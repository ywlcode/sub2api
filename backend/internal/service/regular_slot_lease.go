package service

import (
	"context"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
)

// Regular slots use the shared Redis TTL, independent of the API-key lease.
// The regional authority and Live handoffs have their own lifecycles.
type regularSlotCache interface {
	RegularSlotRefreshInterval() time.Duration
	RefreshRegularSlot(ctx context.Context, accountID, userID int64, platform, requestID string) (bool, error)
}

// A slot may have been acquired using a short-lived queue context. Ownership
// lasts until ReleaseFunc, not the end of that wait. No goroutine or Redis
// work for short requests: only the timer fires for a long-running generation.
func (s *ConcurrencyService) keepRegularSlot(accountID, userID int64, platform, requestID string, release func()) func() {
	cache, ok := s.cache.(regularSlotCache)
	if !ok || cache.RegularSlotRefreshInterval() <= 0 {
		return sync.OnceFunc(release)
	}
	interval := cache.RegularSlotRefreshInterval()
	var mu sync.Mutex
	var stopped bool
	var timer *time.Timer
	var refresh func()
	refresh = func() {
		mu.Lock()
		if stopped {
			mu.Unlock()
			return
		}
		mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), min(2*time.Second, interval))
		exists, err := cache.RefreshRegularSlot(ctx, accountID, userID, platform, requestID)
		cancel()
		if err != nil {
			logger.LegacyPrintf("service.concurrency", "Warning: regular slot renewal failed: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if !stopped && (err != nil || exists) {
			timer = time.AfterFunc(interval, refresh)
		}
	}
	mu.Lock()
	timer = time.AfterFunc(interval, refresh)
	mu.Unlock()
	return sync.OnceFunc(func() {
		mu.Lock()
		stopped = true
		timer.Stop()
		mu.Unlock()
		// The Redis script never recreates an expired, transferred or removed
		// member, even if an already-running heartbeat arrives after this release.
		release()
	})
}
