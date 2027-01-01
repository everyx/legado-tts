package tts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
)

// flight 表示一次同 key 的在途合成；所有字段由 Synthesizer.flightMu 保护。
type flight struct {
	key      string
	buf      []byte
	err      *Error
	done     bool
	closed   bool
	cacheHit bool
	waiters  int
	notify   chan struct{}
	cancel   context.CancelFunc
}

// flightWriter 把执行输出追加到共享缓冲并广播唤醒等待者。永不阻塞。
type flightWriter struct {
	s *Synthesizer
	f *flight
}

var errFlightClosed = errors.New("flight closed")

func (w *flightWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.s.flightMu.Lock()
	defer w.s.flightMu.Unlock()
	if w.f.done || w.f.closed {
		return 0, errFlightClosed
	}
	w.f.buf = append(w.f.buf, p...)
	close(w.f.notify)
	w.f.notify = make(chan struct{})
	return len(p), nil
}

func (s *Synthesizer) maxFlights() int {
	n := s.cfg.MaxConcurrency
	if n < 2 {
		n = 2
	}
	return n
}

// joinFlight 加入或创建同 key flight；因 active flights 达上限而无法创建时返回 nil（调用方回退直写/直算）。
func (s *Synthesizer) joinFlight(ctx context.Context, prep prepared, p Params, stream bool) *flight {
	key := prep.key
	var joined, created *flight
	var flightCtx context.Context
	func() {
		s.flightMu.Lock()
		defer s.flightMu.Unlock()
		if f, ok := s.flights[key]; ok && !f.done && !f.closed {
			f.waiters++
			joined = f
			return
		}
		if len(s.flights) >= s.maxFlights() {
			return
		}
		var cancel context.CancelFunc
		flightCtx, cancel = context.WithCancel(context.WithoutCancel(ctx))
		f := &flight{
			key:     key,
			waiters: 1,
			notify:  make(chan struct{}),
			cancel:  cancel,
		}
		s.flights[key] = f
		created = f
	}()
	if joined != nil {
		return joined
	}
	if created == nil {
		return nil
	}
	go s.runFlight(flightCtx, created, prep, p, stream)
	return created
}

func (s *Synthesizer) leaveFlight(f *flight) {
	var cancel context.CancelFunc
	func() {
		s.flightMu.Lock()
		defer s.flightMu.Unlock()
		f.waiters--
		if f.waiters <= 0 && !f.done {
			f.closed = true
			if s.flights[f.key] == f {
				delete(s.flights, f.key)
			}
			cancel = f.cancel
		}
	}()
	if cancel != nil {
		cancel()
	}
}

func (s *Synthesizer) snapshotFlightBuf(f *flight) []byte {
	s.flightMu.Lock()
	defer s.flightMu.Unlock()
	return f.buf
}

// finishFlight 在同一临界区设 buf/cacheHit/err/done，移除 map 并广播。幂等。
func (s *Synthesizer) finishFlight(f *flight, buf []byte, cacheHit bool, err *Error) {
	s.flightMu.Lock()
	defer s.flightMu.Unlock()
	if f.done {
		return
	}
	f.buf = buf
	f.cacheHit = cacheHit
	f.err = err
	f.done = true
	if s.flights[f.key] == f {
		delete(s.flights, f.key)
	}
	close(f.notify)
}

func (s *Synthesizer) safeCacheGet(key string) (data []byte, ok bool) {
	if s.cfg.Cache == nil {
		return nil, false
	}
	defer func() {
		if r := recover(); r != nil {
			s.logger().Warn("cache get panic", "req", shortKey(key), "err", truncateLogText(fmt.Sprint(r)))
			data = nil
			ok = false
		}
	}()
	return s.cfg.Cache.Get(key)
}

func (s *Synthesizer) safeCachePut(key string, data []byte) {
	if s.cfg.Cache == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			s.logger().Warn("cache put panic", "req", shortKey(key), "err", truncateLogText(fmt.Sprint(r)))
		}
	}()
	s.cfg.Cache.Put(key, data)
}

func (s *Synthesizer) runFlight(flightCtx context.Context, f *flight, prep prepared, p Params, stream bool) {
	defer func() {
		if r := recover(); r != nil {
			e := &Error{Kind: KindUpstream, Msg: "上游合成失败：内部错误", Err: panicError(r)}
			s.logger().Warn("flight panic", "req", shortKey(f.key), "err", errorCauseText(e))
			s.finishFlight(f, s.snapshotFlightBuf(f), false, e)
		}
		f.cancel()
	}()

	// 二次缓存确认：堵住“首次 Get miss → 另一 flight 刚 Put 完”的窗口。
	if data, ok := s.safeCacheGet(prep.key); ok && s.validCachedAudio(p.Format, data) {
		s.finishFlight(f, data, true, nil)
		return
	}

	budget := s.newRetryBudget()
	fw := &flightWriter{s: s, f: f}
	var runErr error
	if stream {
		runErr = s.runStream(flightCtx, prep, p, fw, budget)
	} else {
		runErr = s.runBuffered(flightCtx, prep, p, fw, budget)
	}
	if runErr != nil {
		e := toError(runErr, flightCtx)
		s.finishFlight(f, s.snapshotFlightBuf(f), false, e)
		return
	}
	buf := s.snapshotFlightBuf(f)
	if s.cfg.Cache != nil {
		s.safeCachePut(prep.key, buf)
	}
	s.finishFlight(f, buf, false, nil)
}

// waitFlightBuffered 等待 flight 完成并返回完整音频（非流式）。
func (s *Synthesizer) waitFlightBuffered(ctx context.Context, f *flight) (audio []byte, cacheHit bool, err *Error) {
	var once sync.Once
	defer once.Do(func() { s.leaveFlight(f) })
	for {
		var notify chan struct{}
		var done bool
		func() {
			s.flightMu.Lock()
			defer s.flightMu.Unlock()
			if f.done {
				audio, cacheHit, err = f.buf, f.cacheHit, f.err
				done = true
				return
			}
			notify = f.notify
		}()
		if done {
			return
		}
		select {
		case <-notify:
		case <-ctx.Done():
			return nil, false, ctxError(ctx)
		}
	}
}

// waitFlightStream 从 offset 0 边读边写给 w；先排空缓冲再观察 err。
func (s *Synthesizer) waitFlightStream(ctx context.Context, f *flight, w io.Writer) (cached []byte, cacheHit bool, err *Error) {
	var once sync.Once
	defer once.Do(func() { s.leaveFlight(f) })
	offset := 0
	for {
		var chunk []byte
		var notify chan struct{}
		var done bool
		var doneErr *Error
		var hit bool
		var hitData []byte
		func() {
			s.flightMu.Lock()
			defer s.flightMu.Unlock()
			// cacheHit 与 done/buf 在同一临界区设置；命中时 buf 尚未有字节，直接走全量响应避免双写。
			if f.cacheHit {
				hit, hitData = true, f.buf
				return
			}
			if offset < len(f.buf) {
				chunk = append([]byte(nil), f.buf[offset:]...)
				offset = len(f.buf)
				return
			}
			if f.done {
				done, doneErr = true, f.err
				return
			}
			notify = f.notify
		}()
		if hit {
			return hitData, true, nil
		}
		if len(chunk) > 0 {
			if werr := writeAll(w, chunk); werr != nil {
				return nil, false, normalizeWriteError(ctx, werr)
			}
			continue
		}
		if done {
			return nil, false, doneErr
		}
		select {
		case <-notify:
		case <-ctx.Done():
			return nil, false, ctxError(ctx)
		}
	}
}
