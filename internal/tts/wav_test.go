package tts

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/everyx/legado-tts/internal/mili"
	"github.com/everyx/legado-tts/internal/voiceid"
)

func canonicalWAV(t *testing.T, samples []int16) []byte {
	t.Helper()
	dataLen := len(samples) * 2
	h, err := wavHeader(dataLen)
	if err != nil {
		t.Fatal(err)
	}
	buf := bytes.NewBuffer(h)
	for _, s := range samples {
		_ = binary.Write(buf, binary.LittleEndian, s)
	}
	return buf.Bytes()
}

func TestNormalizeParamsMiliMatrix(t *testing.T) {
	miliDefault, err := NormalizeParams(RawParams{Voice: "mili-suqing"}, "edge-zh-CN-XiaoxiaoNeural")
	if err != nil {
		t.Fatal(err)
	}
	if miliDefault.Format != FormatWAV || miliDefault.ContentType() != "audio/wav" {
		t.Fatalf("mili default=%+v content-type=%q", miliDefault, miliDefault.ContentType())
	}
	if miliDefault.Voice != "mili-suqing" || miliDefault.Rate != "+0%" || miliDefault.Volume != "+0%" || miliDefault.Pitch != "+0Hz" {
		t.Fatalf("mili defaults unexpected: %+v", miliDefault)
	}

	// zero pitch/volume in equivalent syntactic forms are accepted for mili.
	for _, raw := range []RawParams{
		{Voice: "mili-suqing", Volume: "+0%", Pitch: "+0%"},
		{Voice: "mili-suqing", Volume: "-0%", Pitch: "0Hz"},
		{Voice: "mili-suqing", Volume: "0%", Pitch: "+0Hz"},
		{Voice: "mili-suqing", Format: "wav"},
	} {
		if _, err := NormalizeParams(raw, "edge-voice"); err != nil {
			t.Fatalf("mili valid params %+v rejected: %v", raw, err)
		}
	}
	for _, raw := range []RawParams{
		{Voice: "mili-suqing", Format: "mp3"},
		{Voice: "mili-suqing", Format: "mp3-hq"},
		{Voice: "mili-suqing", Format: "webm"},
		{Voice: "mili-suqing", Format: "ogg"},
		{Voice: "mili-suqing", Volume: "+10%"},
		{Voice: "mili-suqing", Pitch: "+10Hz"},
		{Voice: "mili-suqing", Pitch: "+10%"},
		{Voice: "MILI-suqing"},
		{Voice: "mili-"},
	} {
		if _, err := NormalizeParams(raw, "edge-voice"); err == nil {
			t.Fatalf("mili invalid params %+v accepted", raw)
		}
	}

	// defaultVoice substitution happens before engine detection.
	withDefault, err := NormalizeParams(RawParams{}, "mili-linxi")
	if err != nil {
		t.Fatal(err)
	}
	if withDefault.Voice != "mili-linxi" || withDefault.Format != FormatWAV || withDefault.ContentType() != "audio/wav" {
		t.Fatalf("default mili voice params=%+v", withDefault)
	}
	if _, err := NormalizeParams(RawParams{}, "MILI-linxi"); err == nil {
		t.Fatal("uppercase default mili voice should be rejected")
	}
	if _, err := NormalizeParams(RawParams{Voice: "edge-zh-CN-XiaoyiNeural", Format: "wav"}, "edge-voice"); err == nil {
		t.Fatal("edge wav should be rejected")
	}
}

func TestPrepareWAVAndHeader(t *testing.T) {
	samples := []int16{1, -2, 32767, -32768}
	wav := canonicalWAV(t, samples)
	pcm, err := PrepareWAV(wav)
	if err != nil {
		t.Fatal(err)
	}
	if len(pcm) != len(samples)*2 {
		t.Fatalf("pcm len=%d", len(pcm))
	}
	var got []int16
	for i := 0; i < len(pcm); i += 2 {
		got = append(got, int16(binary.LittleEndian.Uint16(pcm[i:i+2])))
	}
	if len(got) != len(samples) || got[0] != 1 || got[3] != -32768 {
		t.Fatalf("pcm samples=%v", got)
	}

	corrupt := func(fn func([]byte)) []byte {
		b := append([]byte(nil), wav...)
		fn(b)
		return b
	}
	bad := [][]byte{
		nil,
		[]byte("short"),
		corrupt(func(b []byte) { b[0] = 'X' }),
		corrupt(func(b []byte) { binary.LittleEndian.PutUint32(b[4:8], 9999) }),
		corrupt(func(b []byte) { binary.LittleEndian.PutUint16(b[20:22], 3) }),
		corrupt(func(b []byte) { binary.LittleEndian.PutUint32(b[24:28], 16000) }),
		corrupt(func(b []byte) { binary.LittleEndian.PutUint16(b[34:36], 8) }),
		corrupt(func(b []byte) { binary.LittleEndian.PutUint32(b[40:44], uint32(len(b))) }),
		append(append([]byte(nil), wav...), 0),
		func() []byte {
			h, _ := wavHeader(2)
			h[40], h[41], h[42], h[43] = 0, 0, 0, 0
			return h[:44]
		}(),
	}
	for i, b := range bad {
		if _, err := PrepareWAV(b); err == nil {
			t.Fatalf("bad wav %d accepted", i)
		}
	}
	if _, err := wavHeader(0); err == nil {
		t.Fatal("empty wavHeader should fail")
	}
	if _, err := wavHeader(3); err == nil {
		t.Fatal("odd wavHeader should fail")
	}
}

