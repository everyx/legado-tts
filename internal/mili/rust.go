//go:build linux && (amd64 || arm64)

package mili

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

const (
	miliABIVersion    = uint32(1)
	errBufSize        = 4096
	defaultCloseWait  = 5 * time.Second
	maxMiliWAVBytes   = 256 << 20
	maxVoicesCSVBytes = 1024
)

// ModelFileNames are the fixed flat model files expected in Config.ModelsDir.
var ModelFileNames = []string{
	"trunk.gguf",
	"yomi.gguf",
	"suqing.film.gguf",
	"linxi.film.gguf",
	"luchuan.film.gguf",
}

type bindings struct {
	abiVersion func() uint32
	create     func(modelsDir, dictZH, dictEN *byte, threads uint32, errBuf *byte, errCap uintptr) unsafe.Pointer
	destroy    func(engine unsafe.Pointer)
	voices     func(engine unsafe.Pointer, outBuf *byte, outCap uintptr) int32
	synthesize func(engine unsafe.Pointer, textPtr *byte, textLen uintptr, voice *byte, speed, pitch float32, seed uint32, cancel unsafe.Pointer, outBuf **byte, outLen *uintptr, errBuf *byte, errCap uintptr) int32
	cancelNew  func() unsafe.Pointer
	cancelReq  func(cancel unsafe.Pointer)
	cancelFree func(cancel unsafe.Pointer)
	freeBuffer func(buf *byte, len uintptr)
}

// Service is the purego-backed Engine.
type Service struct {
	handle       unsafe.Pointer
	libHandle    uintptr
	b            *bindings
	libPath      string
	modelDir     string
	fingerprint  []string
	voices       []string
	closeTimeout time.Duration

	mu        sync.Mutex
	closed    bool
	inFlight  sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
}

// Open loads libPath, validates the ABI and symbols, creates the native engine and returns it.
func Open(cfg Config) (Engine, error) {
	if cfg.LibPath == "" {
		return nil, errf(CodeInternal, "MILI_LIB_PATH 不能为空")
	}
	if cfg.ModelsDir == "" {
		return nil, errf(CodeModel, "MILI_MODELS_DIR 不能为空")
	}
	if cfg.Threads == 0 {
		cfg.Threads = 2
	}
	if cfg.Threads > 64 {
		return nil, errf(CodeInvalid, "mili threads 必须在 1–64 之间")
	}
	closeWait := defaultCloseWait
	if cfg.CloseTimeout > 0 {
		closeWait = cfg.CloseTimeout
	}

	lib, err := purego.Dlopen(cfg.LibPath, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, &Error{Code: CodeModel, Msg: fmt.Sprintf("加载 %s 失败：%v", cfg.LibPath, err), Err: err}
	}
	b, err := bindSymbols(lib)
	if err != nil {
		_ = purego.Dlclose(lib)
		return nil, err
	}
	if got := b.abiVersion(); got != miliABIVersion {
		_ = purego.Dlclose(lib)
		return nil, errf(CodeModel, "mili ABI 版本不匹配：got %d want %d", got, miliABIVersion)
	}

	modelsDir, freeModels := cString(cfg.ModelsDir)
	defer freeModels()
	var dictZH *byte
	freeZH := func() {}
	if cfg.UserDictZH != "" {
		dictZH, freeZH = cString(cfg.UserDictZH)
		defer freeZH()
	}
	var dictEN *byte
	freeEN := func() {}
	if cfg.UserDictEN != "" {
		dictEN, freeEN = cString(cfg.UserDictEN)
		defer freeEN()
	}
	errBuf := make([]byte, errBufSize)
	handle := b.create(modelsDir, dictZH, dictEN, cfg.Threads, &errBuf[0], uintptr(len(errBuf)))
	runtime.KeepAlive(errBuf)
	runtime.KeepAlive(modelsDir)
	if dictZH != nil {
		runtime.KeepAlive(dictZH)
	}
	if dictEN != nil {
		runtime.KeepAlive(dictEN)
	}
	if handle == nil {
		_ = purego.Dlclose(lib)
		return nil, &Error{Code: CodeModel, Msg: "mili 初始化失败：" + cStringAt(errBuf)}
	}

	fpPaths := []string{cfg.LibPath}
	for _, name := range ModelFileNames {
		fpPaths = append(fpPaths, joinPath(cfg.ModelsDir, name))
	}
	if cfg.UserDictZH != "" {
		fpPaths = append(fpPaths, cfg.UserDictZH)
	}
	if cfg.UserDictEN != "" {
		fpPaths = append(fpPaths, cfg.UserDictEN)
	}
	s := &Service{
		handle:       handle,
		libHandle:    lib,
		b:            b,
		libPath:      cfg.LibPath,
		modelDir:     cfg.ModelsDir,
		fingerprint:  fpPaths,
		closeTimeout: closeWait,
	}
	voices, err := s.queryVoices()
	if err != nil {
		b.destroy(handle)
		_ = purego.Dlclose(lib)
		return nil, err
	}
	for _, required := range RequiredVoices {
		if !containsString(voices, required) {
			b.destroy(handle)
			_ = purego.Dlclose(lib)
			return nil, errf(CodeModel, "mili 引擎缺少必需音色 %q，实际：%s", required, strings.Join(voices, ","))
		}
	}
	s.voices = voices
	return s, nil
}

