package tts

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRequestKeyMatchesPreparedKey(t *testing.T) {
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		return mp3Frame(12), nil
	}}
	s := New(testConfig(), f)
	p := mustParams(t)
	for _, text := range []string{"  a & b < c > d  ", "第一段。\r\n第二段\t结束", "  你好  "} {
		prep, err := s.prepare(text, p)
		if err != nil {
			t.Fatalf("prepare %q: %v", text, err)
		}
		if got := s.RequestKey(text, p); got != prep.key[:12] {
			t.Fatalf("RequestKey(%q)=%q, want %q", text, got, prep.key[:12])
		}
	}
	if got := s.RequestKey("", p); len(got) != 12 {
		t.Fatalf("empty RequestKey length=%d, want 12", len(got))
	}
}

func TestRetryBudgetRecoversTransientAndLogsState(t *testing.T) {
	var calls atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		switch calls.Add(1) {
		case 1:
			return nil, &Error{Kind: KindUpstream, Msg: "reset", Err: io.ErrUnexpectedEOF}
		case 2:
			return nil, &Error{Kind: KindTimeout, Msg: "slow", Err: context.DeadlineExceeded}
		default:
			return mp3Frame(16), nil
		}
	}}
	s := New(testConfig(), f)
	res, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Audio) != 16 || calls.Load() != 3 {
		t.Fatalf("audio len=%d calls=%d", len(res.Audio), calls.Load())
	}
}

func TestRetryBudgetExhaustedReturnsLastErr(t *testing.T) {
	cause := io.ErrUnexpectedEOF
	var calls atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		calls.Add(1)
		return nil, &Error{Kind: KindUpstream, Msg: "reset", Err: cause}
	}}
	cfg := testConfig()
	cfg.RetryBudget = 500 * time.Millisecond
	s := New(cfg, f)
	start := time.Now()
	_, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindUpstream || !errors.Is(e.Err, cause) {
		t.Fatalf("expected upstream preserving cause, got %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls=%d, want 2", calls.Load())
	}
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Fatalf("took too long: %v", d)
	}
}

func TestRetryBudgetAllowanceTruncationPreservesPriorErr(t *testing.T) {
	cause := io.ErrUnexpectedEOF
	var calls atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		if calls.Add(1) == 1 {
			return nil, &Error{Kind: KindUpstream, Msg: "reset", Err: cause}
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	cfg := testConfig()
	cfg.RetryBudget = 400 * time.Millisecond // 300ms 退避后仅剩约 100ms 给第二把
	s := New(cfg, f)
	_, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindUpstream || !errors.Is(e.Err, cause) {
		t.Fatalf("expected previous upstream error, got %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls=%d, want 2", calls.Load())
	}
}

func TestRetryBudgetForbiddenTruncatedReturnsForbidden(t *testing.T) {
	var calls atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		if calls.Add(1) == 1 {
			return nil, &Error{Kind: KindForbidden, Msg: "403", Err: errors.New("sec-ms-gec")}
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	cfg := testConfig()
	cfg.RetryBudget = 100 * time.Millisecond
	s := New(cfg, f)
	_, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindForbidden {
		t.Fatalf("expected forbidden preserved, got %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls=%d, want 2", calls.Load())
	}
}

func TestRetryBudgetGateSyntheticErrorBypassesNormalization(t *testing.T) {
	b := &retryBudget{remaining: 0}
	called := false
	err := (&Synthesizer{}).runChunkAttempts(context.Background(), b, &chunkRetryState{}, true, chunkLogMeta{}, func(parent, attemptCtx context.Context, allowance time.Duration) (bool, bool, *Error) {
		called = true
		return false, false, nil
	})
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindTimeout || e.Msg != "重试预算耗尽" {
		t.Fatalf("unexpected err %v", err)
	}
	if called {
		t.Fatal("attempt should not start when budget exhausted")
	}
}

func TestRetryBudgetGateUsesLocalBeforeShared(t *testing.T) {
	shared := &Error{Kind: KindUpstream, Msg: "old"}
	b := &retryBudget{remaining: 0, lastErr: shared}
	state := &chunkRetryState{localErr: &Error{Kind: KindBusy, Msg: "busy"}}
	err := (&Synthesizer{}).runChunkAttempts(context.Background(), b, state, true, chunkLogMeta{}, func(parent, attemptCtx context.Context, allowance time.Duration) (bool, bool, *Error) {
		t.Fatal("should not attempt")
		return false, false, nil
	})
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindBusy {
		t.Fatalf("expected local busy, got %v", err)
	}
}

func TestRetryBudgetAcquireBusyOverridesPriorUpstream(t *testing.T) {
	frame := mp3Frame(12)
	var targetCalls atomic.Int32
	blockerEntered := make(chan struct{})
	blockerRelease := make(chan struct{})
	firstReturned := make(chan struct{})
	var once sync.Once
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		switch text {
		case "block":
			once.Do(func() { close(blockerEntered) })
			select {
			case <-blockerRelease:
				return frame, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		case "target":
			if targetCalls.Add(1) == 1 {
				close(firstReturned)
				return nil, &Error{Kind: KindUpstream, Msg: "reset"}
			}
			return frame, nil
		}
		return frame, nil
	}}
	cfg := testConfig()
	cfg.MaxConcurrency = 1
	cfg.QueueTimeout = 30 * time.Millisecond
	cfg.ChunkTimeout = 2 * time.Second
	cfg.RetryBudget = 500 * time.Millisecond
	s := New(cfg, f)

	done := make(chan error, 1)
	go func() {
		_, err := s.Synthesize(context.Background(), "target", mustParams(t))
		done <- err
	}()
	<-firstReturned
	go func() {
		_, _ = s.Synthesize(context.Background(), "block", mustParams(t))
	}()
	<-blockerEntered
	err := <-done
	close(blockerRelease)
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindBusy {
		t.Fatalf("expected busy to override prior upstream, got %v", err)
	}
	if targetCalls.Load() != 1 {
		t.Fatalf("target upstream calls=%d, want 1", targetCalls.Load())
	}
}

func TestRetryBudgetAcquireCutByAllowanceReturnsBusy(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		if text == "block" {
			close(entered)
			<-release
		}
		return mp3Frame(12), nil
	}}
	cfg := testConfig()
	cfg.MaxConcurrency = 1
	cfg.QueueTimeout = 5 * time.Second
	cfg.ChunkTimeout = 2 * time.Second
	cfg.RetryBudget = 60 * time.Millisecond
	s := New(cfg, f)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = s.Synthesize(context.Background(), "block", mustParams(t))
	}()
	<-entered

	start := time.Now()
	_, err := s.Synthesize(context.Background(), "queued", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindBusy {
		t.Fatalf("expected busy, got %v", err)
	}
	if d := time.Since(start); d > 700*time.Millisecond {
		t.Fatalf("allowance cut took too long: %v", d)
	}
	close(release)
	<-done
}

