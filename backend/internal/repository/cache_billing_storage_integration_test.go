//go:build integration

package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/regional/ledger"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/site"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/stretchr/testify/require"
)

func TestCacheBillingSQLWritersAndReader(t *testing.T) {
	ctx := context.Background()
	billing, cmd, usage, client := durableBillingFixture(t)
	repo := newUsageLogRepositoryWithSQL(client, billing.db)
	setCacheBillingTestUsage(&cmd, &usage)
	for _, mode := range []string{"single", "batch", "best-effort-single", "best-effort-batch"} {
		t.Run(mode, func(t *testing.T) {
			u := usage
			u.RequestID += mode
			prepared := prepareUsageLogInsert(&u)
			key := usageLogBatchKey(u.RequestID, u.APIKeyID)
			switch mode {
			case "single":
				_, err := repo.createSingle(ctx, billing.db, &u)
				require.NoError(t, err)
			case "batch":
				_, _, _, err := repo.batchInsertUsageLogs(billing.db, []string{key}, map[string]usageLogInsertPrepared{key: prepared})
				require.NoError(t, err)
			case "best-effort-single":
				require.NoError(t, execUsageLogInsertNoResult(ctx, billing.db, prepared))
			case "best-effort-batch":
				q, args := buildUsageLogBestEffortInsertQuery([]usageLogInsertPrepared{prepared})
				_, err := billing.db.ExecContext(ctx, q, args...)
				require.NoError(t, err)
			}
			var id int64
			var upstream, billed int
			var base float64
			require.NoError(t, billing.db.QueryRowContext(ctx, `SELECT id,(cache_billing#>>'{upstream,cache_read_tokens}')::int,
				cache_read_tokens,(cache_billing->>'upstream_base_cost')::numeric FROM usage_logs WHERE request_id=$1 AND api_key_id=$2`, u.RequestID, u.APIKeyID).Scan(&id, &upstream, &billed, &base))
			require.Equal(t, 20, upstream)
			require.Equal(t, 70, billed)
			require.Equal(t, 2.0, base)
			got, err := repo.GetByID(ctx, id)
			require.NoError(t, err)
			require.Equal(t, u.CacheBilling, got.CacheBilling)
			entLog, err := client.UsageLog.Get(ctx, id)
			require.NoError(t, err)
			require.Equal(t, "max_cache", entLog.CacheBilling["policy"])
			plain, err := json.Marshal(entLog)
			require.NoError(t, err)
			require.NotContains(t, string(plain), "cache_billing")
		})
	}
	for _, mode := range []string{"historical", "unknown", "known-zero"} {
		u := usage
		u.RequestID += mode
		u.CacheBilling = nil
		if mode != "historical" {
			raw := service.OpenAIUsage{InputTokens: 100, CacheReadKnown: mode == "known-zero"}
			u.CacheBilling = &service.CacheBillingDecision{Version: 1, Policy: "max_cache", Upstream: raw, Effective: raw, FallbackReason: "unavailable"}
		}
		_, err := repo.createSingle(ctx, billing.db, &u)
		require.NoError(t, err)
		var missing bool
		var known sql.NullBool
		var read sql.NullInt64
		var rawCost, simulated sql.NullFloat64
		require.NoError(t, billing.db.QueryRowContext(ctx, `SELECT cache_billing IS NULL,
			(cache_billing#>>'{upstream,cache_read_known}')::boolean,(cache_billing#>>'{upstream,cache_read_tokens}')::int,
			(cache_billing->>'upstream_base_cost')::numeric,(cache_billing->>'simulated_cache_read_tokens')::int
			FROM usage_logs WHERE id=$1`, u.ID).Scan(&missing, &known, &read, &rawCost, &simulated))
		require.Equal(t, mode == "historical", missing)
		require.Equal(t, mode != "historical", known.Valid)
		require.Equal(t, mode == "known-zero", known.Bool)
		require.Equal(t, mode == "known-zero", read.Valid)
		require.Zero(t, read.Int64)
		require.False(t, rawCost.Valid)
		require.False(t, simulated.Valid)
		got, err := repo.GetByID(ctx, u.ID)
		require.NoError(t, err)
		require.Equal(t, u.CacheBilling, got.CacheBilling)
	}
}

