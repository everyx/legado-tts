package tts

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxChunkAttempts   = 8
	defaultRetryBudget = 45 * time.Second
)

// 第 1..7 次失败后的基础退避（每次再叠加 ±20% jitter）。
var retryBackoffBase = [...]time.Duration{
	300 * time.Millisecond,
	800 * time.Millisecond,
	1500 * time.Millisecond,
	3 * time.Second,
	5 * time.Second,
	5 * time.Second,
	5 * time.Second,
}

// retryBudget 是请求/flight 级共享失败时间预算。
// 只有失败尝试的耗时和退避等待扣减 remaining；成功尝试不扣。
type retryBudget struct {
	mu        sync.Mutex
	remaining time.Duration
	lastErr   *Error
}

type chunkRetryState struct {
	attempts         int
	localErr         *Error
	forbiddenRetried bool
}

// chunkLogMeta 携带日志关联字段；chunk 索引从 0 开始。
type chunkLogMeta struct {
	key    string
	chunk  int
	runes  int
	stream bool
	voice  string
	rate   string
	format string
}

func (s *Synthesizer) newRetryBudget() *retryBudget {
	b := s.cfg.RetryBudget
	if b <= 0 {
		b = defaultRetryBudget
	}
	return &retryBudget{remaining: b}
}

func (b *retryBudget) allowance(limit time.Duration) (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.remaining <= 0 {
		return 0, false
	}
	a := b.remaining
	if limit > 0 && a > limit {
		a = limit
	}
	return a, true
}

func (b *retryBudget) charge(elapsed time.Duration) {
	if elapsed <= 0 {
		return
	}
	b.mu.Lock()
	b.remaining -= elapsed
	b.mu.Unlock()
}

func (b *retryBudget) takeDelay(d time.Duration) bool {
	if d <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.remaining < d {
		return false
	}
	b.remaining -= d
	return true
}

func (b *retryBudget) recordErr(e *Error) {
	if e == nil {
		return
	}
	b.mu.Lock()
	b.lastErr = e
	b.mu.Unlock()
}

func (b *retryBudget) getLastErr() *Error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lastErr
}

func ctxError(ctx context.Context) *Error {
	if errors.Is(ctx.Err(), context.Canceled) {
		return &Error{Kind: KindCanceled, Msg: "请求已取消", Err: ctx.Err()}
	}
	return &Error{Kind: KindTimeout, Msg: "请求已超时", Err: ctx.Err()}
}

func (s *Synthesizer) jitter(d time.Duration) time.Duration {
	fn := s.cfg.retryJitter
	if fn == nil {
		fn = defaultJitter
	}
	j := fn(d)
	if j < 0 {
		return 0
	}
	return j
}

func defaultJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	span := int64(d) / 5 // ±20%
	if span <= 0 {
		return d
	}
	return d + time.Duration(rand.Int64N(2*span+1)-span)
}

func (s *Synthesizer) retryDelay(attempts int, kind Kind) time.Duration {
	idx := attempts - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(retryBackoffBase) {
		idx = len(retryBackoffBase) - 1
	}
	base := s.jitter(retryBackoffBase[idx])
	if kind == KindRateLimited && base < 2*time.Second {
		return 2 * time.Second
	}
	return base
}

func sleepContext(ctx context.Context, d time.Duration) *Error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctxError(ctx)
	case <-timer.C:
		return nil
	}
}

// normalizeFinalTimeout 只归一化来自上游尝试的 Timeout；门控合成错误/父超时保持原样。
func normalizeFinalTimeout(e *Error) *Error {
	if e == nil {
		return nil
	}
	if e.Kind == KindTimeout && e.Msg != "重试预算耗尽" && e.Msg != "请求已超时" {
		return &Error{Kind: KindTimeout, Msg: "上游合成超时", Err: e.Err}
	}
	return e
}

func isDeadlineClass(e *Error) bool {
	if e == nil {
		return false
	}
	if e.Kind == KindTimeout {
		return true
	}
	return errors.Is(e.Err, context.DeadlineExceeded)
}

