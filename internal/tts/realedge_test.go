package tts_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/everyx/legado-tts/internal/tts"
	"github.com/everyx/legado-tts/internal/voices"
)

// 真实调用微软 Edge 接口的集成测试，默认跳过：REAL_EDGE=1 go test ./internal/tts -run RealEdge -v
func TestRealEdge(t *testing.T) {
	if os.Getenv("REAL_EDGE") == "" {
		t.Skip("set REAL_EDGE=1 to run against real Edge TTS")
	}
	streamer := &tts.EdgeStreamer{DialTimeout: 20 * time.Second}
	synth := tts.New(tts.Config{
		DefaultVoice:   "edge-zh-CN-YunxiNeural",
		MaxTextRunes:   8000,
		ChunkMaxRunes:  12,
		ChunkBytes:     4096,
		MaxConcurrency: 2,
		QueueTimeout:   30 * time.Second,
		ChunkTimeout:   30 * time.Second,
	}, streamer)

	params, err := tts.NormalizeParams(tts.RawParams{Speed: "15", Voice: "edge-zh-CN-YunxiNeural"}, "edge-zh-CN-YunxiNeural")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := synth.Synthesize(ctx, "第一段测试。第二段带 & 和 <尖括号>。第三段结束。", params)
	if err != nil {
		t.Fatalf("real synthesize failed: %v", err)
	}
	if res.Chunks < 2 {
		t.Fatalf("expected multiple chunks, got %d", res.Chunks)
	}
	if len(res.Audio) < 1000 || res.Audio[0] != 0xFF || res.Audio[1]&0xE0 != 0xE0 {
		t.Fatalf("unexpected audio (len=%d head=% x)", len(res.Audio), res.Audio[:min(4, len(res.Audio))])
	}
	t.Logf("synthesized %d chunks, %d bytes, rate %s", res.Chunks, len(res.Audio), res.EffectiveRate)

	// 不存在音色 → 归类为参数错误，不重试
	bad, err := tts.NormalizeParams(tts.RawParams{Voice: "edge-zh-CN-NotExistNeural"}, "edge-zh-CN-YunxiNeural")
	if err != nil {
		t.Fatal(err)
	}
	_, err = synth.Synthesize(ctx, "测试", bad)
	var e *tts.Error
	if !errors.As(err, &e) || e.Kind != tts.KindBadRequest {
		t.Fatalf("expected KindBadRequest for unknown voice, got %v", err)
	}

	// webm 单段可用
	pWebm, err := tts.NormalizeParams(tts.RawParams{Format: "webm", Voice: "edge-zh-CN-YunxiNeural"}, "edge-zh-CN-YunxiNeural")
	if err != nil {
		t.Fatal(err)
	}
	res, err = synth.Synthesize(ctx, "短文本。", pWebm)
	if err != nil {
		t.Fatalf("webm synthesize failed: %v", err)
	}
	if len(res.Audio) < 4 || res.Audio[0] != 0x1A || res.Audio[1] != 0x45 || res.Audio[2] != 0xDF || res.Audio[3] != 0xA3 {
		t.Fatalf("webm header unexpected: % x", res.Audio[:min(4, len(res.Audio))])
	}

	// 真实音色表
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel2()
	list, err := voices.NewEdgeFetcher("")(ctx2)
	if err != nil || len(list) < 50 {
		t.Fatalf("voices fetch: len=%d err=%v", len(list), err)
	}
	t.Logf("voices: %d", len(list))

	// 流式合成：应更早拿到首字节，且完整输出可解码
	text := "第一句用于流式测试。第二句继续输出内容。第三句带 & 和 <符号>。第四句收尾。"
	pStream, err := tts.NormalizeParams(tts.RawParams{Speed: "10", Voice: "edge-zh-CN-YunxiNeural", Stream: "1"}, "edge-zh-CN-YunxiNeural")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	var firstWrite time.Duration
	startStream := time.Now()
	w := writerFunc(func(b []byte) (int, error) {
		if firstWrite == 0 {
			firstWrite = time.Since(startStream)
		}
		return out.Write(b)
	})
	resStream, err := synth.SynthesizeStream(ctx, text, pStream, w)
	total := time.Since(startStream)
	if err != nil {
		t.Fatalf("real stream synthesize failed: %v", err)
	}
	if resStream.Chunks < 2 {
		t.Fatalf("expected multiple chunks, got %d", resStream.Chunks)
	}
	audio := out.Bytes()
	if len(audio) < 1000 || audio[0] != 0xFF || audio[1]&0xE0 != 0xE0 {
		t.Fatalf("unexpected streamed audio (len=%d)", len(audio))
	}
	if firstWrite == 0 || firstWrite >= total {
		t.Fatalf("expected first byte before completion, first=%v total=%v", firstWrite, total)
	}
	t.Logf("stream: chunks=%d bytes=%d first_byte=%v total=%v", resStream.Chunks, len(audio), firstWrite.Round(time.Millisecond), total.Round(time.Millisecond))
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
