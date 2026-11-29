package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
)

var ErrUsageBillingOutcomeUnknown = errors.New("usage billing outcome is unknown; durable state must be checked")
var ErrUsageBillingEventVersion = errors.New("unsupported usage billing event version")

const (
	UsageBillingEventLegacy = 1
	UsageBillingEventCache  = 2
)

type UsageBillingEventKey struct {
	RequestID string
	APIKeyID  int64
}

// The delivery snapshot contains only billing metadata, never relation objects
// (which may contain API keys, account credentials or customer profile data).
type UsageBillingEvent struct {
	Version int                 `json:"version"`
	Command UsageBillingCommand `json:"command"`
	Usage   UsageLog            `json:"usage"`
}

// The decision is serialized once in the journal. A plain UsageLog never
// exposes this evidence through an incidental JSON response.
type billingEventWire struct {
	Version int                 `json:"version"`
	Command UsageBillingCommand `json:"command"`
	Usage   struct {
		UsageLog
		CacheBilling json.RawMessage `json:"cache_billing,omitempty"`
	} `json:"usage"`
}

func (e UsageBillingEvent) MarshalJSON() ([]byte, error) {
	wire := billingEventWire{Version: e.Version, Command: e.Command}
	wire.Usage.UsageLog = e.Usage
	decision, err := e.Usage.MarshalCacheBilling()
	if err != nil {
		return nil, err
	}
	wire.Usage.CacheBilling = decision
	return json.Marshal(wire)
}

func (e *UsageBillingEvent) UnmarshalJSON(raw []byte) error {
	var wire billingEventWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	if !bytes.Equal(wire.Usage.CacheBilling, []byte("null")) {
		if err := wire.Usage.UnmarshalCacheBilling(wire.Usage.CacheBilling); err != nil {
			return err
		}
	}
	*e = UsageBillingEvent{Version: wire.Version, Command: wire.Command, Usage: wire.Usage.UsageLog}
	return nil
}

// ValidateVersion checks the persisted financial identity before replay. An old
// reader already rejects version 2, so cannot apply the quote as a legacy event.
func (e *UsageBillingEvent) ValidateVersion() error {
	switch e.Version {
	case UsageBillingEventLegacy:
		if e.Usage.CacheBilling != nil {
			return ErrUsageBillingEventVersion
		}
	case UsageBillingEventCache:
		if e.Usage.CacheBilling == nil {
			return ErrUsageBillingEventVersion
		}
		want, err := e.Command.cacheBillingFingerprint(&e.Usage)
		if err != nil {
			return err
		}
		if want != e.Command.RequestFingerprint {
			return ErrUsageBillingRequestConflict
		}
	default:
		return ErrUsageBillingEventVersion
	}
	return nil
}

type UsageBillingRecovery struct {
	Event      UsageBillingEvent
	Result     UsageBillingApplyResult
	NeedsCache bool
}

// Stage is a separate durable boundary before monetary execution. A crash after
// it commits can be recovered without the handler closure or another model call.
type DurableUsageBillingRepository interface {
	StageUsageBilling(context.Context, *UsageBillingCommand, *UsageLog) error
	ApplyStagedUsageBilling(context.Context, UsageBillingEventKey) (*UsageBillingRecovery, error)
	PendingUsageBilling(context.Context, int) ([]UsageBillingEventKey, error)
	AcknowledgeUsageBillingCache(context.Context, UsageBillingEventKey) error
}

func (s *GatewayService) DurableUsageBillingEnabled() bool {
	if s == nil {
		return false
	}
	_, ok := s.usageBillingRepo.(DurableUsageBillingRepository)
	return ok
}

func (s *OpenAIGatewayService) DurableUsageBillingEnabled() bool {
	if s == nil || s.regionalMetering != nil {
		return false
	}
	_, ok := s.usageBillingRepo.(DurableUsageBillingRepository)
	return ok
}

// Invalidations can safely be repeated after a crash. Never replay a Redis
// monetary delta when the caller cannot know whether it was applied previously.
func invalidateDurableUsageBilling(ctx context.Context, recovered *UsageBillingRecovery, cache *BillingCacheService, auth APIKeyAuthCacheInvalidator) error {
	if recovered == nil || !recovered.NeedsCache {
		return nil
	}
	e := &recovered.Event
	var err error
	if cache != nil {
		if e.Command.BalanceCost > 0 {
			err = errors.Join(err, cache.InvalidateUserBalance(ctx, e.Command.UserID))
		}
		if e.Command.SubscriptionCost > 0 && e.Usage.GroupID != nil {
			err = errors.Join(err, cache.InvalidateSubscription(ctx, e.Command.UserID, *e.Usage.GroupID))
		}
		if e.Command.APIKeyRateLimitCost > 0 {
			err = errors.Join(err, cache.InvalidateAPIKeyRateLimit(ctx, e.Command.APIKeyID))
		}
		if e.Command.PlatformQuotaCost > 0 {
			err = errors.Join(err, cache.InvalidateDurablePlatformQuota(ctx, e.Command.UserID, e.Command.PlatformQuotaPlatform))
		}
	}
	if recovered.Result.APIKeyQuotaExhausted {
		checked, ok := auth.(interface {
			InvalidateAuthCacheByUserIDChecked(context.Context, int64) error
		})
		if !ok {
			err = errors.Join(err, errors.New("checked auth cache invalidation unavailable; receipt remains pending"))
		} else {
			err = errors.Join(err, checked.InvalidateAuthCacheByUserIDChecked(ctx, e.Command.UserID))
		}
	}
	return err
}

