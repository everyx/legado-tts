package tts

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/everyx/legado-tts/internal/voiceid"
	edge_tts "github.com/wujunwei928/edge-tts-go/edge_tts"
)

// Streamer 是上游合成调用的抽象，便于测试注入假实现。
// text 是清理后的纯文本（未做 SSML 转义）；Edge 实现负责在发送前转义。
type Streamer interface {
	Stream(ctx context.Context, text string, p Params) ([]byte, error)
}

// StreamingStreamer 是可选能力：把音频按到达顺序写入 w，边合成边输出。
type StreamingStreamer interface {
	StreamTo(ctx context.Context, text string, p Params, w io.Writer) error
}

// edgeSession 抽象可复用的 Edge 连接，便于测试连接池。
type edgeSession interface {
	Synthesize(ctx context.Context, text string, w io.Writer, options ...edge_tts.CommunicateOption) error
	Close() error
	Closed() bool
}

type sessionHandle struct {
	sess     edgeSession
	created  time.Time
	lastUsed time.Time
}

// EdgeStreamer 用 edge-tts-go 访问微软 Edge 朗读接口。
// 内部维护可复用 WebSocket 连接池：Edge 协议允许同一条连接顺序发起多次合成，
// 复用可省掉每次请求的 TCP/TLS/WebSocket 握手延迟。
type EdgeStreamer struct {
	Proxy       string
	DialTimeout time.Duration
	MaxIdle     int
	IdleTTL     time.Duration
	MaxAge      time.Duration

	mu         sync.Mutex
	idle       []*sessionHandle
	newSession func(ctx context.Context) (edgeSession, error) // 仅测试注入
}

func (s *EdgeStreamer) maxIdle() int {
	if s.MaxIdle > 0 {
		return s.MaxIdle
	}
	return 4
}

func (s *EdgeStreamer) idleTTL() time.Duration {
	if s.IdleTTL > 0 {
		return s.IdleTTL
	}
	return 45 * time.Second
}

func (s *EdgeStreamer) maxAge() time.Duration {
	if s.MaxAge > 0 {
		return s.MaxAge
	}
	return 3 * time.Minute
}

func (s *EdgeStreamer) dial(ctx context.Context) (edgeSession, error) {
	if s.newSession != nil {
		return s.newSession(ctx)
	}
	var opts []edge_tts.CommunicateOption
	if s.DialTimeout > 0 {
		opts = append(opts, edge_tts.SetReceiveTimeout(int(s.DialTimeout/time.Second)))
	}
	if s.Proxy != "" {
		opts = append(opts, edge_tts.SetProxy(s.Proxy))
	}
	sess, err := edge_tts.NewSession(ctx, opts...)
	if err != nil {
		return nil, classifyEdgeError(ctx, err)
	}
	return sess, nil
}

func (s *EdgeStreamer) acquire(ctx context.Context) (*sessionHandle, bool, error) {
	now := time.Now()
	s.mu.Lock()
	for len(s.idle) > 0 {
		h := s.idle[len(s.idle)-1]
		s.idle = s.idle[:len(s.idle)-1]
		if h.sess.Closed() || now.Sub(h.lastUsed) > s.idleTTL() || now.Sub(h.created) > s.maxAge() {
			_ = h.sess.Close()
			continue
		}
		s.mu.Unlock()
		return h, true, nil
	}
	s.mu.Unlock()

	sess, err := s.dial(ctx)
	if err != nil {
		return nil, false, err
	}
	return &sessionHandle{sess: sess, created: now, lastUsed: now}, false, nil
}

func (s *EdgeStreamer) release(h *sessionHandle) {
	if h.sess.Closed() {
		return
	}
	h.lastUsed = time.Now()
	s.mu.Lock()
	if len(s.idle) >= s.maxIdle() {
		s.mu.Unlock()
		_ = h.sess.Close()
		return
	}
	s.idle = append(s.idle, h)
	s.mu.Unlock()
}