func TestCacheBillingMigrationKeepsHistoricalNullAndFreezesDecision(t *testing.T) {
	tx := testTx(t)
	_, err := tx.Exec(`CREATE TEMP TABLE usage_logs(id int PRIMARY KEY, total_cost numeric) ON COMMIT DROP; INSERT INTO usage_logs VALUES(1,3.0)`)
	require.NoError(t, err)
	migration, err := migrations.FS.ReadFile("398_usage_log_cache_billing.sql")
	require.NoError(t, err)
	for range 2 {
		_, err = tx.Exec(string(migration))
		require.NoError(t, err)
	}
	var clean bool
	require.NoError(t, tx.QueryRow(`SELECT cache_billing IS NULL AND total_cost=3 FROM usage_logs WHERE id=1`).Scan(&clean))
	require.True(t, clean)
	require.NoError(t, tx.QueryRow(`SELECT atttypid='jsonb'::regtype AND NOT attnotnull AND NOT atthasdef FROM pg_attribute WHERE attrelid='pg_temp.usage_logs'::regclass AND attname='cache_billing'`).Scan(&clean))
	require.True(t, clean)
	_, err = tx.Exec(`INSERT INTO usage_logs VALUES(1,1,'{"version":1}') ON CONFLICT DO NOTHING;
		INSERT INTO usage_logs VALUES(2,1,NULL);
		UPDATE usage_logs SET cache_billing='{"version":1}' WHERE id=2;
		UPDATE usage_logs SET cache_billing=cache_billing`)
	require.NoError(t, err)
	require.NoError(t, tx.QueryRow(`SELECT cache_billing IS NULL AND total_cost=3 FROM usage_logs WHERE id=1`).Scan(&clean))
	require.True(t, clean, "a duplicate insert cannot backfill history")
	for _, stmt := range []string{`UPDATE usage_logs SET cache_billing='{}' WHERE id=2`, `UPDATE usage_logs SET cache_billing=NULL WHERE id=2`} {
		_, err = tx.Exec("SAVEPOINT immutable_test")
		require.NoError(t, err)
		_, err = tx.Exec(stmt)
		require.ErrorContains(t, err, "immutable")
		_, err = tx.Exec("ROLLBACK TO SAVEPOINT immutable_test")
		require.NoError(t, err)
	}
}

func TestCacheBillingJournalRecoveryAndConflictingRetry(t *testing.T) {
	ctx := context.Background()
	billing, cmd, u, _ := durableBillingFixture(t)
	setCacheBillingTestUsage(&cmd, &u)
	require.NoError(t, billing.StageUsageBilling(ctx, &cmd, &u))
	var version int
	var payload []byte
	require.NoError(t, billing.db.QueryRowContext(ctx, `SELECT schema_version,payload FROM usage_billing_events WHERE request_id=$1 AND api_key_id=$2`, cmd.RequestID, cmd.APIKeyID).Scan(&version, &payload))
	require.Equal(t, 2, version)
	// Change only data not represented by the customer's token/charge columns.
	// The same request must not be restaged with a new upstream receipt.
	another := *u.CacheBilling
	another.Upstream.CacheReadInputTokens++
	u.CacheBilling = &another
	retry := cmd
	require.ErrorIs(t, billing.StageUsageBilling(ctx, &retry, &u), service.ErrUsageBillingRequestConflict)
	u.CacheBilling = nil
	require.ErrorIs(t, billing.StageUsageBilling(ctx, &retry, &u), service.ErrUsageBillingRequestConflict)
	var persisted service.UsageBillingEvent
	require.NoError(t, json.Unmarshal(payload, &persisted))
	require.Equal(t, 20, persisted.Usage.CacheBilling.Upstream.CacheReadInputTokens)
	persisted.Usage.CreatedAt = time.Now().Add(time.Second)
	require.NoError(t, billing.StageUsageBilling(ctx, &persisted.Command, &persisted.Usage))
	key := service.UsageBillingEventKey{RequestID: cmd.RequestID, APIKeyID: cmd.APIKeyID}
	results := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := (&usageBillingRepository{db: billing.db}).ApplyStagedUsageBilling(ctx, key)
			results <- err
		}()
	}
	for range 2 {
		require.NoError(t, <-results)
	}
	var balance, quota string
	require.NoError(t, billing.db.QueryRowContext(ctx, `SELECT balance::text,quota_used::text FROM users JOIN api_keys ON users.id=api_keys.user_id WHERE api_keys.id=$1`, key.APIKeyID).Scan(&balance, &quota))
	require.Equal(t, "99.00000000", balance)
	require.Equal(t, "1.00000000", quota)
	var matches bool
	require.NoError(t, billing.db.QueryRowContext(ctx, `SELECT u.cache_billing=e.payload#>'{usage,cache_billing}' FROM usage_logs u JOIN usage_billing_events e USING(request_id,api_key_id)
		WHERE u.request_id=$1 AND u.api_key_id=$2`, key.RequestID, key.APIKeyID).Scan(&matches))
	require.True(t, matches)

	// Deleting a key after observation cannot discard or reprice a staged bill.
	// Existing accounting keeps the user's debit and skips counters on deleted keys.
	persisted.Command.RequestID += "-deleted-key"
	persisted.Usage.RequestID = persisted.Command.RequestID
	key.RequestID = persisted.Command.RequestID
	require.NoError(t, billing.StageUsageBilling(ctx, &persisted.Command, &persisted.Usage))
	_, err := billing.db.Exec(`UPDATE api_keys SET deleted_at=NOW() WHERE id=$1`, key.APIKeyID)
	require.NoError(t, err)
	for range 2 {
		receipt, err := billing.ApplyStagedUsageBilling(ctx, key)
		require.NoError(t, err)
		require.Equal(t, persisted.Usage.CacheBilling, receipt.Event.Usage.CacheBilling)
	}
	require.NoError(t, billing.db.QueryRow(`SELECT u.balance::text,k.quota_used::text,l.cache_billing=e.payload#>'{usage,cache_billing}'
		FROM usage_logs l JOIN usage_billing_events e USING(request_id,api_key_id) JOIN users u ON u.id=l.user_id JOIN api_keys k ON k.id=l.api_key_id
		WHERE l.request_id=$1 AND l.api_key_id=$2`, key.RequestID, key.APIKeyID).Scan(&balance, &quota, &matches))
	require.Equal(t, "98.00000000", balance)
	require.Equal(t, "1.00000000", quota)
	require.True(t, matches)
}

