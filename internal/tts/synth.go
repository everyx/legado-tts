package tts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	cacheSchema = "1"

	defaultMaxAttempts = 3
	backoffFirst       = 300 * time.Millisecond
	backoffSecond      = 1 * time.Second
)

// Config 是合成器配置。
type Config struct {
	DefaultVoice     string
	MaxTextRunes     int
	ChunkMaxRunes    int
	ChunkBytes       int
	MaxConcurrency   int
	ChunkConcurrency int
	QueueTimeout     time.Duration
	ChunkTimeout     time.Duration
	Cache            Cache
	Logger           *slog.Logger
}

// Result 是一次合成请求的产物。
type Result struct {
	Audio         []byte
	ContentType   string
	EffectiveRate string
	CacheHit      bool
	Chunks        int
}

// StreamResult 是流式合成请求的元信息。
// Cached 非空表示命中缓存，调用方应把它当完整音频/完整响应写出；否则音频已流式写入传入的 writer。
type StreamResult struct {
	ContentType   string
	EffectiveRate string
	CacheHit      bool
	Cached        []byte
	Chunks        int
}

// Stats 是并发观测数据。
type Stats struct {
	Inflight int
	Queued   int
}

// Synthesizer 负责清洗、切段、重试、并发控制、缓存与拼接。
type Synthesizer struct {
	cfg      Config
	streamer Streamer
	gate     chan struct{}
	queued   atomic.Int64
	log      *slog.Logger
}

// New 创建合成器。
func New(cfg Config, streamer Streamer) *Synthesizer {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.MaxConcurrency < 1 {
		cfg.MaxConcurrency = 1
	}
	if cfg.ChunkConcurrency < 1 {
		cfg.ChunkConcurrency = 2
	}
	return &Synthesizer{
		cfg:      cfg,
		streamer: streamer,
		gate:     make(chan struct{}, cfg.MaxConcurrency),
		log:      cfg.Logger,
	}
}

// Stats 返回当前并发状态。
func (s *Synthesizer) Stats() Stats {
	return Stats{Inflight: len(s.gate), Queued: int(s.queued.Load())}
}

type prepared struct {
	chunks  []string
	cleaned string
	key     string
}

func (s *Synthesizer) prepare(text string, p Params) (prepared, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return prepared{}, errBad("text 不能为空")
	}
	if n := utf8.RuneCountInString(text); n > s.cfg.MaxTextRunes {
		return prepared{}, &Error{Kind: KindBadRequest, Msg: "文本过长：" + strconv.Itoa(n) + " 字超过上限 " + strconv.Itoa(s.cfg.MaxTextRunes)}
	}
	cleaned := CleanText(text)
	if cleaned == "" {
		return prepared{}, errBad("text 清洗后为空")
	}
	chunks := splitChunks(cleaned, s.cfg.ChunkMaxRunes, s.cfg.ChunkBytes)
	if len(chunks) == 0 {
		return prepared{}, errBad("text 不能为空")
	}
	if p.Format == FormatWebM && len(chunks) > 1 {
		return prepared{}, errBad("webm 不支持长文本（会产生多段无法拼接），请用 mp3 或缩短文本")
	}
	prep := prepared{chunks: chunks, cleaned: cleaned}
	if s.cfg.Cache != nil {
		prep.key = cacheKey(p, s.cfg.ChunkBytes, s.cfg.ChunkMaxRunes, cleaned)
	}
	return prep, nil
}

