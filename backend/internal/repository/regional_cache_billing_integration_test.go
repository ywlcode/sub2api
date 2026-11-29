//go:build integration

package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/regional/ledger"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestRegionalCacheBillingDurableQuoteAndSettlement(t *testing.T) {
	for _, funding := range []string{"balance", "subscription"} {
		t.Run(funding, func(t *testing.T) { testRegionalCacheBillingSettlement(t, funding) })
	}
}

func testRegionalCacheBillingSettlement(t *testing.T, funding string) {
	t.Helper()
	ctx := context.Background()
	guard := func(context.Context, *sql.Tx) error { return nil }
	_, holds, _ := NewRegionalFundsAuthorities(integrationDB, guard)
	client := testEntClient(t)
	user := regionalLedgerUser(t)
	g := &service.Group{Name: "cache-" + uuid.NewString(), Platform: service.PlatformOpenAI, RateMultiplier: 1}
	if funding == "subscription" {
		g.SubscriptionType = service.SubscriptionTypeSubscription
	}
	group := mustCreateGroup(t, client, g)
	var subscription int64
	if funding == "subscription" {
		require.NoError(t, integrationDB.QueryRow("INSERT INTO user_subscriptions(user_id,group_id,starts_at,expires_at,status) VALUES($1,$2,NOW()-interval '1 hour',NOW()+interval '30 days','active') RETURNING id", user, group.ID).Scan(&subscription))
	}
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user, GroupID: &group.ID, Name: "regional cache", Key: "sk-test-" + uuid.NewString()})
	account := mustCreateAccount(t, client, &service.Account{Name: "cache-" + uuid.NewString(), Type: service.AccountTypeAPIKey, Platform: service.PlatformOpenAI, Status: "active", Schedulable: true, Extra: map[string]any{"quota_daily_limit": 10}})
	_, err := integrationDB.Exec("INSERT INTO account_groups(account_id,group_id) VALUES($1,$2)", account.ID, group.ID)
	require.NoError(t, err)
	var channel int64
	require.NoError(t, integrationDB.QueryRow("INSERT INTO upstream_channels(code,name,prompt_cache_billing_mode) VALUES($1::text,$1::text,'max_cache') RETURNING id", "cache-"+uuid.NewString()).Scan(&channel))
	_, err = integrationDB.Exec("INSERT INTO upstream_channel_bindings(account_id,channel_id,revision) VALUES($1,$2,1)", account.ID, channel)
	require.NoError(t, err)
	_, err = integrationDB.Exec("INSERT INTO user_platform_quotas(user_id,platform,daily_limit_usd) VALUES($1,'openai',10)", user)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = integrationDB.Exec("DELETE FROM usage_logs WHERE user_id=$1", user)
		_, _ = integrationDB.Exec("DELETE FROM regional_primary_requests WHERE user_id=$1", user)
		_, _ = integrationDB.Exec("DELETE FROM regional_budget_allocations WHERE user_id=$1", user)
		_, _ = integrationDB.Exec("DELETE FROM upstream_channel_bindings WHERE account_id=$1", account.ID)
		_, _ = integrationDB.Exec("DELETE FROM upstream_channels WHERE id=$1", channel)
	})
	price := ledger.Price{Model: "regional-cache-" + uuid.NewString(), Input: 1_000_000_000_000, Output: 2_000_000_000_000, CacheCreation: 3_000_000_000_000, CacheRead: 100_000_000_000, MaxInput: 100, MaxOutput: 20}
	require.NoError(t, ledger.InstallPrice(ctx, integrationDB, price))
	maximum, err := price.Maximum(5)
	require.NoError(t, err)
	r := regionalLedgerReservation(regionalLedgerLease("unused", user, maximum), uuid.NewString(), maximum)
	r.LeaseID, r.Model, r.PricingVersion = "", price.Model, price.Version()
	r.APIKeyID, r.AccountID = key.ID, account.ID
	policy := ledger.CachePolicy{EventVersion: 2, Version: 1, Policy: "max_cache", ChannelID: channel, ChannelRevision: 1, Algorithm: "anchor_latest_v1"}
	r.CachePolicy = &policy
	r.CacheOutputLimit = 5
	underfunded := r
	underfunded.Maximum -= 10
	_, err = holds.Reserve(ctx, underfunded)
	require.ErrorIs(t, err, ledger.ErrConflict, "a prediction cannot lower the maximum held for upstream usage")
	wrongChannel := policy
	wrongChannel.ChannelID++
	stale := r
	stale.CachePolicy = &wrongChannel
	_, err = holds.Reserve(ctx, stale)
	require.ErrorIs(t, err, ledger.ErrCachePolicyUnavailable)
	fresh, err := holds.Reserve(ctx, r)
	require.NoError(t, err)
	require.True(t, fresh, "rejected policy rolled back the whole hold")
	require.NoError(t, holds.Start(ctx, r.RequestID))
	second := r
	second.RequestID = uuid.NewString()
	_, err = holds.Reserve(ctx, second)
	require.NoError(t, err)
	require.NoError(t, holds.Start(ctx, second.RequestID))
	// An admitted quote remains bound to the revision in its durable hold.
	_, err = integrationDB.Exec("UPDATE upstream_channels SET revision=revision+1,prompt_cache_billing_mode='upstream' WHERE id=$1", channel)
	require.NoError(t, err)

	event := regionalLedgerEvent(r, 25_800_000)
	event.Usage.SchemaVersion = ledger.CacheBillingEventVersion
	event.PricingVersion = ledger.CachePricingVersion(price.Version())
	event.InputTokens, event.OutputTokens, event.CacheCreationTokens, event.CacheReadTokens = 68, 5, 2, 30
	event.CacheBilling = &ledger.CacheBilling{CachePolicy: policy, CacheReadKnown: true, SimulatedCacheReadTokens: 99, EffectiveCacheReadTokens: 98, CacheCreation30mTokens: 1, CacheCreation12hTokens: 1, UpstreamCharge: 87_000_000}
	require.ErrorIs(t, holds.Complete(ctx, event), ledger.ErrConflict, "a v2 event must be durably prepared")
	for _, mutate := range []func(*ledger.Event){
		func(e *ledger.Event) { e.Usage.AccountID++ }, func(e *ledger.Event) { e.Usage.RegionID = "foreign" }, func(e *ledger.Event) { e.Usage.LeaseID = "remote" },
		func(e *ledger.Event) { e.CacheBilling.ChannelRevision++ }, func(e *ledger.Event) { e.CacheBilling.UpstreamCharge -= 10 }, func(e *ledger.Event) { e.Usage.Charge -= 10 },
		func(e *ledger.Event) { e.InputTokens++ }, func(e *ledger.Event) { e.CacheBilling.EffectiveCacheReadTokens++ }, func(e *ledger.Event) { e.Usage.SchemaVersion = 1 },
		func(e *ledger.Event) { e.PricingVersion = price.Version() }, func(e *ledger.Event) { e.OutputTokens = 6 },
	} {
		bad := event
		d := *event.CacheBilling
		bad.CacheBilling = &d
		mutate(&bad)
		require.Error(t, holds.PrepareCacheBilling(ctx, bad))
	}
	require.NoError(t, holds.PrepareCacheBilling(ctx, event))
	require.NoError(t, holds.PrepareCacheBilling(ctx, event))
	var stored []byte
	var state string
	require.NoError(t, integrationDB.QueryRow("SELECT state,event FROM regional_primary_requests WHERE request_id=$1", r.RequestID).Scan(&state, &stored))
	require.Equal(t, "started", state)
	var count int
	require.NoError(t, integrationDB.QueryRow("SELECT COUNT(*) FROM usage_logs WHERE request_id=$1", r.RequestID).Scan(&count))
	require.Zero(t, count)
	var recovered ledger.Event
	require.NoError(t, json.Unmarshal(stored, &recovered))
	_, restarted, _ := NewRegionalFundsAuthorities(integrationDB, guard)
	bad := recovered
	bad.CacheBilling = nil
	bad.PricingVersion = price.Version()
	bad.Usage.SchemaVersion = 1
	bad.Usage.Charge = 87_000_000
	require.ErrorIs(t, restarted.Complete(ctx, bad), ledger.ErrConflict, "a replay cannot downgrade a prepared event")
	require.NoError(t, restarted.Complete(ctx, recovered))
	require.NoError(t, holds.Complete(ctx, recovered))
	require.ErrorIs(t, restarted.Complete(ctx, bad), ledger.ErrConflict)

	var correct bool
	require.NoError(t, integrationDB.QueryRow(`SELECT count(*)=1 AND bool_and(input_tokens=0 AND output_tokens=5 AND cache_creation_tokens=2 AND cache_read_tokens=98
		AND cache_creation_30m_tokens=1 AND cache_creation_12h_tokens=1 AND actual_cost=0.0258 AND total_cost=0.0258 AND account_stats_cost=0.087
		AND (cache_billing->>'upstream_base_cost')::numeric=0.087) FROM usage_logs WHERE request_id=$1 AND api_key_id=$2`, r.RequestID, key.ID).Scan(&correct))
	require.True(t, correct)
	require.NoError(t, integrationDB.QueryRow("SELECT cache_billing FROM usage_logs WHERE request_id=$1", r.RequestID).Scan(&stored))
	var audit service.UsageLog
	require.NoError(t, audit.UnmarshalCacheBilling(stored))
	require.Equal(t, 30, audit.CacheBilling.Upstream.CacheReadInputTokens)
	require.True(t, audit.CacheBilling.Upstream.CacheReadKnown)
	require.Equal(t, 98, audit.CacheBilling.Effective.CacheReadInputTokens)
	require.Equal(t, 99, *audit.CacheBilling.SimulatedCacheReadTokens)
	require.Equal(t, channel, audit.CacheBilling.ChannelID)
	require.Equal(t, int64(1), audit.CacheBilling.ChannelRevision)

	// The insert committed but the gate did not receive its prepare ACK. The
	// client saw raw usage; only this exact unconfirmed quote may be released.
	proposal := event
	proposal.Usage.EventID = second.RequestID
	require.NoError(t, holds.PrepareCacheBilling(ctx, proposal))
	raw := proposal
	raw.PricingVersion = price.Version()
	raw.Usage.SchemaVersion, raw.Usage.Charge, raw.CacheBilling = 1, proposal.CacheBilling.UpstreamCharge, nil
	wrong := proposal
	wrong.Usage.CompletedAt = wrong.Usage.CompletedAt.AddDate(0, 0, 1)
	require.ErrorIs(t, restarted.CompleteRawAfterPrepareError(ctx, raw, wrong), ledger.ErrConflict)
	require.NoError(t, restarted.CompleteRawAfterPrepareError(ctx, raw, proposal))
	require.NoError(t, restarted.Complete(ctx, raw))
	require.ErrorIs(t, holds.Complete(ctx, proposal), ledger.ErrConflict)
	require.NoError(t, integrationDB.QueryRow(`SELECT (SELECT balance=CASE WHEN $5::bigint=0 THEN 10-0.0258-0.087 ELSE 10 END FROM users WHERE id=$1)
		AND (SELECT quota_used=0.0258+0.087 AND usage_5h=0.0258+0.087 FROM api_keys WHERE id=$2)
		AND (SELECT (extra->>'quota_used')::numeric=0.174 AND (extra->>'quota_daily_used')::numeric=0.174 FROM accounts WHERE id=$3)
		AND (SELECT daily_usage_usd=0.0258+0.087 FROM user_platform_quotas WHERE user_id=$1 AND platform='openai')
		AND ($5::bigint=0 OR (SELECT daily_usage_usd=0.1128 AND weekly_usage_usd=0.1128 AND monthly_usage_usd=0.1128 FROM user_subscriptions WHERE id=$5))
		AND (SELECT cache_billing IS NULL AND input_tokens=68 AND cache_read_tokens=30 AND COALESCE(subscription_id,0)=$5 FROM usage_logs WHERE request_id=$4)`, user, key.ID, account.ID, raw.Usage.EventID, subscription).Scan(&correct))
	require.True(t, correct, "customer and upstream budget counters use their own prices")
}

