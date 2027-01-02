package tts

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/everyx/legado-tts/internal/voiceid"
)

// Params 是归一化后的合成参数，格式与 edge-tts-go 的 prosody 语法一致。
type Params struct {
	Engine    voiceid.Engine
	Voice     string // canonical prefixed voice ID, e.g. edge-zh-CN-XiaoyiNeural
	BaseVoice string // upstream/base voice ID without prefix
	Rate      string
	Volume    string
	Pitch     string
	Format    string
	Stream    bool
}

// RawParams 是外部请求传入的原始值，空字符串表示未提供。
type RawParams struct {
	Voice  string
	Rate   string
	Speed  string
	Volume string
	Pitch  string
	Format string
	Stream string
}

const (
	FormatMP3   = "mp3"
	FormatMP3HQ = "mp3-hq"
	FormatWebM  = "webm"
	FormatWAV   = "wav"

	minRatePercent = -50
	maxRatePercent = 100

	minSpeed = 1
	maxSpeed = 100
)

var (
	rateRe      = regexp.MustCompile(`^([+-]?)(\d+)%$`)
	pitchRe     = regexp.MustCompile(`^([+-]?)(\d+)(Hz|hz|HZ|%)$`)
	formatNames = map[string]bool{FormatMP3: true, FormatMP3HQ: true, FormatWebM: true, FormatWAV: true}
)

// NormalizeParams 校验并归一化请求参数；defaultVoice 在请求未带 voice 时生效。
func NormalizeParams(raw RawParams, defaultVoice string) (Params, error) {
	p := Params{Rate: "+0%", Volume: "+0%", Pitch: "+0Hz", Format: FormatMP3}

	rawVoice := strings.TrimSpace(raw.Voice)
	if rawVoice == "" {
		rawVoice = defaultVoice
	}
	id, err := voiceid.Parse(rawVoice)
	if err != nil {
		return Params{}, errBad("voice 不合法：" + err.Error())
	}
	p.Engine = id.Engine
	p.Voice = id.String()
	p.BaseVoice = id.Base
	isMili := id.Engine == voiceid.EngineMili
	if isMili {
		p.Format = FormatWAV
	}

	rateRaw := strings.TrimSpace(raw.Rate)
	speedRaw := strings.TrimSpace(raw.Speed)
	if rateRaw != "" && speedRaw != "" {
		return Params{}, errBad("speed 与 rate 不能同时传")
	}
	switch {
	case speedRaw != "":
		speed, err := parseSpeed(speedRaw)
		if err != nil {
			return Params{}, err
		}
		p.Rate = canonicalPercent((speed - 10) * 10)
		p.Rate = clampRate(p.Rate)
	case rateRaw != "":
		v, err := parseSignedPercent(rateRaw)
		if err != nil {
			return Params{}, errBad("rate 不合法：应为带或不带符号的整数百分比，如 +10%、-20%")
		}
		p.Rate = canonicalPercent(v)
		p.Rate = clampRate(p.Rate)
	}

	if raw.Volume != "" {
		v, err := parseSignedPercent(strings.TrimSpace(raw.Volume))
		if err != nil {
			return Params{}, errBad("volume 不合法：应为带或不带符号的整数百分比，如 +10%、-20%")
		}
		p.Volume = canonicalPercent(v)
	}
	if isMili && !zeroPercentValue(p.Volume) {
		return Params{}, errBad("mili 引擎不支持 volume 参数（仅支持 0%）")
	}

	if raw.Pitch != "" {
		v, err := parseSignedPitch(strings.TrimSpace(raw.Pitch))
		if err != nil {
			return Params{}, errBad("pitch 不合法：应为带或不带符号的整数加 Hz 或 %，如 +10Hz、-5%")
		}
		p.Pitch = v
	}
	if isMili && !zeroPitchValue(p.Pitch) {
		return Params{}, errBad("mili 引擎不支持 pitch 参数（仅支持 0Hz/0%）")
	}

	if f := strings.TrimSpace(raw.Format); f != "" {
		if !formatNames[f] {
			return Params{}, errBad("format 不支持：" + f + "，可选 mp3、mp3-hq、webm、wav")
		}
		if isMili {
			if f != FormatWAV {
				return Params{}, errBad("mili 引擎仅支持 format=wav（省略时默认 wav）")
			}
			p.Format = FormatWAV
		} else {
			if f == FormatWAV {
				return Params{}, errBad("format=wav 仅 mili 引擎支持")
			}
			p.Format = f
		}
	}

	if st := strings.ToLower(strings.TrimSpace(raw.Stream)); st != "" {
		switch st {
		case "1", "true":
			p.Stream = true
		case "0", "false":
		default:
			return Params{}, errBad("stream 只支持 1/0/true/false")
		}
	}

	return p, nil
}

