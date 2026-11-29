//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type cacheBillingStageJournal struct {
	cachePricingJournal
	firstError         error
	stages, deliveries int
}

type cacheBillingCommitGateStageRepo struct {
	cacheBillingStageJournal
	entered chan struct{}
	release chan struct{}
	result  chan error
	started bool
}

func (r *cacheBillingCommitGateStageRepo) StageUsageBilling(ctx context.Context, cmd *UsageBillingCommand, u *UsageLog) error {
	if r.started {
		return r.cacheBillingStageJournal.StageUsageBilling(ctx, cmd, u)
	}
	r.started = true
	if r.release == nil {
		close(r.entered)
		<-ctx.Done()
		err := BeginUsageBillingCommit(ctx)
		r.result <- err
		return err
	}
	if err := BeginUsageBillingCommit(ctx); err != nil {
		r.result <- err
		return err
	}
	close(r.entered)
	<-r.release
	err := r.cacheBillingStageJournal.StageUsageBilling(ctx, cmd, u)
	r.result <- err
	return err
}

func (j *cacheBillingStageJournal) StageUsageBilling(ctx context.Context, cmd *UsageBillingCommand, u *UsageLog) error {
	j.stages++
	if j.stages == 1 && j.firstError != nil && !errors.Is(j.firstError, ErrUsageBillingOutcomeUnknown) {
		return j.firstError
	}
	if j.stages > 1 && (j.event.Command.RequestID != cmd.RequestID || j.event.Command.RequestFingerprint != cmd.RequestFingerprint) {
		return ErrUsageBillingRequestConflict
	}
	if err := j.cachePricingJournal.StageUsageBilling(ctx, cmd, u); err != nil {
		return err
	}
	if j.stages == 1 {
		return j.firstError
	}
	return nil
}

func (j *cacheBillingStageJournal) ApplyStagedUsageBilling(ctx context.Context, key UsageBillingEventKey) (*UsageBillingRecovery, error) {
	j.deliveries++
	return j.cachePricingJournal.ApplyStagedUsageBilling(ctx, key)
}

type cacheBillingFinalTiming struct {
	*openAIRecordUsageLogRepoStub
	row *UsageLog
}

func (r *cacheBillingFinalTiming) RecordCacheBillingTiming(_ context.Context, row *UsageLog) error {
	r.row = row
	return nil
}

func TestCacheBillingStageBeforeProjection(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failure    error
		wantStages int
	}{
		{"confirmed", nil, 1},
		{"lost_commit_reply", ErrUsageBillingOutcomeUnknown, 2},
		{"definite_rollback", errors.New("database unavailable"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCachePricingFixture(t)
			j := &cacheBillingStageJournal{firstError: tc.failure}
			f.svc.usageBillingRepo = j
			timing := &cacheBillingFinalTiming{openAIRecordUsageLogRepoStub: f.logs}
			f.svc.usageLogRepo = timing
			f.bind.RecordMetadata = func(*OpenAIForwardResult) OpenAIRecordUsageInput { return *f.in }
			require.Empty(t, f.freeze())
			ctx := WithCacheBillingPricing(context.Background(), f.bind)
			reason := f.svc.stageCacheBillingDiscount(ctx, f.in.Account, f.in.Result, f.d)
			require.Zero(t, j.deliveries, "no charge before a durable decision is staged")
			if tc.name == "definite_rollback" {
				require.Equal(t, "billing_stage_failed", reason)
				require.Nil(t, f.d.prepared)
				require.Empty(t, j.event.Command.RequestID)
				return
			}
			require.Empty(t, reason)
			require.NotNil(t, f.d.prepared)
			require.Nil(t, j.event.Usage.DurationMs, "the final timer is still running")
			require.Equal(t, f.d.Effective.CacheReadInputTokens, j.event.Usage.CacheReadTokens)
			require.Equal(t, f.d.Upstream.CacheReadInputTokens, j.event.Usage.CacheBilling.Upstream.CacheReadInputTokens)
			expected := j.event.Command
			require.NotEmpty(t, expected.RequestFingerprint)
			require.Positive(t, expected.BalanceCost)

			// The handler completes later. The original quote and ID must survive
			// a price change, request cancellation, and a missing stage ACK.
			f.in.Result.CacheBilling, f.in.Result.RequestID = f.d, "late-provider-id"
			f.svc.resolver, f.svc.billingService = nil, nil
			f.in.Result.Duration, f.in.Result.QueueWait, f.in.Result.QueueWaitMeasured = time.Second, 8*time.Millisecond, true
			first := 15
			f.in.Result.FirstTokenMs = &first
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			require.NoError(t, f.svc.RecordUsage(canceled, f.in))
			require.Equal(t, tc.wantStages, j.stages)
			require.Equal(t, 1, j.deliveries)
			require.Equal(t, expected, j.event.Command)
			require.Equal(t, expected.RequestID, timing.row.RequestID)
			require.Equal(t, 1000, *timing.row.DurationMs)
			require.Equal(t, 15, *timing.row.FirstTokenMs)
			require.Equal(t, 8, *timing.row.QueueWaitMs)

			other := *f.in
			other.User = &User{ID: f.in.User.ID + 1}
			require.ErrorIs(t, f.svc.RecordUsage(context.Background(), &other), ErrUsageBillingRequestConflict)
			require.Equal(t, 1, j.deliveries)
		})
	}
}