func TestSynthesizeWAVMergesChunksAndStreamDelegates(t *testing.T) {
	var calls int
	var mu sync.Mutex
	fake := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			return canonicalWAV(t, []int16{1, 2, 3}), nil
		}
		return canonicalWAV(t, []int16{4, 5, 6}), nil
	}}
	cache := newStubCache()
	s := New(Config{
		DefaultVoice:   "mili-suqing",
		MaxTextRunes:   100,
		ChunkMaxRunes:  3,
		ChunkBytes:     100,
		MaxConcurrency: 1,
		QueueTimeout:   time.Second,
		ChunkTimeout:   time.Second,
		RetryBudget:    2 * time.Second,
		MaxAttempts:    1,
		CacheNamespace: "mili:test",
		Cache:          cache,
	}, fake)
	p := Params{Engine: voiceid.EngineMili, Voice: "mili-suqing", BaseVoice: "suqing", Rate: "+0%", Volume: "+0%", Pitch: "+0Hz", Format: FormatWAV}
	ctx := context.Background()
	res, err := s.Synthesize(ctx, "ab。cd。", p)
	if err != nil {
		t.Fatal(err)
	}
	if res.ContentType != "audio/wav" || res.Chunks != 2 || res.CacheHit {
		t.Fatalf("result meta=%+v", res)
	}
	pcm, err := PrepareWAV(res.Audio)
	if err != nil {
		t.Fatal(err)
	}
	if len(pcm) != 12 {
		t.Fatalf("merged pcm len=%d", len(pcm))
	}
	var got []int16
	for i := 0; i < len(pcm); i += 2 {
		got = append(got, int16(binary.LittleEndian.Uint16(pcm[i:i+2])))
	}
	want := []int16{1, 2, 3, 4, 5, 6}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("merged samples=%v want=%v", got, want)
		}
	}
	if calls != 2 {
		t.Fatalf("calls=%d", calls)
	}

	// SynthesizeStream on WAV must produce a single valid WAV, not per-chunk headers.
	var out bytes.Buffer
	fake.fn = func(ctx context.Context, text string, p Params) ([]byte, error) {
		return canonicalWAV(t, []int16{7, 8}), nil
	}
	s2 := New(Config{
		MaxTextRunes: 100, ChunkMaxRunes: 3, ChunkBytes: 100,
		MaxConcurrency: 1, QueueTimeout: time.Second, ChunkTimeout: time.Second, RetryBudget: 2 * time.Second,
		MaxAttempts: 1, Cache: cache,
	}, fake)
	ms, err := s2.SynthesizeStream(ctx, "ab。cd。", p, &out)
	if err != nil {
		t.Fatal(err)
	}
	if ms.CacheHit || ms.Cached != nil || ms.ContentType != "audio/wav" || ms.Chunks != 2 {
		t.Fatalf("stream meta=%+v", ms)
	}
	merged := out.Bytes()
	if _, err := PrepareWAV(merged); err != nil {
		t.Fatalf("stream WAV invalid: %v", err)
	}
	pcm, _ = PrepareWAV(merged)
	if len(pcm) != 8 {
		t.Fatalf("stream merged pcm len=%d want 8", len(pcm))
	}

	// WAV rejection must not retry when MaxAttempts=1.
	badCalls := 0
	badFake := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		badCalls++
		return mp3Frame(12), nil
	}}
	badSynth := New(Config{
		MaxTextRunes: 100, ChunkMaxRunes: 20, ChunkBytes: 100,
		MaxConcurrency: 1, QueueTimeout: time.Second, ChunkTimeout: time.Second, RetryBudget: 2 * time.Second,
		MaxAttempts: 1,
	}, badFake)
	if _, err := badSynth.Synthesize(ctx, "hi", p); err == nil || badCalls != 1 {
		var e *Error
		if !errors.As(err, &e) || e.Kind != KindUpstream {
			t.Fatalf("bad wav err=%v calls=%d", err, badCalls)
		}
	}
}

