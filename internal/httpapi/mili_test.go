package httpapi

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/everyx/legado-tts/internal/mili"
	"github.com/everyx/legado-tts/internal/tts"
	"github.com/everyx/legado-tts/internal/voices"
)

func makeTestWAV(samples []int16) []byte {
	dataLen := len(samples) * 2
	b := make([]byte, 44+dataLen)
	copy(b[0:4], "RIFF")
	binary.LittleEndian.PutUint32(b[4:8], uint32(36+dataLen))
	copy(b[8:12], "WAVE")
	copy(b[12:16], "fmt ")
	binary.LittleEndian.PutUint32(b[16:20], 16)
	binary.LittleEndian.PutUint16(b[20:22], 1)
	binary.LittleEndian.PutUint16(b[22:24], 1)
	binary.LittleEndian.PutUint32(b[24:28], 24000)
	binary.LittleEndian.PutUint32(b[28:32], 48000)
	binary.LittleEndian.PutUint16(b[32:34], 2)
	binary.LittleEndian.PutUint16(b[34:36], 16)
	copy(b[36:40], "data")
	binary.LittleEndian.PutUint32(b[40:44], uint32(dataLen))
	for i, s := range samples {
		binary.LittleEndian.PutUint16(b[44+i*2:], uint16(s))
	}
	return b
}

type miliTestEnv struct {
	handler    http.Handler
	edgeStream *recorderStreamer
	miliStream *recorderStreamer
	miliSynth  *tts.Synthesizer
	edgeSynth  *tts.Synthesizer
}

func newMiliTestEnv(t *testing.T, enabled bool, miliMaxText int) *miliTestEnv {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	edgeStream := &recorderStreamer{}
	edgeSynth := tts.New(tts.Config{
		DefaultVoice: "edge-zh-CN-YunxiNeural", MaxTextRunes: 100, ChunkMaxRunes: 20, ChunkBytes: 200,
		MaxConcurrency: 2, QueueTimeout: 200 * time.Millisecond, ChunkTimeout: 2 * time.Second,
		RetryBudget: 100 * time.Millisecond, Logger: logger,
	}, edgeStream)

	var miliStream *recorderStreamer
	var miliSynth *tts.Synthesizer
	var miliVoices []string
	var static []voices.Voice
	if enabled {
		miliStream = &recorderStreamer{streamBufFn: func(ctx context.Context, text string, p tts.Params) ([]byte, error) {
			return makeTestWAV([]int16{1, 2, 3}), nil
		}}
		miliSynth = tts.New(tts.Config{
			MaxTextRunes: 100, ChunkMaxRunes: 20, ChunkBytes: 200,
			MaxConcurrency: 1, QueueTimeout: 200 * time.Millisecond, ChunkTimeout: 2 * time.Second,
			RetryBudget: 2 * time.Second, MaxAttempts: 1, Logger: logger,
		}, miliStream)
		miliVoices = []string{"suqing", "linxi", "luchuan"}
		static = mili.VoiceEntries(miliVoices)
	}
	fetch := func(ctx context.Context) ([]voices.Voice, error) {
		return []voices.Voice{
			{ShortName: "edge-zh-CN-YunxiNeural", Locale: "zh-CN", Gender: "Male", FriendlyName: "Yunxi"},
			{ShortName: "edge-zh-CN-XiaoyiNeural", Locale: "zh-CN", Gender: "Female", FriendlyName: "Xiaoyi"},
		}, nil
	}
	voiceSvc := voices.NewWithStatic(fetch, time.Hour, static)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := voiceSvc.List(ctx); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		DefaultVoice:     "edge-zh-CN-YunxiNeural",
		MaxTextRunes:     100,
		Synthesizer:      edgeSynth,
		Voices:           voiceSvc,
		Logger:           logger,
		MiliVoices:       miliVoices,
		MiliMaxTextRunes: miliMaxText,
	}
	if enabled {
		cfg.MiliSynthesizer = miliSynth
	}
	return &miliTestEnv{
		handler:    New(cfg),
		edgeStream: edgeStream,
		miliStream: miliStream,
		miliSynth:  miliSynth,
		edgeSynth:  edgeSynth,
	}
}

