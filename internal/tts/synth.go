package tts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"strconv"
	"strings"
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
	DefaultVoice   string
	MaxTextRunes   int
	ChunkMaxRunes  int
	ChunkBytes     int
	MaxConcurrency int
	QueueTimeout   time.Duration
	ChunkTimeout   time.Duration
	Cache          Cache
	Logger         *slog.Logger
}

// Result 是一次合成请求的产物。
type Result struct {
	Audio         []byte
	ContentType   string
	EffectiveRate string
	CacheHit      bool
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

// Synthesize 合成整段文本的音频。
func (s *Synthesizer) Synthesize(ctx context.Context, text string, p Params) (Result, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Result{}, errBad("text 不能为空")
	}
	if n := utf8.RuneCountInString(text); n > s.cfg.MaxTextRunes {
		return Result{}, &Error{Kind: KindBadRequest, Msg: "文本过长：" + strconv.Itoa(n) + " 字超过上限 " + strconv.Itoa(s.cfg.MaxTextRunes)}
	}
	cleaned := CleanText(text)
	if cleaned == "" {
		return Result{}, errBad("text 清洗后为空")
	}

	chunks := splitChunks(cleaned, s.cfg.ChunkMaxRunes, s.cfg.ChunkBytes)
	if len(chunks) == 0 {
		return Result{}, errBad("text 不能为空")
	}
	if p.Format == FormatWebM && len(chunks) > 1 {
		return Result{}, errBad("webm 不支持长文本（会产生多段无法拼接），请用 mp3 或缩短文本")
	}

	var key string
	if s.cfg.Cache != nil {
		key = cacheKey(p, s.cfg.ChunkBytes, s.cfg.ChunkMaxRunes, cleaned)
		if data, ok := s.cfg.Cache.Get(key); ok {
			return Result{Audio: data, ContentType: p.ContentType(), EffectiveRate: p.Rate, CacheHit: true, Chunks: len(chunks)}, nil
		}
	}

	audio := make([]byte, 0, 32*1024)
	isMP3 := p.Format != FormatWebM
	for i, chunk := range chunks {
		ssmlText := EscapeSSML(chunk)
		data, err := s.synthChunk(ctx, ssmlText, p)
		if err != nil {
			return Result{}, err
		}
		if isMP3 {
			data, err = PrepareChunk(data)
			if err != nil {
				return Result{}, err
			}
		}
		if len(data) == 0 {
			return Result{}, &Error{Kind: KindUpstream, Msg: "上游返回空音频"}
		}
		audio = append(audio, data...)
		s.log.Debug("chunk synthesized", "index", i, "bytes", len(data))
	}

	if s.cfg.Cache != nil {
		s.cfg.Cache.Put(key, audio)
	}
	return Result{Audio: audio, ContentType: p.ContentType(), EffectiveRate: p.Rate, Chunks: len(chunks)}, nil
}

func (s *Synthesizer) synthChunk(ctx context.Context, ssmlText string, p Params) ([]byte, error) {
	var lastErr *Error
	attempts := 0
	forbiddenRetried := false
	for attempts < defaultMaxAttempts {
		attempts++
		data, err := s.streamOnce(ctx, ssmlText, p)
		if err == nil {
			return data, nil
		}
		var e *Error
		if !errors.As(err, &e) {
			switch {
			case errors.Is(err, context.Canceled):
				e = &Error{Kind: KindCanceled, Msg: "请求已取消", Err: err}
			case errors.Is(err, context.DeadlineExceeded):
				e = &Error{Kind: KindTimeout, Msg: "上游合成超时", Err: err}
			default:
				e = &Error{Kind: KindUpstream, Msg: "上游合成失败：" + err.Error(), Err: err}
			}
		}
		if e.Kind == KindCanceled {
			return nil, e
		}
		if e.Kind == KindBadRequest || e.Kind == KindVoiceUnavailable {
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
		wait := backoffFirst
		if attempts == 2 {
			wait = backoffSecond
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, &Error{Kind: KindCanceled, Msg: "请求已取消", Err: ctx.Err()}
			}
			return nil, &Error{Kind: KindTimeout, Msg: "请求已超时", Err: ctx.Err()}
		case <-timer.C:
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

// streamOnce 走一次上游调用：等并发名额 → 单段超时控制 → 调 Streamer。
func (s *Synthesizer) streamOnce(ctx context.Context, ssmlText string, p Params) ([]byte, error) {
	s.queued.Add(1)
	timer := time.NewTimer(s.cfg.QueueTimeout)
	select {
	case s.gate <- struct{}{}:
		timer.Stop()
		s.queued.Add(-1)
	case <-ctx.Done():
		timer.Stop()
		s.queued.Add(-1)
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, &Error{Kind: KindCanceled, Msg: "请求已取消", Err: ctx.Err()}
		}
		return nil, &Error{Kind: KindTimeout, Msg: "请求已超时", Err: ctx.Err()}
	case <-timer.C:
		s.queued.Add(-1)
		return nil, &Error{Kind: KindBusy, Msg: "服务繁忙：等待并发名额超时，请稍后再试"}
	}
	defer func() { <-s.gate }()

	chunkCtx, cancel := context.WithTimeout(ctx, s.cfg.ChunkTimeout)
	defer cancel()
	return s.streamer.Stream(chunkCtx, ssmlText, p)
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
