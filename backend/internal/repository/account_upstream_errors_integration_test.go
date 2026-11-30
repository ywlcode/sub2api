//go:build integration

package repository

import (
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAccountUpstreamErrorsFinalOwnershipAndLegacyExclusions(t *testing.T) {
	ctx := t.Context()
	tx := testEntTx(t)
	client := tx.Client()
	repo := newUsageLogRepositoryWithSQL(client, tx)
	user := mustCreateUser(t, client, &service.User{})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID})
	otherKey := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID})
	group := mustCreateGroup(t, client, &service.Group{Name: "error-stats-group"})
	otherGroup := mustCreateGroup(t, client, &service.Group{Name: "error-stats-other-group"})
	account := mustCreateAccount(t, client, &service.Account{Name: "error-stats-first"})
	finalAccount := mustCreateAccount(t, client, &service.Account{Name: "error-stats-final"})
	start := time.Date(2024, 7, 12, 0, 0, 0, 0, time.UTC)
	sequence := 0
	insert := func(request string, accountID, keyID, groupID int64, status, upstreamStatus int, owner, kind, phase, message string, limited, countTokens bool, at time.Time) {
		t.Helper()
		sequence++
		_, err := tx.ExecContext(ctx, `INSERT INTO ops_error_logs
 (api_key_id, group_id, request_id, account_id, status_code, upstream_status_code,
 error_owner, error_type, error_phase, error_message, is_business_limited,
 is_count_tokens, severity, created_at)
 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,'P2',$13)`,
			keyID, groupID, request, accountID, status, upstreamStatus, owner, kind, phase, message,
			limited, countTokens, at.Add(time.Duration(sequence)*time.Second))
		require.NoError(t, err)
	}
	provider := func(request string, accountID int64, status int) {
		insert(request, accountID, key.ID, group.ID, status, status, "provider", "upstream_error", "upstream", "provider unavailable", false, false, start)
	}
	provider("duplicate", account.ID, 500)
	provider("duplicate", account.ID, 500)
	provider("rate-limit", account.ID, 429)
	provider("recovered", account.ID, 200)
	provider("changed-account", account.ID, 502)
	provider("changed-account", finalAccount.ID, 502)
	provider("changed-owner", account.ID, 502)
	insert("changed-owner", account.ID, key.ID, group.ID, 400, 0, "client", "invalid_request_error", "request", "invalid request", false, false, start)
	insert("transport", account.ID, key.ID, group.ID, 200, 0, "provider", "transport_error", "upstream", "connection reset", false, false, start)
	insert("cyber", account.ID, key.ID, group.ID, 200, 200, "provider", "cyber_policy", "upstream", "policy rejection", false, false, start)
	insert("credential-diagnostic", account.ID, key.ID, group.ID, 200, 401, "provider", "upstream_error", "account_auth", "refresh rejected", false, false, start)
	insert("count-tokens", account.ID, key.ID, group.ID, 500, 500, "provider", "upstream_error", "upstream", "count tokens failed", false, true, start)
	insert("business", account.ID, key.ID, group.ID, 503, 503, "provider", "upstream_error", "upstream", "quota", true, false, start)
	insert("canceled", account.ID, key.ID, group.ID, 499, 499, "provider", "client_canceled", "upstream", "canceled", false, false, start)
	for _, tc := range []struct {
		request, message string
		status, upstream int
	}{
		{"legacy-context", "context_length_exceeded", 502, 502},
		{"normalized-context", "context_length_exceeded", 400, 200},
		{"legacy-model", "model not found", 404, 404},
	} {
		insert(tc.request, account.ID, key.ID, group.ID, tc.status, tc.upstream, "provider", "upstream_error", "upstream", tc.message, false, false, start)
	}
	provider("", account.ID, 500)
	provider("", account.ID, 500)
	provider("cross-key", account.ID, 500)
	insert("cross-key", account.ID, otherKey.ID, group.ID, 500, 500, "provider", "upstream_error", "upstream", "unavailable", false, false, start)
	provider("cross-group", account.ID, 500)
	insert("cross-group", account.ID, key.ID, otherGroup.ID, 500, 500, "provider", "upstream_error", "upstream", "unavailable", false, false, start)
	insert("error-only-day", account.ID, key.ID, group.ID, 500, 500, "provider", "upstream_error", "upstream", "unavailable", false, false, start.AddDate(0, 0, -1))
	insert("outside-window", account.ID, key.ID, group.ID, 500, 500, "provider", "upstream_error", "upstream", "unavailable", false, false, start.AddDate(0, 0, 1))

	counts, err := repo.GetAccountUpstreamErrorCountsBatch(ctx, []int64{account.ID}, start)
	require.NoError(t, err)
	require.Equal(t, map[int64]int64{account.ID: 10}, counts, "a final account outside the page still owns its error")
	counts, err = repo.GetAccountUpstreamErrorCountsBatch(ctx, []int64{account.ID, finalAccount.ID, 999999}, start)
	require.NoError(t, err)
	require.Equal(t, map[int64]int64{account.ID: 10, finalAccount.ID: 1, 999999: 0}, counts)
	daily, err := repo.GetAccountDailyUpstreamErrorCounts(ctx, account.ID, start.AddDate(0, 0, -1), start.AddDate(0, 0, 1))
	require.NoError(t, err)
	require.Equal(t, map[string]int64{"2024-07-11": 1, "2024-07-12": 10}, daily)
	var evidence int
	require.NoError(t, scanSingleRow(ctx, tx, "SELECT COUNT(*) FROM ops_error_logs WHERE account_id IN ($1,$2)", []any{account.ID, finalAccount.ID}, &evidence))
	require.Equal(t, sequence, evidence, "statistics must not rewrite or delete diagnostic evidence")
}
