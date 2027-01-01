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

const cacheSchema = "1"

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
	RetryBudget      time.Duration
	MaxAttempts      int    // 每段最大尝试次数；<=0 时使用默认值 8
	CacheNamespace   string // 非空时纳入缓存 key（引擎/模型指纹隔离）
	Cache            Cache
	Logger           *slog.Logger

	retryJitter func(time.Duration) time.Duration // 测试可注入确定性 jitter
}

// Result 是一次合成请求的产物。
type Result struct {
	// Audio 在缓存命中/合并共享时可能为只读共享切片，调用方不得修改。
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
	// Cached 非空时为整段音频（可能为只读共享切片），调用方不得修改。
	Cached []byte
	Chunks int
}

// Stats 是并发观测数据。
type Stats struct {
	Inflight int
	Queued   int
	Flights  int
	Waiters  int
}

// Synthesizer 负责清洗、切段、重试、并发控制、缓存与拼接。
type Synthesizer struct {
	cfg      Config
	streamer Streamer
	gate     chan struct{}
	queued   atomic.Int64
	log      *slog.Logger

	flightMu sync.Mutex
	flights  map[string]*flight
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
		cfg.ChunkConcurrency = 1
	}
	if cfg.RetryBudget <= 0 {
		cfg.RetryBudget = defaultRetryBudget
	}
	return &Synthesizer{
		cfg:      cfg,
		streamer: streamer,
		gate:     make(chan struct{}, cfg.MaxConcurrency),
		log:      cfg.Logger,
		flights:  make(map[string]*flight),
	}
}

func (s *Synthesizer) validCachedAudio(format string, data []byte) bool {
	if format != FormatWAV {
		return true
	}
	_, err := PrepareWAV(data)
	return err == nil
}

func (s *Synthesizer) maxAttempts() int {
	if s.cfg.MaxAttempts > 0 {
		return s.cfg.MaxAttempts
	}
	return maxChunkAttempts
}

// Stats 返回当前并发状态。
func (s *Synthesizer) Stats() Stats {
	var flights, waiters int
	func() {
		s.flightMu.Lock()
		defer s.flightMu.Unlock()
		flights = len(s.flights)
		for _, f := range s.flights {
			waiters += f.waiters
		}
	}()
	return Stats{Inflight: len(s.gate), Queued: int(s.queued.Load()), Flights: flights, Waiters: waiters}
}

type prepared struct {
	chunks  []string
	cleaned string
	key     string
	runes   int
}

func shortKey(key string) string {
	if len(key) > 12 {
		return key[:12]
	}
	return key
}

// RequestKey 返回用于日志关联的短请求键（与实际缓存 key 同源）。
func (s *Synthesizer) RequestKey(text string, p Params) string {
	text = strings.TrimSpace(text)
	cleaned := CleanText(text)
	return shortKey(cacheKeyWithNamespace(p, s.cfg.ChunkBytes, s.cfg.ChunkMaxRunes, s.cfg.CacheNamespace, cleaned))
}

func (s *Synthesizer) chunkMeta(prep prepared, p Params, idx int) chunkLogMeta {
	return chunkLogMeta{
		key:    shortKey(prep.key),
		chunk:  idx,
		runes:  prep.runes,
		stream: p.Stream,
		voice:  p.Voice,
		rate:   p.Rate,
		format: p.Format,
	}
}

func (s *Synthesizer) prepare(text string, p Params) (prepared, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return prepared{}, errBad("text 不能为空")
	}
	runes := utf8.RuneCountInString(text)
	if runes > s.cfg.MaxTextRunes {
		return prepared{}, &Error{Kind: KindBadRequest, Msg: "文本过长：" + strconv.Itoa(runes) + " 字超过上限 " + strconv.Itoa(s.cfg.MaxTextRunes)}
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
	prep := prepared{chunks: chunks, cleaned: cleaned, runes: runes}
	prep.key = cacheKeyWithNamespace(p, s.cfg.ChunkBytes, s.cfg.ChunkMaxRunes, s.cfg.CacheNamespace, cleaned)
	return prep, nil
}