// Synthesize 合成整段文本的音频（整段缓冲后返回）。
func (s *Synthesizer) Synthesize(ctx context.Context, text string, p Params) (Result, error) {
	prep, err := s.prepare(text, p)
	if err != nil {
		return Result{}, err
	}

	if s.cfg.Cache != nil {
		if data, ok := s.cfg.Cache.Get(prep.key); ok {
			return Result{Audio: data, ContentType: p.ContentType(), EffectiveRate: p.Rate, CacheHit: true, Chunks: len(prep.chunks)}, nil
		}
	}

	isMP3 := p.Format != FormatWebM
	audio := make([]byte, 0, 32*1024)
	for i, chunk := range prep.chunks {
		data, err := s.synthOne(ctx, chunk, p, isMP3, true)
		if err != nil {
			return Result{}, err
		}
		audio = append(audio, data...)
		s.log.Debug("chunk synthesized", "index", i, "bytes", len(data))
	}

	if s.cfg.Cache != nil {
		s.cfg.Cache.Put(prep.key, audio)
	}
	return Result{Audio: audio, ContentType: p.ContentType(), EffectiveRate: p.Rate, Chunks: len(prep.chunks)}, nil
}

// synthOne 合成并校验单段（整段缓冲）。retryBusy=false 时等并发名额超时（KindBusy）不重试，
// 用于流式预取/主循环兜底：把名额等待交给调用方，避免在已开始的流里叠加多轮 QueueTimeout。
func (s *Synthesizer) synthOne(ctx context.Context, chunk string, p Params, isMP3, retryBusy bool) ([]byte, error) {
	data, err := s.synthChunkWithRetry(ctx, EscapeSSML(chunk), p, retryBusy)
	if err != nil {
		return nil, err
	}
	if isMP3 {
		data, err = PrepareChunk(data)
		if err != nil {
			return nil, err
		}
	}
	if len(data) == 0 {
		return nil, &Error{Kind: KindUpstream, Msg: "上游返回空音频"}
	}
	return data, nil
}

// SynthesizeStream 边合成边把音频写入 w。
// 命中缓存时不写 w，而是通过 StreamResult.Cached 返回整段音频。
// 若在已向 w 写出数据后失败，返回错误，调用方应中断连接而不是补一个正常结束。
func (s *Synthesizer) SynthesizeStream(ctx context.Context, text string, p Params, w io.Writer) (StreamResult, error) {
	prep, err := s.prepare(text, p)
	if err != nil {
		return StreamResult{}, err
	}
	res := StreamResult{ContentType: p.ContentType(), EffectiveRate: p.Rate, Chunks: len(prep.chunks)}
	if s.cfg.Cache != nil {
		if data, ok := s.cfg.Cache.Get(prep.key); ok {
			res.CacheHit = true
			res.Cached = data
			return res, nil
		}
	}

	dst := w
	var full []byte
	if s.cfg.Cache != nil {
		dst = io.MultiWriter(w, byteSink{&full})
	}
	isMP3 := p.Format != FormatWebM
	// 流式时第 1 段占 1 个全局名额，预取 worker 数 = min(ChunkConcurrency-1, MaxConcurrency-1)
	streamWorkers := s.cfg.ChunkConcurrency - 1
	if streamWorkers > s.cfg.MaxConcurrency-1 {
		streamWorkers = s.cfg.MaxConcurrency - 1
	}
	if len(prep.chunks) == 1 || streamWorkers < 1 {
		for i, chunk := range prep.chunks {
			if err := s.streamChunk(ctx, EscapeSSML(chunk), p, dst, isMP3); err != nil {
				return StreamResult{}, err
			}
			s.log.Debug("chunk streamed", "index", i)
		}
	} else {
		if err := s.streamChunksPipelined(ctx, prep.chunks, p, dst, isMP3, streamWorkers); err != nil {
			return StreamResult{}, err
		}
	}
	if s.cfg.Cache != nil {
		s.cfg.Cache.Put(prep.key, full)
	}
	return res, nil
}

