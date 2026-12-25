package tts

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type stubCache struct {
	mu        sync.Mutex
	data      map[string][]byte
	getCalls  int
	putCalls  int
	putData   [][]byte
	missFirst bool
	getPanic  bool
	putPanic  bool
}

func newStubCache() *stubCache {
	return &stubCache{data: make(map[string][]byte)}
}

func (c *stubCache) Get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.getCalls++
	if c.getPanic {
		panic("get panic")
	}
	if c.missFirst && c.getCalls == 1 {
		return nil, false
	}
	d, ok := c.data[key]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), d...), true
}

func (c *stubCache) Put(key string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.putCalls++
	if c.putPanic {
		panic("put panic")
	}
	cp := append([]byte(nil), data...)
	c.data[key] = cp
	c.putData = append(c.putData, cp)
}

func (c *stubCache) counts() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.getCalls, c.putCalls
}

type notifyWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *notifyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *notifyWriter) Len() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Len()
}

func (w *notifyWriter) Bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]byte(nil), w.buf.Bytes()...)
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timeout waiting for %s", msg)
}

func TestFlightConcurrentSynthesizeSharesOneCall(t *testing.T) {
	frame := mp3Frame(16)
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return frame, nil
	}}
	s := New(testConfig(), f)
	type result struct {
		res Result
		err error
	}
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		go func() {
			r, err := s.Synthesize(context.Background(), "同一段文本", mustParams(t))
			results <- result{r, err}
		}()
	}
	<-started
	waitFor(t, time.Second, func() bool { return s.Stats().Waiters == 2 }, "two flight waiters")
	close(release)
	for i := 0; i < 2; i++ {
		r := <-results
		if r.err != nil || !bytes.Equal(r.res.Audio, frame) || r.res.CacheHit {
			t.Fatalf("unexpected result: %+v err=%v", r.res, r.err)
		}
	}
	if f.Calls() != 1 {
		t.Fatalf("upstream calls=%d, want 1", f.Calls())
	}
	if st := s.Stats(); st.Flights != 0 || st.Waiters != 0 {
		t.Fatalf("stats not drained: %+v", st)
	}
}

func TestFlightConcurrentStreamSharesOneStreamingCall(t *testing.T) {
	frame := mp3Frame(16)
	started := make(chan struct{})
	release := make(chan struct{})
	var streamCalls atomic.Int32
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		streamCalls.Add(1)
		if _, err := w.Write(frame[:2]); err != nil {
			return err
		}
		close(started)
		<-release
		_, err := w.Write(frame[2:])
		return err
	}}
	s := New(testConfig(), f)
	p := mustParams(t)
	p.Stream = true
	w1, w2 := &notifyWriter{}, &notifyWriter{}
	type result struct {
		res StreamResult
		err error
	}
	results := make(chan result, 2)
	start := func(w io.Writer) {
		go func() {
			r, err := s.SynthesizeStream(context.Background(), "同一段文本", p, w)
			results <- result{r, err}
		}()
	}
	start(w1)
	<-started
	start(w2)
	waitFor(t, time.Second, func() bool {
		return w1.Len() >= 2 && w2.Len() >= 2 && s.Stats().Waiters == 2
	}, "both stream waiters receive first bytes")
	close(release)
	for i := 0; i < 2; i++ {
		r := <-results
		if r.err != nil || r.res.CacheHit || r.res.Cached != nil {
			t.Fatalf("unexpected result: %+v err=%v", r.res, r.err)
		}
	}
	if !bytes.Equal(w1.Bytes(), frame) || !bytes.Equal(w2.Bytes(), frame) {
		t.Fatalf("writers mismatch: w1=% x w2=% x want % x", w1.Bytes(), w2.Bytes(), frame)
	}
	if f.Calls() != 1 || f.StreamCalls() != 0 || streamCalls.Load() != 1 {
		t.Fatalf("upstream calls=%d streamCalls=%d raw=%d", f.Calls(), f.StreamCalls(), streamCalls.Load())
	}
}

