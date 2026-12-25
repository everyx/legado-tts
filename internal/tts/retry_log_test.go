package tts

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

type logRecord struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

type captureHandler struct {
	mu      sync.Mutex
	records []logRecord
}

func (h *captureHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := map[string]string{}
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, logRecord{level: r.Level, msg: r.Message, attrs: attrs})
	h.mu.Unlock()
	return nil
}

func (h *captureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(string) slog.Handler      { return h }

func (h *captureHandler) snapshot() []logRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]logRecord(nil), h.records...)
}

func testConfigWithLogger(logger *slog.Logger) Config {
	cfg := testConfig()
	cfg.Logger = logger
	return cfg
}

func TestKindString(t *testing.T) {
	cases := map[Kind]string{
		KindBadRequest:       "bad_request",
		KindVoiceUnavailable: "voice_unavailable",
		KindForbidden:        "forbidden",
		KindRateLimited:      "rate_limited",
		KindTimeout:          "timeout",
		KindBusy:             "busy",
		KindUpstream:         "upstream",
		KindCanceled:         "canceled",
		Kind(99):             "unknown",
	}
	for k, want := range cases {
		if got := k.String(); got != want {
			t.Fatalf("Kind(%d).String()=%q want %q", k, got, want)
		}
	}
}

func TestRetryAttemptWarnAndRecoveredLogs(t *testing.T) {
	h := &captureHandler{}
	logger := slog.New(h)
	var calls int
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		calls++
		if calls == 1 {
			return nil, &Error{Kind: KindUpstream, Msg: "上游合成失败：connection reset\n line2", Err: errors.New("read tcp: connection reset")}
		}
		return mp3Frame(12), nil
	}}
	s := New(testConfigWithLogger(logger), f)
	text := "机密正文不该进日志"
	if _, err := s.Synthesize(context.Background(), text, mustParams(t)); err != nil {
		t.Fatal(err)
	}
	recs := h.snapshot()
	var failed, recovered *logRecord
	for i := range recs {
		r := &recs[i]
		if r.msg == "chunk attempt failed" {
			failed = r
		}
		if r.msg == "chunk retry recovered" {
			recovered = r
		}
	}
	if failed == nil || failed.level != slog.LevelWarn {
		t.Fatalf("missing WARN attempt log: %+v", recs)
	}
	for _, k := range []string{"req", "chunk", "attempt", "kind", "msg", "err", "elapsed_ms", "retry_in_ms", "runes", "stream", "format", "voice", "rate"} {
		if failed.attrs[k] == "" {
			t.Fatalf("missing log field %q: %+v", k, failed.attrs)
		}
	}
	if len(failed.attrs["req"]) != 12 || failed.attrs["chunk"] != "0" || failed.attrs["attempt"] != "1" || failed.attrs["kind"] != "upstream" {
		t.Fatalf("unexpected fields: %+v", failed.attrs)
	}
	if failed.attrs["retry_in_ms"] == "0" {
		t.Fatalf("expected retry_in_ms > 0: %+v", failed.attrs)
	}
	if strings.Contains(failed.attrs["msg"], "\n") || strings.Contains(failed.attrs["err"], "\n") {
		t.Fatalf("newlines not sanitized: %+v", failed.attrs)
	}
	if strings.Contains(failed.attrs["msg"], text) || strings.Contains(failed.attrs["err"], text) {
		t.Fatalf("request text leaked into logs: %+v", failed.attrs)
	}
	if recovered == nil || recovered.level != slog.LevelInfo || recovered.attrs["attempts"] != "2" {
		t.Fatalf("missing recovery INFO log: %+v", recs)
	}
}

func TestRetryLogNoWarnForBadRequestCancelPrefetchBusy(t *testing.T) {
	h := &captureHandler{}
	logger := slog.New(h)
	// BadRequest
	cfg := testConfigWithLogger(logger)
	cfg.Logger = logger
	fBad := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		return nil, &Error{Kind: KindBadRequest, Msg: "bad"}
	}}
	_, _ = New(cfg, fBad).Synthesize(context.Background(), "你好", mustParams(t))

	// parent canceled
	fCancel := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = New(cfg, fCancel).Synthesize(ctx, "你好", mustParams(t))

	// prefetch Busy(false) 直接走 helper
	cfg2 := testConfigWithLogger(logger)
	cfg2.RetryBudget = time.Second
	s := New(cfg2, &fakeStreamer{})
	_ = s.runChunkAttempts(context.Background(), s.newRetryBudget(), &chunkRetryState{}, false, chunkLogMeta{}, func(parent, attemptCtx context.Context, allowance time.Duration) (bool, bool, *Error) {
		return false, false, &Error{Kind: KindBusy, Msg: "busy"}
	})
	for _, r := range h.snapshot() {
		if r.level >= slog.LevelWarn {
			t.Fatalf("unexpected WARN log: %+v", r)
		}
	}
}

func TestRetryLogTruncatesLongError(t *testing.T) {
	h := &captureHandler{}
	logger := slog.New(h)
	long := strings.Repeat("长", 450) + "\n尾"
	f := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		return nil, &Error{Kind: KindBadRequest, Msg: long}
	}}
	cfg := testConfigWithLogger(logger)
	cfg.RetryBudget = 10 * time.Millisecond
	_, _ = New(cfg, f).Synthesize(context.Background(), "你好", mustParams(t))
	recs := h.snapshot()
	if len(recs) == 0 {
		t.Fatal("expected debug attempt log")
	}
	r := recs[0]
	for _, k := range []string{"msg", "err"} {
		v := r.attrs[k]
		if utf8.RuneCountInString(v) > 400 {
			t.Fatalf("%s too long: %d runes", k, utf8.RuneCountInString(v))
		}
		if strings.ContainsAny(v, "\r\n\t") {
			t.Fatalf("%s not single line: %q", k, v)
		}
	}
	_ = io.Discard
}
