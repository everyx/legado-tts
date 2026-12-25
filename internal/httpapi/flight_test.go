package httpapi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/everyx/legado-tts/internal/tts"
)

func TestHTTPConcurrentStreamRequestsShareFlight(t *testing.T) {
	env := newEnv(t)
	frame := testFrame
	started := make(chan struct{})
	release := make(chan struct{})
	env.stream.streamFn = func(ctx context.Context, text string, p tts.Params, w io.Writer) error {
		if _, err := w.Write(frame[:2]); err != nil {
			return err
		}
		close(started)
		<-release
		_, err := w.Write(frame[2:])
		return err
	}

	type result struct {
		status int
		body   []byte
		header http.Header
	}
	run := func() result {
		body := `{"text":"同一段文本","stream":1,"speed":15}`
		req := httptest.NewRequest(http.MethodPost, "/tts", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		resp := rec.Result()
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return result{status: resp.StatusCode, body: b, header: resp.Header}
	}

	results := make(chan result, 2)
	go func() { results <- run() }()
	<-started
	go func() { results <- run() }()
	deadline := time.Now().Add(time.Second)
	for env.synth.Stats().Waiters < 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if env.synth.Stats().Waiters != 2 {
		t.Fatalf("second request did not join flight: %+v", env.synth.Stats())
	}
	close(release)
	for i := 0; i < 2; i++ {
		r := <-results
		if r.status != http.StatusOK {
			t.Fatalf("req %d status=%d body=%s", i, r.status, r.body)
		}
		if !bytes.Equal(r.body, frame) {
			t.Fatalf("req %d body=% x want % x", i, r.body, frame)
		}
		if r.header.Get("Content-Type") != "audio/mpeg" {
			t.Fatalf("req %d content-type=%q", i, r.header.Get("Content-Type"))
		}
		if r.header.Get("X-Cache") != "MISS" {
			t.Fatalf("req %d X-Cache=%q", i, r.header.Get("X-Cache"))
		}
		if r.header.Get("X-Rate") != "+50%" {
			t.Fatalf("req %d X-Rate=%q", i, r.header.Get("X-Rate"))
		}
		if r.header.Get("Content-Length") != "" {
			t.Fatalf("req %d streaming should be chunked, Content-Length=%q", i, r.header.Get("Content-Length"))
		}
	}
	if env.stream.StreamCalls() != 1 {
		t.Fatalf("upstream stream calls=%d want 1", env.stream.StreamCalls())
	}
	if st := env.synth.Stats(); st.Flights != 0 || st.Waiters != 0 {
		t.Fatalf("stats not drained: %+v", st)
	}
}

func TestHTTPConcurrentStreamFailureBeforeFirstByteBothTextPlain(t *testing.T) {
	env := newEnv(t)
	env.stream.err = &tts.Error{Kind: tts.KindUpstream, Msg: "reset", Err: io.ErrUnexpectedEOF}
	run := func() *http.Response {
		req := httptest.NewRequest(http.MethodGet, "/tts?text=hi&stream=1", nil)
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		return rec.Result()
	}
	ch := make(chan *http.Response, 2)
	go func() { ch <- run() }()
	go func() { ch <- run() }()
	for i := 0; i < 2; i++ {
		resp := <-ch
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status=%d body=%s", resp.StatusCode, b)
		}
		if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
			t.Fatalf("content-type=%q", resp.Header.Get("Content-Type"))
		}
	}
}