func TestFlightStreamAndNonStreamShare(t *testing.T) {
	frame := mp3Frame(16)
	started := make(chan struct{})
	release := make(chan struct{})
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		if _, err := w.Write(frame[:2]); err != nil {
			return err
		}
		close(started)
		<-release
		_, err := w.Write(frame[2:])
		return err
	}}
	s := New(testConfig(), f)
	p := mustParams(t)
	p.Stream = true
	w := &notifyWriter{}
	streamDone := make(chan error, 1)
	go func() {
		_, err := s.SynthesizeStream(context.Background(), "同一段文本", p, w)
		streamDone <- err
	}()
	<-started
	nonDone := make(chan struct {
		res Result
		err error
	}, 1)
	go func() {
		r, err := s.Synthesize(context.Background(), "同一段文本", mustParams(t))
		nonDone <- struct {
			res Result
			err error
		}{r, err}
	}()
	waitFor(t, time.Second, func() bool { return s.Stats().Waiters == 2 }, "nonstream joins stream flight")
	close(release)
	if err := <-streamDone; err != nil {
		t.Fatalf("stream err: %v", err)
	}
	nr := <-nonDone
	if nr.err != nil || !bytes.Equal(nr.res.Audio, frame) || nr.res.CacheHit {
		t.Fatalf("nonstream result: %+v err=%v", nr.res, nr.err)
	}
	if !bytes.Equal(w.Bytes(), frame) || f.Calls() != 1 {
		t.Fatalf("stream output=% x calls=%d", w.Bytes(), f.Calls())
	}
}

func TestFlightDifferentKeysDoNotMerge(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		calls.Add(1)
		<-release
		return mp3Frame(12), nil
	}}
	s := New(testConfig(), f)
	var wg sync.WaitGroup
	for _, text := range []string{"文本一", "文本二"} {
		wg.Add(1)
		go func(text string) {
			defer wg.Done()
			if _, err := s.Synthesize(context.Background(), text, mustParams(t)); err != nil {
				t.Errorf("synthesize %q: %v", text, err)
			}
		}(text)
	}
	waitFor(t, time.Second, func() bool { return calls.Load() == 2 }, "two upstream calls")
	close(release)
	wg.Wait()
	if calls.Load() != 2 {
		t.Fatalf("calls=%d want 2", calls.Load())
	}
}

func TestFlightCreatorCancelDoesNotCancelOtherWaiter(t *testing.T) {
	frame := mp3Frame(16)
	started := make(chan struct{})
	release := make(chan struct{})
	ctxCanceled := make(chan struct{})
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		close(started)
		select {
		case <-ctx.Done():
			close(ctxCanceled)
			return nil, ctx.Err()
		case <-release:
			return frame, nil
		}
	}}
	s := New(testConfig(), f)
	ctx1, cancel1 := context.WithCancel(context.Background())
	firstDone := make(chan error, 1)
	go func() {
		_, err := s.Synthesize(ctx1, "同一段文本", mustParams(t))
		firstDone <- err
	}()
	<-started
	secondDone := make(chan error, 1)
	var secondAudio []byte
	go func() {
		r, err := s.Synthesize(context.Background(), "同一段文本", mustParams(t))
		secondAudio = r.Audio
		secondDone <- err
	}()
	waitFor(t, time.Second, func() bool { return s.Stats().Waiters == 2 }, "second waiter joined")
	cancel1()
	var e *Error
	if err := <-firstDone; !errors.As(err, &e) || e.Kind != KindCanceled {
		t.Fatalf("first should cancel, got %v", err)
	}
	select {
	case <-ctxCanceled:
		t.Fatal("upstream must not be canceled while other waiter remains")
	case <-time.After(40 * time.Millisecond):
	}
	close(release)
	if err := <-secondDone; err != nil {
		t.Fatalf("second failed: %v", err)
	}
	if !bytes.Equal(secondAudio, frame) || f.Calls() != 1 {
		t.Fatalf("second audio mismatch calls=%d", f.Calls())
	}
}