func bindSymbols(lib uintptr) (b *bindings, err error) {
	b = &bindings{}
	defer func() {
		if r := recover(); r != nil {
			b = nil
			err = &Error{Code: CodeModel, Msg: fmt.Sprintf("mili 库符号不完整：%v", r), Err: fmt.Errorf("%v", r)}
		}
	}()
	purego.RegisterLibFunc(&b.abiVersion, lib, "mili_abi_version")
	purego.RegisterLibFunc(&b.create, lib, "mili_create")
	purego.RegisterLibFunc(&b.destroy, lib, "mili_destroy")
	purego.RegisterLibFunc(&b.voices, lib, "mili_voices")
	purego.RegisterLibFunc(&b.synthesize, lib, "mili_synthesize")
	purego.RegisterLibFunc(&b.cancelNew, lib, "mili_cancel_new")
	purego.RegisterLibFunc(&b.cancelReq, lib, "mili_cancel_request")
	purego.RegisterLibFunc(&b.cancelFree, lib, "mili_cancel_free")
	purego.RegisterLibFunc(&b.freeBuffer, lib, "mili_free_buffer")
	return b, nil
}

func (s *Service) queryVoices() ([]string, error) {
	needed := s.b.voices(s.handle, nil, 0)
	if needed <= 0 || needed > maxVoicesCSVBytes {
		return nil, errf(CodeModel, "mili 音色列表长度非法：%d", needed)
	}
	buf := make([]byte, int(needed)+1)
	got := s.b.voices(s.handle, &buf[0], uintptr(len(buf)))
	if got <= 0 {
		return nil, errf(CodeModel, "mili 音色列表查询失败：%d", got)
	}
	n := int(got)
	if n > len(buf) {
		n = len(buf)
	}
	csv := cStringAt(buf[:n])
	if csv == "" {
		return nil, errf(CodeModel, "mili 返回空音色列表")
	}
	parts := strings.Split(csv, ",")
	voices := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			voices = append(voices, p)
		}
	}
	return voices, nil
}

func (s *Service) Voices() []string {
	if s == nil {
		return nil
	}
	out := make([]string, len(s.voices))
	copy(out, s.voices)
	return out
}

func (s *Service) Healthy() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b != nil && s.handle != nil && !s.closed
}

func (s *Service) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()

		done := make(chan struct{})
		go func() {
			s.inFlight.Wait()
			close(done)
		}()
		timer := time.NewTimer(s.closeTimeout)
		defer timer.Stop()
		select {
		case <-done:
			s.mu.Lock()
			handle := s.handle
			s.handle = nil
			libHandle := s.libHandle
			s.libHandle = 0
			s.mu.Unlock()
			if handle != nil {
				s.b.destroy(handle)
			}
			_ = purego.Dlclose(libHandle)
		case <-timer.C:
			// In-flight native call is still running; leave the library mapped so the call
			// cannot use freed memory. Process exit reclaims it.
			s.closeErr = &Error{Code: CodeClosed, Msg: "mili 引擎关闭超时：仍有合成请求未结束，跳过释放"}
		}
	})
	return s.closeErr
}

