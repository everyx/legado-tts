package httpapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/everyx/legado-tts/internal/tts"
)

func TestStreamTTSChunkedResponse(t *testing.T) {
	env := newEnv(t)
	frame := []byte{0xFF, 0xF3, 0x64, 0xC4, 0xAA, 0xBB, 0xCC, 0xDD}
	env.stream.streamFn = func(ctx context.Context, text string, p tts.Params, w io.Writer) error {
		// 分两帧写出
		if _, err := w.Write(frame[:4]); err != nil {
			return err
		}
		_, err := w.Write(frame[4:])
		return err
	}
	resp := doReq(t, env.handler, http.MethodGet, "/tts?text=hi&stream=1", "", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "audio/mpeg" {
		t.Fatalf("content-type %q", ct)
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		t.Fatalf("streaming response must not set Content-Length, got %q", cl)
	}
	if resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("missing X-Accel-Buffering: no")
	}
	if resp.Header.Get("X-Cache") != "MISS" {
		t.Fatalf("x-cache %q", resp.Header.Get("X-Cache"))
	}
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(body, frame) {
		t.Fatalf("body mismatch % x", body)
	}
}

func TestStreamTTSPostJSONBool(t *testing.T) {
	env := newEnv(t)
	resp := doReq(t, env.handler, http.MethodPost, "/tts", "application/json",
		[]byte(`{"text":"你好","stream":true}`), nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d body=%s", resp.StatusCode, b)
	}
	if resp.Header.Get("Content-Length") != "" {
		t.Fatal("expected chunked streaming response")
	}
}

func TestStreamTTSErrorBeforeStart(t *testing.T) {
	env := newEnv(t)
	env.stream.err = &tts.Error{Kind: tts.KindVoiceUnavailable, Msg: "上游未返回音频"}
	resp := doReq(t, env.handler, http.MethodGet, "/tts?text=hi&stream=1", "", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("content-type %q", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("Content-Length") == "" {
		t.Fatal("error response should have Content-Length")
	}
}

func TestStreamTTSMidStreamErrorAborts(t *testing.T) {
	env := newEnv(t)
	env.stream.streamFn = func(ctx context.Context, text string, p tts.Params, w io.Writer) error {
		if _, err := w.Write(testFrame); err != nil {
			return err
		}
		return errors.New("upstream dropped")
	}
	req := httptest.NewRequest(http.MethodGet, "/tts?text=hi&stream=1", nil)
	w := httptest.NewRecorder()
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		env.handler.ServeHTTP(w, req)
	}()
	if panicked != http.ErrAbortHandler {
		t.Fatalf("expected http.ErrAbortHandler, got %v", panicked)
	}
	resp := w.Result()
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status should already be 200, got %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)
	if !bytes.Equal(body, testFrame) {
		t.Fatalf("expected partial body written before abort, got % x", body)
	}
}

