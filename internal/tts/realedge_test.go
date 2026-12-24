package tts_test

import (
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
		DefaultVoice:   "zh-CN-YunxiNeural",
		MaxTextRunes:   8000,
		ChunkMaxRunes:  12,
		ChunkBytes:     4096,
		MaxConcurrency: 2,
		QueueTimeout:   30 * time.Second,
		ChunkTimeout:   30 * time.Second,
	}, streamer)

	params, err := tts.NormalizeParams(tts.RawParams{Speed: "15", Voice: "zh-CN-YunxiNeural"}, "zh-CN-YunxiNeural")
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
	bad := params
	bad.Voice = "zh-CN-NotExistNeural"
	_, err = synth.Synthesize(ctx, "测试", bad)
	var e *tts.Error
	if !errors.As(err, &e) || e.Kind != tts.KindBadRequest {
		t.Fatalf("expected KindBadRequest for unknown voice, got %v", err)
	}

	// webm 单段可用
	pWebm, err := tts.NormalizeParams(tts.RawParams{Format: "webm", Voice: "zh-CN-YunxiNeural"}, "zh-CN-YunxiNeural")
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
}
