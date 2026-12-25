package tts

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Cache 是合成结果的持久化缓存（按 key 存整段音频字节）。
type Cache interface {
	Get(key string) ([]byte, bool)
	Put(key string, data []byte)
}

type diskCache struct {
	dir      string
	maxBytes int64
	mu       sync.Mutex
	size     int64
	seq      atomic.Uint64
}

// NewDiskCache 创建磁盘 LRU 缓存；dir 不存在时自动创建。
func NewDiskCache(dir string, maxMB int) (Cache, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	c := &diskCache{dir: dir, maxBytes: int64(maxMB) << 20}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !info.IsDir() {
			c.size += info.Size()
		}
	}
	return c, nil
}

func (c *diskCache) path(key string) string {
	return filepath.Join(c.dir, key)
}

func (c *diskCache) Get(key string) ([]byte, bool) {
	if !validCacheKey(key) {
		return nil, false
	}
	path := c.path(key)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	// 命中即刷新 mtime，使淘汰顺序按最近访问（真 LRU）
	now := time.Now()
	_ = os.Chtimes(path, now, now)
	return data, true
}

func (c *diskCache) Put(key string, data []byte) {
	if !validCacheKey(key) || len(data) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	tmp := c.path(key) + "." + strconv.FormatUint(c.seq.Add(1), 10) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	if info, err := os.Stat(c.path(key)); err == nil {
		c.size -= info.Size()
	}
	if err := os.Rename(tmp, c.path(key)); err != nil {
		_ = os.Remove(tmp)
		return
	}
	c.size += int64(len(data))
	if c.size <= c.maxBytes {
		return
	}
	c.evictLocked()
}

func (c *diskCache) evictLocked() {
	entries, err := os.ReadDir(c.dir)
	if err != nil {
		return
	}
	type item struct {
		name string
		size int64
		mod  int64
	}
	var items []item
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) == ".tmp" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		items = append(items, item{e.Name(), info.Size(), info.ModTime().UnixNano()})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mod < items[j].mod })
	for _, it := range items {
		if c.size <= c.maxBytes {
			break
		}
		if err := os.Remove(filepath.Join(c.dir, it.name)); err == nil {
			c.size -= it.size
		}
	}
}

func validCacheKey(key string) bool {
	if len(key) != 64 {
		return false
	}
	for i := 0; i < len(key); i++ {
		ch := key[i]
		if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}