func TestFlightAllWaitersCancelCancelsUpstreamAndCleansMap(t *testing.T) {
	started := make(chan struct{})
	ctxCanceled := make(chan struct{})
	var calls atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-ctx.Done()
			close(ctxCanceled)
			return nil, ctx.Err()
		}
		return mp3Frame(12), nil
	}}
	s := New(testConfig(), f)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.Synthesize(ctx, "同一段文本", mustParams(t))
		done <- err
	}()
	<-started
	cancel()
	var e *Error
	if err := <-done; !errors.As(err, &e) || e.Kind != KindCanceled {
		t.Fatalf("expected canceled, got %v", err)
	}
	select {
	case <-ctxCanceled:
	case <-time.After(time.Second):
		t.Fatal("upstream ctx was not canceled")
	}
	waitFor(t, time.Second, func() bool {
		st := s.Stats()
		return st.Flights == 0 && st.Waiters == 0
	}, "flight map cleaned")
	// 清理后同 key 新请求重新合成成功
	if _, err := s.Synthesize(context.Background(), "同一段文本", mustParams(t)); err != nil {
		t.Fatalf("new request failed: %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("calls=%d want 2", calls.Load())
	}
}

func TestFlightJoinTeardownRace(t *testing.T) {
	var calls atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		calls.Add(1)
		select {
		case <-time.After(3 * time.Millisecond):
			return mp3Frame(12), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	s := New(testConfig(), f)
	for i := 0; i < 15; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		first := make(chan struct{})
		go func() {
			_, _ = s.Synthesize(ctx, "竞态文本", mustParams(t))
			close(first)
		}()
		cancel()
		secondDone := make(chan error, 1)
		var audio []byte
		go func() {
			r, err := s.Synthesize(context.Background(), "竞态文本", mustParams(t))
			audio = r.Audio
			secondDone <- err
		}()
		select {
		case err := <-secondDone:
			if err != nil || len(audio) == 0 {
				t.Fatalf("iter %d second request failed: %v len=%d", i, err, len(audio))
			}
		case <-time.After(time.Second):
			t.Fatalf("iter %d second request hung", i)
		}
		<-first
	}
}

func TestFlightFailureSharedZeroBytesNoCache(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var streamCalls atomic.Int32
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		if streamCalls.Add(1) == 1 {
			close(started)
		}
		<-release
		if streamCalls.Load() == 1 {
			return &Error{Kind: KindUpstream, Msg: "boom", Err: errors.New("reset")}
		}
		_, err := w.Write(mp3Frame(12))
		return err
	}}
	cache := newStubCache()
	cfg := testConfig()
	cfg.Cache = cache
	cfg.RetryBudget = 100 * time.Millisecond // 首次失败后延迟 300ms 超出预算，不再重试
	s := New(cfg, f)
	p := mustParams(t)
	p.Stream = true
	type result struct {
		res StreamResult
		err error
	}
	results := make(chan result, 2)
	for i := 0; i < 2; i++ {
		w := &notifyWriter{}
		go func(w *notifyWriter) {
			r, err := s.SynthesizeStream(context.Background(), "同一段文本", p, w)
			results <- result{r, err}
		}(w)
	}
	<-started
	waitFor(t, time.Second, func() bool { return s.Stats().Waiters == 2 }, "two waiters")
	close(release)
	for i := 0; i < 2; i++ {
		r := <-results
		var e *Error
		if !errors.As(r.err, &e) || e.Kind != KindUpstream {
			t.Fatalf("expected upstream error, got %v", r.err)
		}
	}
	if streamCalls.Load() != 1 {
		t.Fatalf("stream calls=%d want 1", streamCalls.Load())
	}
	if _, puts := cache.counts(); puts != 0 {
		t.Fatalf("failure must not cache, puts=%d", puts)
	}
	// 后续新请求重新合成成功
	w := &notifyWriter{}
	if _, err := s.SynthesizeStream(context.Background(), "同一段文本", p, w); err != nil {
		t.Fatal(err)
	}
	if w.Len() == 0 || streamCalls.Load() != 2 {
		t.Fatalf("retry after failure failed: bytes=%d calls=%d", w.Len(), streamCalls.Load())
	}
}

