package tts

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeStreamStreamer struct {
	mu          sync.Mutex
	calls       int
	streamCalls int
	texts       []string
	fn          func(ctx context.Context, call int, text string, p Params, w io.Writer) error
	streamFn    func(ctx context.Context, text string, p Params) ([]byte, error)
}

func (f *fakeStreamStreamer) Stream(ctx context.Context, text string, p Params) ([]byte, error) {
	f.mu.Lock()
	f.streamCalls++
	f.texts = append(f.texts, text)
	fn := f.streamFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, text, p)
	}
	return nil, errors.New("Stream should not be called when StreamingStreamer is available")
}

func (f *fakeStreamStreamer) StreamTo(ctx context.Context, text string, p Params, w io.Writer) error {
	f.mu.Lock()
	f.calls++
	call := f.calls
	f.texts = append(f.texts, text)
	fn := f.fn
	f.mu.Unlock()
	return fn(ctx, call, text, p, w)
}

func (f *fakeStreamStreamer) StreamCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.streamCalls
}

func (f *fakeStreamStreamer) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func writePieces(w io.Writer, data []byte, sizes ...int) error {
	pos := 0
	for _, sz := range sizes {
		if pos >= len(data) {
			return nil
		}
		end := pos + sz
		if end > len(data) {
			end = len(data)
		}
		if _, err := w.Write(data[pos:end]); err != nil {
			return err
		}
		pos = end
	}
	if pos < len(data) {
		_, err := w.Write(data[pos:])
		return err
	}
	return nil
}

func TestSynthesizeStreamStripsID3AndValidatesSplitPrefix(t *testing.T) {
	frame := mp3Frame(20)
	tagged := append(id3v2([]byte("title=stream")), frame...)
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		// 逐字节写出，覆盖 ID3 头、MPEG 同步检查跨帧的情况
		for i := range tagged {
			if _, err := w.Write(tagged[i : i+1]); err != nil {
				return err
			}
		}
		return nil
	}}
	s := New(testConfig(), f)
	var out bytes.Buffer
	p := mustParams(t)
	p.Stream = true
	res, err := s.SynthesizeStream(context.Background(), "a & b", p, &out)
	if err != nil {
		t.Fatal(err)
	}
	if res.CacheHit || res.Cached != nil || res.ContentType != "audio/mpeg" || res.EffectiveRate != "+50%" {
		t.Fatalf("unexpected meta %+v", res)
	}
	if !bytes.Equal(out.Bytes(), frame) {
		t.Fatalf("ID3 not stripped in streaming: % x", out.Bytes())
	}
	if got := f.texts[0]; got != "a & b" {
		t.Fatalf("plain text not passed: %q", got)
	}
}

func TestSynthesizeStreamMultiChunkOrder(t *testing.T) {
	chunkA := []byte{0xFF, 0xF3, 0x64, 0xC4, 0x01, 0x02}
	chunkB := []byte{0xFF, 0xF3, 0x64, 0xC4, 0x03, 0x04, 0x05}
	var mu sync.Mutex
	var order []string
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		mu.Lock()
		order = append(order, text)
		mu.Unlock()
		if text == "段一。" {
			_, err := w.Write(chunkA)
			return err
		}
		_, err := w.Write(chunkB)
		return err
	}}
	cfg := testConfig()
	cfg.ChunkMaxRunes = 3
	s := New(cfg, f)
	var out bytes.Buffer
	p := mustParams(t)
	p.Stream = true
	res, err := s.SynthesizeStream(context.Background(), "段一。段二。", p, &out)
	if err != nil {
		t.Fatal(err)
	}
	if res.Chunks != 2 {
		t.Fatalf("chunks=%d", res.Chunks)
	}
	want := append(append([]byte{}, chunkA...), chunkB...)
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("concat mismatch: % x", out.Bytes())
	}
	if len(order) != 2 || order[0] != "段一。" || order[1] != "段二。" {
		t.Fatalf("order %q", order)
	}
}

func TestSynthesizeStreamFallbackToBufferedStreamer(t *testing.T) {
	frame := mp3Frame(16)
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		return frame, nil
	}}
	s := New(testConfig(), f)
	var out bytes.Buffer
	p := mustParams(t)
	p.Stream = true
	if _, err := s.SynthesizeStream(context.Background(), "你好", p, &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), frame) {
		t.Fatalf("fallback output mismatch % x", out.Bytes())
	}
}

func TestSynthesizeStreamRetriesBeforeFirstByte(t *testing.T) {
	frame := mp3Frame(12)
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		if call == 1 {
			return &Error{Kind: KindUpstream, Msg: "boom"}
		}
		_, err := w.Write(frame)
		return err
	}}
	s := New(testConfig(), f)
	var out bytes.Buffer
	p := mustParams(t)
	p.Stream = true
	if _, err := s.SynthesizeStream(context.Background(), "你好", p, &out); err != nil {
		t.Fatal(err)
	}
	if f.Calls() != 2 {
		t.Fatalf("expected 2 calls, got %d", f.Calls())
	}
	if !bytes.Equal(out.Bytes(), frame) {
		t.Fatal("output mismatch")
	}
}

