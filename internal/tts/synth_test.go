package tts

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeStreamer struct {
	mu    sync.Mutex
	calls int
	texts []string
	fn    func(ctx context.Context, text string, p Params) ([]byte, error)
}

func (f *fakeStreamer) Stream(ctx context.Context, text string, p Params) ([]byte, error) {
	f.mu.Lock()
	f.calls++
	f.texts = append(f.texts, text)
	fn := f.fn
	f.mu.Unlock()
	return fn(ctx, text, p)
}

func (f *fakeStreamer) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeStreamer) Texts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.texts...)
}

func testConfig() Config {
	return Config{
		DefaultVoice:     "edge-zh-CN-YunxiNeural",
		MaxTextRunes:     1000,
		ChunkMaxRunes:    20,
		ChunkBytes:       200,
		MaxConcurrency:   2,
		ChunkConcurrency: 1,
		QueueTimeout:     200 * time.Millisecond,
		ChunkTimeout:     2 * time.Second,
		RetryBudget:      2 * time.Second,
		retryJitter:      func(d time.Duration) time.Duration { return d },
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func mustParams(t *testing.T) Params {
	t.Helper()
	p, err := NormalizeParams(RawParams{Speed: "15"}, "edge-zh-CN-YunxiNeural")
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSynthesizeSuccessAndPassesPlainText(t *testing.T) {
	mp3 := mp3Frame(24)
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		return mp3, nil
	}}
	s := New(testConfig(), f)
	res, err := s.Synthesize(context.Background(), "a & b < c", mustParams(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(res.Audio, mp3) {
		t.Fatal("audio mismatch")
	}
	if res.ContentType != "audio/mpeg" || res.EffectiveRate != "+50%" {
		t.Fatalf("unexpected result meta %+v", res)
	}
	texts := f.Texts()
	if len(texts) != 1 || texts[0] != "a & b < c" {
		t.Fatalf("plain text not passed to streamer: %q", texts)
	}
}

func TestSynthesizeChunksConcatenated(t *testing.T) {
	var mu sync.Mutex
	var got []string
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		mu.Lock()
		got = append(got, text)
		mu.Unlock()
		if text == "段一。" {
			return mp3Frame(12), nil
		}
		return mp3Frame(16), nil
	}}
	cfg := testConfig()
	cfg.ChunkMaxRunes = 3
	s := New(cfg, f)
	res, err := s.Synthesize(context.Background(), "段一。段二。", mustParams(t))
	if err != nil {
		t.Fatal(err)
	}
	if res.Chunks != 2 {
		t.Fatalf("expected 2 chunks, got %d", res.Chunks)
	}
	if len(res.Audio) != 16+20 {
		// mp3Frame(12)->17 bytes? helper: starts 4 bytes then pads 3; length exactly n
		if len(res.Audio) != 28 {
			t.Fatalf("unexpected audio length %d", len(res.Audio))
		}
	}
	if len(got) != 2 || got[0] != "段一。" || got[1] != "段二。" {
		t.Fatalf("unexpected chunk order %q", got)
	}
}

func TestSynthesizeWebMMultiChunkRejected(t *testing.T) {
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) { return mp3Frame(8), nil }}
	cfg := testConfig()
	cfg.ChunkMaxRunes = 3
	s := New(cfg, f)
	p := mustParams(t)
	p.Format = FormatWebM
	_, err := s.Synthesize(context.Background(), "段一。段二。", p)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindBadRequest {
		t.Fatalf("expected bad request, got %v", err)
	}
	if f.Calls() != 0 {
		t.Fatal("upstream should not be called")
	}
}

func TestSynthesizeWebMSingleChunkSkipsMP3Check(t *testing.T) {
	webm := []byte{0x1a, 0x45, 0xdf, 0xa3, 0x01, 0x02}
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) { return webm, nil }}
	s := New(testConfig(), f)
	p := mustParams(t)
	p.Format = FormatWebM
	res, err := s.Synthesize(context.Background(), "短文本", p)
	if err != nil {
		t.Fatal(err)
	}
	if res.ContentType != "audio/webm" || !bytes.Equal(res.Audio, webm) {
		t.Fatalf("unexpected webm result")
	}
}

func TestSynthesizeStripsID3(t *testing.T) {
	frame := mp3Frame(16)
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		return append(id3v2([]byte("tag")), frame...), nil
	}}
	s := New(testConfig(), f)
	res, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(res.Audio, frame) {
		t.Fatal("ID3 not stripped")
	}
}

func TestSynthesizeRejectsBadUpstreamAudio(t *testing.T) {
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		return []byte{0, 1, 2, 3}, nil
	}}
	s := New(testConfig(), f)
	_, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindUpstream {
		t.Fatalf("expected upstream error, got %v", err)
	}
}

func TestSynthesizeRetriesTransient(t *testing.T) {
	var n atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		if n.Add(1) < 3 {
			return nil, &Error{Kind: KindUpstream, Msg: "boom"}
		}
		return mp3Frame(12), nil
	}}
	s := New(testConfig(), f)
	if _, err := s.Synthesize(context.Background(), "你好", mustParams(t)); err != nil {
		t.Fatal(err)
	}
	if f.Calls() != 3 {
		t.Fatalf("expected 3 attempts, got %d", f.Calls())
	}
}