// validateParamsVoice 确认 Params 的 Engine/Voice/BaseVoice 三字段一致，避免内部构造错误导致缓存与上游音色错位。
func validateParamsVoice(p Params) error {
	id, err := voiceid.Parse(p.Voice)
	if err != nil {
		return errBad("voice 不合法：" + err.Error())
	}
	if id.Engine != p.Engine || id.String() != p.Voice || id.Base != p.BaseVoice {
		return errBad("voice 参数不一致：engine=" + string(p.Engine) + " voice=" + p.Voice + " base=" + p.BaseVoice)
	}
	return nil
}

// ContentType 返回该输出格式对应的 MIME 类型。
func (p Params) ContentType() string {
	switch p.Format {
	case FormatWebM:
		return "audio/webm"
	case FormatWAV:
		return "audio/wav"
	default:
		return "audio/mpeg"
	}
}

func zeroPercentValue(s string) bool {
	v, err := parseSignedPercent(s)
	return err == nil && v == 0
}

func zeroPitchValue(s string) bool {
	m := pitchRe.FindStringSubmatch(s)
	if m == nil {
		return false
	}
	v, err := strconv.Atoi(m[2])
	return err == nil && v == 0
}

func parseSpeed(s string) (int, error) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f != math.Trunc(f) {
		return 0, errBad("speed 不合法：应为整数（10 表示 1.0x）")
	}
	v := int(f)
	if v < minSpeed || v > maxSpeed {
		return 0, errBad(fmt.Sprintf("speed 超出范围：%d–%d（10 表示 1.0x）", minSpeed, maxSpeed))
	}
	return v, nil
}

func parseSignedPercent(s string) (int, error) {
	m := rateRe.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("invalid percent %q", s)
	}
	v, err := strconv.Atoi(m[2])
	if err != nil {
		return 0, err
	}
	if m[1] == "-" {
		v = -v
	}
	return v, nil
}

func parseSignedPitch(s string) (string, error) {
	m := pitchRe.FindStringSubmatch(s)
	if m == nil {
		return "", fmt.Errorf("invalid pitch %q", s)
	}
	v, err := strconv.Atoi(m[2])
	if err != nil {
		return "", err
	}
	unit := m[3]
	if strings.EqualFold(unit, "hz") {
		unit = "Hz"
	}
	return canonicalSigned(m[1], v, unit), nil
}

func canonicalPercent(v int) string {
	sign := "+"
	if v < 0 {
		sign = "-"
		v = -v
	}
	return sign + strconv.Itoa(v) + "%"
}

func canonicalSigned(givenSign string, absV int, unit string) string {
	if givenSign == "-" && absV != 0 {
		return "-" + strconv.Itoa(absV) + unit
	}
	return "+" + strconv.Itoa(absV) + unit
}

func clampRate(rate string) string {
	v, err := parseSignedPercent(rate)
	if err != nil {
		return rate
	}
	if v < minRatePercent {
		v = minRatePercent
	}
	if v > maxRatePercent {
		v = maxRatePercent
	}
	return canonicalPercent(v)
}

// SplitChunks 暴露给测试与内部使用。
var _ = strings.TrimSpace
