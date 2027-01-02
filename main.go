package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/everyx/legado-tts/internal/httpapi"
	"github.com/everyx/legado-tts/internal/mili"
	"github.com/everyx/legado-tts/internal/tts"
	"github.com/everyx/legado-tts/internal/voiceid"
	"github.com/everyx/legado-tts/internal/voices"
)

var version = "dev"

type config struct {
	ListenAddr       string
	DefaultVoice     string
	Proxy            string
	MaxTextRunes     int
	ChunkBytes       int
	ChunkMaxRunes    int
	MaxConcurrency   int
	ChunkConcurrency int
	QueueTimeout     time.Duration
	ChunkTimeout     time.Duration
	RetryBudget      time.Duration
	DialTimeout      time.Duration
	VoiceCacheTTL    time.Duration
	CacheDir         string
	CacheMaxMB       int
	AuthToken        string
	ShowVersion      bool

	MiliMode           string
	MiliLibPath        string
	MiliModelsDir      string
	MiliUserDictZH     string
	MiliUserDictEN     string
	MiliThreads        int
	MiliMaxConcurrency int
	MiliTimeout        time.Duration
	MiliMaxAttempts    int
	MiliMaxTextRunes   int
}

func envStr(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envDur(key string, def time.Duration) time.Duration {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func parseConfig() (config, error) {
	var cfg config
	flag.StringVar(&cfg.ListenAddr, "listen-addr", envStr("LISTEN_ADDR", ":8080"), "监听地址")
	flag.StringVar(&cfg.DefaultVoice, "default-voice", envStr("DEFAULT_VOICE", voiceid.Edge("zh-CN-XiaoxiaoNeural")), "请求未带 voice 时的默认音色（需带 edge-/mili- 前缀）")
	flag.StringVar(&cfg.Proxy, "proxy", envStr("PROXY", ""), "访问 Edge 接口的代理 URL")
	flag.IntVar(&cfg.MaxTextRunes, "max-text-runes", envInt("MAX_TEXT_RUNES", 8000), "单次请求文本上限（rune）")
	flag.IntVar(&cfg.ChunkBytes, "chunk-bytes", envInt("CHUNK_BYTES", 4096), "每段转义后字节上限")
	flag.IntVar(&cfg.ChunkMaxRunes, "chunk-max-runes", envInt("CHUNK_MAX_RUNES", 500), "每段原始 rune 数上限")
	flag.IntVar(&cfg.MaxConcurrency, "max-concurrency", envInt("MAX_CONCURRENCY", 1), "全局上游并发上限")
	flag.IntVar(&cfg.ChunkConcurrency, "chunk-concurrency", envInt("CHUNK_CONCURRENCY", 1), "流式预取的 worker 数上限（预取 worker = 值-1；1 表示关闭预取）")
	flag.DurationVar(&cfg.QueueTimeout, "queue-timeout", envDur("QUEUE_TIMEOUT", 30*time.Second), "等待并发名额的超时")
	flag.DurationVar(&cfg.ChunkTimeout, "chunk-timeout", envDur("CHUNK_TIMEOUT", 30*time.Second), "单段合成超时")
	flag.DurationVar(&cfg.RetryBudget, "retry-budget", envDur("RETRY_BUDGET", 45*time.Second), "单请求/flight 失败重试总时间预算")
	flag.DurationVar(&cfg.DialTimeout, "dial-timeout", envDur("DIAL_TIMEOUT", 20*time.Second), "上游建连超时")
	flag.DurationVar(&cfg.VoiceCacheTTL, "voice-cache-ttl", envDur("VOICE_CACHE_TTL", 24*time.Hour), "音色表缓存 TTL")
	flag.StringVar(&cfg.CacheDir, "cache-dir", envStr("CACHE_DIR", ""), "磁盘缓存目录（空 = 不缓存）")
	flag.IntVar(&cfg.CacheMaxMB, "cache-max-mb", envInt("CACHE_MAX_MB", 64), "磁盘缓存上限 MB")
	flag.StringVar(&cfg.AuthToken, "auth-token", envStr("AUTH_TOKEN", ""), "可选鉴权 token（Authorization: Bearer <token>）")

	envParseErrs := map[string]error{}
	envIntStrict := func(key string, def int) int {
		v, ok := os.LookupEnv(key)
		if !ok || v == "" {
			return def
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			if _, exists := envParseErrs[key]; !exists {
				envParseErrs[key] = fmt.Errorf("%s 不是合法整数：%q", key, v)
			}
			return def
		}
		return n
	}
	envDurStrict := func(key string, def time.Duration) time.Duration {
		v, ok := os.LookupEnv(key)
		if !ok || v == "" {
			return def
		}
		d, err := time.ParseDuration(v)
		if err != nil {
			if _, exists := envParseErrs[key]; !exists {
				envParseErrs[key] = fmt.Errorf("%s 不是合法时长：%q", key, v)
			}
			return def
		}
		return d
	}
	flag.StringVar(&cfg.MiliMode, "mili-enabled", envStr("MILI_ENABLED", "auto"), "mili 启用模式：auto（默认按依赖可用性）/on（强制启用，缺失报错）/off（禁用）")
	flag.StringVar(&cfg.MiliLibPath, "mili-lib-path", envStr("MILI_LIB_PATH", ""), "mili 原生库 .so 路径（空 = 交给系统动态加载器查找 libmili_ffi.so）")
	flag.StringVar(&cfg.MiliModelsDir, "mili-models-dir", envStr("MILI_MODELS_DIR", ""), "mili 模型目录（空 = 使用默认目录自动探测）")
	flag.StringVar(&cfg.MiliUserDictZH, "mili-user-dict-zh", envStr("MILI_USER_DICT_ZH", ""), "mili 中文发音词典路径")
	flag.StringVar(&cfg.MiliUserDictEN, "mili-user-dict-en", envStr("MILI_USER_DICT_EN", ""), "mili 英文发音词典路径")
	flag.IntVar(&cfg.MiliThreads, "mili-threads", envIntStrict("MILI_THREADS", 2), "mili Rust 内部并行线程数（1–64）")
	flag.IntVar(&cfg.MiliMaxConcurrency, "mili-max-concurrency", envIntStrict("MILI_MAX_CONCURRENCY", 1), "mili 全局并发上限")
	flag.DurationVar(&cfg.MiliTimeout, "mili-timeout", envDurStrict("MILI_TIMEOUT", 60*time.Second), "mili 单段合成超时")
	flag.IntVar(&cfg.MiliMaxAttempts, "mili-max-attempts", envIntStrict("MILI_MAX_ATTEMPTS", 1), "mili 单段最大尝试次数（1–8）")
	flag.IntVar(&cfg.MiliMaxTextRunes, "mili-max-text-runes", envIntStrict("MILI_MAX_TEXT_RUNES", 2000), "mili 单次请求文本上限")
	flag.BoolVar(&cfg.ShowVersion, "version", false, "打印版本号并退出")
	flag.Parse()
	if len(envParseErrs) > 0 {
		setFlags := map[string]bool{}
		flag.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })
		envToFlag := map[string]string{
			"MILI_THREADS":         "mili-threads",
			"MILI_MAX_CONCURRENCY": "mili-max-concurrency",
			"MILI_TIMEOUT":         "mili-timeout",
			"MILI_MAX_ATTEMPTS":    "mili-max-attempts",
			"MILI_MAX_TEXT_RUNES":  "mili-max-text-runes",
		}
		for envKey, err := range envParseErrs {
			if !setFlags[envToFlag[envKey]] {
				return cfg, err
			}
		}
	}

	if cfg.MaxTextRunes < 1 {
		return cfg, errors.New("max-text-runes 必须 ≥ 1")
	}
	if cfg.ChunkMaxRunes < 1 || cfg.ChunkBytes < 8 {
		return cfg, errors.New("chunk-max-runes 必须 ≥ 1 且 chunk-bytes ≥ 8")
	}
	if cfg.ChunkMaxRunes > cfg.MaxTextRunes {
		return cfg, errors.New("chunk-max-runes 不能大于 max-text-runes")
	}
	if cfg.MaxConcurrency < 1 {
		return cfg, errors.New("max-concurrency 必须 ≥ 1")
	}
	if cfg.ChunkConcurrency < 1 {
		return cfg, errors.New("chunk-concurrency 必须 ≥ 1")
	}
	if cfg.QueueTimeout <= 0 || cfg.ChunkTimeout <= 0 || cfg.RetryBudget <= 0 || cfg.DialTimeout <= 0 || cfg.VoiceCacheTTL <= 0 {
		return cfg, errors.New("超时、重试预算与 TTL 配置必须为正")
	}
	if cfg.CacheDir != "" && cfg.CacheMaxMB < 1 {
		return cfg, errors.New("cache-max-mb 必须 ≥ 1")
	}
	if cfg.MiliThreads < 1 || cfg.MiliThreads > 64 {
		return cfg, errors.New("mili-threads 必须在 1–64 之间")
	}
	if cfg.MiliMaxConcurrency < 1 {
		return cfg, errors.New("mili-max-concurrency 必须 ≥ 1")
	}
	if cfg.MiliTimeout <= 0 {
		return cfg, errors.New("mili-timeout 必须为正")
	}
	if cfg.MiliMaxAttempts < 1 || cfg.MiliMaxAttempts > 8 {
		return cfg, errors.New("mili-max-attempts 必须在 1–8 之间")
	}
	if cfg.MiliMaxTextRunes < 1 {
		return cfg, errors.New("mili-max-text-runes 必须 ≥ 1")
	}
	cfg.MiliMode = strings.ToLower(strings.TrimSpace(cfg.MiliMode))
	switch cfg.MiliMode {
	case "auto", "on", "off":
	default:
		return cfg, fmt.Errorf("mili-enabled 不支持 %q，可选 auto、on、off", cfg.MiliMode)
	}
	defaultID, err := voiceid.Parse(cfg.DefaultVoice)
	if err != nil {
		return cfg, fmt.Errorf("DEFAULT_VOICE 不合法：%w", err)
	}
	cfg.DefaultVoice = defaultID.String()
	return cfg, nil
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "download-mili-models":
			if err := runDownloadMiliModels(os.Args[2:]); err != nil {
				fmt.Fprintln(os.Stderr, "fatal:", err)
				os.Exit(1)
			}
			return
		case "preset":
			if err := runPreset(os.Args[2:], os.Stdout); err != nil {
				fmt.Fprintln(os.Stderr, "fatal:", err)
				os.Exit(1)
			}
			return
		}
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fatal:", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := parseConfig()
	if err != nil {
		return err
	}
	if cfg.ShowVersion {
		fmt.Println(version)
		return nil
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	var cache tts.Cache
	if cfg.CacheDir != "" {
		cache, err = tts.NewDiskCache(cfg.CacheDir, cfg.CacheMaxMB)
		if err != nil {
			return fmt.Errorf("初始化缓存失败: %w", err)
		}
	}

	streamer := &tts.EdgeStreamer{Proxy: cfg.Proxy, DialTimeout: cfg.DialTimeout, MaxIdle: cfg.MaxConcurrency}
	synth := tts.New(tts.Config{
		DefaultVoice:     cfg.DefaultVoice,
		MaxTextRunes:     cfg.MaxTextRunes,
		ChunkMaxRunes:    cfg.ChunkMaxRunes,
		ChunkBytes:       cfg.ChunkBytes,
		MaxConcurrency:   cfg.MaxConcurrency,
		ChunkConcurrency: cfg.ChunkConcurrency,
		QueueTimeout:     cfg.QueueTimeout,
		ChunkTimeout:     cfg.ChunkTimeout,
		RetryBudget:      cfg.RetryBudget,
		Cache:            cache,
		Logger:           logger,
	}, streamer)

	edgeFetcher := voices.NewEdgeFetcher(cfg.Proxy)
	var miliSynth *tts.Synthesizer
	var miliVoices []string
	var miliVoiceEntries []voices.Voice
	var miliHealthy func() bool
	miliMaxTextRunes := cfg.MiliMaxTextRunes
	if miliMaxTextRunes > cfg.MaxTextRunes {
		miliMaxTextRunes = cfg.MaxTextRunes
	}
	rt, err := resolveMiliRuntime(cfg, defaultMiliResolvers())
	if err != nil {
		return err
	}
	miliEnabled := rt.Enabled
	if !miliEnabled {
		hint := "可运行 legado-tts download-mili-models 下载/校验模型"
		if cfg.MiliMode == "off" {
			hint = "已由 MILI_ENABLED=off 禁用"
		}
		logger.Info("mili 未启用",
			"mode", cfg.MiliMode,
			"models_dir", rt.ModelsDir,
			"lib_err", errorText(rt.LibErr),
			"models_err", errorText(rt.ModelsErr),
			"hint", hint,
		)
	}
	if miliEnabled {
		eng, err := mili.Open(mili.Config{
			LibPath:      cfg.MiliLibPath,
			ModelsDir:    rt.ModelsDir,
			UserDictZH:   cfg.MiliUserDictZH,
			UserDictEN:   cfg.MiliUserDictEN,
			Threads:      uint32(cfg.MiliThreads),
			CloseTimeout: 5 * time.Second,
		})
		if err != nil {
			return fmt.Errorf("初始化 mili 引擎失败: %w", err)
		}
		defer func() {
			if err := eng.Close(); err != nil {
				logger.Warn("关闭 mili 引擎失败", "err", err)
			}
		}()
		fp, err := eng.Fingerprint()
		if err != nil {
			return fmt.Errorf("计算 mili 缓存指纹失败: %w", err)
		}
		miliVoices = eng.Voices()
		miliVoiceEntries = mili.VoiceEntries(miliVoices)
		miliHealthy = eng.Healthy
		defaultID, err := voiceid.Parse(cfg.DefaultVoice)
		if err != nil {
			return fmt.Errorf("DEFAULT_VOICE 不合法：%w", err)
		}
		if defaultID.Engine == voiceid.EngineMili && !slices.Contains(miliVoices, defaultID.Base) {
			return fmt.Errorf("DEFAULT_VOICE 的 mili 音色不存在：%s", cfg.DefaultVoice)
		}
		miliSynth = tts.New(tts.Config{
			DefaultVoice:     cfg.DefaultVoice,
			MaxTextRunes:     miliMaxTextRunes,
			ChunkMaxRunes:    cfg.ChunkMaxRunes,
			ChunkBytes:       cfg.ChunkBytes,
			MaxConcurrency:   cfg.MiliMaxConcurrency,
			ChunkConcurrency: 1,
			QueueTimeout:     cfg.QueueTimeout,
			ChunkTimeout:     cfg.MiliTimeout,
			RetryBudget:      cfg.QueueTimeout + cfg.MiliTimeout + 5*time.Second,
			MaxAttempts:      cfg.MiliMaxAttempts,
			CacheNamespace:   "mili:" + fp,
			Cache:            cache,
			Logger:           logger,
		}, tts.NewMiliStreamer(eng))
	}
	var voiceSvc *voices.Service
	if len(miliVoiceEntries) > 0 {
		voiceSvc = voices.NewWithStatic(edgeFetcher, cfg.VoiceCacheTTL, miliVoiceEntries)
	} else {
		voiceSvc = voices.New(edgeFetcher, cfg.VoiceCacheTTL)
	}

	// 启动时后台预热音色表与一条 Edge 连接，失败不影响启动
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := voiceSvc.List(ctx); err != nil {
			logger.Warn("预热音色表失败", "err", err)
		}
	}()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		n := cfg.MaxConcurrency
		if n > 2 {
			n = 2
		}
		for i := 0; i < n; i++ {
			if err := streamer.Prewarm(ctx); err != nil {
				logger.Warn("预热 Edge 连接失败", "err", err)
				return
			}
		}
	}()

	handler := httpapi.New(httpapi.Config{
		DefaultVoice:     cfg.DefaultVoice,
		MaxTextRunes:     cfg.MaxTextRunes,
		AuthToken:        cfg.AuthToken,
		Synthesizer:      synth,
		Voices:           voiceSvc,
		Logger:           logger,
		MiliSynthesizer:  miliSynth,
		MiliVoices:       miliVoices,
		MiliMaxTextRunes: miliMaxTextRunes,
		MiliHealthy:      miliHealthy,
	})

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("legado-tts listening", "addr", cfg.ListenAddr, "default_voice", cfg.DefaultVoice, "mili_enabled", miliEnabled)
		errCh <- srv.ListenAndServe()
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		logger.Info("shutting down", "signal", sig.String())
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("优雅关闭失败: %w", err)
	}
	return nil
}
