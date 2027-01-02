// Package voiceid defines the canonical engine-prefixed voice identifiers used by
// legado-tts. Every voice is "<engine>-<base>", e.g. edge-zh-CN-YunxiNeural or
// mili-suqing; unprefixed voices are rejected.
package voiceid

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

type Engine string

const (
	EngineEdge Engine = "edge"
	EngineMili Engine = "mili"

	EdgePrefix = "edge-"
	MiliPrefix = "mili-"
)

var baseRe = regexp.MustCompile(`^[A-Za-z0-9-]{2,64}$`)

// ID is a parsed canonical voice identifier.
type ID struct {
	Engine Engine
	Base   string
}

// String returns the canonical prefixed form.
func (id ID) String() string {
	if id.Engine == "" {
		return ""
	}
	return string(id.Engine) + "-" + id.Base
}

// Parse validates and splits a canonical prefixed voice ID.
func Parse(raw string) (ID, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ID{}, errors.New("voice 不能为空")
	}
	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(raw, EdgePrefix):
		return parseBase(EngineEdge, raw[len(EdgePrefix):])
	case strings.HasPrefix(raw, MiliPrefix):
		return parseBase(EngineMili, raw[len(MiliPrefix):])
	case strings.HasPrefix(lower, EdgePrefix):
		return ID{}, errors.New("edge 音色前缀必须为小写 edge-")
	case strings.HasPrefix(lower, MiliPrefix):
		return ID{}, errors.New("mili 音色前缀必须为小写 mili-")
	default:
		return ID{}, errors.New("voice 必须以 edge- 或 mili- 开头（如 edge-zh-CN-XiaoyiNeural、mili-suqing）")
	}
}

func parseBase(engine Engine, base string) (ID, error) {
	if base == "" {
		return ID{}, fmt.Errorf("%s 音色名不能为空", engine)
	}
	if !baseRe.MatchString(base) {
		return ID{}, fmt.Errorf("%s 音色名不合法：只允许字母、数字和连字符（2-64 个字符）", engine)
	}
	lowerBase := strings.ToLower(base)
	if strings.HasPrefix(lowerBase, EdgePrefix) || strings.HasPrefix(lowerBase, MiliPrefix) {
		return ID{}, fmt.Errorf("%s 音色名不能包含 edge-/mili- 前缀：%q", engine, base)
	}
	return ID{Engine: engine, Base: base}, nil
}

// Edge returns the canonical Edge voice ID for a base Edge voice name.
func Edge(base string) string { return EdgePrefix + base }

// Mili returns the canonical mili voice ID for a base mili voice name.
func Mili(base string) string { return MiliPrefix + base }