// Prewarm 预先建立一条连接放入池中，降低首个请求的握手延迟。
func (s *EdgeStreamer) Prewarm(ctx context.Context) error {
	sess, err := s.dial(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	s.release(&sessionHandle{sess: sess, created: now, lastUsed: now})
	return nil
}

func turnOptions(p Params) []edge_tts.CommunicateOption {
	return []edge_tts.CommunicateOption{
		edge_tts.SetVoice(p.BaseVoice),
		edge_tts.SetRate(p.Rate),
		edge_tts.SetVolume(p.Volume),
		edge_tts.SetPitch(p.Pitch),
		edge_tts.SetOutputFormat(p.Format),
	}
}

type countWriter struct {
	w io.Writer
	n int
}

func (c *countWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += n
	return n, err
}

func (s *EdgeStreamer) run(ctx context.Context, text string, p Params, dst io.Writer) error {
	if err := validateParamsVoice(p); err != nil {
		return err
	}
	if p.Engine != voiceid.EngineEdge {
		return &Error{Kind: KindBadRequest, Msg: "Edge 音色必须以 edge- 开头"}
	}
	ssml := EscapeSSML(text)
	cw := &countWriter{w: dst}
	for attempt := 0; attempt < 2; attempt++ {
		h, fromPool, err := s.acquire(ctx)
		if err != nil {
			return err
		}
		cw.n = 0
		err = h.sess.Synthesize(ctx, ssml, cw, turnOptions(p)...)
		if err == nil {
			s.release(h)
			return nil
		}
		_ = h.sess.Close()
		e := classifyEdgeError(ctx, err)
		if cw.n > 0 || ctx.Err() != nil || !fromPool || attempt == 1 || e.Kind != KindUpstream {
			return e
		}
		// 复用的连接可能已被上游关闭：立即换新连接重试一次
	}
	return &Error{Kind: KindUpstream, Msg: "上游合成失败"}
}

func (s *EdgeStreamer) Stream(ctx context.Context, text string, p Params) ([]byte, error) {
	var buf bytes.Buffer
	if err := s.run(ctx, text, p, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// StreamTo 实现 StreamingStreamer：音频帧到达即写入 w。
func (s *EdgeStreamer) StreamTo(ctx context.Context, text string, p Params, w io.Writer) error {
	return s.run(ctx, text, p, w)
}

var _ StreamingStreamer = (*EdgeStreamer)(nil)

func classifyEdgeError(ctx context.Context, err error) *Error {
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
	if errors.Is(err, edge_tts.NoAudioReceived) {
		return &Error{Kind: KindVoiceUnavailable, Msg: "上游未返回音频，音色可能已下线，请用 /voices 核对音色", Err: err}
	}
	var he *edge_tts.HandshakeError
	if errors.As(err, &he) {
		switch {
		case he.StatusCode == 403:
			return &Error{Kind: KindForbidden, Msg: "上游握手被拒（403）：Sec-MS-GEC 校验失败，请检查主机时钟（NTP）是否准确", Err: err}
		case he.StatusCode == 429:
			return &Error{Kind: KindRateLimited, Msg: "上游限流（429），请稍后再试", Err: err}
		default:
			return &Error{Kind: KindUpstream, Msg: "上游握手失败（HTTP " + itoa(he.StatusCode) + "）", Err: err}
		}
	}
	msg := err.Error()
	if strings.Contains(msg, "Unsupported voice") {
		return &Error{Kind: KindBadRequest, Msg: "音色不存在或已下线，见 /voices", Err: err}
	}
	if strings.Contains(msg, "close 1007") {
		return &Error{Kind: KindUpstream, Msg: "上游拒绝了 SSML 请求（close 1007）", Err: err}
	}
	return &Error{Kind: KindUpstream, Msg: "上游合成失败：" + msg, Err: err}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