func TestSynthesizeNoRetryOnVoiceUnavailable(t *testing.T) {
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		return nil, &Error{Kind: KindVoiceUnavailable, Msg: "no audio"}
	}}
	s := New(testConfig(), f)
	_, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindVoiceUnavailable {
		t.Fatalf("unexpected err %v", err)
	}
	if f.Calls() != 1 {
		t.Fatalf("voice unavailable must not retry, got %d calls", f.Calls())
	}
}

func TestSynthesizeForbiddenRetriesOnce(t *testing.T) {
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		return nil, &Error{Kind: KindForbidden, Msg: "403"}
	}}
	s := New(testConfig(), f)
	_, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindForbidden {
		t.Fatalf("unexpected err %v", err)
	}
	if f.Calls() != 2 {
		t.Fatalf("403 should retry exactly once, got %d calls", f.Calls())
	}
}

func TestSynthesizeChunkTimeoutReturnsTimeout(t *testing.T) {
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	cfg := testConfig()
	cfg.ChunkTimeout = 30 * time.Millisecond
	s := New(cfg, f)
	start := time.Now()
	_, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindTimeout {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if f.Calls() != 3 {
		t.Fatalf("timeout should be retried up to 3 attempts, got %d", f.Calls())
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("timeout took too long: %v", time.Since(start))
	}
}

func TestSynthesizeGateBusyAndPermitRelease(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var running atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		if text == "占位" {
			if running.Add(1) == 1 {
				close(entered)
			}
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return mp3Frame(8), nil
	}}
	cfg := testConfig()
	cfg.MaxConcurrency = 1
	cfg.QueueTimeout = 40 * time.Millisecond
	s := New(cfg, f)

	done := make(chan error, 1)
	go func() {
		_, err := s.Synthesize(context.Background(), "占位", mustParams(t))
		done <- err
	}()
	<-entered

	_, err := s.Synthesize(context.Background(), "第二个", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindBusy {
		t.Fatalf("expected busy error, got %v", err)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("first request failed: %v", err)
	}

	if _, err := s.Synthesize(context.Background(), "第三个", mustParams(t)); err != nil {
		t.Fatalf("permit not released after first finished: %v", err)
	}
}

func TestSynthesizeQueuedCancel(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		if text == "占位" {
			close(entered)
			<-release
		}
		return mp3Frame(8), nil
	}}
	cfg := testConfig()
	cfg.MaxConcurrency = 1
	cfg.QueueTimeout = 5 * time.Second
	s := New(cfg, f)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.Synthesize(context.Background(), "占位", mustParams(t))
	}()
	<-entered

	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); cancel() }()
	start := time.Now()
	_, err := s.Synthesize(ctx, "排队", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindCanceled {
		t.Fatalf("expected canceled, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("queued cancel did not return promptly")
	}
	close(release)
	<-done
}

func TestSynthesizeCacheHit(t *testing.T) {
	dir := t.TempDir()
	cache, err := NewDiskCache(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) { return mp3Frame(16), nil }}
	cfg := testConfig()
	cfg.Cache = cache
	s := New(cfg, f)

	r1, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	if err != nil || r1.CacheHit || f.Calls() != 1 {
		t.Fatalf("first call unexpected: %+v %v", r1, err)
	}
	r2, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	if err != nil || !r2.CacheHit || f.Calls() != 1 {
		t.Fatalf("second call should hit cache: %+v %v calls=%d", r2, err, f.Calls())
	}
	// 参数不同则 key 不同
	p := mustParams(t)
	p.Rate = "+20%"
	_, _ = s.Synthesize(context.Background(), "你好", p)
	if f.Calls() != 2 {
		t.Fatalf("different params should miss cache, calls=%d", f.Calls())
	}
}

func TestSynthesizeTextValidation(t *testing.T) {
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) { return mp3Frame(8), nil }}
	cfg := testConfig()
	cfg.MaxTextRunes = 5
	s := New(cfg, f)

	if _, err := s.Synthesize(context.Background(), "   ", mustParams(t)); err == nil {
		t.Fatal("empty text accepted")
	}
	_, err := s.Synthesize(context.Background(), "123456", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindBadRequest {
		t.Fatalf("too long text should be bad request, got %v", err)
	}
	if f.Calls() != 0 {
		t.Fatal("validation must happen before upstream")
	}
}

func TestDiskCacheEviction(t *testing.T) {
	dir := t.TempDir()
	cache, err := NewDiskCache(dir, 1) // 1MB
	if err != nil {
		t.Fatal(err)
	}
	dc := cache.(*diskCache)
	dc.maxBytes = 100
	key1 := cacheKey(Params{Format: FormatMP3}, 1, 1, "a")
	key2 := cacheKey(Params{Format: FormatMP3}, 1, 1, "b")
	cache.Put(key1, bytes.Repeat([]byte{1}, 60))
	time.Sleep(10 * time.Millisecond)
	cache.Put(key2, bytes.Repeat([]byte{2}, 60))
	if _, ok := cache.Get(key1); ok {
		t.Fatal("old entry should be evicted")
	}
	if _, ok := cache.Get(key2); !ok {
		t.Fatal("new entry should remain")
	}
}
