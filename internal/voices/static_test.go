package voices

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestStaticVoicesSurviveEdgeFailureAndRetrySoon(t *testing.T) {
	static := []Voice{{ShortName: "mili-suqing", Locale: "zh-CN", Gender: "Female"}}
	var calls atomic.Int32
	fail := true
	fetch := func(ctx context.Context) ([]Voice, error) {
		n := calls.Add(1)
		if fail || n == 1 {
			return nil, errors.New("edge down")
		}
		return []Voice{{ShortName: "edge-zh-CN-YunxiNeural", Locale: "zh-CN", Gender: "Male"}}, nil
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var clockNanos atomic.Int64
	clockNanos.Store(now.UnixNano())
	clock := func() time.Time { return time.Unix(0, clockNanos.Load()).UTC() }

	s := NewWithStatic(fetch, 24*time.Hour, static)
	s.SetClock(clock)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	list, err := s.List(ctx)
	if err != nil || len(list) != 1 || list[0].ShortName != "mili-suqing" {
		t.Fatalf("static fallback list=%+v err=%v", list, err)
	}
	if !s.Cached() {
		t.Fatal("static fallback should mark cached")
	}
	if known, exists := s.Check("mili-suqing"); !known || !exists {
		t.Fatalf("static voice check known=%v exists=%v", known, exists)
	}
	if known, exists := s.Check("edge-zh-CN-YunxiNeural"); known || exists {
		t.Fatalf("edge voice must stay unknown in static-only mode: known=%v exists=%v", known, exists)
	}

	// 30s 内不重试；超过 min(ttl, 30s) 后下一次 List 应触发后台刷新。
	clockNanos.Store(clockNanos.Load() + int64(29*time.Second))
	if _, err := s.List(ctx); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("should not retry before staticRetryTTL, calls=%d", calls.Load())
	}
	clockNanos.Store(clockNanos.Load() + int64(2*time.Second))
	fail = false
	if _, err := s.List(ctx); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if calls.Load() >= 2 {
			if known, exists := s.Check("edge-zh-CN-YunxiNeural"); known && exists {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if calls.Load() < 2 {
		t.Fatalf("static fallback did not retry edge after 30s, calls=%d", calls.Load())
	}
	if known, exists := s.Check("edge-zh-CN-YunxiNeural"); !known || !exists {
		t.Fatalf("edge voice missing after recovery: known=%v exists=%v", known, exists)
	}
	if known, exists := s.Check("mili-suqing"); !known || !exists {
		t.Fatalf("static voice missing after merge: known=%v exists=%v", known, exists)
	}
	if known, exists := s.Check("edge-zh-CN-Ghost"); !known || exists {
		t.Fatalf("after full edge fetch unknown should be known-not-exists: known=%v exists=%v", known, exists)
	}
}

func TestStaticVoicesMergedWithEdgeSuccess(t *testing.T) {
	static := []Voice{
		{ShortName: "mili-suqing", Locale: "zh-CN"},
		{ShortName: "edge-zh-CN-YunxiNeural", Locale: "zh-CN", FriendlyName: "static-should-not-win"},
	}
	fetch := func(ctx context.Context) ([]Voice, error) {
		return []Voice{{ShortName: "edge-zh-CN-YunxiNeural", Locale: "zh-CN", FriendlyName: "edge-wins"}}, nil
	}
	s := NewWithStatic(fetch, time.Hour, static)
	list, err := s.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 {
		t.Fatalf("merged list=%+v", list)
	}
	if list[0].ShortName != "edge-zh-CN-YunxiNeural" || list[0].FriendlyName != "edge-wins" {
		t.Fatalf("edge voice should win duplicate: %+v", list[0])
	}
	if list[1].ShortName != "mili-suqing" {
		t.Fatalf("static voice missing: %+v", list[1])
	}
}