func TestCacheKeyGoldenAndNamespace(t *testing.T) {
	edge := Params{Engine: voiceid.EngineEdge, Voice: "edge-zh-CN-XiaoxiaoNeural", BaseVoice: "zh-CN-XiaoxiaoNeural", Rate: "+0%", Volume: "+0%", Pitch: "+0Hz", Format: FormatMP3}
	const golden = "396a84e59173af84af534660e0031c22aa2d5b6f5ac4fb31b36645c120ad7d70"
	if got := cacheKey(edge, 4096, 500, "你好"); got != golden {
		t.Fatalf("edge cache key changed: %s", got)
	}
	const nsGolden = "a8916bc431eaa5cbeabe4321d990e9a9ce34d776b7ef637ddf2b7009cb4718d5"
	if got := cacheKeyWithNamespace(edge, 4096, 500, "mili:abc", "你好"); got != nsGolden {
		t.Fatalf("namespace cache key: %s", got)
	}
	if cacheKeyWithNamespace(edge, 4096, 500, "mili:def", "你好") == nsGolden {
		t.Fatal("namespace must affect key")
	}
}

type fakeMiliEngine struct {
	mu      sync.Mutex
	reqs    []mili.Request
	data    []byte
	err     error
	closeCt int
}

func (f *fakeMiliEngine) Voices() []string { return []string{"suqing", "linxi", "luchuan"} }
func (f *fakeMiliEngine) Synthesize(ctx context.Context, req mili.Request) ([]byte, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	data, err := f.data, f.err
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return data, nil
}
func (f *fakeMiliEngine) Fingerprint() (string, error) { return "fp", nil }
func (f *fakeMiliEngine) Healthy() bool                { return true }
func (f *fakeMiliEngine) Close() error {
	f.mu.Lock()
	f.closeCt++
	f.mu.Unlock()
	return nil
}

func TestMiliStreamerRequestAndErrorMapping(t *testing.T) {
	wav := canonicalWAV(t, []int16{1, 2})
	eng := &fakeMiliEngine{data: wav}
	ms := NewMiliStreamer(eng)
	if _, ok := any(ms).(StreamingStreamer); ok {
		t.Fatal("MiliStreamer must not implement StreamingStreamer")
	}
	p := Params{Engine: voiceid.EngineMili, Voice: "mili-suqing", BaseVoice: "suqing", Rate: "+50%", Format: FormatWAV}
	got, err := ms.Stream(context.Background(), "a & b", p)
	if err != nil || !bytes.Equal(got, wav) {
		t.Fatalf("stream=%v err=%v", got, err)
	}
	eng.mu.Lock()
	req := eng.reqs[len(eng.reqs)-1]
	eng.mu.Unlock()
	if req.Text != "a & b" || req.Voice != "suqing" || req.Speed != 1.5 || req.PitchShift != 0 || req.Seed != 0 {
		t.Fatalf("request=%+v", req)
	}

	cases := []struct {
		err  error
		ctx  context.Context
		want Kind
	}{
		{&mili.Error{Code: mili.CodeInvalid, Msg: "bad"}, context.Background(), KindBadRequest},
		{&mili.Error{Code: mili.CodeCancelled, Msg: "c"}, context.Background(), KindCanceled},
		{&mili.Error{Code: mili.CodeTimeout, Msg: "t"}, context.Background(), KindTimeout},
		{&mili.Error{Code: mili.CodeSynth, Msg: "s"}, context.Background(), KindUpstream},
		{&mili.Error{Code: mili.CodePanic, Msg: "p"}, context.Background(), KindUpstream},
	}
	for _, c := range cases {
		eng.err = c.err
		_, err := ms.Stream(c.ctx, "x", p)
		var te *Error
		if !errors.As(err, &te) || te.Kind != c.want {
			t.Fatalf("err %v got %v want kind %v", c.err, err, c.want)
		}
	}

	eng.err = &mili.Error{Code: mili.CodeCancelled, Msg: "c"}
	deadlineCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err = ms.Stream(deadlineCtx, "x", p)
	var te *Error
	if !errors.As(err, &te) || te.Kind != KindTimeout {
		t.Fatalf("deadline should map timeout, got %v", err)
	}
	eng.err = &mili.Error{Code: mili.CodeCancelled, Msg: "c"}
	canceledCtx, cancel2 := context.WithCancel(context.Background())
	cancel2()
	_, err = ms.Stream(canceledCtx, "x", p)
	if !errors.As(err, &te) || te.Kind != KindCanceled {
		t.Fatalf("canceled ctx should map canceled, got %v", err)
	}
}