// Synthesize 合成整段文本的音频（整段缓冲后返回）。
func (s *Synthesizer) Synthesize(ctx context.Context, text string, p Params) (Result, error) {
	prep, err := s.prepare(text, p)
	if err != nil {
		return Result{}, err
	}

	if data, ok := s.safeCacheGet(prep.key); ok && s.validCachedAudio(p.Format, data) {
		return Result{Audio: data, ContentType: p.ContentType(), EffectiveRate: p.Rate, CacheHit: true, Chunks: len(prep.chunks)}, nil
	}
	if f := s.joinFlight(ctx, prep, p, false); f != nil {
		audio, cacheHit, e := s.waitFlightBuffered(ctx, f)
		if e != nil {
			return Result{}, e
		}
		return Result{Audio: audio, ContentType: p.ContentType(), EffectiveRate: p.Rate, CacheHit: cacheHit, Chunks: len(prep.chunks)}, nil
	}

	var buf bytes.Buffer
	if err := s.runGuarded("synthesize panic", prep.key, func() error {
		return s.runBuffered(ctx, prep, p, &buf, s.newRetryBudget())
	}); err != nil {
		return Result{}, err
	}
	audio := buf.Bytes()
	s.safeCachePut(prep.key, audio)
	return Result{Audio: audio, ContentType: p.ContentType(), EffectiveRate: p.Rate, Chunks: len(prep.chunks)}, nil
}

// runBuffered 顺序合成所有段并写入 dst（整段缓冲路径与 flight 共用）。
// WAV 需要合并多段 PCM 并重写单一 RIFF 头；MP3/WebM 按段直接拼接。
func (s *Synthesizer) runBuffered(ctx context.Context, prep prepared, p Params, dst io.Writer, budget *retryBudget) error {
	if p.Format == FormatWAV {
		var pcm bytes.Buffer
		for i, chunk := range prep.chunks {
			state := &chunkRetryState{}
			data, err := s.synthOne(ctx, chunk, p, p.Format, true, budget, state, s.chunkMeta(prep, p, i))
			if err != nil {
				return err
			}
			part, err := PrepareWAV(data)
			if err != nil {
				return err
			}
			if err := writeAll(&pcm, part); err != nil {
				return normalizeWriteError(ctx, err)
			}
			s.log.Debug("chunk synthesized", "index", i, "bytes", len(data))
		}
		header, err := wavHeader(pcm.Len())
		if err != nil {
			return err
		}
		if err := writeAll(dst, header); err != nil {
			return normalizeWriteError(ctx, err)
		}
		if err := writeAll(dst, pcm.Bytes()); err != nil {
			return normalizeWriteError(ctx, err)
		}
		return nil
	}
	for i, chunk := range prep.chunks {
		state := &chunkRetryState{}
		data, err := s.synthOne(ctx, chunk, p, p.Format, true, budget, state, s.chunkMeta(prep, p, i))
		if err != nil {
			return err
		}
		if err := writeAll(dst, data); err != nil {
			return normalizeWriteError(ctx, err)
		}
		s.log.Debug("chunk synthesized", "index", i, "bytes", len(data))
	}
	return nil
}

// runStream 流式写出所有段（串行或预取流水线；直写与 flight 共用）。
func (s *Synthesizer) runStream(ctx context.Context, prep prepared, p Params, dst io.Writer, budget *retryBudget) error {
	// 流式时第 1 段占 1 个全局名额，预取 worker 数 = min(ChunkConcurrency-1, MaxConcurrency-1)
	streamWorkers := s.cfg.ChunkConcurrency - 1
	if streamWorkers > s.cfg.MaxConcurrency-1 {
		streamWorkers = s.cfg.MaxConcurrency - 1
	}
	if len(prep.chunks) == 1 || streamWorkers < 1 {
		for i, chunk := range prep.chunks {
			state := &chunkRetryState{}
			if err := s.streamChunk(ctx, chunk, p, dst, p.Format, budget, state, s.chunkMeta(prep, p, i)); err != nil {
				return err
			}
			s.log.Debug("chunk streamed", "index", i)
		}
		return nil
	}
	return s.streamChunksPipelined(ctx, prep, p, dst, p.Format, streamWorkers, budget)
}