func TestRegionalCacheBillingOutboxPreservesUnknownEvidence(t *testing.T) {
	ctx := context.Background()
	l := regionalLedgerLease(uuid.NewString(), regionalLedgerUser(t), 100)
	local := &ledger.Local{DB: integrationDB, Region: l.RegionID}
	require.NoError(t, local.Install(ctx, l))
	r := regionalLedgerReservation(l, uuid.NewString(), l.Granted)
	_, err := local.Reserve(ctx, r)
	require.NoError(t, err)
	require.NoError(t, local.Start(ctx, r.RequestID))
	e := regionalLedgerEvent(r, 10)
	require.NoError(t, local.Complete(ctx, e))
	pending, err := local.Pending(ctx, 100)
	require.NoError(t, err)
	require.Contains(t, pending, e)
	_, err = integrationDB.Exec(`UPDATE regional_usage_outbox SET event=event || '{"unknown_future_quote":5}'::jsonb WHERE event_id=$1`, r.RequestID)
	require.NoError(t, err)
	pending, err = local.Pending(ctx, 100)
	require.Error(t, err)
	require.Empty(t, pending)
	var intact bool
	require.NoError(t, integrationDB.QueryRow("SELECT NOT acknowledged AND event->>'unknown_future_quote'='5' FROM regional_usage_outbox WHERE event_id=$1", r.RequestID).Scan(&intact))
	require.True(t, intact)
}

func TestRegionalCacheBillingRequiresBothSchemaCapabilities(t *testing.T) {
	tx, err := integrationDB.Begin()
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.Exec("SET LOCAL search_path=pg_temp,pg_catalog")
	require.NoError(t, err)
	for _, tc := range []struct {
		ddl   string
		ready bool
	}{
		{"CREATE TEMP TABLE usage_logs(id bigint)", false},
		{"ALTER TABLE usage_logs ADD COLUMN cache_billing jsonb", false},
		{"CREATE TEMP TABLE upstream_channels(prompt_cache_billing_mode integer)", false},
		{"ALTER TABLE upstream_channels ALTER COLUMN prompt_cache_billing_mode TYPE text", true},
		{"ALTER TABLE usage_logs DROP COLUMN cache_billing", false},
	} {
		_, err := tx.Exec(tc.ddl)
		require.NoError(t, err)
		var ready bool
		require.NoError(t, tx.QueryRow(regionalCacheSchemaReadySQL).Scan(&ready))
		require.Equal(t, tc.ready, ready)
	}
}