type attemptFn func(parent, attemptCtx context.Context, allowance time.Duration) (emitted, truncated bool, err *Error)

// runChunkAttempts 是整段缓冲与流式写出共用的重试驱动。
func (s *Synthesizer) runChunkAttempts(parent context.Context, budget *retryBudget, state *chunkRetryState, retryBusy bool, meta chunkLogMeta, fn attemptFn) error {
	if budget == nil {
		budget = s.newRetryBudget()
	}
	if state == nil {
		state = &chunkRetryState{}
	}
	started := time.Now()
	for {
		if parent.Err() != nil {
			return ctxError(parent)
		}
		if state.attempts >= s.maxAttempts() {
			if state.localErr != nil {
				return normalizeFinalTimeout(state.localErr)
			}
			if le := budget.getLastErr(); le != nil {
				return normalizeFinalTimeout(le)
			}
			return &Error{Kind: KindUpstream, Msg: "上游合成失败"}
		}
		allowance, ok := budget.allowance(s.cfg.QueueTimeout + s.cfg.ChunkTimeout)
		if !ok {
			if state.localErr != nil {
				return normalizeFinalTimeout(state.localErr)
			}
			if le := budget.getLastErr(); le != nil {
				return normalizeFinalTimeout(le)
			}
			return &Error{Kind: KindTimeout, Msg: "重试预算耗尽"}
		}
		attemptCtx, cancel := context.WithTimeout(parent, allowance)
		attemptStart := time.Now()
		state.attempts++
		emitted, truncated, e := fn(parent, attemptCtx, allowance)
		elapsed := time.Since(attemptStart)
		cancel()
		if elapsed < 0 {
			elapsed = 0
		}
		if elapsed > allowance {
			elapsed = allowance
		}
		if e == nil {
			if state.attempts > 1 {
				s.logger().Info("chunk retry recovered",
					"req", meta.key,
					"chunk", meta.chunk,
					"attempts", state.attempts,
					"elapsed_ms", time.Since(started).Milliseconds(),
				)
			}
			return nil
		}
		if parent.Err() != nil {
			s.logAttempt(meta, state.attempts, e, elapsed, 0, true, false)
			return ctxError(parent)
		}
		if e.Kind == KindCanceled || e.Kind == KindBadRequest {
			s.logAttempt(meta, state.attempts, e, elapsed, 0, true, false)
			return e
		}
		if e.Kind == KindVoiceUnavailable {
			s.logAttempt(meta, state.attempts, e, elapsed, 0, false, false)
			return e
		}
		if emitted {
			s.logAttempt(meta, state.attempts, e, elapsed, 0, false, false)
			return e
		}
		budget.charge(elapsed)
		if e.Kind == KindBusy && !retryBusy {
			state.localErr = e
			s.logAttempt(meta, state.attempts, e, elapsed, 0, true, true)
			return e
		}
		if e.Kind == KindBusy {
			state.localErr = e
			budget.recordErr(e)
		} else if truncated {
			s.logAttempt(meta, state.attempts, e, elapsed, 0, false, false)
			if state.localErr != nil {
				return normalizeFinalTimeout(state.localErr)
			}
			if le := budget.getLastErr(); le != nil {
				return normalizeFinalTimeout(le)
			}
			return &Error{Kind: KindTimeout, Msg: "上游合成超时", Err: e.Err}
		} else {
			state.localErr = e
			budget.recordErr(e)
		}
		if state.attempts >= s.maxAttempts() {
			s.logAttempt(meta, state.attempts, e, elapsed, 0, false, false)
			return normalizeFinalTimeout(state.localErr)
		}
		if e.Kind == KindForbidden {
			if state.forbiddenRetried {
				s.logAttempt(meta, state.attempts, e, elapsed, 0, false, false)
				return normalizeFinalTimeout(e)
			}
			state.forbiddenRetried = true
			s.logAttempt(meta, state.attempts, e, elapsed, 0, false, false)
			continue
		}
		delay := s.retryDelay(state.attempts, e.Kind)
		if delay > 0 {
			if !budget.takeDelay(delay) {
				s.logAttempt(meta, state.attempts, e, elapsed, 0, false, false)
				return normalizeFinalTimeout(state.localErr)
			}
			s.logAttempt(meta, state.attempts, e, elapsed, delay, false, false)
			if serr := sleepContext(parent, delay); serr != nil {
				return serr
			}
		} else {
			s.logAttempt(meta, state.attempts, e, elapsed, 0, false, false)
		}
	}
}

