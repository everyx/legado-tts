// Package mili wraps the native mili-tts C ABI loaded through purego.
package mili

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// VoicePrefix is the legado-facing voice namespace for the mili engine.
const VoicePrefix = "mili-"

// SystemLibraryName is the bare soname handed to the OS dynamic loader when MILI_LIB_PATH
// is not set.
const SystemLibraryName = "libmili_ffi.so"

// ErrLibraryNotFound means no explicit or system-loader libmili_ffi.so is available.
var ErrLibraryNotFound = errors.New("mili 原生库未找到")

// parseMapsLibraryPath extracts a mapped shared library path from /proc/self/maps content.
func parseMapsLibraryPath(maps, libraryName string) string {
	for _, line := range strings.Split(maps, "\n") {
		idx := strings.IndexByte(line, '/')
		if idx < 0 {
			continue
		}
		path := strings.TrimSpace(line[idx:])
		path = strings.TrimSuffix(path, " (deleted)")
		if strings.HasSuffix(path, "/"+libraryName) {
			return path
		}
	}
	return ""
}

// RequiredVoices are the three bundled mili voices that must be present in the loaded engine.
var RequiredVoices = []string{"suqing", "linxi", "luchuan"}

// Code mirrors the numeric error codes returned by mili-ffi.
type Code int32

const (
	CodeOK        Code = 0
	CodeInvalid   Code = 1
	CodeModel     Code = 2
	CodeSynth     Code = 3
	CodePanic     Code = 4
	CodeCancelled Code = 5
	// Go-side codes (not produced by the Rust ABI itself).
	CodeTimeout  Code = 6
	CodeClosed   Code = 7
	CodeInternal Code = 8
)

// Error describes a mili engine failure.
type Error struct {
	Code Code
	Msg  string
	Err  error
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Msg != "" {
		return e.Msg
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("mili error %d", e.Code)
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func errf(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// Request is one synthesis request passed to the native engine.
type Request struct {
	Text       string
	Voice      string // base name: suqing / linxi / luchuan
	Speed      float32
	PitchShift float32
	Seed       uint32
}

// Config configures a native engine instance.
type Config struct {
	LibPath      string
	ModelsDir    string
	UserDictZH   string
	UserDictEN   string
	Threads      uint32
	CloseTimeout time.Duration // 0 means default 5s
}

// Engine is the backend interface kept stable for the future Go SIMD implementation.
type Engine interface {
	Voices() []string
	Synthesize(ctx context.Context, req Request) ([]byte, error)
	Fingerprint() (string, error)
	Healthy() bool
	Close() error
}

// IsVoice reports whether voice belongs to the mili namespace (case-sensitive lowercase prefix).
func IsVoice(voice string) bool {
	return strings.HasPrefix(voice, VoicePrefix)
}

// BaseVoice strips the mili- prefix from a mili voice name.
func BaseVoice(voice string) string {
	if IsVoice(voice) {
		return voice[len(VoicePrefix):]
	}
	return voice
}

// IsClosedError reports whether err is a closed-engine error.
func IsClosedError(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == CodeClosed
}
