//go:build linux && (amd64 || arm64)

package mili

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func compileTestLib(t *testing.T, source string, extra ...string) string {
	t.Helper()
	if _, err := exec.LookPath("gcc"); err != nil {
		t.Skip("gcc not available for fake mili .so")
	}
	out := filepath.Join(t.TempDir(), "libmili_fake.so")
	include, err := filepath.Abs(filepath.Join("..", "..", "mili-ffi", "include"))
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-shared", "-fPIC", "-O2", "-I", include, "-o", out, filepath.Join("testdata", source)}
	args = append(args, extra...)
	if output, err := exec.Command("gcc", args...).CombinedOutput(); err != nil {
		t.Fatalf("gcc %v: %v\n%s", args, err, output)
	}
	return out
}

func openFake(t *testing.T, extra ...string) Engine {
	t.Helper()
	lib := compileTestLib(t, "fake_mili.c", extra...)
	models := t.TempDir()
	for _, name := range ModelFileNames {
		if err := os.WriteFile(filepath.Join(models, name), []byte("dummy-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	eng, err := Open(Config{
		LibPath:      lib,
		ModelsDir:    models,
		Threads:      2,
		CloseTimeout: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

func TestOpenSynthesizeAndClose(t *testing.T) {
	eng := openFake(t)
	if !eng.Healthy() {
		t.Fatal("engine should be healthy")
	}
	gotVoices := eng.Voices()
	if len(gotVoices) != 3 || gotVoices[0] != "suqing" || gotVoices[1] != "linxi" || gotVoices[2] != "luchuan" {
		t.Fatalf("voices=%v", gotVoices)
	}
	data, err := eng.Synthesize(context.Background(), Request{Text: "hello", Voice: "suqing", Speed: 1.5, PitchShift: 0.25, Seed: 7})
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != 44+8 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		t.Fatalf("unexpected wav len=%d head=%q", len(data), data[:12])
	}
	samples := []int16{150, 25, 7, 5}
	for i, want := range samples {
		got := int16(uint16(data[44+i*2]) | uint16(data[45+i*2])<<8)
		if got != want {
			t.Fatalf("sample %d = %d want %d (speed/pitch/seed/text_len ABI order)", i, got, want)
		}
	}
	_, err = eng.Synthesize(context.Background(), Request{Text: "你好", Voice: "unknown", Speed: 1})
	var me *Error
	if !errors.As(err, &me) || me.Code != CodeInvalid {
		t.Fatalf("unknown voice err=%v", err)
	}
	_, err = eng.Synthesize(context.Background(), Request{Text: "FAIL", Voice: "suqing", Speed: 1})
	if !errors.As(err, &me) || me.Code != CodeSynth {
		t.Fatalf("synth failure err=%v", err)
	}
	_, err = eng.Synthesize(context.Background(), Request{Text: "PANIC", Voice: "suqing", Speed: 1})
	if !errors.As(err, &me) || me.Code != CodePanic {
		t.Fatalf("panic code err=%v", err)
	}
	if err := eng.Close(); err != nil {
		t.Fatal(err)
	}
	if eng.Healthy() {
		t.Fatal("closed engine should not be healthy")
	}
	if err := eng.Close(); err != nil {
		t.Fatalf("second Close should be idempotent: %v", err)
	}
	if _, err := eng.Synthesize(context.Background(), Request{Text: "你好", Voice: "suqing", Speed: 1}); !IsClosedError(err) {
		t.Fatalf("synthesize after close err=%v", err)
	}
}

func TestOpenRejectsMissingModelDirAndBadThreads(t *testing.T) {
	lib := compileTestLib(t, "fake_mili.c")
	if _, err := Open(Config{LibPath: lib, ModelsDir: "missing-dir", Threads: 2}); err == nil {
		t.Fatal("missing model dir should fail")
	}
	if _, err := Open(Config{LibPath: lib, ModelsDir: t.TempDir(), Threads: 65}); err == nil {
		t.Fatal("threads=65 should fail")
	}
	if _, err := Open(Config{LibPath: filepath.Join(t.TempDir(), "missing.so"), ModelsDir: t.TempDir()}); err == nil {
		t.Fatal("missing explicit lib path should fail")
	}
}

func TestOpenRecoversMissingSymbolsAndABIMismatch(t *testing.T) {
	lib := compileTestLib(t, "incomplete_mili.c")
	if _, err := Open(Config{LibPath: lib, ModelsDir: t.TempDir()}); err == nil {
		t.Fatal("incomplete library should fail without panic")
	}
	lib = compileTestLib(t, "fake_mili.c", "-DBAD_ABI")
	if _, err := Open(Config{LibPath: lib, ModelsDir: t.TempDir(), Threads: 1}); err == nil || !strings.Contains(err.Error(), "ABI") {
		t.Fatalf("bad ABI error=%v", err)
	}
}

func TestSynthesizeCancelAndTimeoutMapping(t *testing.T) {
	eng := openFake(t)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := eng.Synthesize(ctx, Request{Text: "WAIT", Voice: "suqing", Speed: 1})
	var me *Error
	if !errors.As(err, &me) || me.Code != CodeCancelled {
		t.Fatalf("cancel err=%v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("cancel took %v", d)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	_, err = eng.Synthesize(ctx2, Request{Text: "WAIT", Voice: "suqing", Speed: 1})
	if !errors.As(err, &me) || me.Code != CodeTimeout {
		t.Fatalf("deadline err=%v", err)
	}

	canceledCtx, cancel3 := context.WithCancel(context.Background())
	cancel3()
	_, err = eng.Synthesize(canceledCtx, Request{Text: "你好", Voice: "suqing", Speed: 1})
	if !errors.As(err, &me) || me.Code != CodeCancelled {
		t.Fatalf("pre-canceled err=%v", err)
	}
}

func TestCloseTimeoutDoesNotDestroyInFlight(t *testing.T) {
	eng := openFake(t)
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		data, err := eng.Synthesize(context.Background(), Request{Text: "SLOWCLOSE", Voice: "suqing", Speed: 1})
		ch <- result{data, err}
	}()
	time.Sleep(10 * time.Millisecond)
	closeErr := eng.Close()
	var me *Error
	if !errors.As(closeErr, &me) || me.Code != CodeClosed {
		t.Fatalf("Close timeout err=%v", closeErr)
	}
	if err := eng.Close(); !errors.As(err, &me) || me.Code != CodeClosed {
		t.Fatalf("second Close err=%v", err)
	}
	res := <-ch
	if res.err != nil || len(res.data) < 44 {
		t.Fatalf("in-flight synth result=%v err=%v", len(res.data), res.err)
	}
}

func TestFingerprintAndVoiceMetadata(t *testing.T) {
	eng := openFake(t)
	fp1, err := eng.Fingerprint()
	if err != nil || len(fp1) != 16 {
		t.Fatalf("fingerprint=%q err=%v", fp1, err)
	}
	fp2, err := eng.Fingerprint()
	if err != nil || fp1 != fp2 {
		t.Fatalf("fingerprint unstable: %q %q err=%v", fp1, fp2, err)
	}
	entries := VoiceEntries([]string{"suqing", "linxi", "luchuan"})
	if len(entries) != 3 {
		t.Fatalf("voice entries=%+v", entries)
	}
	if entries[0].ShortName != "mili-suqing" || entries[0].Gender != "Female" || entries[1].Gender != "Female" || entries[2].Gender != "Male" || entries[0].Locale != "zh-CN" {
		t.Fatalf("voice metadata=%+v", entries)
	}
	if entries[0].VoicePersonalities == nil || len(entries[0].VoicePersonalities) != 0 {
		t.Fatalf("personalities should be empty non-nil slice: %#v", entries[0].VoicePersonalities)
	}
	raw, err := json.Marshal(entries[0])
	if err != nil {
		t.Fatal(err)
	}
	want := `{"shortName":"mili-suqing","gender":"Female","locale":"zh-CN","friendlyName":"mili-suqing","contentCategories":["General"],"voicePersonalities":[]}`
	if string(raw) != want {
		t.Fatalf("voice JSON=%s want=%s", raw, want)
	}
}

func TestHealthyCloseConcurrentNoRace(t *testing.T) {
	eng := openFake(t)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				_ = eng.Healthy()
			}
		}
	}()
	ch := make(chan error, 1)
	go func() {
		_, err := eng.Synthesize(context.Background(), Request{Text: "SLOWCLOSE", Voice: "suqing", Speed: 1})
		ch <- err
	}()
	time.Sleep(3 * time.Millisecond)
	_ = eng.Close()
	_ = eng.Close()
	<-ch
	close(stop)
	<-done
	if eng.Healthy() {
		t.Fatal("closed engine should not be healthy")
	}
}
