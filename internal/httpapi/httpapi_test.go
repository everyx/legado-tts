package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/everyx/legado-tts/internal/tts"
	"github.com/everyx/legado-tts/internal/voiceid"
	"github.com/everyx/legado-tts/internal/voices"
)

var testFrame = []byte{0xFF, 0xF3, 0x64, 0xC4, 0x11, 0x22, 0x33, 0x44}

type recorderStreamer struct {
	mu          sync.Mutex
	texts       []string
	params      []tts.Params
	err         error
	streamCalls int
	streamFn    func(ctx context.Context, text string, p tts.Params, w io.Writer) error
	streamBufFn func(ctx context.Context, text string, p tts.Params) ([]byte, error)
}

func (r *recorderStreamer) Stream(ctx context.Context, text string, p tts.Params) ([]byte, error) {
	r.mu.Lock()
	r.texts = append(r.texts, text)
	r.params = append(r.params, p)
	err := r.err
	bufFn := r.streamBufFn
	r.mu.Unlock()
	if bufFn != nil {
		return bufFn(ctx, text, p)
	}
	if err != nil {
		return nil, err
	}
	return testFrame, nil
}

func (r *recorderStreamer) StreamTo(ctx context.Context, text string, p tts.Params, w io.Writer) error {
	r.mu.Lock()
	r.texts = append(r.texts, text)
	r.params = append(r.params, p)
	r.streamCalls++
	fn := r.streamFn
	err := r.err
	r.mu.Unlock()
	if fn != nil {
		return fn(ctx, text, p, w)
	}
	if err != nil {
		return err
	}
	_, werr := w.Write(testFrame)
	return werr
}

func (r *recorderStreamer) Texts() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.texts...)
}

func (r *recorderStreamer) StreamCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.streamCalls
}

func (r *recorderStreamer) Params() []tts.Params {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]tts.Params(nil), r.params...)
}

type testEnv struct {
	handler http.Handler
	stream  *recorderStreamer
	synth   *tts.Synthesizer
}

func newEnv(t *testing.T, opts ...func(*tts.Config)) *testEnv {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	return newEnvWithLogger(t, logger, opts...)
}

