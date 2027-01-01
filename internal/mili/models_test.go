package mili

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func testAsset(name, content string) ModelAsset {
	sum := sha256.Sum256([]byte(content))
	return ModelAsset{Name: name, RemotePath: "path/" + name, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(content)), IsModel: true}
}

func TestVerifyAssetsAndDownloadAssets(t *testing.T) {
	a := testAsset("a.bin", "alpha")
	b := testAsset("b.bin", "beta")
	assets := []ModelAsset{a, b}
	dir := t.TempDir()
	if err := verifyAssets(dir, assets); err == nil {
		t.Fatal("missing files should fail")
	}

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if strings.HasSuffix(r.URL.Path, "/a.bin") {
			_, _ = w.Write([]byte("alpha"))
		} else {
			_, _ = w.Write([]byte("beta"))
		}
	}))
	defer srv.Close()

	var progress bytes.Buffer
	if err := downloadAssets(context.Background(), srv.URL, assets, dir, &progress); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits=%d", hits.Load())
	}
	if err := verifyAssets(dir, assets); err != nil {
		t.Fatalf("verify downloaded: %v", err)
	}
	// Second run should skip both verified files.
	if err := downloadAssets(context.Background(), srv.URL, assets, dir, &progress); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 2 {
		t.Fatalf("verified files should be skipped, hits=%d", hits.Load())
	}
	if !strings.Contains(progress.String(), "已存在且校验通过") {
		t.Fatalf("progress=%q", progress.String())
	}
}

func TestDownloadAssetsHashMismatchRemovesTemp(t *testing.T) {
	content := "alpha"
	asset := testAsset("a.bin", content)
	asset.SHA256 = strings.Repeat("0", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(content))
	}))
	defer srv.Close()
	dir := t.TempDir()
	err := downloadAssets(context.Background(), srv.URL, []ModelAsset{asset}, dir, nil)
	if err == nil || !strings.Contains(err.Error(), "SHA256") {
		t.Fatalf("expected sha mismatch, got %v", err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("temp/target files left behind: %v", entries)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "a.bin")); !os.IsNotExist(statErr) {
		t.Fatalf("target should not exist after mismatch: %v", statErr)
	}

	// HTTP error path.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusBadGateway)
	}))
	defer srv2.Close()
	if err := downloadAssets(context.Background(), srv2.URL, []ModelAsset{testAsset("b.bin", "b")}, dir, nil); err == nil {
		t.Fatal("expected HTTP error")
	}
}

func TestDownloadAssetsOversizedAndCorruptExistingReplaced(t *testing.T) {
	content := "alpha"
	asset := testAsset("a.bin", content)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("alpha-overflow"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.bin"), []byte("corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := downloadAssets(context.Background(), srv.URL, []ModelAsset{asset}, dir, nil)
	if err == nil || !strings.Contains(err.Error(), "大小不符") {
		t.Fatalf("oversized response should fail size check, got %v", err)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("tmp file left behind: %s", e.Name())
		}
	}

	// Correct response must overwrite a corrupt existing file.
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(content))
	}))
	defer good.Close()
	if err := downloadAssets(context.Background(), good.URL, []ModelAsset{asset}, dir, nil); err != nil {
		t.Fatal(err)
	}
	if err := verifyAssets(dir, []ModelAsset{asset}); err != nil {
		t.Fatalf("corrupt existing file was not replaced: %v", err)
	}
}

func TestParseMapsLibraryPath(t *testing.T) {
	maps := strings.Join([]string{
		"7f0000-7f1000 r-xp 00000000 08:01 1234 /usr/lib/libc.so.6",
		"7f1000-7f2000 r-xp 00000000 08:01 5678 /usr/local/lib/libmili_ffi.so",
		"7f2000-7f3000 r-xp 00000000 08:01 9999 /tmp/other/libmili_ffi.so (deleted)",
	}, "\n")
	if got := parseMapsLibraryPath(maps, SystemLibraryName); got != "/usr/local/lib/libmili_ffi.so" {
		t.Fatalf("parseMapsLibraryPath=%q", got)
	}
	deleted := "7f1000-7f2000 r-xp 00000000 08:01 5678 /tmp/libmili_ffi.so (deleted)\n"
	if got := parseMapsLibraryPath(deleted, SystemLibraryName); got != "/tmp/libmili_ffi.so" {
		t.Fatalf("deleted path=%q", got)
	}
	if got := parseMapsLibraryPath(maps, "libother.so"); got != "" {
		t.Fatalf("unexpected path=%q", got)
	}
}

func TestResolveModelsDirDefaults(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)
	got := ResolveModelsDir("")
	if got != DefaultModelsDir {
		t.Fatalf("default models dir=%q want %q", got, DefaultModelsDir)
	}
	explicit := filepath.Join(tmp, "custom")
	if got := ResolveModelsDir(explicit); got != explicit {
		t.Fatalf("explicit models dir=%q", got)
	}
	if err := VerifyModels(tmp); err == nil {
		t.Fatal("empty dir should fail VerifyModels")
	}
}

func TestResolveLibraryExplicitAndMissing(t *testing.T) {
	tmp := t.TempDir()
	lib := filepath.Join(tmp, "libmili_ffi.so")
	if err := os.WriteFile(lib, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveLibrary(lib)
	if err != nil || got != lib {
		t.Fatalf("explicit library got=%q err=%v", got, err)
	}
	if _, err := ResolveLibrary(filepath.Join(tmp, "nope.so")); err == nil {
		t.Fatal("missing explicit library should fail")
	}
	if _, err := ResolveLibrary(tmp); err == nil {
		t.Fatal("directory should be rejected")
	}
	// Default resolution must honestly probe the system loader (present or absent).
	got, err = ResolveLibrary("")
	if SystemLibraryAvailable() {
		if err != nil || got != SystemLibraryName {
			t.Fatalf("system library available but got=%q err=%v", got, err)
		}
	} else if !errors.Is(err, ErrLibraryNotFound) {
		t.Fatalf("system library absent should return ErrLibraryNotFound, got=%q err=%v", got, err)
	}
}

func TestModelAssetsManifestShape(t *testing.T) {
	if len(ModelAssets) < 7 {
		t.Fatalf("manifest too short: %d", len(ModelAssets))
	}
	names := map[string]bool{}
	for _, a := range ModelAssets {
		if names[a.Name] {
			t.Fatalf("duplicate asset %s", a.Name)
		}
		names[a.Name] = true
		if len(a.SHA256) != 64 || a.Size <= 0 {
			t.Fatalf("bad manifest entry %+v", a)
		}
		if a.IsModel && !strings.HasSuffix(a.Name, ".gguf") {
			t.Fatalf("unexpected model name %s", a.Name)
		}
	}
	for _, name := range ModelFileNames {
		if !names[name] {
			t.Fatalf("ModelFileNames %s missing from ModelAssets", name)
		}
	}
	gotModels := modelAssets()
	if len(gotModels) != len(ModelFileNames) {
		t.Fatalf("modelAssets len=%d want %d", len(gotModels), len(ModelFileNames))
	}
	for i, name := range ModelFileNames {
		if gotModels[i].Name != name || !gotModels[i].IsModel {
			t.Fatalf("modelAssets[%d]=%+v want %s", i, gotModels[i], name)
		}
	}
}
