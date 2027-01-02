package main

import (
	"errors"
	"flag"
	"os"
	"testing"
	"time"

	"github.com/everyx/legado-tts/internal/mili"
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
		"MILI_ENABLED", "MILI_LIB_PATH", "MILI_MODELS_DIR", "MILI_USER_DICT_ZH", "MILI_USER_DICT_EN", "MILI_THREADS",
		"MILI_MAX_CONCURRENCY", "MILI_TIMEOUT", "MILI_MAX_ATTEMPTS", "MILI_MAX_TEXT_RUNES",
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
	if cfg.DefaultVoice != "edge-zh-CN-XiaoxiaoNeural" {
		t.Fatalf("default voice=%q, want edge-zh-CN-XiaoxiaoNeural", cfg.DefaultVoice)
	}
	if cfg.MiliLibPath != "" || cfg.MiliModelsDir != "" {
		t.Fatalf("mili should be unconfigured by default: %+v", cfg)
	}
	if cfg.MiliThreads != 2 || cfg.MiliMaxConcurrency != 1 || cfg.MiliTimeout != 60*time.Second || cfg.MiliMaxAttempts != 1 || cfg.MiliMaxTextRunes != 2000 {
		t.Fatalf("unexpected mili defaults: %+v", cfg)
	}
}

func TestParseConfigMiliStrictEnvAndValidation(t *testing.T) {
	// Invalid MILI_* env must error, not silently fall back.
	isolateFlags(t)
	t.Setenv("MILI_THREADS", "abc")
	os.Args = []string{"legado-tts"}
	flag.CommandLine = flag.NewFlagSet("legado-tts", flag.ContinueOnError)
	if _, err := parseConfig(); err == nil {
		t.Fatal("invalid MILI_THREADS should fail")
	}
	isolateFlags(t)
	t.Setenv("MILI_TIMEOUT", "soon")
	os.Args = []string{"legado-tts"}
	flag.CommandLine = flag.NewFlagSet("legado-tts", flag.ContinueOnError)
	if _, err := parseConfig(); err == nil {
		t.Fatal("invalid MILI_TIMEOUT should fail")
	}

	badArgs := [][]string{
		{"--mili-threads=0", "--mili-lib-path=/x", "--mili-models-dir=/m"},
		{"--mili-threads=65", "--mili-lib-path=/x", "--mili-models-dir=/m"},
		{"--mili-max-concurrency=0"},
		{"--mili-timeout=0s"},
		{"--mili-max-attempts=0"},
		{"--mili-max-attempts=9"},
		{"--mili-max-text-runes=0"},
		{"--default-voice=MILI-suqing", "--mili-lib-path=/x", "--mili-models-dir=/m"},
		{"--default-voice=zh-CN-XiaoyiNeural"},
		{"--default-voice=EDGE-zh-CN-XiaoyiNeural"},
		{"--default-voice=mili-"},
	}
	for _, args := range badArgs {
		if _, err := parseWithArgs(t, args...); err == nil {
			t.Fatalf("args %v should fail", args)
		}
	}
	cfg, err := parseWithArgs(t,
		"--default-voice=mili-suqing",
		"--mili-lib-path=/tmp/libmili.so",
		"--mili-models-dir=/tmp/models",
		"--mili-threads=4",
		"--mili-max-concurrency=2",
		"--mili-timeout=90s",
		"--mili-max-attempts=3",
		"--mili-max-text-runes=3000",
	)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MiliThreads != 4 || cfg.MiliMaxConcurrency != 2 || cfg.MiliTimeout != 90*time.Second || cfg.MiliMaxAttempts != 3 || cfg.MiliMaxTextRunes != 3000 {
		t.Fatalf("mili flags unexpected: %+v", cfg)
	}
}

func TestParseConfigDefaultVoicePrefix(t *testing.T) {
	cfg, err := parseWithArgs(t, "--default-voice", "edge-zh-CN-XiaoyiNeural")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultVoice != "edge-zh-CN-XiaoyiNeural" {
		t.Fatalf("default voice=%q", cfg.DefaultVoice)
	}
	if _, err := parseWithArgs(t, "--default-voice", "mili-linxi"); err != nil {
		t.Fatalf("canonical mili default voice should parse: %v", err)
	}
	for _, bad := range []string{"zh-CN-XiaoyiNeural", "EDGE-zh-CN-XiaoyiNeural", "MILI-linxi", "mili-", "edge-"} {
		if _, err := parseWithArgs(t, "--default-voice", bad); err == nil {
			t.Fatalf("default-voice %q should fail", bad)
		}
	}
}

func TestParseConfigMiliPartialPathsAllowed(t *testing.T) {
	cfg, err := parseWithArgs(t, "--mili-lib-path=/tmp/libmili.so")
	if err != nil {
		t.Fatalf("lib path alone should parse: %v", err)
	}
	if cfg.MiliLibPath != "/tmp/libmili.so" {
		t.Fatalf("mili lib path=%q", cfg.MiliLibPath)
	}
	cfg, err = parseWithArgs(t, "--mili-models-dir=/tmp/models")
	if err != nil {
		t.Fatalf("models dir alone should parse: %v", err)
	}
	if cfg.MiliModelsDir != "/tmp/models" {
		t.Fatalf("mili models dir=%q", cfg.MiliModelsDir)
	}
	cfg, err = parseWithArgs(t, "--default-voice=mili-suqing")
	if err != nil {
		t.Fatalf("default mili voice should parse before resolving runtime deps: %v", err)
	}
	if cfg.DefaultVoice != "mili-suqing" {
		t.Fatalf("default voice=%q", cfg.DefaultVoice)
	}
}