// streamChunksPipelined：第 1 段边合成边写出；收到第 1 段首字节后才启动后续段的预取，
// 保证第 1 段先拿到全局并发名额。预取按索引顺序投放（feeder 先取窗口令牌再启动该段 goroutine），
// 窗口大小 = workers（主循环消费完第 i 段后归还令牌），既避免提前合成整段，也保证不会乱序自锁。
// 任一段失败会取消其余在途段并优先返回真实错误。
func (s *Synthesizer) streamChunksPipelined(ctx context.Context, chunks []string, p Params, dst io.Writer, isMP3 bool, workers int) error {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()

	n := len(chunks)
	type chunkResult struct {
		data []byte
		err  error
	}
	resCh := make([]chan chunkResult, n)
	for i := 1; i < n; i++ {
		resCh[i] = make(chan chunkResult, 1)
	}
	// 预取窗口 = worker 数 + 1：允许 1 个已合成结果等待写出，后续段可继续合成
	windowSize := workers + 1
	window := make(chan struct{}, windowSize)
	for i := 0; i < windowSize; i++ {
		window <- struct{}{}
	}
	firstByte := make(chan struct{})

	var errMu sync.Mutex
	var realErr error
	recordErr := func(err error) {
		if isCanceledError(err) || isBusyError(err) {
			return
		}
		errMu.Lock()
		if realErr == nil {
			realErr = err
		}
		errMu.Unlock()
	}
	getRealErr := func() error {
		errMu.Lock()
		defer errMu.Unlock()
		return realErr
	}

	var wg sync.WaitGroup
	// feeder 按索引顺序获取窗口令牌并启动该段的预取 goroutine
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-firstByte:
		case <-pctx.Done():
			return
		}
		for idx := 1; idx < n; idx++ {
			select {
			case <-window:
			case <-pctx.Done():
				return
			}
			idx := idx
			wg.Add(1)
			go func() {
				defer wg.Done()
				data, err := s.synthOne(pctx, chunks[idx], p, isMP3, false)
				if err != nil {
					// KindBusy 是预取等名额超时，不视为致命错误：主循环会改为同步重试该段
					if !isCanceledError(err) && !isBusyError(err) {
						recordErr(err)
						cancel()
					}
				}
				resCh[idx] <- chunkResult{data: data, err: err}
			}()
		}
	}()

	chunk0Out := &firstWriteSignal{w: dst, ch: firstByte}
	streamErr := s.streamChunk(pctx, EscapeSSML(chunks[0]), p, chunk0Out, isMP3)
	if streamErr != nil {
		cancel()
		wg.Wait()
		if isCanceledError(streamErr) {
			if re := getRealErr(); re != nil {
				return re
			}
		}
		return streamErr
	}
	s.log.Debug("chunk streamed", "index", 0)

	returnWindow := func() { window <- struct{}{} }
	for i := 1; i < n; i++ {
		r := <-resCh[i]
		if r.err != nil {
			if isBusyError(r.err) {
				if pctx.Err() != nil {
					cancel()
					wg.Wait()
					if re := getRealErr(); re != nil {
						return re
					}
					return &Error{Kind: KindCanceled, Msg: "请求已取消", Err: pctx.Err()}
				}
				// 预取等名额超时：此时第 1 段已结束，改为同步合成该段（不重复等名额）
				data, err := s.synthOne(pctx, chunks[i], p, isMP3, false)
				if err != nil {
					cancel()
					wg.Wait()
					if isCanceledError(err) {
						if re := getRealErr(); re != nil {
							return re
						}
					}
					return err
				}
				r = chunkResult{data: data}
			} else {
				cancel()
				wg.Wait()
				if isCanceledError(r.err) {
					if re := getRealErr(); re != nil {
						return re
					}
				}
				return r.err
			}
		}
		if err := writeAll(dst, r.data); err != nil {
			cancel()
			wg.Wait()
			return normalizeWriteError(ctx, err)
		}
		returnWindow()
		s.log.Debug("chunk streamed (prefetched)", "index", i, "bytes", len(r.data))
	}
	wg.Wait()
	return nil
}

type byteSink struct{ dst *[]byte }

func (b byteSink) Write(p []byte) (int, error) {
	*b.dst = append(*b.dst, p...)
	return len(p), nil
}

// firstWriteSignal 在第一次成功写出数据后关闭 ch，用于通知预取 worker 第 1 段已开始输出。
type firstWriteSignal struct {
	w    io.Writer
	once sync.Once
	ch   chan struct{}
}

