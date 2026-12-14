package service

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	upstreamPromptCacheShadowPolicyTTL      = 5 * time.Second
	upstreamPromptCacheShadowRefreshTimeout = 250 * time.Millisecond
)

type upstreamPromptCacheShadowSnapshot struct {
	loadedAt time.Time
	accounts map[int64]UpstreamChannelPromptCacheShadowAccount
}

func (v *upstreamPromptCacheShadowSnapshot) fresh() bool {
	return v != nil && time.Since(v.loadedAt) < upstreamPromptCacheShadowPolicyTTL
}

// An unavailable policy falls back to upstream usage and skips observation.
type upstreamPromptCacheShadowPolicy struct {
	snapshot  atomic.Pointer[upstreamPromptCacheShadowSnapshot]
	refreshMu sync.Mutex
}

func (p *upstreamPromptCacheShadowPolicy) invalidate() {
	// A distinct expired snapshot also fences a refresh that started from nil.
	p.snapshot.Store(&upstreamPromptCacheShadowSnapshot{})
}

// PromptCacheBillingSupported reports whether this node can resolve local
// upstream channel policies. Replicas forward eligible requests to the primary.
func (s *ChannelService) PromptCacheBillingSupported() bool {
	if s == nil || s.siteReplica.Load() {
		return false
	}
	_, ok := s.repo.(UpstreamChannelPromptCacheShadowRepository)
	return ok
}

// PromptCachePolicyForAccount snapshots the selected upstream attempt's policy.
// max_cache requires prediction even when observe is false. A missing or expired
// snapshot returns the upstream default immediately while one refresh runs.
func (s *ChannelService) PromptCachePolicyForAccount(ctx context.Context, accountID int64) (channelID int64, observe bool, mode string, revision int64) {
	a := s.promptCacheAccount(ctx, accountID)
	return a.ChannelID, a.Observe, a.Mode, a.Revision
}

// Use the inbound User-Agent before upstream identity rewrites. Only billing
// changes for excluded clients. Observation is an independent channel setting.
func (s *ChannelService) promptCachePolicyForRequest(ctx context.Context, c *gin.Context, accountID int64) (channelID int64, observe bool, mode string, revision int64) {
	a := s.promptCacheAccount(ctx, accountID)
	if a.Mode == PromptCacheBillingModeMaxCache {
		var ua string
		if c != nil && c.Request != nil {
			ua = c.Request.UserAgent()
		}
		if !a.ClientPolicy.allowsMax(ua) {
			a.Mode = PromptCacheBillingModeUpstream
		}
	}
	return a.ChannelID, a.Observe, a.Mode, a.Revision
}

func (s *ChannelService) promptCacheAccount(ctx context.Context, accountID int64) UpstreamChannelPromptCacheShadowAccount {
	fallback := UpstreamChannelPromptCacheShadowAccount{Mode: PromptCacheBillingModeUpstream}
	if s == nil || accountID < 1 || s.siteReplica.Load() {
		return fallback
	}
	p := &s.promptCacheShadowPolicy
	if v := p.snapshot.Load(); v.fresh() {
		if a, ok := v.accounts[accountID]; ok {
			return a
		}
		return fallback
	}
	if r, ok := s.repo.(UpstreamChannelPromptCacheShadowRepository); ok && p.refreshMu.TryLock() {
		// Claim the refresh before starting a goroutine so misses never queue.
		go func() {
			defer p.refreshMu.Unlock()
			p.refreshLocked(ctx, r)
		}()
	}
	return fallback
}

// PromptCacheShadowChannelForAccount serves callers that only log observations.
func (s *ChannelService) PromptCacheShadowChannelForAccount(ctx context.Context, accountID int64) int64 {
	id, observe, _, _ := s.PromptCachePolicyForAccount(ctx, accountID)
	if observe {
		return id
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
		next.accounts = make(map[int64]UpstreamChannelPromptCacheShadowAccount, len(accounts))
		for _, a := range accounts {
			if a.AccountID <= 0 || a.ChannelID <= 0 {
				continue
			}
			if a.Mode == "" && a.Revision == 0 {
				// Legacy observation loaders supplied only the two IDs.
				a.Observe = true
				a.Mode = PromptCacheBillingModeUpstream
			} else if !validPromptCacheBillingMode(a.Mode) || a.Revision < 1 {
				continue
			}
			next.accounts[a.AccountID] = a
		}
	}
	// Cache failures as empty snapshots for the same TTL. Invalidation discards
	// either result if the policy changed while the query was running.
	if p.snapshot.CompareAndSwap(before, next) && err != nil {
		slog.Warn("prompt cache channel policy unavailable; using upstream usage", "error", err)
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
