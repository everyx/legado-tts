package tts

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDiskCacheLRUEvictsLeastRecentlyUsed(t *testing.T) {
	dir := t.TempDir()
	cache, err := NewDiskCache(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	dc := cache.(*diskCache)
	dc.maxBytes = 120
	key1 := cacheKey(Params{Format: FormatMP3}, 1, 1, "a")
	key2 := cacheKey(Params{Format: FormatMP3}, 1, 1, "b")
	key3 := cacheKey(Params{Format: FormatMP3}, 1, 1, "c")
	now := time.Now()
	t1 := now.Add(-3 * time.Hour)
	t2 := now.Add(-2 * time.Hour)

	cache.Put(key1, bytes.Repeat([]byte{1}, 60))
	cache.Put(key2, bytes.Repeat([]byte{2}, 60))
	// 显式固定 mtime，避免依赖 Sleep 与文件系统时间戳粒度
	if err := os.Chtimes(filepath.Join(dir, key1), t1, t1); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, key2), t2, t2); err != nil {
		t.Fatal(err)
	}
	if _, ok := cache.Get(key1); !ok { // 命中应把 key1 的 mtime 刷新为当前时间
		t.Fatal("key1 should exist")
	}
	info, err := os.Stat(filepath.Join(dir, key1))
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().After(t2) {
		t.Fatalf("cache hit should refresh mtime, got %v (want after %v)", info.ModTime(), t2)
	}

	cache.Put(key3, bytes.Repeat([]byte{3}, 60))
	if _, ok := cache.Get(key1); !ok {
		t.Fatal("recently used key1 should survive eviction")
	}
	if _, ok := cache.Get(key2); ok {
		t.Fatal("least recently used key2 should be evicted")
	}
	if _, ok := cache.Get(key3); !ok {
		t.Fatal("new key3 should exist")
	}
}
