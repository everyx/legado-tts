package voices

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	edge_tts "github.com/wujunwei928/edge-tts-go/edge_tts"
)

func TestListCachesAndRefreshes(t *testing.T) {
	var calls atomic.Int32
	var clockNanos atomic.Int64
	clockNanos.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	var current func() time.Time = func() time.Time { return time.Unix(0, clockNanos.Load()).UTC() }

	fetch := func(ctx context.Context) ([]Voice, error) {
		n := calls.Add(1)
		if n == 1 {
			return []Voice{{ShortName: "edge-zh-CN-YunxiNeural", Locale: "zh-CN"}}, nil
		}
		return []Voice{
			{ShortName: "edge-zh-CN-YunxiNeural", Locale: "zh-CN"},
			{ShortName: "edge-zh-CN-XiaoyiNeural", Locale: "zh-CN"},
		}, nil
	}
	s := New(fetch, time.Hour)
	s.SetClock(current)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	list, err := s.List(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("first list: %v len=%d", err, len(list))
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 fetch, got %d", calls.Load())
	}
	if _, exists := s.Check("edge-zh-CN-YunxiNeural"); !exists {
		t.Fatal("voice should exist")
	}
	if known, exists := s.Check("edge-zh-CN-XiaoyiNeural"); !known || exists {
		t.Fatalf("Xiaoyi should be not exist yet: %v %v", known, exists)
	}

	// 未过期：直接用缓存
	if _, err := s.List(ctx); err != nil || calls.Load() != 1 {
		t.Fatalf("fresh cache should not refetch, calls=%d err=%v", calls.Load(), err)
	}

	// 过期：先返回旧数据，同时后台刷新
	clockNanos.Store(clockNanos.Load() + int64(2*time.Hour))
	list, err = s.List(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("stale list should be served immediately: %v len=%d", err, len(list))
	}
	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// 等待刷新完成
	for time.Now().Before(deadline) {
		if known, exists := s.Check("edge-zh-CN-XiaoyiNeural"); known && exists {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if known, exists := s.Check("edge-zh-CN-XiaoyiNeural"); !known || !exists {
		t.Fatalf("refreshed voice missing: known=%v exists=%v", known, exists)
	}
}

func TestListNoCacheErrorAndRetry(t *testing.T) {
	var calls atomic.Int32
	fetch := func(ctx context.Context) ([]Voice, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("network down")
		}
		return []Voice{{ShortName: "edge-zh-CN-YunxiNeural"}}, nil
	}
	s := New(fetch, time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := s.List(ctx); err == nil {
		t.Fatal("expected error on first fetch failure")
	}
	if s.Cached() {
		t.Fatal("failed fetch must not mark cached")
	}
	list, err := s.List(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("retry should succeed: %v len=%d", err, len(list))
	}
}

func TestListRefreshFailureKeepsOld(t *testing.T) {
	var calls atomic.Int32
	var clockNanos atomic.Int64
	now := func() time.Time { return time.Unix(0, clockNanos.Load()).UTC() }
	fetch := func(ctx context.Context) ([]Voice, error) {
		if calls.Add(1) == 1 {
			return []Voice{{ShortName: "edge-zh-CN-YunxiNeural"}}, nil
		}
		return nil, errors.New("down")
	}
	s := New(fetch, time.Hour)
	s.SetClock(now)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := s.List(ctx); err != nil {
		t.Fatal(err)
	}
	clockNanos.Store(clockNanos.Load() + int64(2*time.Hour))
	if _, err := s.List(ctx); err != nil {
		t.Fatalf("stale served despite failing refresh: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if !s.Cached() {
		t.Fatal("cache lost after failed refresh")
	}
	if _, exists := s.Check("edge-zh-CN-YunxiNeural"); !exists {
		t.Fatal("old voice missing after failed refresh")
	}
}

func TestListWaitsForInFlightRefresh(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	fetch := func(ctx context.Context) ([]Voice, error) {
		close(started)
		<-release
		return []Voice{{ShortName: "edge-zh-CN-YunxiNeural"}}, nil
	}
	s := New(fetch, time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	result := make(chan []Voice, 1)
	go func() {
		l, _ := s.List(ctx)
		result <- l
	}()
	<-started
	// 第二个调用者不应触发第二次 fetch，而是等待同一次刷新
	second := make(chan []Voice, 1)
	go func() {
		l, err := s.List(ctx)
		if err != nil {
			l = nil
		}
		second <- l
	}()
	time.Sleep(20 * time.Millisecond)
	close(release)
	if l := <-result; len(l) != 1 {
		t.Fatalf("first list failed: %v", l)
	}
	if l := <-second; len(l) != 1 {
		t.Fatalf("second list failed: %v", l)
	}
}

func TestFilter(t *testing.T) {
	list := []Voice{
		{ShortName: "edge-zh-CN-YunxiNeural", Locale: "zh-CN", FriendlyName: "Yunxi"},
		{ShortName: "edge-zh-CN-XiaoyiNeural", Locale: "zh-CN", FriendlyName: "Xiaoyi"},
		{ShortName: "edge-en-US-EmmaMultilingualNeural", Locale: "en-US", FriendlyName: "Emma"},
	}
	if got := Filter(list, "zh-cn", ""); len(got) != 2 {
		t.Fatalf("locale filter got %d", len(got))
	}
	if got := Filter(list, "", "xiaoyi"); len(got) != 1 || got[0].ShortName != "edge-zh-CN-XiaoyiNeural" {
		t.Fatalf("q filter got %v", got)
	}
	if got := Filter(list, "zh-CN", "neural"); len(got) != 2 {
		t.Fatalf("q filter on shortName got %d", len(got))
	}
	if got := Filter(list, "", "en-"); len(got) != 1 {
		t.Fatalf("q filter on locale got %v", got)
	}
}

func TestEdgeVoiceGetsPrefix(t *testing.T) {
	got := edgeVoice(edge_tts.Voice{
		ShortName:    "zh-CN-XiaoyiNeural",
		Gender:       "Female",
		Locale:       "zh-CN",
		FriendlyName: "Xiaoyi",
		VoiceTag: edge_tts.VoiceTag{
			ContentCategories:  []string{"General"},
			VoicePersonalities: []string{"Friendly"},
		},
	})
	if got.ShortName != "edge-zh-CN-XiaoyiNeural" {
		t.Fatalf("ShortName=%q", got.ShortName)
	}
	if got.FriendlyName != "Xiaoyi" || got.Locale != "zh-CN" || got.Gender != "Female" {
		t.Fatalf("voice=%+v", got)
	}
	if len(got.ContentCategories) != 1 || len(got.VoicePersonalities) != 1 {
		t.Fatalf("tags=%+v", got)
	}
}