func TestCacheBillingStageTimeoutCannotCommitAfterRawFallback(t *testing.T) {
	f := newCachePricingFixture(t)
	repo := &cacheBillingCommitGateStageRepo{entered: make(chan struct{}), result: make(chan error, 1)}
	f.svc.usageBillingRepo = repo
	f.bind.RecordMetadata = func(*OpenAIForwardResult) OpenAIRecordUsageInput { return *f.in }
	require.Empty(t, f.freeze())
	pricing := WithCacheBillingPricing(context.Background(), f.bind)
	ctx, cancel := context.WithCancel(pricing)
	started := time.Now()
	finished := make(chan string, 1)
	go func() { finished <- f.svc.stageCacheBillingDiscount(ctx, f.in.Account, f.in.Result, f.d) }()
	select {
	case <-repo.entered:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("stage worker did not start")
	}
	cancel()
	reason := <-finished
	require.Equal(t, cacheBillingTimeoutReason, reason)
	require.Less(t, time.Since(started), 500*time.Millisecond)
	require.Nil(t, f.d.prepared)
	select {
	case err := <-repo.result:
		require.ErrorIs(t, err, ErrUsageBillingCommitAbandoned)
	case <-time.After(time.Second):
		t.Fatal("stage worker did not reach the commit gate")
	}
}

func TestCacheBillingStageTimeoutAfterCommitStartKeepsSameDiscountEvent(t *testing.T) {
	f := newCachePricingFixture(t)
	repo := &cacheBillingCommitGateStageRepo{entered: make(chan struct{}), release: make(chan struct{}), result: make(chan error, 1)}
	f.svc.usageBillingRepo = repo
	f.bind.RecordMetadata = func(*OpenAIForwardResult) OpenAIRecordUsageInput { return *f.in }
	require.Empty(t, f.freeze())
	pricing := WithCacheBillingPricing(context.Background(), f.bind)
	ctx, cancel := context.WithCancel(pricing)
	started := time.Now()
	finished := make(chan string, 1)
	go func() { finished <- f.svc.stageCacheBillingDiscount(ctx, f.in.Account, f.in.Result, f.d) }()
	select {
	case <-repo.entered:
	case <-time.After(time.Second):
		cancel()
		t.Fatal("stage worker did not reach commit")
	}
	cancel()
	reason := <-finished
	require.Empty(t, reason)
	require.Less(t, time.Since(started), 500*time.Millisecond)
	require.NotNil(t, f.d.prepared)
	require.True(t, f.d.prepared.stageUnconfirmed)
	close(repo.release)
	select {
	case err := <-repo.result:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("stage worker did not finish the already-started commit")
	}
}
