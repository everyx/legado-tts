//go:build !(linux && (amd64 || arm64))

package mili

import "context"

// Service is a stub on platforms where purego/linux dynamic loading is unsupported.
type Service struct{}

func SystemLibraryAvailable() bool { return false }

func ResolveLibrary(string) (string, error) {
	return "", ErrLibraryNotFound
}

func Open(Config) (Engine, error) {
	return nil, errf(CodeModel, "mili 原生引擎仅支持 linux amd64/arm64")
}

func (s *Service) Voices() []string { return nil }
func (s *Service) Healthy() bool    { return false }
func (s *Service) Close() error     { return nil }
func (s *Service) Synthesize(context.Context, Request) ([]byte, error) {
	return nil, &Error{Code: CodeClosed, Msg: "mili 引擎不可用"}
}
func (s *Service) Fingerprint() (string, error) {
	return "", errf(CodeModel, "mili 引擎不可用")
}