func applyDurableUsageBilling(ctx context.Context, repo DurableUsageBillingRepository, cmd *UsageBillingCommand, usage *UsageLog, p *postUsageBillingParams, deps *billingDeps) (bool, error) {
	if err := repo.StageUsageBilling(ctx, cmd, usage); err != nil {
		return false, err
	}
	key := UsageBillingEventKey{RequestID: cmd.RequestID, APIKeyID: cmd.APIKeyID}
	return settleStagedUsageBilling(ctx, repo, key, p, deps)
}

func settleStagedUsageBilling(ctx context.Context, repo DurableUsageBillingRepository, key UsageBillingEventKey, p *postUsageBillingParams, deps *billingDeps) (bool, error) {
	recovered, err := repo.ApplyStagedUsageBilling(ctx, key)
	if err != nil {
		return false, err
	}
	auth, _ := p.APIKeyService.(APIKeyAuthCacheInvalidator)
	if err := invalidateDurableUsageBilling(ctx, recovered, deps.billingCacheService, auth); err != nil {
		// The committed canonical usage is already authoritative. Cache work
		// stays pending for the recovery worker; never call legacy billing.
		deferUsageBillingCache(repo, ctx, key)
		return false, err
	}
	if recovered != nil && recovered.NeedsCache {
		if err := repo.AcknowledgeUsageBillingCache(ctx, key); err != nil {
			return false, err
		}
	}
	if deps.deferredService != nil && p.Account != nil {
		deps.deferredService.ScheduleLastUsedUpdate(p.Account.ID)
	}
	if recovered != nil && recovered.Result.Applied && !p.SimpleModeKeyRateLimitOnly {
		go notifyBalanceLow(p, deps, &recovered.Result)
		go notifyAccountQuota(p, deps, &recovered.Result)
	}
	return recovered != nil && recovered.Result.Applied, nil
}

// This provider deliberately shares the pool's shutdown/join boundary. It does
// not start financial work merely by constructing a repository in a test/tool.
func ProvideUsageRecordWorkerPool(cfg *config.Config, billing UsageBillingRepository, cache *BillingCacheService, auth APIKeyAuthCacheInvalidator) *UsageRecordWorkerPool {
	p := NewUsageRecordWorkerPool(cfg)
	repo, ok := billing.(DurableUsageBillingRepository)
	if !ok {
		return p
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.billingRecoveryCancel = cancel
	p.lifecycleWg.Add(1)
	go func() {
		defer p.lifecycleWg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			cycle, stop := context.WithTimeout(ctx, 5*time.Second)
			if err := recoverUsageBillingBatch(cycle, repo, cache, auth); err != nil && ctx.Err() == nil {
				logger.LegacyPrintf("usage_billing.recovery", "durable billing cycle incomplete: %v", err)
			}
			stop()
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	return p
}

func recoverUsageBillingBatch(ctx context.Context, repo DurableUsageBillingRepository, cache *BillingCacheService, auth APIKeyAuthCacheInvalidator) error {
	keys, err := repo.PendingUsageBilling(ctx, 64)
	if err != nil {
		return err
	}
	var failures error
	for _, key := range keys {
		if ctx.Err() != nil {
			return errors.Join(failures, ctx.Err())
		}
		r, err := repo.ApplyStagedUsageBilling(ctx, key)
		if err == nil {
			err = invalidateDurableUsageBilling(ctx, r, cache, auth)
		}
		if err == nil && r != nil && r.NeedsCache {
			err = repo.AcknowledgeUsageBillingCache(ctx, key)
		}
		if err != nil && r != nil && r.NeedsCache {
			deferUsageBillingCache(repo, ctx, key)
		}
		failures = errors.Join(failures, err)
	}
	return failures
}

func deferUsageBillingCache(repo DurableUsageBillingRepository, parent context.Context, key UsageBillingEventKey) {
	if retry, ok := repo.(interface {
		DeferUsageBillingCache(context.Context, UsageBillingEventKey) error
	}); ok {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), time.Second)
		defer cancel()
		_ = retry.DeferUsageBillingCache(ctx, key)
	}
}