func TestRetryTruncationOnlyForDeadlineErrors(t *testing.T) {
	var calls atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		calls.Add(1)
		return nil, &Error{Kind: KindUpstream, Msg: "reset", Err: io.ErrUnexpectedEOF}
	}}
	cfg := testConfig()
	cfg.RetryBudget = 200 * time.Millisecond // 小于 ChunkTimeout：本把预算拥有 deadline
	s := New(cfg, f)
	_, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindUpstream {
		t.Fatalf("real upstream error must not be misclassified as truncation, got %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls=%d, want 1 (delay > remaining)", calls.Load())
	}
}

func TestChunkDeadlineTieOwnedByChunkTimeout(t *testing.T) {
	now := time.Unix(100, 0)
	deadline := now.Add(2 * time.Second)
	attemptCtx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	if d, budget := chunkDeadlineFor(attemptCtx, now, 2*time.Second); budget || !d.Equal(deadline) {
		t.Fatalf("equal deadline should be owned by ChunkTimeout: budget=%v d=%v", budget, d)
	}
	if d, budget := chunkDeadlineFor(attemptCtx, now.Add(time.Nanosecond), 2*time.Second); !budget || !d.Equal(deadline) {
		t.Fatalf("earlier chunk deadline should be owned by budget: budget=%v d=%v", budget, d)
	}
}

func TestRetryBackoffScheduleJitterAndRateLimit(t *testing.T) {
	cfg := testConfig()
	cfg.retryJitter = func(d time.Duration) time.Duration { return d }
	s := New(cfg, &fakeStreamer{})
	want := []time.Duration{
		300 * time.Millisecond,
		800 * time.Millisecond,
		1500 * time.Millisecond,
		3 * time.Second,
		5 * time.Second,
		5 * time.Second,
		5 * time.Second,
	}
	for i, w := range want {
		if got := s.retryDelay(i+1, KindUpstream); got != w {
			t.Fatalf("delay[%d]=%v want %v", i, got, w)
		}
	}
	if got := s.retryDelay(1, KindRateLimited); got != 2*time.Second {
		t.Fatalf("rate-limited first delay=%v want 2s", got)
	}
	cfg.retryJitter = func(d time.Duration) time.Duration { return 0 }
	s2 := New(cfg, &fakeStreamer{})
	if got := s2.retryDelay(1, KindRateLimited); got < 2*time.Second {
		t.Fatalf("rate-limited delay below 2s: %v", got)
	}
	// 默认 jitter 应在 ±20% 内
	for i := 0; i < 100; i++ {
		base := 5 * time.Second
		got := defaultJitter(base)
		if got < 4*time.Second || got > 6*time.Second {
			t.Fatalf("jitter out of range: %v", got)
		}
	}
}