func TestFlightEmittedPartialFailureSharedToAllStreamWaiters(t *testing.T) {
	frame := mp3Frame(16)
	started := make(chan struct{})
	release := make(chan struct{})
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		if _, err := w.Write(frame[:4]); err != nil {
			return err
		}
		close(started)
		<-release
		return &Error{Kind: KindUpstream, Msg: "boom"}
	}}
	s := New(testConfig(), f)
	p := mustParams(t)
	p.Stream = true
	w1, w2 := &notifyWriter{}, &notifyWriter{}
	errCh := make(chan error, 2)
	for _, w := range []*notifyWriter{w1, w2} {
		go func(w *notifyWriter) {
			_, err := s.SynthesizeStream(context.Background(), "同一段文本", p, w)
			errCh <- err
		}(w)
	}
	<-started
	waitFor(t, time.Second, func() bool {
		return w1.Len() >= 4 && w2.Len() >= 4 && s.Stats().Waiters == 2
	}, "both waiters got partial bytes")
	close(release)
	for i := 0; i < 2; i++ {
		if err := <-errCh; err == nil {
			t.Fatal("expected error on both waiters")
		}
	}
	if !bytes.Equal(w1.Bytes(), frame[:4]) || !bytes.Equal(w2.Bytes(), frame[:4]) {
		t.Fatalf("partial mismatch: w1=% x w2=% x", w1.Bytes(), w2.Bytes())
	}
}

func TestFlightSecondCacheCheckHit(t *testing.T) {
	frame := mp3Frame(16)
	cache := newStubCache()
	key := cacheKey(mustParams(t), testConfig().ChunkBytes, testConfig().ChunkMaxRunes, CleanText("你好"))
	cache.data[key] = frame
	cache.missFirst = true // 首次 Get miss，flight 内二次确认命中
	var calls atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		calls.Add(1)
		return frame, nil
	}}
	cfg := testConfig()
	cfg.Cache = cache
	s := New(cfg, f)
	res, err := s.Synthesize(context.Background(), "你好", mustParams(t))
	if err != nil {
		t.Fatal(err)
	}
	if !res.CacheHit || !bytes.Equal(res.Audio, frame) || calls.Load() != 0 {
		t.Fatalf("buffered second cache hit: res=%+v calls=%d", res, calls.Load())
	}
	if _, puts := cache.counts(); puts != 0 {
		t.Fatalf("cache hit must not Put, puts=%d", puts)
	}
	// 流式二次确认命中：不写 writer，返回 Cached 全量
	cache.mu.Lock()
	cache.getCalls = 0
	cache.mu.Unlock()
	w := &notifyWriter{}
	p := mustParams(t)
	p.Stream = true
	sres, err := s.SynthesizeStream(context.Background(), "你好", p, w)
	if err != nil {
		t.Fatal(err)
	}
	if !sres.CacheHit || !bytes.Equal(sres.Cached, frame) || w.Len() != 0 || calls.Load() != 0 {
		t.Fatalf("stream second cache hit: res=%+v writer=%d calls=%d", sres, w.Len(), calls.Load())
	}
}

