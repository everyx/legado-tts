//go:build linux && (amd64 || arm64)

package mili

import (
	"context"
	"errors"
	"fmt"
	"os"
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
	libHash      string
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

// SystemLibraryAvailable probes whether the system dynamic loader can actually resolve
// libmili_ffi.so (LD_LIBRARY_PATH / ld.so.cache / system dirs). It loads and immediately
// closes the library once; Rust cdylibs have no side-effecting constructors.
func SystemLibraryAvailable() bool {
	return probeSystemLibrary() == nil
}

func probeSystemLibrary() error {
	lib, err := purego.Dlopen(SystemLibraryName, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return err
	}
	_ = purego.Dlclose(lib)
	return nil
}

// ResolveLibrary returns the explicit path, or SystemLibraryName if the system loader can
// find it. Returns an error wrapping ErrLibraryNotFound when no system library is available.
func ResolveLibrary(explicit string) (string, error) {
	if explicit != "" {
		info, err := os.Stat(explicit)
		if err != nil {
			return "", fmt.Errorf("mili 原生库不存在：%s: %w", explicit, err)
		}
		if info.IsDir() {
			return "", fmt.Errorf("mili 原生库路径是目录：%s", explicit)
		}
		return explicit, nil
	}
	if err := probeSystemLibrary(); err != nil {
		return "", fmt.Errorf("%w: %v", ErrLibraryNotFound, err)
	}
	return SystemLibraryName, nil
}

// loadedLibraryHash resolves the mapped libmili_ffi.so path from /proc/self/maps and hashes
// the actual file so cache namespaces change when a system-loader library is upgraded.
// Failing to determine it is an error rather than a silent constant that would keep stale
// cached audio across upgrades.
func loadedLibraryHash() (string, error) {
	data, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		return "", fmt.Errorf("读取 /proc/self/maps 失败：%w", err)
	}
	path := parseMapsLibraryPath(string(data), SystemLibraryName)
	if path == "" {
		return "", fmt.Errorf("/proc/self/maps 中找不到已加载的 %s", SystemLibraryName)
	}
	sum, err := fileSHA256(path)
	if err != nil {
		return "", fmt.Errorf("计算已加载 mili 库 %s 指纹失败：%w", path, err)
	}
	return sum, nil
}

// Open resolves libPath (explicit path or system soname), validates the ABI and symbols,
// creates the native engine and returns it.
func Open(cfg Config) (Engine, error) {
	if cfg.ModelsDir == "" {
		return nil, errf(CodeModel, "mili 模型目录不能为空")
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

	source, err := ResolveLibrary(cfg.LibPath)
	if err != nil {
		return nil, &Error{Code: CodeModel, Msg: err.Error(), Err: err}
	}
	lib, err := purego.Dlopen(source, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, &Error{Code: CodeModel, Msg: fmt.Sprintf("加载 %s 失败（可设置 MILI_LIB_PATH，或通过 LD_LIBRARY_PATH/ldconfig 将 libmili_ffi.so 加入系统库搜索路径）：%v", source, err), Err: err}
	}
	var libHash string
	if source == SystemLibraryName {
		libHash, err = loadedLibraryHash()
	} else {
		libHash, err = fileSHA256(source)
	}
	if err != nil {
		_ = purego.Dlclose(lib)
		return nil, &Error{Code: CodeModel, Msg: fmt.Sprintf("计算 mili 库指纹失败：%v", err), Err: err}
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

	var fpPaths []string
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
		libPath:      source,
		libHash:      libHash,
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
	return fingerprintWithLib(s.libHash, s.fingerprint)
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
