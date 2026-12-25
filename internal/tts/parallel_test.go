package tts

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"
)

func frameWithMarker(marker byte) []byte {
	return []byte{0xFF, 0xF3, 0x64, 0xC4, marker, marker, marker, marker}
}

func markerOf(text string) byte {
	switch text {
	case "段一。":
		return 1
	case "段二。":
		return 2
	case "段三。":
		return 3
	case "段四。":
		return 4
	}
	return 0
}

func TestSynthesizeStreamPipelinedPrefetch(t *testing.T) {
	prefetchDone := make(chan struct{})
	chunkA := frameWithMarker(1)
	chunkB := frameWithMarker(2)
	f := &fakeStreamStreamer{
		fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
			if text != "段一。" {
				return errors.New("unexpected streamed chunk: " + text)
			}
			// 先写出首 4 字节触发预取，再等第二段预完成，证明两者并行
			if _, err := w.Write(chunkA[:4]); err != nil {
				return err
			}
			select {
			case <-prefetchDone:
			case <-time.After(2 * time.Second):
				return errors.New("prefetch did not run concurrently")
			}
			_, err := w.Write(chunkA[4:])
			return err
		},
		streamFn: func(ctx context.Context, text string, p Params) ([]byte, error) {
			if text != "段二。" {
				return nil, errors.New("unexpected prefetched chunk: " + text)
			}
			close(prefetchDone)
			return chunkB, nil
		},
	}
	cfg := testConfig()
	cfg.ChunkMaxRunes = 3
	cfg.ChunkConcurrency = 2
	cfg.MaxConcurrency = 2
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
	if !bytes.Equal(out.Bytes(), append(append([]byte{}, chunkA...), chunkB...)) {
		t.Fatalf("output mismatch: % x", out.Bytes())
	}
	if f.Calls() != 1 || f.StreamCalls() != 1 {
		t.Fatalf("calls=%d streamCalls=%d", f.Calls(), f.StreamCalls())
	}
}

func TestSynthesizeStreamPipelinedOrder(t *testing.T) {
	chunkA := frameWithMarker(1)
	chunkB := frameWithMarker(2)
	chunkC := frameWithMarker(3)
	f := &fakeStreamStreamer{
		fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
			_, err := w.Write(chunkA)
			return err
		},
		streamFn: func(ctx context.Context, text string, p Params) ([]byte, error) {
			switch text {
			case "段二。":
				time.Sleep(40 * time.Millisecond) // 让段三更早完成，验证仍按索引写出
				return chunkB, nil
			case "段三。":
				return chunkC, nil
			}
			return nil, errors.New("unexpected chunk " + text)
		},
	}
	cfg := testConfig()
	cfg.ChunkMaxRunes = 3
	cfg.ChunkConcurrency = 3
	cfg.MaxConcurrency = 3
	s := New(cfg, f)
	var out bytes.Buffer
	p := mustParams(t)
	p.Stream = true
	if _, err := s.SynthesizeStream(context.Background(), "段一。段二。段三。", p, &out); err != nil {
		t.Fatal(err)
	}
	want := append(append(append([]byte{}, chunkA...), chunkB...), chunkC...)
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("order mismatch: % x", out.Bytes())
	}
}

func TestSynthesizeStreamPipelinedPrefetchError(t *testing.T) {
	chunkA := frameWithMarker(1)
	f := &fakeStreamStreamer{
		fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
			_, err := w.Write(chunkA)
			return err
		},
		streamFn: func(ctx context.Context, text string, p Params) ([]byte, error) {
			return nil, &Error{Kind: KindBadRequest, Msg: "prefetch failed"}
		},
	}
	cfg := testConfig()
	cfg.ChunkMaxRunes = 3
	cfg.ChunkConcurrency = 2
	s := New(cfg, f)
	var out bytes.Buffer
	p := mustParams(t)
	p.Stream = true
	_, err := s.SynthesizeStream(context.Background(), "段一。段二。", p, &out)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindBadRequest {
		t.Fatalf("expected prefetch error, got %v", err)
	}
	if !bytes.Equal(out.Bytes(), chunkA) {
		t.Fatalf("chunk0 should already be emitted, got % x", out.Bytes())
	}
}

func TestSynthesizeStreamPipelinedChunk0ErrorBeforeFirstByte(t *testing.T) {
	f := &fakeStreamStreamer{
		fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
			return &Error{Kind: KindBadRequest, Msg: "chunk0 failed"}
		},
		streamFn: func(ctx context.Context, text string, p Params) ([]byte, error) {
			return nil, errors.New("prefetch must not start before first byte")
		},
	}
	cfg := testConfig()
	cfg.ChunkMaxRunes = 3
	cfg.ChunkConcurrency = 2
	s := New(cfg, f)
	var out bytes.Buffer
	p := mustParams(t)
	p.Stream = true
	_, err := s.SynthesizeStream(context.Background(), "段一。段二。", p, &out)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindBadRequest {
		t.Fatalf("expected chunk0 error, got %v", err)
	}
	if f.StreamCalls() != 0 {
		t.Fatalf("prefetch must not run when chunk0 fails before first byte, got %d", f.StreamCalls())
	}
	if out.Len() != 0 {
		t.Fatalf("no bytes should be emitted, got % x", out.Bytes())
	}
}

