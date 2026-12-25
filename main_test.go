package main

import (
	"flag"
	"os"
	"testing"
	"time"
)

func isolateFlags(t *testing.T) {
	t.Helper()
	oldArgs := os.Args
	oldCmd := flag.CommandLine
	t.Cleanup(func() {
		os.Args = oldArgs
		flag.CommandLine = oldCmd
	})
	for _, k := range []string{
		"LISTEN_ADDR", "DEFAULT_VOICE", "PROXY", "MAX_TEXT_RUNES", "CHUNK_BYTES",
		"CHUNK_MAX_RUNES", "MAX_CONCURRENCY", "CHUNK_CONCURRENCY", "QUEUE_TIMEOUT",
		"CHUNK_TIMEOUT", "RETRY_BUDGET", "DIAL_TIMEOUT", "VOICE_CACHE_TTL", "CACHE_DIR", "CACHE_MAX_MB", "AUTH_TOKEN",
	} {
		t.Setenv(k, "")
	}
}

func parseWithArgs(t *testing.T, args ...string) (config, error) {
	t.Helper()
	isolateFlags(t)
	os.Args = append([]string{"legado-tts"}, args...)
	flag.CommandLine = flag.NewFlagSet("legado-tts", flag.ContinueOnError)
	return parseConfig()
}

func TestParseConfigDefaults(t *testing.T) {
	cfg, err := parseWithArgs(t)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ChunkMaxRunes != 500 {
		t.Fatalf("default chunk-max-runes=%d, want 500", cfg.ChunkMaxRunes)
	}
	if cfg.ChunkConcurrency != 1 {
		t.Fatalf("default chunk-concurrency=%d, want 1", cfg.ChunkConcurrency)
	}
	if cfg.MaxConcurrency != 1 || cfg.MaxTextRunes != 8000 || cfg.ChunkBytes != 4096 {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if cfg.RetryBudget != 45*time.Second {
		t.Fatalf("default retry-budget=%v, want 45s", cfg.RetryBudget)
	}
}

func TestParseConfigChunkConcurrencyValidation(t *testing.T) {
	if _, err := parseWithArgs(t, "--chunk-concurrency=0"); err == nil {
		t.Fatal("chunk-concurrency=0 should be rejected")
	}
	cfg, err := parseWithArgs(t, "--chunk-concurrency=3", "--max-concurrency=6")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ChunkConcurrency != 3 || cfg.MaxConcurrency != 6 {
		t.Fatalf("flags not applied: %+v", cfg)
	}
	// chunk-concurrency 大于 max-concurrency 不报错，由合成器夹紧有效预取并发
	if _, err := parseWithArgs(t, "--chunk-concurrency=8", "--max-concurrency=2"); err != nil {
		t.Fatalf("chunk-concurrency > max-concurrency should be allowed (auto-capped): %v", err)
	}
}

func TestParseConfigChunkMaxRunesValidation(t *testing.T) {
	if _, err := parseWithArgs(t, "--chunk-max-runes=0"); err == nil {
		t.Fatal("chunk-max-runes=0 should be rejected")
	}
	if _, err := parseWithArgs(t, "--chunk-max-runes=100", "--max-text-runes=50"); err == nil {
		t.Fatal("chunk-max-runes > max-text-runes should be rejected")
	}
}

func TestParseConfigRetryBudgetValidation(t *testing.T) {
	if _, err := parseWithArgs(t, "--retry-budget=0"); err == nil {
		t.Fatal("retry-budget=0 should be rejected")
	}
	if _, err := parseWithArgs(t, "--retry-budget=-1s"); err == nil {
		t.Fatal("negative retry-budget should be rejected")
	}
	cfg, err := parseWithArgs(t, "--retry-budget=12s")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RetryBudget != 12*time.Second {
		t.Fatalf("retry-budget=%v, want 12s", cfg.RetryBudget)
	}
}