func (f *firstWriteSignal) Write(b []byte) (int, error) {
	n, err := f.w.Write(b)
	if n > 0 {
		f.once.Do(func() { close(f.ch) })
	}
	return n, err
}

func isCanceledError(err error) bool {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind == KindCanceled
	}
	return errors.Is(err, context.Canceled)
}

func isBusyError(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Kind == KindBusy
}

func (s *Synthesizer) synthChunk(ctx context.Context, ssmlText string, p Params) ([]byte, error) {
	return s.synthChunkWithRetry(ctx, ssmlText, p, true)
}

func (s *Synthesizer) synthChunkWithRetry(ctx context.Context, ssmlText string, p Params, retryBusy bool) ([]byte, error) {
	var lastErr *Error
	attempts := 0
	forbiddenRetried := false
	for attempts < defaultMaxAttempts {
		attempts++
		data, err := s.streamOnce(ctx, ssmlText, p)
		if err == nil {
			return data, nil
		}
		e := toError(err, ctx)
		if e.Kind == KindCanceled {
			return nil, e
		}
		if e.Kind == KindBadRequest || e.Kind == KindVoiceUnavailable {
			return nil, e
		}
		if e.Kind == KindBusy && !retryBusy {
			return nil, e
		}
		if e.Kind == KindForbidden {
			if forbiddenRetried || attempts >= defaultMaxAttempts {
				return nil, e
			}
			forbiddenRetried = true
			continue
		}
		lastErr = e
		if attempts >= defaultMaxAttempts {
			break
		}
		if err := s.backoff(ctx, attempts); err != nil {
			return nil, err
		}
	}
	if lastErr == nil {
		lastErr = &Error{Kind: KindUpstream, Msg: "上游合成失败"}
	}
	if lastErr.Kind == KindTimeout {
		return nil, &Error{Kind: KindTimeout, Msg: "上游合成超时", Err: lastErr.Err}
	}
	return nil, lastErr
}

func (s *Synthesizer) streamChunk(ctx context.Context, ssmlText string, p Params, out io.Writer, isMP3 bool) error {
	var lastErr *Error
	attempts := 0
	forbiddenRetried := false
	for attempts < defaultMaxAttempts {
		attempts++
		emitted, err := s.streamOnceTo(ctx, ssmlText, p, out, isMP3)
		if err == nil {
			return nil
		}
		e := toError(err, ctx)
		if e.Kind == KindCanceled {
			return e
		}
		if emitted {
			// 本段已有字节写给客户端，重试会造成重复/错乱，直接失败
			return e
		}
		if e.Kind == KindBadRequest || e.Kind == KindVoiceUnavailable {
			return e
		}
		if e.Kind == KindForbidden {
			if forbiddenRetried || attempts >= defaultMaxAttempts {
				return e
			}
			forbiddenRetried = true
			continue
		}
		lastErr = e
		if attempts >= defaultMaxAttempts {
			break
		}
		if err := s.backoff(ctx, attempts); err != nil {
			return err
		}
	}
	if lastErr == nil {
		lastErr = &Error{Kind: KindUpstream, Msg: "上游合成失败"}
	}
	if lastErr.Kind == KindTimeout {
		return &Error{Kind: KindTimeout, Msg: "上游合成超时", Err: lastErr.Err}
	}
	return lastErr
}

func (s *Synthesizer) backoff(ctx context.Context, attempts int) error {
	wait := backoffFirst
	if attempts == 2 {
		wait = backoffSecond
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return &Error{Kind: KindCanceled, Msg: "请求已取消", Err: ctx.Err()}
		}
		return &Error{Kind: KindTimeout, Msg: "请求已超时", Err: ctx.Err()}
	case <-timer.C:
		return nil
	}
}