func TestMiliDisabledVoiceRejected(t *testing.T) {
	env := newMiliTestEnv(t, false, 0)
	resp := doReq(t, env.handler, http.MethodGet, "/tts?text=hi&voice=mili-suqing", "", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "mili 引擎未启用") {
		t.Fatalf("body=%q", b)
	}
	if len(env.edgeStream.Texts()) != 0 {
		t.Fatal("edge upstream should not be called")
	}
}

func TestMiliWAVRequestAlwaysHasExactContentLength(t *testing.T) {
	env := newMiliTestEnv(t, true, 20)
	for _, target := range []string{
		"/tts?text=hi&voice=mili-suqing",
		"/tts?text=hi&voice=mili-linxi&stream=1",
		"/tts?text=hi&voice=mili-luchuan&format=wav&volume=+0%25&pitch=+0%25",
	} {
		resp := doReq(t, env.handler, http.MethodGet, target, "", nil, nil)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("%s status=%d body=%s", target, resp.StatusCode, body)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "audio/wav" {
			t.Fatalf("%s content-type=%q", target, ct)
		}
		if cl := resp.Header.Get("Content-Length"); cl != "50" || len(body) != 50 {
			t.Fatalf("%s content-length=%q body=%d", target, cl, len(body))
		}
		if string(body[:4]) != "RIFF" || string(body[8:12]) != "WAVE" {
			t.Fatalf("%s invalid wav", target)
		}
	}
	if len(env.edgeStream.Texts()) != 0 {
		t.Fatal("edge upstream should not be called")
	}
	if env.miliStream.StreamCalls() != 0 {
		t.Fatalf("mili must use buffered path, streamCalls=%d", env.miliStream.StreamCalls())
	}
}

func TestMiliRequestValidationMatrix(t *testing.T) {
	env := newMiliTestEnv(t, true, 20)
	cases := []struct {
		target string
		status int
		substr string
	}{
		{"/tts?text=hi&voice=mili-suqing&format=mp3", 400, "仅支持 format=wav"},
		{"/tts?text=hi&voice=mili-suqing&format=webm", 400, "仅支持 format=wav"},
		{"/tts?text=hi&voice=mili-suqing&volume=+10%25", 400, "不支持 volume"},
		{"/tts?text=hi&voice=mili-suqing&pitch=+10Hz", 400, "不支持 pitch"},
		{"/tts?text=hi&voice=mili-ghost", 400, "不存在"},
		{"/tts?text=hi&voice=MILI-suqing", 400, "小写"},
		{"/tts?text=" + strings.Repeat("a", 101) + "&voice=bad%27", 413, "文本过长"},
		{"/tts?text=123456789012345678901&voice=mili-suqing", 413, "文本过长"},
		{"/tts?text=" + strings.Repeat("a", 101), 413, "文本过长"},
	}
	for _, c := range cases {
		resp := doReq(t, env.handler, http.MethodGet, c.target, "", nil, nil)
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != c.status || !strings.Contains(string(b), c.substr) {
			t.Fatalf("%s status=%d body=%q want %d/%q", c.target, resp.StatusCode, b, c.status, c.substr)
		}
	}
}

func TestMiliHealthAndVoices(t *testing.T) {
	env := newMiliTestEnv(t, true, 0)
	resp := doReq(t, env.handler, http.MethodGet, "/healthz", "", nil, nil)
	defer resp.Body.Close()
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatal(err)
	}
	mh, ok := m["mili"].(map[string]any)
	if !ok || mh["enabled"] != true || mh["ready"] != true {
		t.Fatalf("health mili=%v", m["mili"])
	}
	for _, k := range []string{"inflight", "queued", "flights", "waiters"} {
		if _, ok := mh[k]; !ok {
			t.Fatalf("mili health missing %s", k)
		}
	}
	resp2 := doReq(t, env.handler, http.MethodGet, "/voices?locale=zh-CN&q=mili", "", nil, nil)
	body, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	var list []voices.Voice
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 3 || list[0].ShortName != "mili-suqing" {
		t.Fatalf("voices=%+v", list)
	}

	disabled := newMiliTestEnv(t, false, 0)
	resp3 := doReq(t, disabled.handler, http.MethodGet, "/healthz", "", nil, nil)
	defer resp3.Body.Close()
	var md map[string]any
	_ = json.NewDecoder(resp3.Body).Decode(&md)
	dm, ok := md["mili"].(map[string]any)
	if !ok || dm["enabled"] != false || dm["ready"] != false {
		t.Fatalf("disabled health mili=%v", md["mili"])
	}
}
