package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/everyx/legado-tts/internal/tts"
)

type apiLogRecord struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

type apiCaptureHandler struct {
	mu      sync.Mutex
	records []apiLogRecord
}

func (h *apiCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *apiCaptureHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]string{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, apiLogRecord{level: r.Level, msg: r.Message, attrs: attrs})
	h.mu.Unlock()
	return nil
}

func (h *apiCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *apiCaptureHandler) WithGroup(string) slog.Handler      { return h }

func (h *apiCaptureHandler) snapshot() []apiLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]apiLogRecord(nil), h.records...)
}

func TestHTTPLogTTSErrorFieldsAndSanitize(t *testing.T) {
	h := &apiCaptureHandler{}
	logger := slog.New(h)
	env := newEnvWithLogger(t, logger)
	env.stream.err = &tts.Error{
		Kind: tts.KindUpstream,
		Msg:  "上游合成失败：reset\nsecond line",
		Err:  errors.New("read tcp: connection reset\r\n"),
	}
	text := "机密正文不该出现在日志"
	resp := doReq(t, env.handler, http.MethodPost, "/tts", "application/json", []byte(`{"text":"`+text+`"}`), nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	var warn *apiLogRecord
	for _, r := range h.snapshot() {
		if r.level == slog.LevelWarn && r.msg == "tts failed" {
			rr := r
			warn = &rr
		}
	}
	if warn == nil {
		t.Fatal("missing tts failed WARN log")
	}
	for _, k := range []string{"stage", "status", "kind", "msg", "err", "req", "runes", "stream", "format", "voice", "rate", "bytes"} {
		if _, ok := warn.attrs[k]; !ok {
			t.Fatalf("missing field %q: %+v", k, warn.attrs)
		}
	}
	if warn.attrs["stage"] != "synthesize" || warn.attrs["status"] != "502" || warn.attrs["kind"] != "upstream" {
		t.Fatalf("unexpected attrs: %+v", warn.attrs)
	}
	if len(warn.attrs["req"]) != 12 || warn.attrs["runes"] == "0" || warn.attrs["bytes"] != "0" || warn.attrs["stream"] != "false" {
		t.Fatalf("unexpected attrs: %+v", warn.attrs)
	}
	for _, k := range []string{"msg", "err"} {
		if strings.ContainsAny(warn.attrs[k], "\r\n\t") {
			t.Fatalf("%s not sanitized: %q", k, warn.attrs[k])
		}
		if strings.Contains(warn.attrs[k], text) {
			t.Fatalf("%s leaked request text: %q", k, warn.attrs[k])
		}
	}
}

func TestHTTPLogNoWarnForBadRequest(t *testing.T) {
	h := &apiCaptureHandler{}
	logger := slog.New(h)
	env := newEnvWithLogger(t, logger)
	// 输入校验 400 走请求日志，不应产生 WARN
	resp := doReq(t, env.handler, http.MethodGet, "/tts?text=hi&rate=fast", "", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	// 合成路径返回 BadRequest 也不 WARN
	env.stream.err = &tts.Error{Kind: tts.KindBadRequest, Msg: "bad request"}
	resp = doReq(t, env.handler, http.MethodGet, "/tts?text=hi", "", nil, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status=%d", resp.StatusCode)
	}
	for _, r := range h.snapshot() {
		if r.level >= slog.LevelWarn {
			t.Fatalf("unexpected WARN log: %+v", r)
		}
	}
}

func TestHTTPLogStreamAbortAlwaysWarns(t *testing.T) {
	h := &apiCaptureHandler{}
	logger := slog.New(h)
	env := newEnvWithLogger(t, logger)
	env.stream.streamFn = func(ctx context.Context, text string, p tts.Params, w io.Writer) error {
		if _, err := w.Write(testFrame); err != nil {
			return err
		}
		return &tts.Error{Kind: tts.KindBadRequest, Msg: "after emit bad request"}
	}
	req := httptest.NewRequest(http.MethodGet, "/tts?text=hi&stream=1", nil)
	rec := httptest.NewRecorder()
	var panicked any
	func() {
		defer func() { panicked = recover() }()
		env.handler.ServeHTTP(rec, req)
	}()
	if panicked != http.ErrAbortHandler {
		t.Fatalf("expected http.ErrAbortHandler, got %v", panicked)
	}
	var warn *apiLogRecord
	for _, r := range h.snapshot() {
		if r.level == slog.LevelWarn && r.attrs["stage"] == "stream_abort" {
			rr := r
			warn = &rr
		}
	}
	if warn == nil {
		t.Fatalf("stream abort must always warn, records=%+v", h.snapshot())
	}
	if warn.attrs["status"] != "200" || warn.attrs["kind"] != "bad_request" || warn.attrs["bytes"] == "0" {
		t.Fatalf("unexpected abort attrs: %+v", warn.attrs)
	}
	if warn.attrs["msg"] != "stream aborted after response started" && warn.msg != "stream aborted after response started" {
		t.Fatalf("unexpected abort msg: %+v", warn)
	}
}