func TestStreamTTSCacheHitWritesFullResponse(t *testing.T) {
	dir := t.TempDir()
	cache, err := tts.NewDiskCache(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	env := newEnv(t, func(c *tts.Config) { c.Cache = cache })

	resp := doReq(t, env.handler, http.MethodGet, "/tts?text=hi&stream=1", "", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-Cache") != "MISS" || resp.Header.Get("Content-Length") != "" {
		t.Fatalf("first streaming request unexpected: %d %v", resp.StatusCode, resp.Header)
	}

	resp2 := doReq(t, env.handler, http.MethodGet, "/tts?text=hi&stream=1", "", nil, nil)
	defer resp2.Body.Close()
	if resp2.StatusCode != 200 {
		t.Fatalf("status %d", resp2.StatusCode)
	}
	if resp2.Header.Get("X-Cache") != "HIT" {
		t.Fatalf("second request should hit cache, X-Cache=%q", resp2.Header.Get("X-Cache"))
	}
	if resp2.Header.Get("Content-Length") != "8" {
		t.Fatalf("cached response should carry Content-Length, got %q", resp2.Header.Get("Content-Length"))
	}
	body, _ := io.ReadAll(resp2.Body)
	if !bytes.Equal(body, testFrame) {
		t.Fatalf("cached body mismatch % x", body)
	}
}

func TestStreamTTSWebMMultiChunkRejectedBeforeStart(t *testing.T) {
	env := newEnv(t)
	resp := doReq(t, env.handler, http.MethodGet, "/tts?text="+strings.Repeat("a", 25)+"&format=webm&stream=1", "", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 400 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("expected 400 text/plain, got %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}

func TestStreamTTSCancelledContext(t *testing.T) {
	env := newEnv(t)
	env.stream.streamFn = func(ctx context.Context, text string, p tts.Params, w io.Writer) error {
		if _, err := w.Write(testFrame); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); cancel() }()
	req := httptest.NewRequest(http.MethodGet, "/tts?text=hi&stream=1", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	env.handler.ServeHTTP(w, req)
	body := w.Result().Body
	defer body.Close()
	// 客户端取消：已写出的帧仍在，handler 不应把取消当成错误写 text/plain
	b, _ := io.ReadAll(body)
	if !bytes.Equal(b, testFrame) {
		t.Fatalf("body % x", b)
	}
}

func TestStreamParamValidation(t *testing.T) {
	env := newEnv(t)
	resp := doReq(t, env.handler, http.MethodGet, "/tts?text=hi&stream=maybe", "", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != 400 || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("status %d ct %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}

func TestStreamTTSMultiChunkPipelined(t *testing.T) {
	env := newEnv(t, func(c *tts.Config) {
		c.ChunkMaxRunes = 20
		c.ChunkConcurrency = 2
	})
	frameA := []byte{0xFF, 0xF3, 0x64, 0xC4, 0x0A, 0x0A, 0x0A, 0x0A}
	frameB := []byte{0xFF, 0xF3, 0x64, 0xC4, 0x0B, 0x0B, 0x0B, 0x0B}
	env.stream.streamFn = func(ctx context.Context, text string, p tts.Params, w io.Writer) error {
		if text != "第一段测试文本用于切分。" {
			return errors.New("unexpected streamed chunk: " + text)
		}
		_, err := w.Write(frameA)
		return err
	}
	env.stream.streamBufFn = func(ctx context.Context, text string, p tts.Params) ([]byte, error) {
		if text != "第二段测试文本用于切分。" {
			return nil, errors.New("unexpected prefetched chunk: " + text)
		}
		return frameB, nil
	}
	body := `{"text":"第一段测试文本用于切分。第二段测试文本用于切分。","stream":1}`
	resp := doReq(t, env.handler, http.MethodPost, "/tts", "application/json", []byte(body), nil)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d body=%s", resp.StatusCode, b)
	}
	if resp.Header.Get("Content-Length") != "" {
		t.Fatal("streaming response must not set Content-Length")
	}
	got, _ := io.ReadAll(resp.Body)
	want := append(append([]byte{}, frameA...), frameB...)
	if !bytes.Equal(got, want) {
		t.Fatalf("body mismatch: % x", got)
	}
}

func TestStreamTTSFirstChunkErrorReturnsPlainText(t *testing.T) {
	env := newEnv(t, func(c *tts.Config) {
		c.ChunkMaxRunes = 20
		c.ChunkConcurrency = 2
	})
	env.stream.streamFn = func(ctx context.Context, text string, p tts.Params, w io.Writer) error {
		return &tts.Error{Kind: tts.KindBadRequest, Msg: "音色不存在或已下线"}
	}
	env.stream.streamBufFn = func(ctx context.Context, text string, p tts.Params) ([]byte, error) {
		return nil, errors.New("prefetch must not start before first byte")
	}
	body := `{"text":"第一段测试文本用于切分。第二段测试文本用于切分。","stream":1}`
	resp := doReq(t, env.handler, http.MethodPost, "/tts", "application/json", []byte(body), nil)
	defer resp.Body.Close()
	if resp.StatusCode != 400 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 400 text/plain, got %d body=%s", resp.StatusCode, b)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("content-type %q", resp.Header.Get("Content-Type"))
	}
	if resp.Header.Get("Content-Length") == "" {
		t.Fatal("error response should carry Content-Length")
	}
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "音色") {
		t.Fatalf("unexpected body %q", b)
	}
}