// synthOne 合成并校验单段（整段缓冲）。
func (s *Synthesizer) synthOne(ctx context.Context, chunk string, p Params, format string, retryBusy bool, budget *retryBudget, state *chunkRetryState, meta chunkLogMeta) ([]byte, error) {
	var out []byte
	err := s.runChunkAttempts(ctx, budget, state, retryBusy, meta, func(parent, attemptCtx context.Context, allowance time.Duration) (bool, bool, *Error) {
		_, truncated, data, e := s.bufferedAttempt(parent, attemptCtx, chunk, p, format)
		if e == nil {
			out = data
		}
		return false, truncated, e
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SynthesizeStream 边合成边把音频写入 w。
// 命中缓存时不写 w，而是通过 StreamResult.Cached 返回整段音频。
// 若在已向 w 写出数据后失败，返回错误，调用方应中断连接而不是补一个正常结束。
func (s *Synthesizer) SynthesizeStream(ctx context.Context, text string, p Params, w io.Writer) (StreamResult, error) {
	// WAV 需要单文件 RIFF 头，必须整段合并后一次写出；HTTP 层对 mili 走 Synthesize，
	// 这里委托缓冲路径保证任何直调方也不会得到多个 WAV 头拼接的坏音频。
	if p.Format == FormatWAV {
		res, err := s.Synthesize(ctx, text, p)
		if err != nil {
			return StreamResult{}, err
		}
		sr := StreamResult{ContentType: res.ContentType, EffectiveRate: res.EffectiveRate, CacheHit: res.CacheHit, Chunks: res.Chunks}
		if res.CacheHit {
			sr.Cached = res.Audio
			return sr, nil
		}
		if err := writeAll(w, res.Audio); err != nil {
			return StreamResult{}, normalizeWriteError(ctx, err)
		}
		return sr, nil
	}
	prep, err := s.prepare(text, p)
	if err != nil {
		return StreamResult{}, err
	}
	res := StreamResult{ContentType: p.ContentType(), EffectiveRate: p.Rate, Chunks: len(prep.chunks)}
	if data, ok := s.safeCacheGet(prep.key); ok && s.validCachedAudio(p.Format, data) {
		res.CacheHit = true
		res.Cached = data
		return res, nil
	}
	if f := s.joinFlight(ctx, prep, p, true); f != nil {
		cached, hit, e := s.waitFlightStream(ctx, f, w)
		if e != nil {
			return StreamResult{}, e
		}
		if hit {
			res.CacheHit = true
			res.Cached = cached
		}
		return res, nil
	}

	dst := w
	var full []byte
	if s.cfg.Cache != nil {
		dst = io.MultiWriter(w, byteSink{&full})
	}
	if err := s.runGuarded("synthesize stream panic", prep.key, func() error {
		return s.runStream(ctx, prep, p, dst, s.newRetryBudget())
	}); err != nil {
		return StreamResult{}, err
	}
	s.safeCachePut(prep.key, full)
	return res, nil
}

// streamChunksPipelined：第 1 段边合成边写出；收到第 1 段首字节后才启动后续段的预取，
// 保证第 1 段先拿到全局并发名额。预取按索引顺序投放（feeder 先取窗口令牌再启动该段 goroutine），
// 窗口大小 = workers（主循环消费完第 i 段后归还令牌），既避免提前合成整段，也保证不会乱序自锁。
// 任一段失败会取消其余在途段并优先返回真实错误。
func (s *Synthesizer) streamChunksPipelined(ctx context.Context, prep prepared, p Params, dst io.Writer, format string, workers int, budget *retryBudget) error {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()

	chunks := prep.chunks
	n := len(chunks)
	type chunkResult struct {
		data  []byte
		err   error
		state *chunkRetryState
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
				state := &chunkRetryState{}
				meta := s.chunkMeta(prep, p, idx)
				var data []byte
				var err error
				defer func() {
					if r := recover(); r != nil {
						err = &Error{Kind: KindUpstream, Msg: "上游合成失败：内部错误", Err: panicError(r)}
						data = nil
					}
					if err != nil {
						// KindBusy 是预取等名额超时，不视为致命错误：主循环会改为同步重试该段
						if !isCanceledError(err) && !isBusyError(err) {
							recordErr(err)
							cancel()
						}
					}
					resCh[idx] <- chunkResult{data: data, err: err, state: state}
				}()
				data, err = s.synthOne(pctx, chunks[idx], p, format, false, budget, state, meta)
			}()
		}
	}()

	chunk0Out := &firstWriteSignal{w: dst, ch: firstByte}
	state0 := &chunkRetryState{}
	streamErr := s.streamChunk(pctx, chunks[0], p, chunk0Out, format, budget, state0, s.chunkMeta(prep, p, 0))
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
				// 预取等名额超时：此时第 1 段已结束，用同一预算/计数兜底重试该段
				fallbackState := r.state
				if fallbackState == nil {
					fallbackState = &chunkRetryState{}
				}
				data, err := s.synthOne(pctx, chunks[i], p, format, true, budget, fallbackState, s.chunkMeta(prep, p, i))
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
				r = chunkResult{data: data, state: fallbackState}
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

func (s *Synthesizer) streamChunk(ctx context.Context, plainText string, p Params, out io.Writer, format string, budget *retryBudget, state *chunkRetryState, meta chunkLogMeta) error {
	return s.runChunkAttempts(ctx, budget, state, true, meta, func(parent, attemptCtx context.Context, allowance time.Duration) (bool, bool, *Error) {
		return s.streamingAttempt(parent, attemptCtx, plainText, p, out, format)
	})
}

func (s *Synthesizer) acquire(parent, attemptCtx context.Context) error {
	s.queued.Add(1)
	timer := time.NewTimer(s.cfg.QueueTimeout)
	defer timer.Stop()
	select {
	case s.gate <- struct{}{}:
		s.queued.Add(-1)
		return nil
	case <-parent.Done():
		s.queued.Add(-1)
		return ctxError(parent)
	case <-attemptCtx.Done():
		s.queued.Add(-1)
		if parent.Err() != nil {
			return ctxError(parent)
		}
		return &Error{Kind: KindBusy, Msg: "服务繁忙：等待并发名额超时，请稍后再试"}
	case <-timer.C:
		s.queued.Add(-1)
		return &Error{Kind: KindBusy, Msg: "服务繁忙：等待并发名额超时，请稍后再试"}
	}
}

type writerFunc func([]byte) error

func (f writerFunc) Write(p []byte) (int, error) {
	if err := f(p); err != nil {
		return 0, err
	}
	return len(p), nil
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
	format   string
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
	if e.format == FormatWAV {
		return &Error{Kind: KindBadRequest, Msg: "wav 不支持流式写出"}
	}
	if e.format != FormatMP3 && e.format != FormatMP3HQ {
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
	return cacheKeyWithNamespace(p, chunkBytes, chunkMaxRunes, "", text)
}

func cacheKeyWithNamespace(p Params, chunkBytes, chunkMaxRunes int, namespace, text string) string {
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
	}
	if namespace != "" {
		parts = append(parts, "namespace="+namespace)
	}
	parts = append(parts, "text="+text)
	for _, part := range parts {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
