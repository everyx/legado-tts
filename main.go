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
	"strconv"
	"syscall"
	"time"

	"github.com/everyx/legado-tts/internal/httpapi"
	"github.com/everyx/legado-tts/internal/tts"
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
	flag.StringVar(&cfg.DefaultVoice, "default-voice", envStr("DEFAULT_VOICE", "zh-CN-XiaoxiaoNeural"), "请求未带 voice 时的默认音色")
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
	flag.BoolVar(&cfg.ShowVersion, "version", false, "打印版本号并退出")
	flag.Parse()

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
	return cfg, nil
}

func main() {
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

	voiceSvc := voices.New(voices.NewEdgeFetcher(cfg.Proxy), cfg.VoiceCacheTTL)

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
		DefaultVoice: cfg.DefaultVoice,
		MaxTextRunes: cfg.MaxTextRunes,
		AuthToken:    cfg.AuthToken,
		Synthesizer:  synth,
		Voices:       voiceSvc,
		Logger:       logger,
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
		logger.Info("legado-tts listening", "addr", cfg.ListenAddr, "default_voice", cfg.DefaultVoice)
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
