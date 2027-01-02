package httpapi

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/everyx/legado-tts/internal/tts"
	"github.com/everyx/legado-tts/internal/voiceid"
	"github.com/everyx/legado-tts/internal/voices"
)

const (
	maxBodyBytes      = 128 << 10
	voicesWaitTimeout = 10 * time.Second
	writeDeadline     = 30 * time.Second
)

// Config 是 HTTP 层配置。
type Config struct {
	DefaultVoice string
	MaxTextRunes int
	AuthToken    string
	Synthesizer  *tts.Synthesizer
	Voices       *voices.Service
	Logger       *slog.Logger

	MiliSynthesizer  *tts.Synthesizer // nil 表示 mili 未启用
	MiliVoices       []string         // 允许的 base 名，如 suqing/linxi/luchuan
	MiliMaxTextRunes int              // <=0 时回退到 MaxTextRunes
	MiliHealthy      func() bool      // 可选：引擎真实健康状态（nil 时视为已配置即 ready）
}

// Server 装配 HTTP 处理器。
type Server struct {
	cfg Config
	log *slog.Logger
}

// New 返回带路由与日志中间件的 http.Handler。
func New(cfg Config) http.Handler {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	s := &Server{cfg: cfg, log: cfg.Logger}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /tts", s.handleTTS)
	mux.HandleFunc("POST /tts", s.handleTTS)
	mux.HandleFunc("GET /voices", s.handleVoices)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	return s.logMiddleware(mux)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	st := s.cfg.Synthesizer.Stats()
	miliHealth := map[string]any{
		"enabled": false, "ready": false,
		"inflight": 0, "queued": 0, "flights": 0, "waiters": 0,
	}
	if s.cfg.MiliSynthesizer != nil {
		ms := s.cfg.MiliSynthesizer.Stats()
		ready := s.cfg.MiliHealthy == nil || s.cfg.MiliHealthy()
		miliHealth = map[string]any{
			"enabled": true, "ready": ready,
			"inflight": ms.Inflight, "queued": ms.Queued,
			"flights": ms.Flights, "waiters": ms.Waiters,
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"voicesCached": s.cfg.Voices.Cached(),
		"inflight":     st.Inflight,
		"queued":       st.Queued,
		"flights":      st.Flights,
		"waiters":      st.Waiters,
		"mili":         miliHealth,
	})
}

func (s *Server) handleVoices(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), voicesWaitTimeout)
	defer cancel()
	list, err := s.cfg.Voices.List(ctx)
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, "音色列表暂不可用："+err.Error())
		return
	}
	q := r.URL.Query()
	filtered := voices.Filter(list, q.Get("locale"), q.Get("q"))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(filtered)
}

func (s *Server) handleTTS(w http.ResponseWriter, r *http.Request) {
	if !s.authorized(r) {
		writeErr(w, http.StatusUnauthorized, "鉴权失败：Authorization 需为 Bearer <token>")
		return
	}

	raw, err := parseRequest(r, w)
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求体过大，上限 128KiB")
			return
		}
		writeErr(w, http.StatusBadRequest, "请求参数解析失败："+err.Error())
		return
	}

	if strings.TrimSpace(raw.Text) == "" {
		writeErr(w, http.StatusBadRequest, "text 不能为空")
		return
	}
	n := utf8.RuneCountInString(strings.TrimSpace(raw.Text))
	if n > s.cfg.MaxTextRunes {
		writeErr(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("文本过长：%d 字超过上限 %d", n, s.cfg.MaxTextRunes))
		return
	}

	params, err := tts.NormalizeParams(tts.RawParams{
		Voice: raw.Voice, Rate: raw.Rate, Speed: raw.Speed,
		Volume: raw.Volume, Pitch: raw.Pitch, Format: raw.Format, Stream: raw.Stream,
	}, s.cfg.DefaultVoice)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	isMili := params.Engine == voiceid.EngineMili
	var synth *tts.Synthesizer
	maxRunes := s.cfg.MaxTextRunes
	if isMili {
		if s.cfg.MiliSynthesizer == nil {
			writeErr(w, http.StatusBadRequest, "mili 引擎未启用（检查 MILI_ENABLED、原生库与模型，见 /healthz）")
			return
		}
		base := params.BaseVoice
		if !containsString(s.cfg.MiliVoices, base) {
			writeErr(w, http.StatusBadRequest, fmt.Sprintf("音色 %s 不存在，见 /voices", params.Voice))
			return
		}
		if s.cfg.MiliMaxTextRunes > 0 && s.cfg.MiliMaxTextRunes < maxRunes {
			maxRunes = s.cfg.MiliMaxTextRunes
		}
		synth = s.cfg.MiliSynthesizer
	} else {
		synth = s.cfg.Synthesizer
	}
	if n > maxRunes {
		writeErr(w, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("文本过长：%d 字超过上限 %d", n, maxRunes))
		return
	}
	if known, exists := s.cfg.Voices.Check(params.Voice); known && !exists {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("音色 %s 不存在，见 /voices", params.Voice))
		return
	}

	if params.Stream && !isMili {
		s.serveStream(w, r, raw.Text, params, synth)
		return
	}

	res, err := synth.Synthesize(r.Context(), raw.Text, params)
	if err != nil {
		if r.Context().Err() != nil {
			return // 客户端已断开，无需写响应
		}
		status, msg := mapError(err)
		s.logTTSError("tts failed", "synthesize", r, err, raw.Text, params, status, 0)
		writeErr(w, status, msg)
		return
	}
	writeFullAudio(w, res.ContentType, res.EffectiveRate, res.CacheHit, res.Audio)
}

