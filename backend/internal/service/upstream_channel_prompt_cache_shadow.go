package service

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

const (
	upstreamPromptCacheShadowPolicyTTL      = 5 * time.Second
	upstreamPromptCacheShadowRefreshTimeout = 250 * time.Millisecond
)

type upstreamPromptCacheShadowSnapshot struct {
	loadedAt          time.Time
	channelsByAccount map[int64]int64
}

func (v *upstreamPromptCacheShadowSnapshot) fresh() bool {
	return v != nil && time.Since(v.loadedAt) < upstreamPromptCacheShadowPolicyTTL
}

// This is independent of model pricing and gateway scheduling. An unavailable
// policy disables diagnostics only; it must never reject a user's request.
type upstreamPromptCacheShadowPolicy struct {
	snapshot  atomic.Pointer[upstreamPromptCacheShadowSnapshot]
	refreshMu sync.Mutex
}

func (p *upstreamPromptCacheShadowPolicy) invalidate() {
	// A distinct expired snapshot also fences a refresh that started from nil.
	p.snapshot.Store(&upstreamPromptCacheShadowSnapshot{})
}

// PromptCacheShadowChannelForAccount skips observation for this request unless
// a fresh snapshot already enables the account.
func (s *ChannelService) PromptCacheShadowChannelForAccount(ctx context.Context, accountID int64) int64 {
	if s == nil || accountID < 1 || s.siteReplica.Load() {
		return 0
	}
	p := &s.promptCacheShadowPolicy
	if v := p.snapshot.Load(); v.fresh() {
		return v.channelsByAccount[accountID]
	}
	if r, ok := s.repo.(UpstreamChannelPromptCacheShadowRepository); ok && p.refreshMu.TryLock() {
		// Claim the refresh before starting a goroutine so misses never queue.
		go func() {
			defer p.refreshMu.Unlock()
			p.refreshLocked(ctx, r)
		}()
	}
	return 0
}

// refreshPromptCacheShadowChannels synchronously warms a missing or expired
// policy for non-request callers. It shares the gate with background refreshes.
func (s *ChannelService) refreshPromptCacheShadowChannels(ctx context.Context) {
	if s == nil || s.siteReplica.Load() {
		return
	}
	r, ok := s.repo.(UpstreamChannelPromptCacheShadowRepository)
	if !ok {
		return
	}
	p := &s.promptCacheShadowPolicy
	p.refreshMu.Lock()
	defer p.refreshMu.Unlock()
	p.refreshLocked(ctx, r)
}

func (p *upstreamPromptCacheShadowPolicy) refreshLocked(ctx context.Context, r UpstreamChannelPromptCacheShadowRepository) {
	before := p.snapshot.Load()
	if before.fresh() {
		return
	}
	deadline := time.Now().Add(upstreamPromptCacheShadowRefreshTimeout)
	queryCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	accounts, err := r.ListPromptCacheShadowAccounts(queryCtx)
	next := &upstreamPromptCacheShadowSnapshot{loadedAt: time.Now()}
	if err == nil && !next.loadedAt.Before(deadline) {
		err = context.DeadlineExceeded
	}
	if err == nil {
		next.channelsByAccount = make(map[int64]int64, len(accounts))
		for _, a := range accounts {
			if a.AccountID > 0 && a.ChannelID > 0 {
				next.channelsByAccount[a.AccountID] = a.ChannelID
			}
		}
	}
	// Cache failures as empty snapshots for the same TTL. Invalidation discards
	// either result if the policy changed while the query was running.
	if p.snapshot.CompareAndSwap(before, next) && err != nil {
		slog.Warn("prompt cache channel policy unavailable; observation skipped", "error", err)
	}
}

// Admin writes take effect on this process immediately. Existing Redis channel
// notifications invalidate other processes; TTL also covers automatic binding
// updates and missed notifications without changing model-pricing settings.
func (s *ChannelService) InvalidatePromptCacheShadowPolicy() {
	if s == nil {
		return
	}
	s.promptCacheShadowPolicy.invalidate()
	s.notifyCacheUpdate()
}
