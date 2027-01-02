package tts

import (
	"context"
	"errors"

	"github.com/everyx/legado-tts/internal/mili"
	"github.com/everyx/legado-tts/internal/voiceid"
)

// MiliStreamer adapts mili.Engine to the per-chunk Streamer interface.
// It intentionally does not implement StreamingStreamer: WAV output is buffered and
// merged by the Synthesizer, and the HTTP layer returns a full WAV with Content-Length.
type MiliStreamer struct {
	engine mili.Engine
}

func NewMiliStreamer(engine mili.Engine) *MiliStreamer {
	return &MiliStreamer{engine: engine}
}

var _ Streamer = (*MiliStreamer)(nil)

func (m *MiliStreamer) Stream(ctx context.Context, text string, p Params) ([]byte, error) {
	if m == nil || m.engine == nil {
		return nil, &Error{Kind: KindUpstream, Msg: "mili 引擎未初始化"}
	}
	if p.Engine != voiceid.EngineMili {
		return nil, &Error{Kind: KindBadRequest, Msg: "mili 音色必须以 mili- 开头"}
	}
	if err := validateParamsVoice(p); err != nil {
		return nil, err
	}
	if p.Format != FormatWAV {
		return nil, &Error{Kind: KindBadRequest, Msg: "mili 引擎仅支持 format=wav"}
	}
	if p.Volume != "" && !zeroPercentValue(p.Volume) {
		return nil, &Error{Kind: KindBadRequest, Msg: "mili 引擎不支持 volume 参数（仅支持 0%）"}
	}
	if p.Pitch != "" && !zeroPitchValue(p.Pitch) {
		return nil, &Error{Kind: KindBadRequest, Msg: "mili 引擎不支持 pitch 参数（仅支持 0Hz/0%）"}
	}
	v, err := parseSignedPercent(p.Rate)
	if err != nil {
		return nil, &Error{Kind: KindBadRequest, Msg: "rate 不合法：" + p.Rate}
	}
	speed := 1.0 + float32(v)/100.0
	data, err := m.engine.Synthesize(ctx, mili.Request{
		Text:       text,
		Voice:      p.BaseVoice,
		Speed:      speed,
		PitchShift: 0,
		Seed:       0,
	})
	if err != nil {
		return nil, mapMiliError(ctx, err)
	}
	return data, nil
}

func mapMiliError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		if errors.Is(ctxErr, context.DeadlineExceeded) {
			return &Error{Kind: KindTimeout, Msg: "mili 合成超时", Err: ctxErr}
		}
		return &Error{Kind: KindCanceled, Msg: "请求已取消", Err: ctxErr}
	}
	var me *mili.Error
	if errors.As(err, &me) {
		switch me.Code {
		case mili.CodeInvalid:
			return &Error{Kind: KindBadRequest, Msg: me.Msg, Err: me}
		case mili.CodeCancelled:
			return &Error{Kind: KindCanceled, Msg: "请求已取消", Err: me}
		case mili.CodeTimeout:
			return &Error{Kind: KindTimeout, Msg: "mili 合成超时", Err: me}
		default:
			return &Error{Kind: KindUpstream, Msg: "mili 合成失败：" + me.Error(), Err: me}
		}
	}
	var te *Error
	if errors.As(err, &te) {
		return te
	}
	return &Error{Kind: KindUpstream, Msg: "mili 合成失败：" + err.Error(), Err: err}
}
