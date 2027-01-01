package tts

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	edge_tts "github.com/wujunwei928/edge-tts-go/edge_tts"
)

type fakeEdgeSession struct {
	mu         sync.Mutex
	calls      int
	closed     bool
	closeCount int
	fn         func(ctx context.Context, text string, w io.Writer) error
}

func (f *fakeEdgeSession) Synthesize(ctx context.Context, text string, w io.Writer, options ...edge_tts.CommunicateOption) error {
	f.mu.Lock()
	f.calls++
	fn := f.fn
	closed := f.closed
	f.mu.Unlock()
	if closed {
		return errors.New("edge_tts: session is closed")
	}
	if fn != nil {
		return fn(ctx, text, w)
	}
	_, err := w.Write(mp3Frame(12))
	return err
}

func (f *fakeEdgeSession) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeCount++
	f.closed = true
	return nil
}

func (f *fakeEdgeSession) Closed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeEdgeSession) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func newPoolStreamer(sessions ...*fakeEdgeSession) (*EdgeStreamer, *int) {
	dials := 0
	idx := 0
	s := &EdgeStreamer{MaxIdle: 4}
	s.newSession = func(ctx context.Context) (edgeSession, error) {
		dials++
		if idx >= len(sessions) {
			return nil, errors.New("no more fake sessions")
		}
		sess := sessions[idx]
		idx++
		return sess, nil
	}
	return s, &dials
}

func TestEdgeStreamerReusesIdleSession(t *testing.T) {
	sess := &fakeEdgeSession{}
	s, dials := newPoolStreamer(sess)
	p := mustParams(t)

	var out bytes.Buffer
	if err := s.StreamTo(context.Background(), "第一段", p, &out); err != nil {
		t.Fatal(err)
	}
	if err := s.StreamTo(context.Background(), "第二段", p, &out); err != nil {
		t.Fatal(err)
	}
	if *dials != 1 {
		t.Fatalf("expected 1 dial (reuse), got %d", *dials)
	}
	if sess.Calls() != 2 {
		t.Fatalf("expected 2 turns on same session, got %d", sess.Calls())
	}
	if out.Len() != 24 {
		t.Fatalf("unexpected output len %d", out.Len())
	}
}

func TestEdgeStreamerStreamBufferedUsesPool(t *testing.T) {
	sess := &fakeEdgeSession{}
	s, dials := newPoolStreamer(sess)
	p := mustParams(t)
	if _, err := s.Stream(context.Background(), "你好", p); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stream(context.Background(), "再见", p); err != nil {
		t.Fatal(err)
	}
	if *dials != 1 || sess.Calls() != 2 {
		t.Fatalf("dials=%d calls=%d", *dials, sess.Calls())
	}
}

