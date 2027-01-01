package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/everyx/legado-tts/internal/mili"
)

// runDownloadMiliModels downloads and verifies the pinned mili model files into the
// explicit --models-dir, or the default resolved models directory.
func runDownloadMiliModels(args []string) error {
	fs := flag.NewFlagSet("download-mili-models", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var dir string
	fs.StringVar(&dir, "models-dir", "", "模型保存目录（默认使用当前可用的默认目录）")
	fs.StringVar(&dir, "d", "", "同 --models-dir")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "用法：legado-tts download-mili-models [--models-dir DIR | -d DIR]\n\n下载并校验 mili-tts v0.3.3 模型（trunk/yomi/3 个音色）及 LICENSE/NOTICE。\n未传目录时优先使用 MILI_MODELS_DIR，否则使用 ./models/mili。\n\n选项：\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("多余的参数：%v", fs.Args())
	}
	target := resolveDownloadModelsDir(dir)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return mili.DownloadModels(ctx, target, os.Stdout)
}

func resolveDownloadModelsDir(flagDir string) string {
	if flagDir != "" {
		return flagDir
	}
	if env := os.Getenv("MILI_MODELS_DIR"); env != "" {
		return env
	}
	return mili.DefaultModelsDir
}