func TestRetryRateLimitedBudgetInsufficientNoSleep(t *testing.T) {
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		return nil, &Error{Kind: KindRateLimited, Msg: "429"}
	}}
	cfg := testConfig()
	cfg.RetryBudget = 500 * time.Millisecond
	s := New(cfg, f)
	start := time.Now()
	_, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindRateLimited {
		t.Fatalf("expected rate limited, got %v", err)
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("should stop without sleeping 2s, took %v", d)
	}
}

func TestRetryInvalidMP3RetriedInBufferedAndStream(t *testing.T) {
	bad := []byte{0, 1, 2, 3}
	good := mp3Frame(16)
	// 缓冲路径
	var bufCalls atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		if bufCalls.Add(1) == 1 {
			return bad, nil
		}
		return good, nil
	}}
	s := New(testConfig(), f)
	res, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	if err != nil || !bytes.Equal(res.Audio, good) || bufCalls.Load() != 2 {
		t.Fatalf("buffered retry: err=%v calls=%d audioMatch=%v", err, bufCalls.Load(), bytes.Equal(res.Audio, good))
	}

	// 流式路径
	var streamCalls atomic.Int32
	sf := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		if streamCalls.Add(1) == 1 {
			_, err := w.Write(bad)
			return err
		}
		_, err := w.Write(good)
		return err
	}}
	ss := New(testConfig(), sf)
	p := mustParams(t)
	p.Stream = true
	var out bytes.Buffer
	if _, err := ss.SynthesizeStream(context.Background(), "你好", p, &out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), good) || streamCalls.Load() != 2 {
		t.Fatalf("stream retry: calls=%d out=% x", streamCalls.Load(), out.Bytes())
	}
}

func TestRetryPrefetchBusyFallbackUsesSameState(t *testing.T) {
	frame0 := mp3Frame(16)
	frame1 := mp3Frame(16)
	blockerEntered := make(chan struct{})
	blockerRelease := make(chan struct{})
	var prefetchCalls atomic.Int32
	f := &fakeStreamStreamer{
		fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
			switch text {
			case "阻塞":
				close(blockerEntered)
				<-blockerRelease
				_, err := w.Write(mp3Frame(12))
				return err
			case "段一。":
				if _, err := w.Write(frame0[:2]); err != nil {
					return err
				}
				time.Sleep(90 * time.Millisecond)
				_, err := w.Write(frame0[2:])
				return err
			default:
				return errors.New("unexpected streamed chunk: " + text)
			}
		},
		streamFn: func(ctx context.Context, text string, p Params) ([]byte, error) {
			prefetchCalls.Add(1)
			if text != "段二。" {
				return nil, errors.New("unexpected prefetched chunk: " + text)
			}
			return frame1, nil
		},
	}
	cfg := testConfig()
	cfg.ChunkMaxRunes = 3
	cfg.ChunkConcurrency = 2
	cfg.MaxConcurrency = 2
	cfg.QueueTimeout = 35 * time.Millisecond
	cfg.ChunkTimeout = 2 * time.Second
	cfg.RetryBudget = 2 * time.Second
	s := New(cfg, f)
	p := mustParams(t)
	p.Stream = true

	// 占住 1 个全局名额；段一占第 2 个名额，使段二预取在 QueueTimeout 内抢不到名额 → Busy(false)
	blockerDone := make(chan error, 1)
	go func() {
		_, err := s.SynthesizeStream(context.Background(), "阻塞", p, &notifyWriter{})
		blockerDone <- err
	}()
	<-blockerEntered

	var out bytes.Buffer
	res, err := s.SynthesizeStream(context.Background(), "段一。段二。", p, &out)
	if err != nil {
		t.Fatal(err)
	}
	if res.Chunks != 2 || !bytes.Equal(out.Bytes(), append(append([]byte{}, frame0...), frame1...)) {
		t.Fatalf("unexpected output chunks=%d len=%d", res.Chunks, out.Len())
	}
	if prefetchCalls.Load() != 1 {
		t.Fatalf("prefetch/fallback upstream calls=%d, want 1 (fallback only)", prefetchCalls.Load())
	}
	close(blockerRelease)
	if err := <-blockerDone; err != nil {
		t.Fatalf("blocker request failed: %v", err)
	}
}