func TestWAVFlightSharesAndStreamCacheHit(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls int
	var mu sync.Mutex
	fake := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		select {
		case <-started:
		default:
			close(started)
			<-release
		}
		return canonicalWAV(t, []int16{1, 2}), nil
	}}
	cache := newStubCache()
	s := New(Config{
		MaxTextRunes: 100, ChunkMaxRunes: 20, ChunkBytes: 100,
		MaxConcurrency: 2, QueueTimeout: time.Second, ChunkTimeout: time.Second,
		RetryBudget: 2 * time.Second, MaxAttempts: 1, Cache: cache,
	}, fake)
	p := Params{Engine: voiceid.EngineMili, Voice: "mili-suqing", BaseVoice: "suqing", Rate: "+0%", Volume: "+0%", Pitch: "+0Hz", Format: FormatWAV}
	type result struct {
		res Result
		err error
	}
	ch := make(chan result, 2)
	go func() {
		res, err := s.Synthesize(context.Background(), "你好。", p)
		ch <- result{res, err}
	}()
	<-started
	go func() {
		res, err := s.Synthesize(context.Background(), "你好。", p)
		ch <- result{res, err}
	}()
	time.Sleep(20 * time.Millisecond)
	close(release)
	for i := 0; i < 2; i++ {
		r := <-ch
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.res.ContentType != "audio/wav" {
			t.Fatalf("content-type=%q", r.res.ContentType)
		}
		if _, err := PrepareWAV(r.res.Audio); err != nil {
			t.Fatalf("invalid shared WAV: %v", err)
		}
	}
	mu.Lock()
	gotCalls := calls
	mu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("flight should share one synthesis, calls=%d", gotCalls)
	}

	// Cache hit on stream path returns Cached full WAV and writes nothing.
	var out bytes.Buffer
	sr, err := s.SynthesizeStream(context.Background(), "你好。", p, &out)
	if err != nil {
		t.Fatal(err)
	}
	if !sr.CacheHit || sr.Cached == nil || out.Len() != 0 || sr.ContentType != "audio/wav" {
		t.Fatalf("cache hit stream result=%+v outLen=%d", sr, out.Len())
	}
	if _, err := PrepareWAV(sr.Cached); err != nil {
		t.Fatalf("invalid cached WAV: %v", err)
	}
}

func TestCorruptWAVCacheIsTreatedAsMiss(t *testing.T) {
	wav := canonicalWAV(t, []int16{1, 2})
	var calls int
	fake := &fakeStreamer{fn: func(ctx context.Context, text string, p Params) ([]byte, error) {
		calls++
		return wav, nil
	}}
	cache := newStubCache()
	cfg := Config{
		MaxTextRunes: 100, ChunkMaxRunes: 20, ChunkBytes: 100,
		MaxConcurrency: 1, QueueTimeout: time.Second, ChunkTimeout: time.Second,
		RetryBudget: 2 * time.Second, MaxAttempts: 1, CacheNamespace: "mili:test", Cache: cache,
	}
	s := New(cfg, fake)
	p := Params{Engine: voiceid.EngineMili, Voice: "mili-suqing", BaseVoice: "suqing", Rate: "+0%", Volume: "+0%", Pitch: "+0Hz", Format: FormatWAV}
	key := cacheKeyWithNamespace(p, cfg.ChunkBytes, cfg.ChunkMaxRunes, cfg.CacheNamespace, "你好。")
	cache.data[key] = []byte("corrupt-wav")
	res, err := s.Synthesize(context.Background(), "你好。", p)
	if err != nil {
		t.Fatal(err)
	}
	if res.CacheHit || calls != 1 {
		t.Fatalf("corrupt cache should be miss: hit=%v calls=%d", res.CacheHit, calls)
	}
	if _, err := PrepareWAV(res.Audio); err != nil {
		t.Fatalf("replacement WAV invalid: %v", err)
	}
}

func TestMiliStreamerRejectsDirectInvalidParams(t *testing.T) {
	eng := &fakeMiliEngine{data: canonicalWAV(t, []int16{1})}
	ms := NewMiliStreamer(eng)
	cases := []Params{
		{Engine: voiceid.EngineMili, Voice: "mili-suqing", BaseVoice: "suqing", Rate: "+0%", Format: FormatMP3},
		{Engine: voiceid.EngineMili, Voice: "mili-suqing", BaseVoice: "suqing", Rate: "+0%", Format: FormatWAV, Volume: "+10%"},
		{Engine: voiceid.EngineMili, Voice: "mili-suqing", BaseVoice: "suqing", Rate: "+0%", Format: FormatWAV, Pitch: "+10Hz"},
		{Engine: voiceid.EngineMili, Voice: "mili-suqing", BaseVoice: "suqing", Rate: "bad", Format: FormatWAV},
	}
	for _, p := range cases {
		_, err := ms.Stream(context.Background(), "x", p)
		var te *Error
		if !errors.As(err, &te) || te.Kind != KindBadRequest {
			t.Fatalf("params %+v err=%v want bad request", p, err)
		}
	}
}