func (s *Synthesizer) acquire(ctx context.Context) error {
	s.queued.Add(1)
	timer := time.NewTimer(s.cfg.QueueTimeout)
	defer timer.Stop()
	select {
	case s.gate <- struct{}{}:
		s.queued.Add(-1)
		return nil
	case <-ctx.Done():
		s.queued.Add(-1)
		if errors.Is(ctx.Err(), context.Canceled) {
			return &Error{Kind: KindCanceled, Msg: "请求已取消", Err: ctx.Err()}
		}
		return &Error{Kind: KindTimeout, Msg: "请求已超时", Err: ctx.Err()}
	case <-timer.C:
		s.queued.Add(-1)
		return &Error{Kind: KindBusy, Msg: "服务繁忙：等待并发名额超时，请稍后再试"}
	}
}

// streamOnce 走一次上游调用：等并发名额 → 单段超时控制 → 调 Streamer（整段返回）。
func (s *Synthesizer) streamOnce(ctx context.Context, ssmlText string, p Params) ([]byte, error) {
	if err := s.acquire(ctx); err != nil {
		return nil, err
	}
	defer func() { <-s.gate }()

	chunkCtx, cancel := context.WithTimeout(ctx, s.cfg.ChunkTimeout)
	defer cancel()
	return s.streamer.Stream(chunkCtx, ssmlText, p)
}

type writerFunc func([]byte) error

func (f writerFunc) Write(p []byte) (int, error) {
	if err := f(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// streamOnceTo 走一次流式上游调用：边收帧边校验前缀并写入 out。
// 返回的 emitted 表示本次尝试是否已向 out 写出过音频字节。
func (s *Synthesizer) streamOnceTo(ctx context.Context, ssmlText string, p Params, out io.Writer, isMP3 bool) (emitted bool, err error) {
	if err := s.acquire(ctx); err != nil {
		return false, err
	}
	defer func() { <-s.gate }()

	chunkCtx, cancel := context.WithTimeout(ctx, s.cfg.ChunkTimeout)
	defer cancel()

	ss, ok := s.streamer.(StreamingStreamer)
	if !ok {
		data, err := s.streamer.Stream(chunkCtx, ssmlText, p)
		if err != nil {
			return false, err
		}
		if isMP3 {
			data, err = PrepareChunk(data)
			if err != nil {
				return false, err
			}
		}
		if len(data) == 0 {
			return false, &Error{Kind: KindUpstream, Msg: "上游返回空音频"}
		}
		if err := writeAll(out, data); err != nil {
			return false, normalizeWriteError(ctx, err)
		}
		return true, nil
	}

	em := &chunkEmitter{isMP3: isMP3, out: out}
	frames := make(chan []byte)
	errCh := make(chan error, 1)
	go func() {
		errCh <- ss.StreamTo(chunkCtx, ssmlText, p, writerFunc(func(b []byte) error {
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
				cancel()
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

	if upErr != nil {
		if em.writeErr != nil {
			return em.started, normalizeWriteError(ctx, em.writeErr)
		}
		e := toError(upErr, ctx)
		// 来自本地校验/写出阶段的错误（非上游 transport 错误）直接保留
		if em.localErr != nil {
			return em.started, em.localErr
		}
		return em.started, e
	}
	if ferr := em.finish(); ferr != nil {
		return em.started, ferr
	}
	return em.started, nil
}

func toError(err error, ctx context.Context) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	switch {
	case errors.Is(err, context.Canceled):
		return &Error{Kind: KindCanceled, Msg: "请求已取消", Err: err}
	case errors.Is(err, context.DeadlineExceeded):
		return &Error{Kind: KindTimeout, Msg: "上游合成超时", Err: err}
	}
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return &Error{Kind: KindCanceled, Msg: "请求已取消", Err: err}
		}
		return &Error{Kind: KindTimeout, Msg: "上游合成超时", Err: err}
	}
	return &Error{Kind: KindUpstream, Msg: "上游合成失败：" + err.Error(), Err: err}
}

func normalizeWriteError(ctx context.Context, err error) *Error {
	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return &Error{Kind: KindCanceled, Msg: "请求已取消", Err: err}
		}
		return &Error{Kind: KindTimeout, Msg: "请求已超时", Err: err}
	}
	return &Error{Kind: KindCanceled, Msg: "客户端连接中断", Err: err}
}

func writeAll(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		b = b[n:]
	}
	return nil
}