func TestFlightMaxFlightsFallbackDirect(t *testing.T) {
	var calls atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		calls.Add(1)
		if text != "c" {
			t.Errorf("unexpected upstream text %q", text)
		}
		return mp3Frame(16), nil
	}}
	cfg := testConfig()
	cfg.MaxConcurrency = 2 // maxFlights=2；占满 map 但 gate 空闲，验证回退直算路径
	s := New(cfg, f)
	for _, k := range []string{"dummy1", "dummy2"} {
		s.flights[k] = &flight{key: k, waiters: 1, notify: make(chan struct{})}
	}
	if st := s.Stats(); st.Flights != 2 || st.Waiters != 2 {
		t.Fatalf("stats before fallback: %+v", st)
	}
	res, err := s.Synthesize(context.Background(), "c", mustParams(t))
	if err != nil {
		t.Fatalf("fallback failed: %v", err)
	}
	if len(res.Audio) != 16 || calls.Load() != 1 {
		t.Fatalf("fallback result len=%d calls=%d", len(res.Audio), calls.Load())
	}
	if st := s.Stats(); st.Flights != 2 || st.Waiters != 2 {
		t.Fatalf("fallback must not register flight: %+v", st)
	}
}

func TestFlightSlowWaiterDoesNotBlockOther(t *testing.T) {
	frame := mp3Frame(32)
	started := make(chan struct{})
	releaseUpstream := make(chan struct{})
	f := &fakeStreamStreamer{fn: func(ctx context.Context, call int, text string, p Params, w io.Writer) error {
		if _, err := w.Write(frame[:4]); err != nil {
			return err
		}
		close(started)
		<-releaseUpstream
		_, err := w.Write(frame[4:])
		return err
	}}
	s := New(testConfig(), f)
	p := mustParams(t)
	p.Stream = true
	slowEntered := make(chan struct{})
	slowRelease := make(chan struct{})
	slow := &gatedWriter{entered: slowEntered, release: slowRelease}
	fast := &notifyWriter{}
	slowDone := make(chan error, 1)
	go func() {
		_, err := s.SynthesizeStream(context.Background(), "同一段文本", p, slow)
		slowDone <- err
	}()
	<-started
	// 慢 writer 在第一笔写时阻塞；快 writer 应能独立完成
	<-slowEntered
	fastDone := make(chan error, 1)
	go func() {
		_, err := s.SynthesizeStream(context.Background(), "同一段文本", p, fast)
		fastDone <- err
	}()
	waitFor(t, time.Second, func() bool { return s.Stats().Waiters == 2 }, "fast waiter joined")
	close(releaseUpstream)
	waitFor(t, time.Second, func() bool { return len(fast.Bytes()) == len(frame) }, "fast waiter finished")
	close(slowRelease)
	if err := <-slowDone; err != nil {
		t.Fatalf("slow err: %v", err)
	}
	if err := <-fastDone; err != nil {
		t.Fatalf("fast err: %v", err)
	}
	if !bytes.Equal(fast.Bytes(), frame) {
		t.Fatalf("fast output mismatch")
	}
	if !bytes.Equal(slow.Bytes(), frame) {
		t.Fatalf("slow output mismatch")
	}
}

type gatedWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (w *gatedWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		close(w.entered)
		<-w.release
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *gatedWriter) Bytes() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]byte(nil), w.buf.Bytes()...)
}