// serveStream 处理 stream=1：边合成边写出 chunked 音频。
// 写出开始后若合成失败，无法再改状态码/错误文案，直接中断连接让客户端感知流被截断。
func (s *Server) serveStream(w http.ResponseWriter, r *http.Request, text string, params tts.Params, synth *tts.Synthesizer) {
	sr := &streamResponseWriter{w: w, contentType: params.ContentType(), rate: params.Rate}
	res, err := synth.SynthesizeStream(r.Context(), text, params, sr)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		if sr.started {
			s.logTTSError("stream aborted after response started", "stream_abort", r, err, text, params, http.StatusOK, sr.bytes)
			panic(http.ErrAbortHandler)
		}
		status, msg := mapError(err)
		s.logTTSError("tts failed", "stream", r, err, text, params, status, 0)
		writeErr(w, status, msg)
		return
	}
	if res.Cached != nil {
		writeFullAudio(w, res.ContentType, res.EffectiveRate, true, res.Cached)
		return
	}
	if !sr.started {
		emptyErr := &tts.Error{Kind: tts.KindUpstream, Msg: "上游返回空音频"}
		s.logTTSError("tts failed", "stream_empty", r, emptyErr, text, params, http.StatusBadGateway, 0)
		writeErr(w, http.StatusBadGateway, "上游返回空音频")
	}
}

func writeFullAudio(w http.ResponseWriter, contentType, effectiveRate string, cacheHit bool, audio []byte) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Length", strconv.Itoa(len(audio)))
	h.Set("Cache-Control", "no-store")
	if cacheHit {
		h.Set("X-Cache", "HIT")
	} else {
		h.Set("X-Cache", "MISS")
	}
	h.Set("X-Rate", effectiveRate)
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Now().Add(writeDeadline))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(audio)
}

type streamResponseWriter struct {
	w           http.ResponseWriter
	contentType string
	rate        string
	started     bool
	bytes       int
	rc          *http.ResponseController
}

func (s *streamResponseWriter) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	if s.rc == nil {
		s.rc = http.NewResponseController(s.w)
	}
	if !s.started {
		h := s.w.Header()
		h.Set("Content-Type", s.contentType)
		h.Set("Cache-Control", "no-store")
		h.Set("X-Cache", "MISS")
		h.Set("X-Rate", s.rate)
		h.Set("X-Accel-Buffering", "no")
		_ = s.rc.SetWriteDeadline(time.Now().Add(writeDeadline))
		s.w.WriteHeader(http.StatusOK)
		s.started = true
	}
	_ = s.rc.SetWriteDeadline(time.Now().Add(writeDeadline))
	n, err := s.w.Write(b)
	s.bytes += n
	if err == nil {
		_ = s.rc.Flush()
	}
	return n, err
}

type rawRequest struct {
	Text, Voice, Rate, Speed, Volume, Pitch, Format, Stream string
}