func TestEdgeStreamerRetriesFreshWhenPooledSessionStale(t *testing.T) {
	stale := &fakeEdgeSession{fn: func(ctx context.Context, text string, w io.Writer) error {
		return errors.New("websocket: close 1006 (abnormal closure)")
	}}
	fresh := &fakeEdgeSession{}
	s, dials := newPoolStreamer(stale, fresh)
	p := mustParams(t)

	// 第一次：stale 是新建连接（fromPool=false），失败后不立即换新，直接返回错误
	if err := s.StreamTo(context.Background(), "第一段", p, &bytes.Buffer{}); err == nil {
		t.Fatal("expected error from stale session")
	}
	if *dials != 1 {
		t.Fatalf("fresh dial should not happen for non-pooled failure, dials=%d", *dials)
	}

	// 构造一个池中已失效的连接：先让一个正常会话进入池，再让它失败
	good := &fakeEdgeSession{}
	s2, dials2 := newPoolStreamer(good, fresh)
	if err := s2.StreamTo(context.Background(), "预热", p, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	good.mu.Lock()
	good.fn = func(ctx context.Context, text string, w io.Writer) error {
		return errors.New("websocket: close 1006 (abnormal closure)")
	}
	good.mu.Unlock()
	var out bytes.Buffer
	if err := s2.StreamTo(context.Background(), "第二段", p, &out); err != nil {
		t.Fatalf("stale pooled session should be retried with fresh one: %v", err)
	}
	if *dials2 != 2 {
		t.Fatalf("expected 2 dials (initial + fresh retry), got %d", *dials2)
	}
	if !good.Closed() {
		t.Fatal("stale session should be closed")
	}
	if fresh.Calls() != 1 {
		t.Fatalf("fresh session calls=%d", fresh.Calls())
	}
	if out.Len() != 12 {
		t.Fatalf("output len=%d", out.Len())
	}
}

func TestEdgeStreamerNoRetryAfterBytesWritten(t *testing.T) {
	sess := &fakeEdgeSession{fn: func(ctx context.Context, text string, w io.Writer) error {
		if _, err := w.Write(mp3Frame(12)); err != nil {
			return err
		}
		return errors.New("upstream dropped")
	}}
	s, dials := newPoolStreamer(sess)
	p := mustParams(t)
	var out bytes.Buffer
	err := s.StreamTo(context.Background(), "你好", p, &out)
	if err == nil {
		t.Fatal("expected error")
	}
	if *dials != 1 {
		t.Fatalf("must not dial again after bytes written, dials=%d", *dials)
	}
	if !sess.Closed() {
		t.Fatal("failed session should be closed")
	}
	if out.Len() != 12 {
		t.Fatalf("partial output len=%d", out.Len())
	}
}

func TestEdgeStreamerIdleTTLExpiry(t *testing.T) {
	first := &fakeEdgeSession{}
	second := &fakeEdgeSession{}
	s, dials := newPoolStreamer(first, second)
	s.IdleTTL = 10 * time.Millisecond
	p := mustParams(t)
	if err := s.StreamTo(context.Background(), "一", p, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(25 * time.Millisecond)
	if err := s.StreamTo(context.Background(), "二", p, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if *dials != 2 {
		t.Fatalf("expired idle session should not be reused, dials=%d", *dials)
	}
	if !first.Closed() {
		t.Fatal("expired session should be closed")
	}
}

func TestEdgeStreamerMaxIdleClosesExtra(t *testing.T) {
	s1 := &fakeEdgeSession{}
	s2 := &fakeEdgeSession{}
	s, dials := newPoolStreamer(s1, s2)
	s.MaxIdle = 1
	ctx := context.Background()
	if err := s.Prewarm(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Prewarm(ctx); err != nil {
		t.Fatal(err)
	}
	if *dials != 2 {
		t.Fatalf("dials=%d", *dials)
	}
	if !s1.Closed() && !s2.Closed() {
		t.Fatal("one of the prewarmed sessions should be closed due to MaxIdle=1")
	}
	// 池里仍有一条可用
	if err := s.StreamTo(ctx, "你好", mustParams(t), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if *dials != 2 {
		t.Fatalf("should reuse remaining idle session, dials=%d", *dials)
	}
}

func TestEdgeStreamerPrewarmReused(t *testing.T) {
	sess := &fakeEdgeSession{}
	s, dials := newPoolStreamer(sess)
	if err := s.Prewarm(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := s.StreamTo(context.Background(), "你好", mustParams(t), &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if *dials != 1 {
		t.Fatalf("prewarmed session should be reused, dials=%d", *dials)
	}
}

func TestEdgeStreamerEscapesPlainTextBeforeSending(t *testing.T) {
	for _, streamTo := range []bool{false, true} {
		sess := &fakeEdgeSession{}
		var got string
		sess.fn = func(ctx context.Context, text string, w io.Writer) error {
			got = text
			_, err := w.Write(mp3Frame(12))
			return err
		}
		s, _ := newPoolStreamer(sess)
		p := mustParams(t)
		plain := `a & b < c > d`
		var err error
		if streamTo {
			err = s.StreamTo(context.Background(), plain, p, &bytes.Buffer{})
		} else {
			_, err = s.Stream(context.Background(), plain, p)
		}
		if err != nil {
			t.Fatal(err)
		}
		want := `a &amp; b &lt; c &gt; d`
		if got != want {
			t.Fatalf("streamTo=%v got %q want %q", streamTo, got, want)
		}
	}
}