func TestCacheBillingSecondaryCannotAuthorizeDecision(t *testing.T) {
	ctx := context.Background()
	p := newSiteFollowupPair(t)
	valid := p.bill(t)
	var e service.UsageBillingEvent
	require.NoError(t, json.Unmarshal(valid.Payload, &e))
	setCacheBillingTestUsage(&e.Command, &e.Usage)
	e.Command.BalanceCost = 0
	e.Version = service.UsageBillingEventCache
	require.NoError(t, e.Command.BindCacheBilling(&e.Usage))
	r := &usageBillingRepository{db: p.replica, secondary: true}
	require.ErrorIs(t, r.StageUsageBilling(ctx, &e.Command, &e.Usage), service.ErrUsageBillingEventVersion)
	// Even a correctly bound v2 event from a granted secondary is unauthorized.
	// Smuggling the same decision inside v1 cannot grant the discount either.
	v2, err := json.Marshal(e)
	require.NoError(t, err)
	// A copied/restored journal entry must not bypass the secondary's stage check.
	imported := e
	imported.Command.RequestID += "-injected"
	imported.Usage.RequestID = imported.Command.RequestID
	require.NoError(t, (&usageBillingRepository{db: p.replica}).StageUsageBilling(ctx, &imported.Command, &imported.Usage))
	_, err = r.ApplyStagedUsageBilling(ctx, service.UsageBillingEventKey{RequestID: imported.Command.RequestID, APIKeyID: imported.Command.APIKeyID})
	require.ErrorIs(t, err, service.ErrUsageBillingEventVersion)
	var state string
	require.NoError(t, p.replica.QueryRow(`SELECT state FROM usage_billing_events WHERE request_id=$1 AND api_key_id=$2`, imported.Command.RequestID, imported.Command.APIKeyID).Scan(&state))
	require.Equal(t, "blocked", state)
	e.Version = service.UsageBillingEventLegacy
	v1, err := json.Marshal(e)
	require.NoError(t, err)
	response, err := p.primary.Deliver(ctx, p.peer, []site.Event{
		{ID: valid.ID + 1, Kind: "billing", Payload: v2}, {ID: valid.ID + 2, Kind: "billing", Payload: v1}, valid,
	})
	require.NoError(t, err)
	require.Len(t, response.Rejected, 2)
	require.Equal(t, []int64{valid.ID}, response.Acknowledged)
	for _, rejected := range response.Rejected {
		require.False(t, rejected.Retryable)
	}
	p.balance(t, "99.00000000", "99.00000000")
	var rows, decisions int
	require.NoError(t, p.db.QueryRow(`SELECT count(*),count(cache_billing) FROM usage_logs WHERE api_key_id=$1`, p.key).Scan(&rows, &decisions))
	require.Equal(t, 1, rows)
	require.Zero(t, decisions)
}