func parseRequest(r *http.Request, w http.ResponseWriter) (rawRequest, error) {
	if r.Method == http.MethodGet {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			return rawRequest{}, errors.New("URL 查询串编码非法（% 需写成 %25，如 rate=+10%25）")
		}
		return rawFromValues(func(k string) string { return q.Get(k) }), nil
	}

	ct := r.Header.Get("Content-Type")
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(ct)), "application/json") {
		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			return rawRequest{}, err
		}
		vals := make(map[string]string, len(m))
		for k, v := range m {
			switch vv := v.(type) {
			case nil:
			case string:
				vals[k] = vv
			case json.Number:
				vals[k] = vv.String()
			case bool:
				if vv {
					vals[k] = "1"
				} else {
					vals[k] = "0"
				}
			default:
				return rawRequest{}, fmt.Errorf("参数 %s 类型不支持（需为字符串或数字）", k)
			}
		}
		return rawFromValues(func(k string) string { return vals[k] }), nil
	}

	if err := r.ParseForm(); err != nil {
		return rawRequest{}, err
	}
	return rawFromValues(func(k string) string { return r.PostForm.Get(k) }), nil
}

func rawFromValues(get func(string) string) rawRequest {
	return rawRequest{
		Text:   get("text"),
		Voice:  get("voice"),
		Rate:   get("rate"),
		Speed:  get("speed"),
		Volume: get("volume"),
		Pitch:  get("pitch"),
		Format: get("format"),
		Stream: get("stream"),
	}
}

func (s *Server) synthForParams(params tts.Params) *tts.Synthesizer {
	if params.Engine == voiceid.EngineMili && s.cfg.MiliSynthesizer != nil {
		return s.cfg.MiliSynthesizer
	}
	return s.cfg.Synthesizer
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func (s *Server) authorized(r *http.Request) bool {
	if s.cfg.AuthToken == "" {
		return true
	}
	got := r.Header.Get("Authorization")
	want := "Bearer " + s.cfg.AuthToken
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func mapError(err error) (int, string) {
	var e *tts.Error
	if !errors.As(err, &e) {
		return http.StatusBadGateway, err.Error()
	}
	msg := e.Error()
	switch e.Kind {
	case tts.KindBadRequest:
		return http.StatusBadRequest, msg
	case tts.KindTimeout:
		return http.StatusGatewayTimeout, msg
	case tts.KindBusy:
		return http.StatusServiceUnavailable, msg
	case tts.KindCanceled:
		return http.StatusBadGateway, "请求已取消"
	default:
		return http.StatusBadGateway, msg
	}
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(msg)+1))
	w.WriteHeader(status)
	_, _ = io.WriteString(w, msg+"\n")
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (s *Server) logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		logIt := func() {
			if rec.status == 0 {
				rec.status = http.StatusOK
			}
			attrs := []any{
				"method", r.Method,
				"path", r.URL.Path,
				"status", rec.status,
				"bytes", rec.bytes,
				"dur_ms", time.Since(start).Milliseconds(),
			}
			if v := rec.Header().Get("X-Cache"); v != "" {
				attrs = append(attrs, "cache", v)
			}
			if v := rec.Header().Get("X-Rate"); v != "" {
				attrs = append(attrs, "rate", v)
			}
			s.log.Info("request", attrs...)
		}
		// 流式中断会用 panic(http.ErrAbortHandler) 断开连接，仍需留下日志
		defer func() {
			rec2 := recover()
			logIt()
			if rec2 != nil {
				panic(rec2)
			}
		}()
		next.ServeHTTP(rec, r)
	})
}

// truncateLogText 单行化并按 rune 截断到 400 以内。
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
	out := b.String()
	const maxRunes = 400
	if utf8.RuneCountInString(out) <= maxRunes {
		return out
	}
	return string([]rune(out)[:maxRunes-1]) + "…"
}

func (s *Server) logTTSError(event, stage string, r *http.Request, err error, rawText string, params tts.Params, status, startedBytes int) {
	kind := "unknown"
	msg := err.Error()
	cause := msg
	var te *tts.Error
	if errors.As(err, &te) {
		kind = te.Kind.String()
		if te.Msg != "" {
			msg = te.Msg
		}
		if te.Err != nil {
			cause = te.Err.Error()
		} else {
			cause = msg
		}
	}
	if stage != "stream_abort" && startedBytes == 0 && kind == tts.KindBadRequest.String() {
		return
	}
	s.log.Warn(event,
		"stage", stage,
		"status", status,
		"kind", kind,
		"msg", truncateLogText(msg),
		"err", truncateLogText(cause),
		"req", s.synthForParams(params).RequestKey(rawText, params),
		"runes", utf8.RuneCountInString(strings.TrimSpace(rawText)),
		"stream", params.Stream,
		"format", params.Format,
		"voice", params.Voice,
		"rate", params.Rate,
		"bytes", startedBytes,
	)
}