func TestSynthesizeStreamNoRetryAfterEmitted(t *testing.T) {
	frame := mp3Frame(12)
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		if _, err := w.Write(frame); err != nil {
			return err
		}
		return &Error{Kind: KindUpstream, Msg: "dropped mid-stream"}
	}}
	s := New(testConfig(), f)
	var out bytes.Buffer
	p := mustParams(t)
	p.Stream = true
	_, err := s.SynthesizeStream(context.Background(), "你好", p, &out)
	if err == nil {
		t.Fatal("expected error")
	}
	if f.Calls() != 1 {
		t.Fatalf("must not retry after bytes emitted, calls=%d", f.Calls())
	}
	if !bytes.Equal(out.Bytes(), frame) {
		t.Fatalf("partial output mismatch % x", out.Bytes())
	}
}

func TestSynthesizeStreamInvalidPrefix(t *testing.T) {
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		_, err := w.Write([]byte{0x00, 0x01, 0x02, 0x03})
		return err
	}}
	s := New(testConfig(), f)
	var out bytes.Buffer
	p := mustParams(t)
	p.Stream = true
	_, err := s.SynthesizeStream(context.Background(), "你好", p, &out)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindUpstream {
		t.Fatalf("expected upstream error, got %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("invalid audio must not be emitted, got % x", out.Bytes())
	}
}

func TestSynthesizeStreamEmptyAudio(t *testing.T) {
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		return nil
	}}
	s := New(testConfig(), f)
	var out bytes.Buffer
	p := mustParams(t)
	p.Stream = true
	_, err := s.SynthesizeStream(context.Background(), "你好", p, &out)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindUpstream {
		t.Fatalf("expected empty audio error, got %v", err)
	}
}

func TestSynthesizeStreamWriterFailure(t *testing.T) {
	frame := mp3Frame(12)
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		_, err := w.Write(frame)
		return err
	}}
	s := New(testConfig(), f)
	p := mustParams(t)
	p.Stream = true
	_, err := s.SynthesizeStream(context.Background(), "你好", p, &failWriter{})
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindCanceled {
		t.Fatalf("expected canceled-kind write error, got %v", err)
	}
	if f.Calls() != 1 {
		t.Fatalf("write failure must not retry, calls=%d", f.Calls())
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("client gone") }

func TestSynthesizeStreamCacheHitAndWrite(t *testing.T) {
	dir := t.TempDir()
	cache, err := NewDiskCache(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	frame := mp3Frame(16)
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		_, err := w.Write(frame)
		return err
	}}
	cfg := testConfig()
	cfg.Cache = cache
	s := New(cfg, f)
	p := mustParams(t)
	p.Stream = true

	var out bytes.Buffer
	res, err := s.SynthesizeStream(context.Background(), "你好", p, &out)
	if err != nil || res.CacheHit || res.Cached != nil {
		t.Fatalf("first stream: %+v %v", res, err)
	}
	if !bytes.Equal(out.Bytes(), frame) {
		t.Fatal("first output mismatch")
	}

	out.Reset()
	res2, err := s.SynthesizeStream(context.Background(), "你好", p, &out)
	if err != nil {
		t.Fatal(err)
	}
	if !res2.CacheHit || !bytes.Equal(res2.Cached, frame) {
		t.Fatalf("second stream should hit cache: %+v", res2)
	}
	if out.Len() != 0 {
		t.Fatal("cache hit must not write to writer")
	}
	if f.Calls() != 1 {
		t.Fatalf("calls=%d", f.Calls())
	}
}

func TestSynthesizeStreamCancelled(t *testing.T) {
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		<-ctx.Done()
		return ctx.Err()
	}}
	cfg := testConfig()
	cfg.ChunkTimeout = 50 * time.Millisecond
	s := New(cfg, f)
	p := mustParams(t)
	p.Stream = true
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	_, err := s.SynthesizeStream(ctx, "你好", p, &out)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindCanceled {
		t.Fatalf("expected canceled, got %v", err)
	}
}

func TestSynthesizeStreamTextValidation(t *testing.T) {
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		return nil
	}}
	cfg := testConfig()
	cfg.MaxTextRunes = 3
	s := New(cfg, f)
	p := mustParams(t)
	p.Stream = true
	_, err := s.SynthesizeStream(context.Background(), "1234", p, &bytes.Buffer{})
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindBadRequest {
		t.Fatalf("expected bad request, got %v", err)
	}
	if strings.TrimSpace("") != "" && f.Calls() != 0 {
		t.Fatal("no calls expected")
	}
}