func TestCacheBillingRegionalPrimaryPersistsDecision(t *testing.T) {
	ctx := context.Background()
	db, client := newBillingAuditDatabase(t)
	user := mustCreateUser(t, client, &service.User{Email: "local-cache@example.test", PasswordHash: "hash", Balance: 100})
	group := mustCreateGroup(t, client, &service.Group{Name: "local-cache", Platform: service.PlatformOpenAI, RateMultiplier: 1})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, GroupID: &group.ID, Key: "sk-local-cache", Name: "local-cache"})
	account := mustCreateAccount(t, client, &service.Account{Name: "local-cache", Type: service.AccountTypeAPIKey, Platform: service.PlatformOpenAI})
	_, err := db.Exec(`INSERT INTO account_groups(account_id,group_id) VALUES($1,$2)`, account.ID, group.ID)
	require.NoError(t, err)
	policy := ledger.CachePolicy{EventVersion: ledger.CacheBillingEventVersion, Version: 1, Policy: "max_cache", Algorithm: ledger.CacheAlgorithm}
	require.NoError(t, db.QueryRow(`INSERT INTO upstream_channels(code,name,prompt_cache_billing_mode) VALUES('local-cache','local cache','max_cache') RETURNING id,revision`).Scan(&policy.ChannelID, &policy.ChannelRevision))
	_, err = db.Exec(`INSERT INTO upstream_channel_bindings(account_id,channel_id,revision) VALUES($1,$2,1)`, account.ID, policy.ChannelID)
	require.NoError(t, err)

	price := ledger.Price{Model: "local-cache", Input: 10_000_000_000, Output: 2_000_000_000, CacheRead: 1_000_000_000, CacheCreation: 5_000_000_000, MaxInput: 100, MaxOutput: 4}
	require.NoError(t, ledger.InstallPrice(ctx, db, price))
	maximum, err := price.Maximum(price.MaxOutput)
	require.NoError(t, err)
	res := regionalLedgerReservation(regionalLedgerLease("", user.ID, maximum), "local-cache", maximum)
	res.AccountID, res.APIKeyID, res.Model, res.PricingVersion, res.CachePolicy = account.ID, key.ID, price.Model, price.Version(), &policy
	res.CacheOutputLimit = price.MaxOutput
	guard := func(context.Context, *sql.Tx) error { return nil }
	_, holds, _ := NewRegionalFundsAuthorities(db, guard)
	_, err = holds.Reserve(ctx, res)
	require.NoError(t, err)
	require.NoError(t, holds.Start(ctx, res.RequestID))
	e := regionalLedgerEvent(res, 0)
	e.Usage.SchemaVersion = ledger.CacheBillingEventVersion
	e.PricingVersion = ledger.CachePricingVersion(res.PricingVersion)
	e.InputTokens, e.OutputTokens, e.CacheReadTokens, e.CacheCreationTokens = 70, 4, 20, 10
	e.CacheBilling = &ledger.CacheBilling{CachePolicy: policy, CacheReadKnown: true, SimulatedCacheReadTokens: 70, EffectiveCacheReadTokens: 70, CacheCreation30mTokens: 3, CacheCreation12hTokens: 7}
	raw, customer, err := e.CacheCharges(price)
	require.NoError(t, err)
	require.Greater(t, raw, customer)
	e.CacheBilling.UpstreamCharge, e.Usage.Charge = raw, customer
	require.NoError(t, holds.PrepareCacheBilling(ctx, e))
	_, err = db.Exec(`UPDATE upstream_channels SET prompt_cache_billing_mode='upstream',revision=revision+1 WHERE id=$1`, policy.ChannelID)
	require.NoError(t, err)
	_, restarted, _ := NewRegionalFundsAuthorities(db, guard)
	for range 2 {
		require.NoError(t, restarted.Complete(ctx, e))
	}
	row, err := scanUsageLog(db.QueryRow(`SELECT `+usageLogSelectColumns+` FROM usage_logs WHERE request_id=$1 AND api_key_id=$2`, res.RequestID, key.ID))
	require.NoError(t, err)
	require.NotNil(t, row.CacheBilling)
	require.Equal(t, 20, row.CacheBilling.Upstream.CacheReadInputTokens)
	require.Equal(t, 70, row.CacheReadTokens)
	require.Equal(t, 70, row.CacheBilling.Effective.CacheReadInputTokens)
	require.Equal(t, 3, row.CacheCreation30mTokens)
	require.Equal(t, 7, row.CacheCreation12hTokens)
	require.Equal(t, policy.ChannelRevision, row.CacheBilling.ChannelRevision)
	require.Equal(t, float64(raw)/1e9, *row.CacheBilling.UpstreamBaseCost)
	require.Equal(t, float64(customer)/1e9, row.ActualCost)
	var amountsMatch bool
	require.NoError(t, db.QueryRow(`SELECT u.balance=100-l.actual_cost AND k.quota_used=l.actual_cost AND
		(a.extra->>'quota_used')::numeric=(l.cache_billing->>'upstream_base_cost')::numeric
		FROM usage_logs l JOIN users u ON u.id=l.user_id JOIN api_keys k ON k.id=l.api_key_id JOIN accounts a ON a.id=l.account_id
		WHERE l.request_id=$1 AND k.id=$2`, res.RequestID, key.ID).Scan(&amountsMatch))
	require.True(t, amountsMatch)
}