func (s *Service) Synthesize(ctx context.Context, req Request) ([]byte, error) {
	if s == nil {
		return nil, &Error{Code: CodeClosed, Msg: "mili 引擎未初始化"}
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, &Error{Code: CodeClosed, Msg: "mili 引擎已关闭"}
	}
	s.inFlight.Add(1)
	s.mu.Unlock()
	defer s.inFlight.Done()

	if ctx.Err() != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, &Error{Code: CodeTimeout, Msg: "mili 合成超时", Err: ctx.Err()}
		}
		return nil, &Error{Code: CodeCancelled, Msg: "请求已取消", Err: ctx.Err()}
	}
	if req.Text == "" {
		return nil, errf(CodeInvalid, "text 不能为空")
	}
	textBytes := []byte(req.Text)
	voice, freeVoice := cString(req.Voice)
	defer freeVoice()

	cancel := s.b.cancelNew()
	if cancel == nil {
		return nil, errf(CodeInternal, "mili 取消令牌创建失败")
	}
	stopWatcher := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-ctx.Done():
			s.b.cancelReq(cancel)
		case <-stopWatcher:
		}
	}()

	var outPtr *byte
	var outLen uintptr
	errBuf := make([]byte, errBufSize)
	rc := s.b.synthesize(
		s.handle,
		&textBytes[0], uintptr(len(textBytes)),
		voice,
		req.Speed, req.PitchShift, req.Seed,
		cancel,
		&outPtr, &outLen,
		&errBuf[0], uintptr(len(errBuf)),
	)
	close(stopWatcher)
	<-watcherDone
	s.b.cancelFree(cancel)
	runtime.KeepAlive(textBytes)
	runtime.KeepAlive(voice)
	runtime.KeepAlive(cancel)
	runtime.KeepAlive(errBuf)

	if rc != 0 {
		if outPtr != nil && outLen > 0 {
			s.b.freeBuffer(outPtr, outLen)
		}
		// Context deadline/cancel must take precedence over the native CANCELLED code.
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				return nil, &Error{Code: CodeTimeout, Msg: "mili 合成超时", Err: ctxErr}
			}
			return nil, &Error{Code: CodeCancelled, Msg: "请求已取消", Err: ctxErr}
		}
		return nil, mapNativeError(rc, cStringAt(errBuf))
	}
	if outPtr == nil || outLen == 0 {
		return nil, errf(CodeInternal, "mili 返回空音频")
	}
	if outLen > maxMiliWAVBytes {
		s.b.freeBuffer(outPtr, outLen)
		return nil, errf(CodeInternal, "mili 输出音频过大：%d 字节", outLen)
	}
	data := make([]byte, int(outLen))
	copy(data, unsafe.Slice(outPtr, int(outLen)))
	s.b.freeBuffer(outPtr, outLen)
	return data, nil
}

// Fingerprint returns a short SHA-256 over the loaded library, model files and user dictionaries.
func (s *Service) Fingerprint() (string, error) {
	if s == nil {
		return "", errors.New("nil mili service")
	}
	return fingerprintFiles(s.fingerprint)
}

func mapNativeError(rc int32, msg string) *Error {
	if msg == "" {
		msg = fmt.Sprintf("mili 合成失败（code=%d）", rc)
	}
	code := Code(rc)
	switch code {
	case CodeInvalid, CodeModel, CodeSynth, CodePanic, CodeCancelled:
		return &Error{Code: code, Msg: msg}
	default:
		return &Error{Code: CodeSynth, Msg: fmt.Sprintf("mili 返回未知错误码 %d：%s", rc, msg)}
	}
}

func cString(s string) (*byte, func()) {
	b := append([]byte(s), 0)
	return &b[0], func() { runtime.KeepAlive(b) }
}

func cStringAt(buf []byte) string {
	for i, b := range buf {
		if b == 0 {
			return string(buf[:i])
		}
	}
	return string(buf)
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