func TestDownloadMiliModelsRejectsExtraArgs(t *testing.T) {
	if err := runDownloadMiliModels([]string{"extra"}); err == nil {
		t.Fatal("extra positional argument should fail")
	}
}

func TestResolveDownloadModelsDir(t *testing.T) {
	t.Setenv("MILI_MODELS_DIR", "")
	if got := resolveDownloadModelsDir(""); got != mili.DefaultModelsDir {
		t.Fatalf("default download dir=%q", got)
	}
	t.Setenv("MILI_MODELS_DIR", "/env-models")
	if got := resolveDownloadModelsDir(""); got != "/env-models" {
		t.Fatalf("env download dir=%q", got)
	}
	if got := resolveDownloadModelsDir("/flag-models"); got != "/flag-models" {
		t.Fatalf("flag download dir=%q", got)
	}
}

func TestParseConfigMiliEnabledMode(t *testing.T) {
	for _, mode := range []string{"auto", "on", "off"} {
		cfg, err := parseWithArgs(t, "--mili-enabled="+mode)
		if err != nil {
			t.Fatalf("mode %s: %v", mode, err)
		}
		if cfg.MiliMode != mode {
			t.Fatalf("mode got %q want %q", cfg.MiliMode, mode)
		}
	}
	if _, err := parseWithArgs(t, "--mili-enabled=maybe"); err == nil {
		t.Fatal("invalid mili-enabled should fail")
	}
}

type fakeMiliResolvers struct {
	libErr    error
	modelsErr error
}

func (f fakeMiliResolvers) resolvers() miliResolvers {
	return miliResolvers{
		resolveLibrary: func(explicit string) (string, error) {
			if f.libErr != nil {
				return "", f.libErr
			}
			if explicit != "" {
				return explicit, nil
			}
			return mili.SystemLibraryName, nil
		},
		resolveModelsDir: func(explicit string) string {
			if explicit != "" {
				return explicit
			}
			return mili.DefaultModelsDir
		},
		verifyModels: func(string) error { return f.modelsErr },
	}
}

func TestResolveMiliRuntimeTruthTable(t *testing.T) {
	libMissing := mili.ErrLibraryNotFound
	modelsMissing := errors.New("missing models")
	cases := []struct {
		name       string
		cfg        config
		libErr     error
		modelsErr  error
		wantEnable bool
		wantErr    bool
	}{
		{"auto defaults missing both", config{MiliMode: "auto", DefaultVoice: "edge-test"}, libMissing, modelsMissing, false, false},
		{"auto systems lib missing models ok", config{MiliMode: "auto", DefaultVoice: "edge-test"}, libMissing, nil, false, false},
		{"auto lib ok models missing", config{MiliMode: "auto", DefaultVoice: "edge-test"}, nil, modelsMissing, false, false},
		{"auto both ok", config{MiliMode: "auto", DefaultVoice: "edge-test"}, nil, nil, true, false},
		{"auto explicit lib invalid", config{MiliMode: "auto", DefaultVoice: "edge-test", MiliLibPath: "/bad.so"}, errors.New("missing explicit"), nil, false, true},
		{"auto explicit models invalid", config{MiliMode: "auto", DefaultVoice: "edge-test", MiliModelsDir: "/bad"}, libMissing, modelsMissing, false, true},
		{"auto explicit models no lib", config{MiliMode: "auto", DefaultVoice: "edge-test", MiliModelsDir: "/models"}, libMissing, nil, false, true},
		{"auto explicit lib models missing", config{MiliMode: "auto", DefaultVoice: "edge-test", MiliLibPath: "/lib.so"}, nil, modelsMissing, false, true},
		{"on missing dependencies", config{MiliMode: "on", DefaultVoice: "edge-test"}, libMissing, nil, false, true},
		{"on both ok", config{MiliMode: "on", DefaultVoice: "edge-test"}, nil, nil, true, false},
		{"off both ok", config{MiliMode: "off", DefaultVoice: "edge-test"}, nil, nil, false, false},
		{"off mili default voice", config{MiliMode: "off", DefaultVoice: "mili-suqing"}, nil, nil, false, true},
		{"auto mili default voice disabled", config{MiliMode: "auto", DefaultVoice: "mili-suqing"}, libMissing, nil, false, true},
		{"auto mili default voice enabled", config{MiliMode: "auto", DefaultVoice: "mili-suqing"}, nil, nil, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rt, err := resolveMiliRuntime(c.cfg, fakeMiliResolvers{libErr: c.libErr, modelsErr: c.modelsErr}.resolvers())
			if (err != nil) != c.wantErr {
				t.Fatalf("err=%v wantErr=%v", err, c.wantErr)
			}
			if rt.Enabled != c.wantEnable {
				t.Fatalf("enabled=%v want %v", rt.Enabled, c.wantEnable)
			}
		})
	}
}

func TestParseConfigMiliEnvInvalidOverriddenByFlag(t *testing.T) {
	isolateFlags(t)
	t.Setenv("MILI_THREADS", "abc")
	os.Args = []string{"legado-tts", "--mili-threads=4"}
	flag.CommandLine = flag.NewFlagSet("legado-tts", flag.ContinueOnError)
	cfg, err := parseConfig()
	if err != nil {
		t.Fatalf("flag override should ignore invalid env: %v", err)
	}
	if cfg.MiliThreads != 4 {
		t.Fatalf("mili-threads=%d", cfg.MiliThreads)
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