func TestSynthesizeStreamPipelinedPrefetchErrorCancelsChunk0(t *testing.T) {
	chunk0Canceled := make(chan struct{})
	chunkA := frameWithMarker(1)
	f := &fakeStreamStreamer{
		fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
			if _, err := w.Write(chunkA[:4]); err != nil {
				return err
			}
			<-ctx.Done()
			close(chunk0Canceled)
			return ctx.Err()
		},
		streamFn: func(ctx context.Context, text string, p Params) ([]byte, error) {
			return nil, &Error{Kind: KindBadRequest, Msg: "prefetch failed first"}
		},
	}
	cfg := testConfig()
	cfg.ChunkMaxRunes = 3
	cfg.ChunkConcurrency = 2
	s := New(cfg, f)
	var out bytes.Buffer
	p := mustParams(t)
	p.Stream = true
	_, err := s.SynthesizeStream(context.Background(), "段一。段二。", p, &out)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindBadRequest {
		t.Fatalf("expected prefetch's real error, got %v", err)
	}
	select {
	case <-chunk0Canceled:
	case <-time.After(time.Second):
		t.Fatal("chunk0 was not canceled by prefetch failure")
	}
	if !bytes.Equal(out.Bytes(), chunkA[:4]) {
		t.Fatalf("partial output mismatch: % x", out.Bytes())
	}
}

func TestSynthesizeStreamPipelinedWindow(t *testing.T) {
	releaseChunk0 := make(chan struct{})
	startedChunk4 := make(chan struct{})
	var streamStarted atomic.Int32
	chunkA := frameWithMarker(1)
	chunkB := frameWithMarker(2)
	chunkC := frameWithMarker(3)
	chunkD := frameWithMarker(4)
	f := &fakeStreamStreamer{
		fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
			if _, err := w.Write(chunkA[:4]); err != nil {
				return err
			}
			<-releaseChunk0
			_, err := w.Write(chunkA[4:])
			return err
		},
		streamFn: func(ctx context.Context, text string, p Params) ([]byte, error) {
			switch text {
			case "段二。":
				streamStarted.Add(1)
				return chunkB, nil
			case "段三。":
				streamStarted.Add(1)
				return chunkC, nil
			case "段四。":
				close(startedChunk4)
				return chunkD, nil
			}
			return nil, errors.New("unexpected chunk " + text)
		},
	}
	cfg := testConfig()
	cfg.ChunkMaxRunes = 3
	cfg.ChunkConcurrency = 2 // 预取 worker = 1，窗口 = worker + 1 = 2
	cfg.MaxConcurrency = 4
	s := New(cfg, f)
	var out bytes.Buffer
	done := make(chan error, 1)
	p := mustParams(t)
	p.Stream = true
	go func() {
		_, err := s.SynthesizeStream(context.Background(), "段一。段二。段三。段四。", p, &out)
		done <- err
	}()
	deadline := time.After(2 * time.Second)
	for streamStarted.Load() < 2 {
		select {
		case <-deadline:
			t.Fatal("window-2 prefetch did not start")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	// 窗口已有 2 段在途/待消费，段四（第 4 段）必须等主循环消费完段二后才启动
	time.Sleep(60 * time.Millisecond)
	select {
	case <-startedChunk4:
		t.Fatal("window exceeded: chunk4 started while chunk0 still streaming")
	default:
	}
	close(releaseChunk0)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	want := append(append(append(append([]byte{}, chunkA...), chunkB...), chunkC...), chunkD...)
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("output mismatch: % x", out.Bytes())
	}
}

func TestSynthesizeStreamMaxConcurrencyOneIsSequential(t *testing.T) {
	chunkA := frameWithMarker(1)
	chunkB := frameWithMarker(2)
	f := &fakeStreamStreamer{
		fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
			if text == "段一。" {
				_, err := w.Write(chunkA)
				return err
			}
			_, err := w.Write(chunkB)
			return err
		},
		streamFn: func(ctx context.Context, text string, p Params) ([]byte, error) {
			return nil, errors.New("prefetch must not run when MaxConcurrency=1")
		},
	}
	cfg := testConfig()
	cfg.ChunkMaxRunes = 3
	cfg.ChunkConcurrency = 2
	cfg.MaxConcurrency = 1
	s := New(cfg, f)
	var out bytes.Buffer
	p := mustParams(t)
	p.Stream = true
	if _, err := s.SynthesizeStream(context.Background(), "段一。段二。", p, &out); err != nil {
		t.Fatal(err)
	}
	if f.Calls() != 2 || f.StreamCalls() != 0 {
		t.Fatalf("calls=%d streamCalls=%d", f.Calls(), f.StreamCalls())
	}
	if !bytes.Equal(out.Bytes(), append(append([]byte{}, chunkA...), chunkB...)) {
		t.Fatalf("output mismatch: % x", out.Bytes())
	}
}

func TestSynthesizeIsSequential(t *testing.T) {
	var active, maxActive atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		cur := active.Add(1)
		defer active.Add(-1)
		for {
			old := maxActive.Load()
			if cur <= old || maxActive.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		return frameWithMarker(markerOf(text)), nil
	}}
	cfg := testConfig()
	cfg.ChunkMaxRunes = 3
	cfg.ChunkConcurrency = 4
	cfg.MaxConcurrency = 4
	s := New(cfg, f)
	res, err := s.Synthesize(context.Background(), "段一。段二。段三。", mustParams(t))
	if err != nil {
		t.Fatal(err)
	}
	if maxActive.Load() != 1 {
		t.Fatalf("non-stream synthesis must be sequential, maxActive=%d", maxActive.Load())
	}
	want := append(append(frameWithMarker(1), frameWithMarker(2)...), frameWithMarker(3)...)
	if !bytes.Equal(res.Audio, want) {
		t.Fatalf("output order mismatch: % x", res.Audio)
	}
}