func newEnvWithLogger(t *testing.T, logger *slog.Logger, opts ...func(*tts.Config)) *testEnv {
	t.Helper()
	stream := &recorderStreamer{}
	cfg := tts.Config{
		DefaultVoice:   "edge-zh-CN-YunxiNeural",
		MaxTextRunes:   100,
		ChunkMaxRunes:  20,
		ChunkBytes:     200,
		MaxConcurrency: 2,
		QueueTimeout:   200 * time.Millisecond,
		ChunkTimeout:   2 * time.Second,
		RetryBudget:    100 * time.Millisecond,
		Logger:         logger,
	}
	for _, o := range opts {
		o(&cfg)
	}
	synth := tts.New(cfg, stream)
	voiceSvc := voices.New(func(ctx context.Context) ([]voices.Voice, error) {
		return []voices.Voice{
			{ShortName: "edge-zh-CN-YunxiNeural", Locale: "zh-CN", Gender: "Male", FriendlyName: "Yunxi"},
			{ShortName: "edge-zh-CN-XiaoyiNeural", Locale: "zh-CN", Gender: "Female", FriendlyName: "Xiaoyi"},
		}, nil
	}, time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := voiceSvc.List(ctx); err != nil {
		t.Fatal(err)
	}
	h := New(Config{
		DefaultVoice: cfg.DefaultVoice,
		MaxTextRunes: cfg.MaxTextRunes,
		Synthesizer:  synth,
		Voices:       voiceSvc,
		Logger:       logger,
	})
	return &testEnv{handler: h, stream: stream, synth: synth}
}

func TestEdgePrefixedVoiceStripsBaseForUpstream(t *testing.T) {
	env := newEnv(t)
	resp := doReq(t, env.handler, http.MethodGet, "/tts?text=hi&voice=edge-zh-CN-XiaoyiNeural", "", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	ps := env.stream.Params()
	if len(ps) != 1 {
		t.Fatalf("stream params=%+v", ps)
	}
	p := ps[0]
	if p.Engine != voiceid.EngineEdge || p.Voice != "edge-zh-CN-XiaoyiNeural" || p.BaseVoice != "zh-CN-XiaoyiNeural" {
		t.Fatalf("params=%+v", p)
	}
}

func doReq(t *testing.T, h http.Handler, method, target, contentType string, body []byte, headers map[string]string) *http.Response {
	t.Helper()
	var r *http.Request
	if body != nil {
		r = httptest.NewRequest(method, target, bytes.NewReader(body))
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Result()
}

func TestGETTTSSuccessContract(t *testing.T) {
	env := newEnv(t)
	resp := doReq(t, env.handler, http.MethodGet, "/tts?text=%E4%BD%A0%E5%A5%BD&speed=15", "", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "audio/mpeg" {
		t.Fatalf("content type %q", ct)
	}
	if resp.Header.Get("Content-Length") != "8" {
		t.Fatalf("content-length %q", resp.Header.Get("Content-Length"))
	}
	if resp.Header.Get("X-Rate") != "+50%" || resp.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("unexpected headers: %v", resp.Header)
	}
	if resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("cache-control %q", resp.Header.Get("Cache-Control"))
	}
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(body, testFrame) {
		t.Fatalf("body mismatch % x", body)
	}
}

func TestGETTTSPassesPlainTextToStreamer(t *testing.T) {
	env := newEnv(t)
	resp := doReq(t, env.handler, http.MethodGet, "/tts?text=a%20%26%20b%20%3C%20c", "", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	texts := env.stream.Texts()
	if len(texts) != 1 || texts[0] != "a & b < c" {
		t.Fatalf("plain text %q", texts)
	}
}

func TestTTSErrorContractPlainText(t *testing.T) {
	env := newEnv(t)
	cases := []struct {
		name   string
		target string
		status int
		substr string
	}{
		{"missing text", "/tts", 400, "text 不能为空"},
		{"bad rate", "/tts?text=hi&rate=fast", 400, "rate 不合法"},
		{"unknown voice", "/tts?text=hi&voice=edge-zh-CN-GhostNeural", 400, "不存在"},
		{"invalid voice chars", "/tts?text=hi&voice=zh%27%3E", 400, "voice 不合法"},
		{"unprefixed voice", "/tts?text=hi&voice=zh-CN-XiaoyiNeural", 400, "voice 不合法"},
		{"uppercase prefix", "/tts?text=hi&voice=EDGE-zh-CN-XiaoyiNeural", 400, "前缀"},
		{"bare percent", "/tts?text=hi&rate=10%25%25", 400, ""},
		{"speed zero", "/tts?text=hi&speed=0", 400, "speed 超出范围"},
		{"edge rejects wav", "/tts?text=hi&format=wav", 400, "format=wav 仅 mili"},
		{"too long", "/tts?text=" + strings.Repeat("a", 101), 413, "文本过长"},
		{"webm multi chunk", "/tts?text=" + strings.Repeat("a", 25) + "&format=webm", 400, "webm"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.name == "bare percent" {
				c.target = "/tts?text=hi&rate=10%"
				c.substr = "编码非法"
			}
			resp := doReq(t, env.handler, http.MethodGet, c.target, "", nil, nil)
			defer resp.Body.Close()
			if resp.StatusCode != c.status {
				b, _ := io.ReadAll(resp.Body)
				t.Fatalf("status got %d want %d body=%s", resp.StatusCode, c.status, b)
			}
			ct := resp.Header.Get("Content-Type")
			if !strings.HasPrefix(ct, "text/plain") {
				t.Fatalf("error content-type must be text/plain, got %q", ct)
			}
			b, _ := io.ReadAll(resp.Body)
			if len(b) == 0 || b[len(b)-1] != '\n' {
				t.Fatalf("error body should end with newline: %q", b)
			}
			if c.substr != "" && !strings.Contains(string(b), c.substr) {
				t.Fatalf("body %q missing %q", b, c.substr)
			}
		})
	}
}

func TestTTSUpstreamErrorMapping(t *testing.T) {
	env := newEnv(t, func(c *tts.Config) { c.ChunkTimeout = 20 * time.Millisecond })
	env.stream.err = &tts.Error{Kind: tts.KindTimeout, Msg: "上游合成超时"}
	resp := doReq(t, env.handler, http.MethodGet, "/tts?text=hi", "", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("timeout should map to 504, got %d", resp.StatusCode)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("content type %q", resp.Header.Get("Content-Type"))
	}
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "超时") {
		t.Fatalf("body %q", b)
	}
}

func TestTTSPostJSONAndNumberSpeed(t *testing.T) {
	env := newEnv(t)
	payload := `{"text":"第一行\n\"引号\" & <尖括号>","speed":10.0}`
	resp := doReq(t, env.handler, http.MethodPost, "/tts", "application/json", []byte(payload), nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d body=%s", resp.StatusCode, b)
	}
	texts := env.stream.Texts()
	if len(texts) != 1 || !strings.Contains(texts[0], `& <尖括号>`) || !strings.Contains(texts[0], "\"引号\"") || !strings.Contains(texts[0], "\n") {
		t.Fatalf("unexpected upstream text %q", texts)
	}
}

func TestTTSPostForm(t *testing.T) {
	env := newEnv(t)
	body := []byte("text=" + "%E4%BD%A0%E5%A5%BD" + "&speed=15&voice=edge-zh-CN-XiaoyiNeural")
	resp := doReq(t, env.handler, http.MethodPost, "/tts", "application/x-www-form-urlencoded", body, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d body=%s", resp.StatusCode, b)
	}
}

func TestTTSAuth(t *testing.T) {
	env := newEnv(t)
	h := New(Config{
		DefaultVoice: "edge-zh-CN-YunxiNeural",
		MaxTextRunes: 100,
		AuthToken:    "s3cret",
		Synthesizer:  env.synth,
		Voices:       voices.New(func(ctx context.Context) ([]voices.Voice, error) { return nil, errors.New("no") }, time.Hour),
	})
	resp := doReq(t, h, http.MethodGet, "/tts?text=hi", "", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != 401 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("unauthorized: %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	resp = doReq(t, h, http.MethodGet, "/tts?text=hi", "", nil, map[string]string{"Authorization": "Bearer s3cret"})
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("authorized request failed: %d", resp.StatusCode)
	}
}

func TestTTSBodyTooLarge(t *testing.T) {
	env := newEnv(t)
	big := `{"text":"` + strings.Repeat("a", maxBodyBytes+10) + `"}`
	resp := doReq(t, env.handler, http.MethodPost, "/tts", "application/json", []byte(big), nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d body=%s", resp.StatusCode, b)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("content type %q", resp.Header.Get("Content-Type"))
	}
}

func TestTTSCacheHeaderHIT(t *testing.T) {
	dir := t.TempDir()
	cache, err := tts.NewDiskCache(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	env := newEnv(t, func(c *tts.Config) { c.Cache = cache })
	for i, want := range []string{"MISS", "HIT"} {
		resp := doReq(t, env.handler, http.MethodGet, "/tts?text=hi", "", nil, nil)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("req %d status %d", i, resp.StatusCode)
		}
		if got := resp.Header.Get("X-Cache"); got != want {
			t.Fatalf("req %d X-Cache got %q want %q", i, got, want)
		}
	}
}

func TestTTSVoiceFallbackWhenListUnavailable(t *testing.T) {
	stream := &recorderStreamer{}
	synth := tts.New(tts.Config{
		DefaultVoice: "edge-zh-CN-YunxiNeural", MaxTextRunes: 100, ChunkMaxRunes: 20, ChunkBytes: 200,
		MaxConcurrency: 1, QueueTimeout: time.Second, ChunkTimeout: time.Second,
	}, stream)
	voiceSvc := voices.New(func(ctx context.Context) ([]voices.Voice, error) {
		return nil, errors.New("voices down")
	}, time.Hour)
	h := New(Config{
		DefaultVoice: "edge-zh-CN-YunxiNeural", MaxTextRunes: 100,
		Synthesizer: synth, Voices: voiceSvc,
	})
	resp := doReq(t, h, http.MethodGet, "/tts?text=hi", "", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("synthesis should not block on voice list, status %d", resp.StatusCode)
	}
	// /voices 无缓存时返回 503 text/plain
	resp = doReq(t, h, http.MethodGet, "/voices", "", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("voices unavailable: %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}

func TestVoicesEndpoint(t *testing.T) {
	env := newEnv(t)
	resp := doReq(t, env.handler, http.MethodGet, "/voices?locale=zh-CN&q=xiaoyi", "", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var got []voices.Voice
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ShortName != "edge-zh-CN-XiaoyiNeural" {
		t.Fatalf("unexpected voices %+v", got)
	}
}

func TestVoicesEndpointRestrictedByAuth(t *testing.T) {
	env := newEnv(t)
	h := New(Config{
		DefaultVoice: "edge-zh-CN-YunxiNeural", MaxTextRunes: 100, AuthToken: "t",
		Synthesizer: env.synth,
		Voices:      voices.New(func(ctx context.Context) ([]voices.Voice, error) { return []voices.Voice{{ShortName: "x"}}, nil }, time.Hour),
	})
	resp := doReq(t, h, http.MethodGet, "/voices", "", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("/voices should stay open, got %d", resp.StatusCode)
	}
}

func TestHealthz(t *testing.T) {
	env := newEnv(t)
	resp := doReq(t, env.handler, http.MethodGet, "/healthz", "", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"voicesCached", "inflight", "queued", "flights", "waiters"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("missing key %q in %v", k, m)
		}
	}
	if m["voicesCached"] != true {
		t.Fatalf("voicesCached=%v", m["voicesCached"])
	}
}
