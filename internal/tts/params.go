package tts

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Params 是归一化后的合成参数，格式与 edge-tts-go 的 prosody 语法一致。
type Params struct {
	Voice  string
	Rate   string
	Volume string
	Pitch  string
	Format string
	Stream bool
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

	minRatePercent = -50
	maxRatePercent = 100

	minSpeed = 1
	maxSpeed = 100
)

var (
	voiceRe     = regexp.MustCompile(`^[A-Za-z0-9-]{2,64}$`)
	rateRe      = regexp.MustCompile(`^([+-]?)(\d+)%$`)
	pitchRe     = regexp.MustCompile(`^([+-]?)(\d+)(Hz|hz|HZ|%)$`)
	formatNames = map[string]bool{FormatMP3: true, FormatMP3HQ: true, FormatWebM: true}
)

// NormalizeParams 校验并归一化请求参数；defaultVoice 在请求未带 voice 时生效。
func NormalizeParams(raw RawParams, defaultVoice string) (Params, error) {
	p := Params{Voice: strings.TrimSpace(raw.Voice), Rate: "+0%", Volume: "+0%", Pitch: "+0Hz", Format: FormatMP3}

	if p.Voice == "" {
		p.Voice = defaultVoice
	}
	if !voiceRe.MatchString(p.Voice) {
		return Params{}, errBad("voice 不合法：只允许字母、数字和连字符（2-64 个字符）")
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

	if raw.Pitch != "" {
		v, err := parseSignedPitch(strings.TrimSpace(raw.Pitch))
		if err != nil {
			return Params{}, errBad("pitch 不合法：应为带或不带符号的整数加 Hz 或 %，如 +10Hz、-5%")
		}
		p.Pitch = v
	}

	if f := strings.TrimSpace(raw.Format); f != "" {
		if !formatNames[f] {
			return Params{}, errBad("format 不支持：" + f + "，可选 mp3、mp3-hq、webm")
		}
		p.Format = f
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

// ContentType 返回该输出格式对应的 MIME 类型。
func (p Params) ContentType() string {
	if p.Format == FormatWebM {
		return "audio/webm"
	}
	return "audio/mpeg"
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
