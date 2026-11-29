//go:build integration

package repository

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPriorityAccountCostMultiplierRoundTrip(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	repo := newAccountRepositoryWithSQL(tx.Client(), tx, nil)
	billing, group := 1.0, 5.0
	account := mustCreateAccount(t, tx.Client(), &service.Account{Name: "cost-roundtrip", Platform: service.PlatformOpenAI, RateMultiplier: &billing, GroupRateMultiplier: &group, Extra: map[string]any{"untouched": true}})
	require.NoError(t, repo.Update(ctx, account))
	require.Equal(t, 0.1, account.CostMultiplier())
	for _, cost := range []float64{0.25, 0} {
		require.NoError(t, repo.UpdateExtra(ctx, account.ID, map[string]any{service.AccountCostMultiplierExtraKey: cost}))
		loaded, err := repo.GetByID(ctx, account.ID)
		require.NoError(t, err)
		require.Equal(t, cost, loaded.CostMultiplier())
		require.Equal(t, billing, loaded.BillingRateMultiplier())
		require.Equal(t, group, loaded.UserGroupRateMultiplier())
		require.Equal(t, true, loaded.Extra["untouched"])
	}
	require.True(t, shouldEnqueueSchedulerOutboxForExtraUpdates(map[string]any{service.AccountCostMultiplierExtraKey: 0.1}), "cost edits invalidate cached scheduler accounts")
}

// Multi-model plans save the executed model on each result. Plan.ModelID is
// only the legacy fallback, and a malformed legacy round cannot poison usage.

func TestPrioritySchedulingFinanceScopeAndMissingPerformance(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	client := tx.Client()
	repo := newUsageLogRepositoryWithSQL(client, tx)
	suffix := uuid.NewString()
	user := mustCreateUser(t, client, &service.User{Email: "priority-finance-" + suffix + "@test.invalid"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "synthetic-priority-finance-" + suffix, Name: "test"})
	account := mustCreateAccount(t, client, &service.Account{Name: "finance", Platform: service.PlatformOpenAI})
	now := time.Now().UTC().Truncate(time.Second)
	for _, model := range []string{"model-a", "model-b"} {
		_, err := repo.Create(ctx, &service.UsageLog{UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID, RequestID: model, Model: model, InputTokens: 10, ActualCost: 2, TotalCost: 4, CreatedAt: now})
		require.NoError(t, err)
	}
	durationMs, firstTokenMs := 1000, 100
	unknown := &service.UsageLog{UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID, RequestID: "model-a-unknown-price", Model: "model-a",
		InputTokens: 100, OutputTokens: 100, ActualCost: 100, TotalCost: 100, Stream: true, DurationMs: &durationMs, FirstTokenMs: &firstTokenMs, CreatedAt: now}
	inserted, err := repo.Create(ctx, unknown)
	require.NoError(t, err)
	require.True(t, inserted)
	_, err = tx.ExecContext(ctx, `UPDATE usage_logs SET cache_billing=$2::jsonb WHERE id=$1`, unknown.ID,
		`{"upstream":{"total_input_tokens":100,"output_tokens":100,"cache_read_known":false},"upstream_base_cost":null}`)
	require.NoError(t, err)
	trace, err := json.Marshal(map[string]any{
		"version": 1, "started_at": now.Format(time.RFC3339Nano), "outcome": "success", "status": 200,
		"body_complete": true, "canceled": false, "truncated": false, "client_disconnect": false,
		"downstream_error": false, "terminal": "completed",
	})
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO request_timing_details(usage_log_id,trace_id,created_at,detail) VALUES($1,$2::uuid,$3,$4::jsonb)`, unknown.ID, uuid.NewString(), now, string(trace))
	require.NoError(t, err)
	query := service.PrioritySchedulingQuery{AccountIDs: []int64{account.ID}, Model: "model-a", UsageSince: now.Add(-time.Hour), UsageUntil: now.Add(time.Second)}
	got, err := repo.ReadPrioritySchedulingSignals(ctx, query)
	require.NoError(t, err)
	require.Equal(t, 1, got[account.ID].ProfitSamples)
	require.Equal(t, 2.0, got[account.ID].Revenue)
	require.Equal(t, 4.0, got[account.ID].BaseCost, "unknown account cost is excluded from both financial totals and the financial sample count")
	require.NotNil(t, got[account.ID].Performance)
	require.Equal(t, 1, got[account.ID].Performance.TPSSamples, "unknown pricing does not remove a valid latency/performance observation")
	require.Equal(t, 1, got[account.ID].Performance.TTFTSamples)
	require.InDelta(t, 100, *got[account.ID].Performance.AvgTPS, 0.00001)
	require.InDelta(t, 100, *got[account.ID].Performance.AvgTTFTMs, 0.00001)
	require.Zero(t, got[account.ID].Performance.CacheSamples, "unknown cache-read evidence remains excluded from cache-rate samples")
	require.Nil(t, got[account.ID].Performance.DegradationPercent)
	query.Model = "missing-model"
	missing, err := repo.ReadPrioritySchedulingSignals(ctx, query)
	require.NoError(t, err)
	require.Zero(t, missing[account.ID].ProfitSamples)
	require.Equal(t, got[account.ID].Performance, missing[account.ID].Performance)
}
