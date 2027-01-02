package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/everyx/legado-tts/internal/mili"
	"github.com/everyx/legado-tts/internal/voiceid"
)

type miliRuntime struct {
	Enabled   bool
	ModelsDir string
	LibErr    error
	ModelsErr error
}

type miliResolvers struct {
	resolveLibrary   func(explicit string) (string, error)
	resolveModelsDir func(explicit string) string
	verifyModels     func(dir string) error
}

func defaultMiliResolvers() miliResolvers {
	return miliResolvers{
		resolveLibrary:   mili.ResolveLibrary,
		resolveModelsDir: mili.ResolveModelsDir,
		verifyModels:     mili.VerifyModels,
	}
}

func isMiliVoiceID(v string) bool {
	id, err := voiceid.Parse(v)
	return err == nil && id.Engine == voiceid.EngineMili
}

// resolveMiliRuntime implements the MILI_ENABLED=auto|on|off and explicit-path decision table.
func resolveMiliRuntime(cfg config, r miliResolvers) (miliRuntime, error) {
	mode := strings.ToLower(strings.TrimSpace(cfg.MiliMode))
	modelsDir := r.resolveModelsDir(cfg.MiliModelsDir)
	rt := miliRuntime{ModelsDir: modelsDir}

	switch mode {
	case "off":
		if isMiliVoiceID(cfg.DefaultVoice) {
			return rt, errors.New("DEFAULT_VOICE 是 mili 音色但 MILI_ENABLED=off")
		}
		return rt, nil
	case "", "auto", "on":
		if mode == "" {
			mode = "auto"
		}
	default:
		return rt, fmt.Errorf("MILI_ENABLED 不支持 %q，可选 auto、on、off", cfg.MiliMode)
	}

	libExplicit := cfg.MiliLibPath != ""
	modelsExplicit := cfg.MiliModelsDir != ""

	_, libErr := r.resolveLibrary(cfg.MiliLibPath)
	rt.LibErr = libErr
	libAvailable := libErr == nil
	if libErr != nil && (libExplicit || !errors.Is(libErr, mili.ErrLibraryNotFound)) {
		return rt, fmt.Errorf("初始化 mili 库失败: %w", libErr)
	}

	modelsErr := r.verifyModels(modelsDir)
	rt.ModelsErr = modelsErr
	modelsAvailable := modelsErr == nil

	if modelsExplicit && modelsErr != nil {
		return rt, fmt.Errorf("mili 模型目录不可用：%s（%v）；可运行 legado-tts download-mili-models --models-dir %s", modelsDir, modelsErr, modelsDir)
	}
	if libExplicit && !modelsAvailable {
		return rt, fmt.Errorf("mili 模型未找到或不完整（目录 %s：%v）；可运行 legado-tts download-mili-models", modelsDir, modelsErr)
	}
	if modelsExplicit && !libAvailable {
		return rt, fmt.Errorf("mili 原生库不可用（%v）；官方镜像已安装到系统库路径，源码部署请设置 MILI_LIB_PATH 或通过 ldconfig/LD_LIBRARY_PATH 提供 libmili_ffi.so", libErr)
	}
	enabled := libAvailable && modelsAvailable
	rt.Enabled = enabled
	if mode == "on" && !enabled {
		return rt, fmt.Errorf("MILI_ENABLED=on 但 mili 依赖不可用：原生库=%v，模型目录 %s=%v；可运行 legado-tts download-mili-models 并确保 libmili_ffi.so 可被系统加载器找到", libErr, modelsDir, modelsErr)
	}
	if !enabled && isMiliVoiceID(cfg.DefaultVoice) {
		return rt, errors.New("DEFAULT_VOICE 是 mili 音色但 mili 引擎未启用（未找到可用原生库或模型；可运行 legado-tts download-mili-models 下载模型）")
	}
	return rt, nil
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
