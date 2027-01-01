//go:build linux && (amd64 || arm64)

package mili

import (
	"context"
	"os"
	"testing"
)

// TestRealEngineSmoke runs against a real libmili_ffi.so and model directory when configured:
//
//	MILI_REAL_LIB=/path/to/libmili_ffi.so MILI_TEST_MODELS_DIR=/path/to/models go test ./internal/mili -run RealEngineSmoke -v
func TestRealEngineSmoke(t *testing.T) {
	lib := os.Getenv("MILI_REAL_LIB")
	models := os.Getenv("MILI_TEST_MODELS_DIR")
	if lib == "" || models == "" {
		t.Skip("MILI_REAL_LIB or MILI_TEST_MODELS_DIR not set")
	}
	eng, err := Open(Config{LibPath: lib, ModelsDir: models, Threads: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := eng.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	if !eng.Healthy() {
		t.Fatal("engine should be healthy")
	}
	if fp, err := eng.Fingerprint(); err != nil || len(fp) != 16 {
		t.Fatalf("fingerprint=%q err=%v", fp, err)
	}
	for _, voice := range []string{"suqing", "linxi", "luchuan"} {
		data, err := eng.Synthesize(context.Background(), Request{Text: "你好，世界。", Voice: voice, Speed: 1})
		if err != nil {
			t.Fatalf("%s: %v", voice, err)
		}
		if len(data) < 44+2 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
			t.Fatalf("%s: invalid wav len=%d", voice, len(data))
		}
	}
}
