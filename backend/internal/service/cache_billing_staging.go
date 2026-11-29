package service

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

// Build the normal v2 event once, before publishing discounted usage. The
// database recovery worker can deliver it even if the HTTP process goes away.
// Neither this in-memory handoff nor its SQL payload retains the request body.
type preparedCacheBilling struct {
	cmd              *UsageBillingCommand
	row              *UsageLog
	params           *postUsageBillingParams
	stageUnconfirmed bool
}
type stagingCacheBillingKey struct{}

func stagingCacheBilling(ctx context.Context) *preparedCacheBilling {
	p, _ := ctx.Value(stagingCacheBillingKey{}).(*preparedCacheBilling)
	return p
}

func (s *OpenAIGatewayService) stageCacheBillingDiscount(ctx context.Context, account *Account, raw *OpenAIForwardResult, d *CacheBillingDecision) string {
	store, ok := s.usageBillingRepo.(DurableUsageBillingRepository)
	binding, has := cacheBillingPricingFromContext(ctx)
	if !ok || !has || binding.RecordMetadata == nil || binding.APIKey == nil || binding.APIKey.User == nil || s.cfg == nil || s.cfg.RunMode == config.RunModeSimple {
		return "durable_billing_unavailable"
	}
	result := *raw
	result.CacheBilling = d
	result.HeaderTimeoutRetries = binding.HeaderTimeoutRetries
	in := binding.RecordMetadata(&result)
	in.APIKey, in.User, in.Subscription, in.Account, in.Result = binding.APIKey, binding.APIKey.User, binding.Subscription, account, &result
	in.ChannelUsageFields, in.PricingAt = binding.ChannelUsageFields, binding.PricingAt
	p := new(preparedCacheBilling)
	buildCtx := context.WithValue(ctx, stagingCacheBillingKey{}, p)
	if err := s.RecordUsage(buildCtx, &in); err != nil || p.cmd == nil || p.row == nil || p.params == nil {
		return "durable_billing_unavailable"
	}
	stageCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	err := store.StageUsageBilling(stageCtx, p.cmd, p.row)
	if err != nil && !errors.Is(err, ErrUsageBillingOutcomeUnknown) {
		// No commit or a definite identity conflict. The discount has not
		// been published and cannot be recovered as a new charge.
		return "billing_stage_failed"
	}
	if err != nil {
		// The commit may already be recovering. The subsequent delivery must
		// retry exactly this ID, allocation and amount, never the raw rate.
		logger.L().Warn("cache_billing.stage_ack_unknown", zap.String("request_id", p.cmd.RequestID), zap.Int64("api_key_id", p.cmd.APIKeyID))
		p.stageUnconfirmed = true
	}
	d.prepared = p
	return ""
}

func (s *OpenAIGatewayService) settlePreparedCacheBilling(ctx context.Context, in *OpenAIRecordUsageInput, p *preparedCacheBilling) error {
	store, ok := s.usageBillingRepo.(DurableUsageBillingRepository)
	if !ok || in.APIKey == nil || in.User == nil || in.Account == nil || in.APIKey.ID != p.cmd.APIKeyID || in.User.ID != p.cmd.UserID || in.Account.ID != p.cmd.AccountID {
		return ErrUsageBillingRequestConflict
	}
	cmd, usage := *p.cmd, *p.row // the repository normalizes its input command
	settleCtx, cancel := detachedBillingContext(ctx)
	defer cancel()
	if in.Result.AuthConnectionID != "" && s.excelOAuthReauth != nil {
		s.excelOAuthReauth.recordConnectionUsage(settleCtx, cmd.AccountID, cmd.APIKeyID, in.Result.AuthConnectionID, cmd.RequestID)
	}
	if p.stageUnconfirmed {
		if err := store.StageUsageBilling(settleCtx, &cmd, &usage); err != nil {
			return err
		}
	}
	_, err := settleStagedUsageBilling(settleCtx, store, UsageBillingEventKey{RequestID: cmd.RequestID, APIKeyID: cmd.APIKeyID}, p.params, s.billingDeps())
	if err == nil {
		if timing, ok := s.usageLogRepo.(interface {
			RecordCacheBillingTiming(context.Context, *UsageLog) error
		}); ok {
			setOpenAIUsageTiming(&usage, in.Result)
			if err := timing.RecordCacheBillingTiming(settleCtx, &usage); err != nil {
				logger.L().Warn("cache_billing.timing_write_failed", zap.String("request_id", cmd.RequestID), zap.Error(err))
			}
		}
		recordDurableUsageTiming(ctx, s.usageLogRepo, &usage)
	}
	return err
}
