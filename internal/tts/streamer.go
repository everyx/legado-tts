package tts

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	edge_tts "github.com/wujunwei928/edge-tts-go/edge_tts"
)

// Streamer 是上游合成调用的抽象，便于测试注入假实现。
// text 是已转义好的 SSML 文本内容。
type Streamer interface {
	Stream(ctx context.Context, text string, p Params) ([]byte, error)
}

// StreamingStreamer 是可选能力：把音频按到达顺序写入 w，边合成边输出。
type StreamingStreamer interface {
	StreamTo(ctx context.Context, text string, p Params, w io.Writer) error
}

// EdgeStreamer 用 edge-tts-go 访问微软 Edge 朗读接口。
type EdgeStreamer struct {
	Proxy       string
	DialTimeout time.Duration
}

func (s *EdgeStreamer) newCommunicate(text string, p Params) (*edge_tts.Communicate, error) {
	opts := []edge_tts.CommunicateOption{
		edge_tts.SetVoice(p.Voice),
		edge_tts.SetRate(p.Rate),
		edge_tts.SetVolume(p.Volume),
		edge_tts.SetPitch(p.Pitch),
		edge_tts.SetOutputFormat(p.Format),
	}
	if s.DialTimeout > 0 {
		opts = append(opts, edge_tts.SetReceiveTimeout(int(s.DialTimeout/time.Second)))
	}
	if s.Proxy != "" {
		opts = append(opts, edge_tts.SetProxy(s.Proxy))
	}
	c, err := edge_tts.NewCommunicate(text, opts...)
	if err != nil {
		return nil, &Error{Kind: KindBadRequest, Msg: "合成参数被拒绝：" + err.Error(), Err: err}
	}
	return c, nil
}

func (s *EdgeStreamer) Stream(ctx context.Context, text string, p Params) ([]byte, error) {
	c, err := s.newCommunicate(text, p)
	if err != nil {
		return nil, err
	}
	data, err := c.StreamContext(ctx)
	if err != nil {
		return nil, classifyEdgeError(ctx, err)
	}
	return data, nil
}

// StreamTo 实现 StreamingStreamer：音频帧到达即写入 w。
func (s *EdgeStreamer) StreamTo(ctx context.Context, text string, p Params, w io.Writer) error {
	c, err := s.newCommunicate(text, p)
	if err != nil {
		return err
	}
	if err := c.StreamContextTo(ctx, w); err != nil {
		return classifyEdgeError(ctx, err)
	}
	return nil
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
