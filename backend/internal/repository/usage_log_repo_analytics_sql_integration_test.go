//go:build integration

package repository

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestUsageLogAccountCostPostgresSavedSnapshotHistoricalAndUnknown(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	client := tx.Client()
	suffix := uuid.NewString()
	user := mustCreateUser(t, client, &service.User{Email: "account-cost-" + suffix + "@test.invalid"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "account-cost-" + suffix, Name: "synthetic"})
	account := mustCreateAccount(t, client, &service.Account{Name: "account-cost-" + suffix, Platform: service.PlatformOpenAI})

	rows := []struct {
		requestID        string
		totalCost        float64
		statsCost        any
		multiplier       float64
		cacheBillingJSON any
	}{
		{requestID: "historical", totalCost: 4, multiplier: 2},
		{requestID: "snapshot-priced", totalCost: 100, multiplier: 2, cacheBillingJSON: `{"upstream_base_cost":0.25}`},
		{requestID: "snapshot-zero", totalCost: 100, multiplier: 2, cacheBillingJSON: `{"upstream_base_cost":0}`},
		{requestID: "snapshot-unknown", totalCost: 100, multiplier: 2, cacheBillingJSON: `{"upstream_base_cost":null}`},
		{requestID: "saved-stats-override", totalCost: 100, statsCost: 3, multiplier: 2, cacheBillingJSON: `{"upstream_base_cost":null}`},
	}
	for _, row := range rows {
		_, err := tx.ExecContext(ctx, `INSERT INTO usage_logs(user_id,api_key_id,account_id,request_id,model,total_cost,account_stats_cost,account_rate_multiplier,cache_billing,created_at) VALUES($1,$2,$3,$4,'account-cost-fixture',$5,$6,$7,$8::jsonb,$9)`,
			user.ID, key.ID, account.ID, suffix+"-"+row.requestID, row.totalCost, row.statsCost, row.multiplier, row.cacheBillingJSON, time.Now().UTC())
		require.NoError(t, err)
	}

	query := `SELECT u.request_id, ` + usageLogAccountCostSQL("u") + ` FROM usage_logs u WHERE u.account_id=$1 ORDER BY u.request_id`
	resultRows, err := tx.QueryContext(ctx, query, account.ID)
	require.NoError(t, err)
	defer func() { _ = resultRows.Close() }()
	got := make(map[string]sql.NullFloat64, len(rows))
	for resultRows.Next() {
		var requestID string
		var cost sql.NullFloat64
		require.NoError(t, resultRows.Scan(&requestID, &cost))
		got[requestID] = cost
	}
	require.NoError(t, resultRows.Err())
	require.NoError(t, resultRows.Close())
	require.Equal(t, sql.NullFloat64{Float64: 8, Valid: true}, got[suffix+"-historical"], "SQL-NULL snapshots retain the historical total_cost fallback")
	require.Equal(t, sql.NullFloat64{Float64: 0.5, Valid: true}, got[suffix+"-snapshot-priced"], "snapshot account cost uses upstream_base_cost")
	require.Equal(t, sql.NullFloat64{Float64: 0, Valid: true}, got[suffix+"-snapshot-zero"], "a known zero snapshot cost remains a valid cost")
	require.False(t, got[suffix+"-snapshot-unknown"].Valid, "a non-NULL snapshot with unknown base cost remains NULL")
	require.Equal(t, sql.NullFloat64{Float64: 6, Valid: true}, got[suffix+"-saved-stats-override"], "saved account_stats_cost takes precedence over unknown snapshot pricing")
}

func TestUsageLogAccountFilteredStatsDoNotDoubleCountCacheTokens(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	client := tx.Client()
	repo := newUsageLogRepositoryWithSQL(client, tx)
	suffix := uuid.NewString()
	user := mustCreateUser(t, client, &service.User{Email: "cache-stats-" + suffix + "@test.invalid"})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "cache-stats-" + suffix, Name: "synthetic"})
	account := mustCreateAccount(t, client, &service.Account{Name: "cache-stats-" + suffix, Platform: service.PlatformOpenAI})
	endpoint := "/v1/responses"
	now := time.Now().UTC()
	start, end := now.Add(-time.Minute), now.Add(time.Minute)

	known := service.OpenAIUsage{InputTokens: 1000, OutputTokens: 100, CacheReadInputTokens: 600, CacheReadKnown: true}
	unknown := service.OpenAIUsage{InputTokens: 1000, OutputTokens: 100}
	rows := []*service.UsageLog{
		{
			UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID, RequestID: "cache-stats-historical-" + suffix,
			Model: "cache-stats-model", InputTokens: 400, OutputTokens: 100, CacheReadTokens: 600,
			TotalCost: 0.01, ActualCost: 0.01, InboundEndpoint: &endpoint, CreatedAt: now,
		},
		{
			UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID, RequestID: "cache-stats-known-" + suffix,
			Model: "cache-stats-model", InputTokens: 400, OutputTokens: 100, CacheReadTokens: 600,
			TotalCost: 0.01, ActualCost: 0.01, InboundEndpoint: &endpoint, CreatedAt: now,
			CacheBilling: &service.CacheBillingDecision{Version: 1, Policy: service.PromptCacheBillingModeMaxCache, Upstream: known, Effective: known, FallbackReason: "fixture"},
		},
		{
			UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID, RequestID: "cache-stats-unknown-" + suffix,
			Model: "cache-stats-model", InputTokens: 1000, OutputTokens: 100,
			TotalCost: 0.01, ActualCost: 0.01, InboundEndpoint: &endpoint, CreatedAt: now,
			CacheBilling: &service.CacheBillingDecision{Version: 1, Policy: service.PromptCacheBillingModeMaxCache, Upstream: unknown, Effective: unknown, FallbackReason: "fixture"},
		},
	}
	for _, row := range rows {
		_, err := repo.Create(ctx, row)
		require.NoError(t, err)
	}

	filters := UsageLogFilters{AccountID: account.ID, StartTime: &start, EndTime: &end}
	stats, err := repo.GetStatsWithFilters(ctx, filters)
	require.NoError(t, err)
	require.Equal(t, int64(1800), stats.TotalInputTokens, "known cache reads must be removed from input while unknown snapshots retain their stored input")
	require.Equal(t, int64(300), stats.TotalOutputTokens)
	require.Equal(t, int64(1200), stats.TotalCacheReadTokens)
	require.Equal(t, int64(3300), stats.TotalTokens)

	modelStats, err := repo.GetModelStatsWithFilters(ctx, start, end, 0, 0, account.ID, 0, nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, modelStats, 1)
	require.Equal(t, int64(1800), modelStats[0].InputTokens)
	require.Equal(t, int64(1200), modelStats[0].CacheReadTokens)
	require.Equal(t, int64(3300), modelStats[0].TotalTokens)

	accountStats, err := repo.GetAccountStatsAggregated(ctx, account.ID, start, end)
	require.NoError(t, err)
	require.Equal(t, int64(1800), accountStats.TotalInputTokens)
	require.Equal(t, int64(1200), accountStats.TotalCacheReadTokens)
	require.Equal(t, int64(3300), accountStats.TotalTokens)

	endpointStats, err := repo.GetEndpointStatsWithFilters(ctx, start, end, 0, 0, account.ID, 0, "", nil, nil, nil)
	require.NoError(t, err)
	require.Len(t, endpointStats, 1)
	require.Equal(t, int64(3300), endpointStats[0].TotalTokens, "endpoint total remains the inclusive upstream input plus output")
}