func (s *Synthesizer) logger() *slog.Logger {
	if s.log != nil {
		return s.log
	}
	return slog.Default()
}

// truncateLogText 单行化并按 rune 截断到 400 以内，避免日志泄漏/刷屏。
func truncateLogText(in string) string {
	if in == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(in))
	for _, r := range in {
		switch r {
		case '\r', '\n', '\t':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	s := b.String()
	const maxRunes = 400
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	rs := []rune(s)
	return string(rs[:maxRunes-1]) + "…"
}

func errorMessageText(e *Error) string {
	if e == nil {
		return ""
	}
	if e.Msg != "" {
		return truncateLogText(e.Msg)
	}
	return truncateLogText(e.Error())
}

func errorCauseText(e *Error) string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return truncateLogText(e.Err.Error())
	}
	return errorMessageText(e)
}

func (s *Synthesizer) logAttempt(meta chunkLogMeta, attempt int, e *Error, elapsed, retryIn time.Duration, debug, prefetchBusy bool) {
	attrs := []any{
		"req", meta.key,
		"chunk", meta.chunk,
		"attempt", attempt,
		"kind", e.Kind.String(),
		"msg", errorMessageText(e),
		"err", errorCauseText(e),
		"elapsed_ms", elapsed.Milliseconds(),
		"retry_in_ms", retryIn.Milliseconds(),
		"runes", meta.runes,
		"stream", meta.stream,
		"format", meta.format,
		"voice", meta.voice,
		"rate", meta.rate,
	}
	switch {
	case prefetchBusy:
		s.logger().Debug("prefetch busy, fallback to main loop", attrs...)
	case debug:
		s.logger().Debug("chunk attempt failed", attrs...)
	default:
		s.logger().Warn("chunk attempt failed", attrs...)
	}
}

// withAttemptContext 在 attempt 额度内创建 chunkCtx，并冻结“是否由预算额度拥有 deadline”的判定。
// 判定逻辑：attemptDeadline 严格早于 now+ChunkTimeout 才归预算；相等归 ChunkTimeout。
// truncatedByBudget 只在返回 deadline 类错误且父 ctx 存活时为真，真实 Upstream 错误不误判。
func chunkDeadlineFor(attemptCtx context.Context, now time.Time, chunkTimeout time.Duration) (time.Time, bool) {
	chunkDeadline := now.Add(chunkTimeout)
	if d, ok := attemptCtx.Deadline(); ok && d.Before(chunkDeadline) {
		return d, true
	}
	return chunkDeadline, false
}

func (s *Synthesizer) withAttemptContext(parent, attemptCtx context.Context, fn func(chunkCtx context.Context) *Error) (truncated bool, err *Error) {
	chunkDeadline, budgetBound := chunkDeadlineFor(attemptCtx, time.Now(), s.cfg.ChunkTimeout)
	chunkCtx, cancel := context.WithDeadline(attemptCtx, chunkDeadline)
	defer cancel()
	e := fn(chunkCtx)
	if e != nil && budgetBound && parent.Err() == nil &&
		errors.Is(chunkCtx.Err(), context.DeadlineExceeded) && isDeadlineClass(e) {
		return true, e
	}
	return false, e
}