func TestFlightPanicRecoveryAndCachePanics(t *testing.T) {
	// streamer panic -> waiter 收到 Upstream 错误而不是挂死/进程崩溃
	fPanic := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		panic("boom")
	}}
	s := New(testConfig(), fPanic)
	done := make(chan error, 1)
	go func() {
		_, err := s.Synthesize(context.Background(), "你好", mustParams(t))
		done <- err
	}()
	select {
	case err := <-done:
		var e *Error
		if !errors.As(err, &e) || e.Kind != KindUpstream || !strings.Contains(e.Msg, "内部错误") {
			t.Fatalf("panic should map to upstream internal error, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter hung after panic")
	}

	// Cache.Get panic 视为 miss，继续上游成功
	cache := newStubCache()
	cache.getPanic = true
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		return mp3Frame(12), nil
	}}
	cfg := testConfig()
	cfg.Cache = cache
	s2 := New(cfg, f)
	res, err := s2.Synthesize(context.Background(), "你好", mustParams(t))
	if err != nil || len(res.Audio) == 0 || res.CacheHit {
		t.Fatalf("cache get panic should be treated as miss: res=%+v err=%v", res, err)
	}

	// Cache.Put panic 不影响成功结果
	cache2 := newStubCache()
	cache2.putPanic = true
	cfg2 := testConfig()
	cfg2.Cache = cache2
	s3 := New(cfg2, f)
	res, err = s3.Synthesize(context.Background(), "你好", mustParams(t))
	if err != nil || len(res.Audio) == 0 {
		t.Fatalf("cache put panic must not fail request: res=%+v err=%v", res, err)
	}
}

func TestDiskCacheConcurrentPutSameKeyUniqueTmp(t *testing.T) {
	dir := t.TempDir()
	cache, err := NewDiskCache(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	key := cacheKey(Params{Format: FormatMP3}, 1, 1, "same")
	payloads := [][]byte{
		bytes.Repeat([]byte{1}, 64),
		bytes.Repeat([]byte{2}, 64),
		bytes.Repeat([]byte{3}, 64),
	}
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cache.Put(key, payloads[i%len(payloads)])
			_, _ = cache.Get(key)
		}(i)
	}
	wg.Wait()
	got, ok := cache.Get(key)
	if !ok {
		t.Fatal("cache missing after concurrent puts")
	}
	matched := false
	for _, p := range payloads {
		if bytes.Equal(got, p) {
			matched = true
			break
		}
	}
	if !matched {
		t.Fatalf("cache file corrupted/interleaved: len=%d head=% x", len(got), got[:min(8, len(got))])
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("leftover tmp file: %s", e.Name())
		}
	}
	if _, err := os.Stat(filepath.Join(dir, key)); err != nil {
		t.Fatalf("final cache file missing: %v", err)
	}
}

func TestFlightConcurrentWithCachePutsOnceThenHits(t *testing.T) {
	frame := mp3Frame(16)
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return frame, nil
	}}
	cache := newStubCache()
	cfg := testConfig()
	cfg.Cache = cache
	s := New(cfg, f)
	errCh := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			res, err := s.Synthesize(context.Background(), "同一段文本", mustParams(t))
			if err == nil && !bytes.Equal(res.Audio, frame) {
				err = errors.New("audio mismatch")
			}
			errCh <- err
		}()
	}
	<-started
	waitFor(t, time.Second, func() bool { return s.Stats().Waiters == 2 }, "two waiters")
	close(release)
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("upstream calls=%d want 1", calls.Load())
	}
	if _, puts := cache.counts(); puts != 1 {
		t.Fatalf("cache puts=%d want 1", puts)
	}
	res, err := s.Synthesize(context.Background(), "同一段文本", mustParams(t))
	if err != nil || !res.CacheHit || !bytes.Equal(res.Audio, frame) || calls.Load() != 1 {
		t.Fatalf("third request should hit cache: res=%+v err=%v calls=%d", res, err, calls.Load())
	}
}

func TestDirectFallbackPanicRecovered(t *testing.T) {
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		panic("fallback boom")
	}}
	cfg := testConfig()
	cfg.MaxConcurrency = 2
	s := New(cfg, f)
	s.flights["dummy1"] = &flight{key: "dummy1", waiters: 1, notify: make(chan struct{})}
	s.flights["dummy2"] = &flight{key: "dummy2", waiters: 1, notify: make(chan struct{})}
	_, err := s.Synthesize(context.Background(), "触发回退", mustParams(t))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindUpstream || !strings.Contains(e.Msg, "内部错误") {
		t.Fatalf("fallback panic should be recovered as upstream error, got %v", err)
	}
}