func TestRetryParallelPrefetchFailuresBounded(t *testing.T) {
	frame := mp3Frame(12)
	var chunk0Calls, prefetchCalls atomic.Int32
	f := &fakeStreamStreamer{
		fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
			if text != "段一。" {
				return errors.New("unexpected streamed chunk: " + text)
			}
			if chunk0Calls.Add(1) == 1 {
				return &Error{Kind: KindUpstream, Msg: "reset"}
			}
			_, err := w.Write(frame)
			return err
		},
		streamFn: func(ctx context.Context, text string, p Params) ([]byte, error) {
			prefetchCalls.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	cfg := testConfig()
	cfg.ChunkMaxRunes = 3
	cfg.ChunkConcurrency = 3
	cfg.MaxConcurrency = 3
	cfg.QueueTimeout = 20 * time.Millisecond
	cfg.ChunkTimeout = 200 * time.Millisecond
	cfg.RetryBudget = 380 * time.Millisecond
	s := New(cfg, f)
	p := mustParams(t)
	p.Stream = true
	start := time.Now()
	_, err := s.SynthesizeStream(context.Background(), "段一。段二。段三。", p, &notifyWriter{})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error")
	}
	if elapsed < 300*time.Millisecond || elapsed > 2*cfg.RetryBudget {
		t.Fatalf("parallel budget bound not exercised properly: elapsed=%v budget=%v", elapsed, cfg.RetryBudget)
	}
	if prefetchCalls.Load() != 2 {
		t.Fatalf("prefetch upstream calls=%d, want 2", prefetchCalls.Load())
	}
}

func TestRetryParentCancelNotBlockedByBudget(t *testing.T) {
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		return nil, &Error{Kind: KindUpstream, Msg: "reset"}
	}}
	cfg := testConfig()
	cfg.RetryBudget = 5 * time.Second
	s := New(cfg, f)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := s.Synthesize(ctx, "你好", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindTimeout || e.Msg != "请求已超时" {
		t.Fatalf("expected parent timeout, got %v", err)
	}
}

func TestRetryBudgetGateSharedLastErr(t *testing.T) {
	shared := &Error{Kind: KindUpstream, Msg: "old"}
	b := &retryBudget{remaining: 0, lastErr: shared}
	err := (&Synthesizer{}).runChunkAttempts(context.Background(), b, &chunkRetryState{}, true, chunkLogMeta{}, func(parent, attemptCtx context.Context, allowance time.Duration) (bool, bool, *Error) {
		t.Fatal("should not attempt")
		return false, false, nil
	})
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindUpstream || e.Msg != "old" {
		t.Fatalf("expected shared lastErr, got %v", err)
	}
}

func TestRetryAttemptsCapAcrossHelperInvocations(t *testing.T) {
	var calls atomic.Int32
	s := New(testConfig(), &fakeStreamer{})
	state := &chunkRetryState{attempts: 7}
	err := s.runChunkAttempts(context.Background(), s.newRetryBudget(), state, true, chunkLogMeta{}, func(parent, attemptCtx context.Context, allowance time.Duration) (bool, bool, *Error) {
		calls.Add(1)
		return false, false, &Error{Kind: KindUpstream, Msg: "reset"}
	})
	if calls.Load() != 1 {
		t.Fatalf("calls=%d want exactly 1 (8th attempt)", calls.Load())
	}
	if state.attempts != 8 {
		t.Fatalf("attempts=%d want 8", state.attempts)
	}
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindUpstream {
		t.Fatalf("expected upstream, got %v", err)
	}
}

func TestRetryAttemptsGateWithoutLocalErrReturnsError(t *testing.T) {
	s := New(testConfig(), &fakeStreamer{})
	state := &chunkRetryState{attempts: maxChunkAttempts}
	err := s.runChunkAttempts(context.Background(), s.newRetryBudget(), state, true, chunkLogMeta{}, func(parent, attemptCtx context.Context, allowance time.Duration) (bool, bool, *Error) {
		t.Fatal("attempt must not start")
		return false, false, nil
	})
	var e *Error
	if err == nil || !errors.As(err, &e) || e.Kind != KindUpstream {
		t.Fatalf("expected synthetic upstream error, got %v", err)
	}
}