// bufferedAttempt 执行一次整段缓冲尝试：等名额 → 额度内 chunkCtx → 上游整段返回 / 校验。
func (s *Synthesizer) bufferedAttempt(parent, attemptCtx context.Context, plainText string, p Params, format string) (emitted, truncated bool, data []byte, e *Error) {
	if err := s.acquire(parent, attemptCtx); err != nil {
		return false, false, nil, toError(err, parent)
	}
	defer func() { <-s.gate }()

	truncated, e = s.withAttemptContext(parent, attemptCtx, func(chunkCtx context.Context) *Error {
		var err error
		data, err = s.streamer.Stream(chunkCtx, plainText, p)
		if err != nil {
			return toError(err, chunkCtx)
		}
		data, err = prepareChunkForFormat(format, data)
		if err != nil {
			return toError(err, chunkCtx)
		}
		if len(data) == 0 {
			return &Error{Kind: KindUpstream, Msg: "上游返回空音频"}
		}
		return nil
	})
	if e != nil {
		data = nil
	}
	return false, truncated, data, e
}

// streamingAttempt 执行一次流式尝试：等名额 → 额度内 chunkCtx → 帧校验并写给 out。
func (s *Synthesizer) streamingAttempt(parent, attemptCtx context.Context, plainText string, p Params, out io.Writer, format string) (emitted, truncated bool, e *Error) {
	if err := s.acquire(parent, attemptCtx); err != nil {
		return false, false, toError(err, parent)
	}
	defer func() { <-s.gate }()

	truncated, e = s.withAttemptContext(parent, attemptCtx, func(chunkCtx context.Context) *Error {
		ss, ok := s.streamer.(StreamingStreamer)
		if !ok {
			if format == FormatWAV {
				return &Error{Kind: KindBadRequest, Msg: "wav 不支持流式写出"}
			}
			data, err := s.streamer.Stream(chunkCtx, plainText, p)
			if err != nil {
				return toError(err, chunkCtx)
			}
			data, err = prepareChunkForFormat(format, data)
			if err != nil {
				return toError(err, chunkCtx)
			}
			if len(data) == 0 {
				return &Error{Kind: KindUpstream, Msg: "上游返回空音频"}
			}
			if err := writeAll(out, data); err != nil {
				return normalizeWriteError(parent, err)
			}
			emitted = true
			return nil
		}

		em := &chunkEmitter{format: format, out: out}
		frames := make(chan []byte)
		errCh := make(chan error, 1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					errCh <- &Error{Kind: KindUpstream, Msg: "上游合成失败：内部错误", Err: panicError(r)}
				}
			}()
			errCh <- ss.StreamTo(chunkCtx, plainText, p, writerFunc(func(b []byte) error {
				select {
				case frames <- b:
					return nil
				case <-chunkCtx.Done():
					return chunkCtx.Err()
				}
			}))
		}()

		var upErr error
	loop:
		for {
			select {
			case b := <-frames:
				if ferr := em.feed(b); ferr != nil {
					upErr = ferr
					break loop
				}
			case uerr := <-errCh:
				upErr = uerr
				break loop
			case <-chunkCtx.Done():
				upErr = <-errCh
				break loop
			}
		}

		emitted = em.started
		if upErr != nil {
			if em.writeErr != nil {
				return normalizeWriteError(parent, em.writeErr)
			}
			if em.localErr != nil {
				return em.localErr
			}
			return toError(upErr, chunkCtx)
		}
		if ferr := em.finish(); ferr != nil {
			return toError(ferr, chunkCtx)
		}
		return nil
	})
	return emitted, truncated, e
}

func panicError(r any) error {
	if e, ok := r.(error); ok {
		return e
	}
	return errors.New("panic")
}

// runGuarded 捕获非 flight 直写/直算路径的 panic，转为结构化上游错误。
func (s *Synthesizer) runGuarded(event, key string, fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			e := &Error{Kind: KindUpstream, Msg: "上游合成失败：内部错误", Err: panicError(r)}
			s.logger().Warn(event, "req", shortKey(key), "err", errorCauseText(e))
			err = e
		}
	}()
	return fn()
}
