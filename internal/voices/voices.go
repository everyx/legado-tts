package voices

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	edge_tts "github.com/wujunwei928/edge-tts-go/edge_tts"
)

const refreshTimeout = 10 * time.Second

// Voice 是对外返回的扁平音色结构。
type Voice struct {
	ShortName          string   `json:"shortName"`
	Gender             string   `json:"gender"`
	Locale             string   `json:"locale"`
	FriendlyName       string   `json:"friendlyName"`
	ContentCategories  []string `json:"contentCategories"`
	VoicePersonalities []string `json:"voicePersonalities"`
}

// Fetcher 拉取全部音色，便于测试替换。
type Fetcher func(ctx context.Context) ([]Voice, error)

// Service 缓存音色表：24h TTL、single-flight 刷新、过期先用旧值后台刷新、无缓存时阻塞等待最多 10s。
type Service struct {
	fetch Fetcher
	ttl   time.Duration
	now   func() time.Time

	mu         sync.Mutex
	data       []Voice
	index      map[string]struct{}
	fetchedAt  time.Time
	refreshing bool
	done       chan struct{}
	lastErr    error
}

// New 创建音色服务。
func New(fetch Fetcher, ttl time.Duration) *Service {
	return &Service{fetch: fetch, ttl: ttl, now: time.Now}
}

// NewEdgeFetcher 返回使用 edge-tts-go 的音色拉取函数。
func NewEdgeFetcher(proxy string) Fetcher {
	return func(ctx context.Context) ([]Voice, error) {
		list, err := edge_tts.ListVoicesContext(ctx, proxy)
		if err != nil {
			return nil, err
		}
		out := make([]Voice, 0, len(list))
		for _, v := range list {
			out = append(out, Voice{
				ShortName:          v.ShortName,
				Gender:             v.Gender,
				Locale:             v.Locale,
				FriendlyName:       v.FriendlyName,
				ContentCategories:  v.VoiceTag.ContentCategories,
				VoicePersonalities: v.VoiceTag.VoicePersonalities,
			})
		}
		return out, nil
	}
}

// SetClock 仅供测试注入时间。
func (s *Service) SetClock(now func() time.Time) { s.now = now }

// List 返回音色表。有旧值时立即返回（过期则后台刷新）；无值则等待刷新，最长受 ctx 约束。
func (s *Service) List(ctx context.Context) ([]Voice, error) {
	s.mu.Lock()
	if s.data != nil {
		if s.now().Sub(s.fetchedAt) > s.ttl && !s.refreshing {
			s.startRefreshLocked()
		}
		out := s.data
		s.mu.Unlock()
		return out, nil
	}
	done := s.startRefreshLocked()
	s.mu.Unlock()

	select {
	case <-done:
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.data != nil {
			return s.data, nil
		}
		if s.lastErr != nil {
			return nil, s.lastErr
		}
		return nil, errors.New("voices unavailable")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Check 在已有缓存时判断音色是否存在；无缓存（或缓存为空）时 known=false 表示无法判断。
func (s *Service) Check(name string) (known, exists bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.index == nil {
		return false, false
	}
	_, ok := s.index[name]
	return true, ok
}

// Cached 报告是否已有音色缓存（含过期）。
func (s *Service) Cached() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data != nil
}

func (s *Service) startRefreshLocked() chan struct{} {
	if s.refreshing {
		return s.done
	}
	s.refreshing = true
	done := make(chan struct{})
	s.done = done
	go s.refresh(done)
	return done
}

func (s *Service) refresh(done chan struct{}) {
	ctx, cancel := context.WithTimeout(context.Background(), refreshTimeout)
	defer cancel()
	list, err := s.fetch(ctx)

	s.mu.Lock()
	if err == nil && len(list) > 0 {
		idx := make(map[string]struct{}, len(list))
		for _, v := range list {
			idx[v.ShortName] = struct{}{}
		}
		s.data = list
		s.index = idx
		s.fetchedAt = s.now()
		s.lastErr = nil
	} else {
		if err == nil {
			err = errors.New("empty voice list")
		}
		s.lastErr = err
	}
	s.refreshing = false
	s.mu.Unlock()
	close(done)
}

// Filter 按 locale 精确匹配（忽略大小写）与关键词模糊匹配过滤音色。
func Filter(list []Voice, locale, q string) []Voice {
	qLower := strings.ToLower(strings.TrimSpace(q))
	out := make([]Voice, 0, len(list))
	for _, v := range list {
		if locale != "" && !strings.EqualFold(v.Locale, locale) {
			continue
		}
		if qLower != "" {
			if !strings.Contains(strings.ToLower(v.ShortName), qLower) &&
				!strings.Contains(strings.ToLower(v.FriendlyName), qLower) &&
				!strings.Contains(strings.ToLower(v.Locale), qLower) {
				continue
			}
		}
		out = append(out, v)
	}
	return out
}