// chunkEmitter 在写出前校验一段 MP3 的前缀（剥离 ID3v2、检查 MPEG 帧同步），
// 校验通过后把缓冲的前缀和后续数据直接透传给 out。
type chunkEmitter struct {
	isMP3    bool
	out      io.Writer
	started  bool
	buf      []byte
	writeErr error
	localErr *Error
}

func (e *chunkEmitter) feed(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	if !e.isMP3 {
		if err := e.emit(b); err != nil {
			return err
		}
		return nil
	}
	if e.started {
		return e.emit(b)
	}
	e.buf = append(e.buf, b...)
	for {
		if err := e.tryValidatePrefix(); err != nil {
			e.localErr = err
			return err
		}
		if e.started || len(e.buf) < 2 {
			return nil
		}
		// 前缀仍在等待更多数据（如 ID3 头未收全）
		return nil
	}
}

// tryValidatePrefix 校验并消费前缀缓冲；若数据不足则返回 nil 等待更多字节。
func (e *chunkEmitter) tryValidatePrefix() *Error {
	for {
		// 可能是 ID3v2 标签开头：等够 10 字节再解析
		if len(e.buf) < 3 && bytes.HasPrefix([]byte("ID3"), e.buf) {
			return nil
		}
		if bytes.HasPrefix(e.buf, []byte("ID3")) {
			if len(e.buf) < 10 {
				return nil
			}
			flags := e.buf[5]
			size := int(e.buf[6]&0x7f)<<21 | int(e.buf[7]&0x7f)<<14 | int(e.buf[8]&0x7f)<<7 | int(e.buf[9]&0x7f)
			total := 10 + size
			if flags&0x10 != 0 {
				total += 10
			}
			if len(e.buf) < total {
				return nil
			}
			e.buf = e.buf[total:]
			continue
		}
		if len(e.buf) == 0 {
			return nil
		}
		if len(e.buf) == 1 {
			if e.buf[0] != 0xFF {
				return &Error{Kind: KindUpstream, Msg: "上游返回的音频不是合法的 MP3 帧"}
			}
			return nil
		}
		if e.buf[0] != 0xFF || (e.buf[1]&0xE0) != 0xE0 {
			return &Error{Kind: KindUpstream, Msg: "上游返回的音频不是合法的 MP3 帧"}
		}
		pending := e.buf
		e.buf = nil
		if err := e.emit(pending); err != nil {
			e.writeErr = err
			return &Error{Kind: KindCanceled, Msg: "写出响应失败", Err: err}
		}
		return nil
	}
}

func (e *chunkEmitter) emit(b []byte) error {
	e.started = true
	if err := writeAll(e.out, b); err != nil {
		e.writeErr = err
		return &Error{Kind: KindCanceled, Msg: "写出响应失败", Err: err}
	}
	return nil
}

func (e *chunkEmitter) finish() error {
	if !e.started {
		if e.localErr != nil {
			return e.localErr
		}
		return &Error{Kind: KindUpstream, Msg: "上游返回空音频"}
	}
	return nil
}

func cacheKey(p Params, chunkBytes, chunkMaxRunes int, text string) string {
	h := sha256.New()
	parts := []string{
		"schema=" + cacheSchema,
		"voice=" + p.Voice,
		"rate=" + p.Rate,
		"volume=" + p.Volume,
		"pitch=" + p.Pitch,
		"format=" + p.Format,
		"chunkBytes=" + strconv.Itoa(chunkBytes),
		"chunkMaxRunes=" + strconv.Itoa(chunkMaxRunes),
		"text=" + text,
	}
	for _, part := range parts {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
