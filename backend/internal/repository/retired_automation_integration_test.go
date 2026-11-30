//go:build integration

package repository

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/site"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type retiredDegradationObserver struct {
	service.AccountRepository
	concurrency service.AccountConcurrencyRepository
	reads       atomic.Int64
	processed   chan struct{}
}

func (r *retiredDegradationObserver) OAuthDegradationIDs(context.Context, int64, int) ([]int64, error) {
	r.reads.Add(1)
	return nil, nil
}

func (r *retiredDegradationObserver) EvaluateOAuthDegradation(context.Context, int64, time.Time) error {
	r.reads.Add(1)
	return nil
}

func (r *retiredDegradationObserver) RecordConcurrencyResult(ctx context.Context, result service.AccountConcurrencyResult, config service.OAuthAutoConfig) error {
	err := r.concurrency.RecordConcurrencyResult(ctx, result, config)
	if err == nil {
		select {
		case r.processed <- struct{}{}:
		default:
		}
	}
	return err
}

func TestRetiredDegradationWorkerDoesNotReadOrApplyLegacyPolicy(t *testing.T) {
	ctx := t.Context()
	account, group := degradationChainFixture(t, 20, false)
	// Prove the normal result worker has actually run, instead of relying on a
	// sleep or passing because every background action happened to be disabled.
	_, err := integrationDB.ExecContext(ctx, `UPDATE settings SET value=jsonb_set(jsonb_set(jsonb_set(value::jsonb,'{upgrade_enabled}','true'),'{successes_per_step}','100'),'{upgrade_group_ids}',jsonb_build_array($2::bigint))::text WHERE key=$1`, service.SettingKeyOAuthAutoConfig, group.ID)
	require.NoError(t, err)
	_, err = service.GetOAuthAutoConfig(ctx, NewSettingRepository(integrationEntClient))
	require.NoError(t, err, "the fixture must load a valid ordinary upgrade configuration")
	repo := newAccountRepositoryWithSQL(integrationEntClient, integrationDB, nil)
	observed := &retiredDegradationObserver{AccountRepository: repo, concurrency: repo, processed: make(chan struct{}, 32)}
	cfg := &config.Config{Timezone: "UTC"}
	cfg.Runtime.Role = config.RuntimeRoleGateway
	ops := service.ProvideAccountOpsService(NewSettingRepository(integrationEntClient), NewAccountOpsRepository(integrationDB), nil,
		observed, NewGroupRepository(integrationEntClient, integrationDB), cfg, nil, nil, nil, nil, nil)
	t.Cleanup(ops.Stop)
	require.Eventually(t, func() bool {
		select {
		case <-observed.processed:
			return true
		default:
			ops.ObserveConcurrencyResult(service.AccountConcurrencyResult{AccountID: account.ID, StartedAt: time.Now(), Success: true})
			return false
		}
	}, 5*time.Second, 20*time.Millisecond, "ordinary result processing remains active")
	ops.Stop()
	require.Zero(t, observed.reads.Load(), "enabled historical degradation policy must not cause background performance reads")
	current, err := repo.GetByID(ctx, account.ID)
	require.NoError(t, err)
	require.Equal(t, 20, current.Concurrency)
	require.NotContains(t, current.Extra, service.OAuthDegradationActionExtraKey)
	require.Equal(t, []int64{group.ID}, current.GroupIDs)
	require.Equal(t, "gpt-6.1-terra", current.GetMappedModel("gpt-6.1-terra"))
}

func TestRetiredAutomationMigrationPreservesMoneyAndIndependentPauses(t *testing.T) {
	ctx := context.Background()
	tx := testEntTx(t)
	client := tx.Client()
	user := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.test", Balance: 10})
	account := mustCreateAccount(t, client, &service.Account{Name: "retired-monitor-migration"})
	require.NoError(t, client.Account.UpdateOneID(account.ID).SetSchedulable(false).Exec(ctx))
	_, err := tx.ExecContext(ctx, `INSERT INTO account_performance_monitors(account_id,config,paused,revision) VALUES($1,'{"enabled":true,"tps":{"min":20}}',true,3)`, account.ID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO ai_ops_controls(account_id,ai_paused) VALUES($1,true)`, account.ID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO auto_credit_config(user_id,enabled,notify_email,threshold,amount,cap,version) VALUES($1,true,true,5,5,10,4)`, user.ID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO auto_credit_ledger(user_id,epoch,trigger_identity,amount,balance_before,balance_after) VALUES($1,0,'historical',5,5,10)`, user.ID)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `DELETE FROM scheduler_outbox WHERE account_id=$1`, account.ID)
	require.NoError(t, err)
	raw, err := migrations.FS.ReadFile("401_retire_performance_and_auto_credit.sql")
	require.NoError(t, err)
	// Reapplying the data transition must not create more invalidations or money.
	for range 2 {
		_, err = tx.ExecContext(ctx, string(raw))
		require.NoError(t, err)
	}
	var enabled, paused, schedulable, aiPaused, notify bool
	var revision, version int64
	var threshold int
	require.NoError(t, scanSingleRow(ctx, tx, `SELECT (m.config->>'enabled')::boolean,m.paused,m.revision,(m.config->'tps'->>'min')::int,a.schedulable,c.ai_paused FROM account_performance_monitors m JOIN accounts a ON a.id=m.account_id JOIN ai_ops_controls c ON c.account_id=a.id WHERE a.id=$1`, []any{account.ID}, &enabled, &paused, &revision, &threshold, &schedulable, &aiPaused))
	require.False(t, enabled)
	require.False(t, paused)
	require.EqualValues(t, 4, revision)
	require.Equal(t, 20, threshold)
	require.False(t, schedulable, "manual account disable remains in force")
	require.True(t, aiPaused)
	require.NoError(t, scanSingleRow(ctx, tx, `SELECT enabled,notify_email,version FROM auto_credit_config WHERE user_id=$1`, []any{user.ID}, &enabled, &notify, &version))
	require.False(t, enabled)
	require.False(t, notify)
	require.EqualValues(t, 5, version)
	var balance float64
	var ledgerCount, eventCount int
	require.NoError(t, scanSingleRow(ctx, tx, `SELECT balance FROM users WHERE id=$1`, []any{user.ID}, &balance))
	require.Equal(t, 10.0, balance)
	require.NoError(t, scanSingleRow(ctx, tx, `SELECT count(*) FROM auto_credit_ledger WHERE user_id=$1 AND status='pending'`, []any{user.ID}, &ledgerCount))
	require.Equal(t, 1, ledgerCount)
	require.NoError(t, scanSingleRow(ctx, tx, `SELECT count(*) FROM scheduler_outbox WHERE account_id=$1 AND event_type='account_changed'`, []any{account.ID}, &eventCount))
	require.Equal(t, 1, eventCount)
}

func TestRetiredCreditCannotIssueThroughOrdinaryBilling(t *testing.T) {
	ctx := context.Background()
	client := testEntClient(t)
	user := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.test", Balance: 10})
	t.Cleanup(func() {
		// This legacy table intentionally retains its user FK. A committed test
		// configuration must not prevent later suites from clearing their users.
		_, cleanupErr := integrationDB.ExecContext(context.Background(), `DELETE FROM auto_credit_config WHERE user_id=$1`, user.ID)
		require.NoError(t, cleanupErr)
	})
	key := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "sk-retired-" + uuid.NewString(), Name: "retired-credit"})
	account := mustCreateAccount(t, client, &service.Account{Name: "retired-credit-" + uuid.NewString(), Type: service.AccountTypeAPIKey})
	// Simulate an enabled legacy row even after the upgrade transition.
	_, err := integrationDB.ExecContext(ctx, `INSERT INTO auto_credit_config(user_id,enabled,notify_email,threshold,amount,cap) VALUES($1,true,true,20,5,50)`, user.ID)
	require.NoError(t, err)
	cmd := &service.UsageBillingCommand{RequestID: fmt.Sprintf("retired-credit-%d-%d", user.ID, time.Now().UnixNano()), UserID: user.ID, APIKeyID: key.ID, AccountID: account.ID, AccountType: service.AccountTypeAPIKey, BalanceCost: 2}
	result, err := NewUsageBillingRepository(client, integrationDB).Apply(ctx, cmd)
	require.NoError(t, err)
	require.True(t, result.Applied)
	require.False(t, result.AutoCreditIssued)
	var balance float64
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT balance FROM users WHERE id=$1`, user.ID).Scan(&balance))
	require.Equal(t, 8.0, balance)
	for _, table := range []string{"auto_credit_ledger", "auto_credit_cache_outbox", "auto_credit_audit"} {
		var count int
		require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT count(*) FROM `+table+` WHERE user_id=$1`, user.ID).Scan(&count))
		require.Zero(t, count, table)
	}
	var epoch int
	require.NoError(t, integrationDB.QueryRowContext(ctx, `SELECT debit_epoch FROM auto_credit_config WHERE user_id=$1`, user.ID).Scan(&epoch))
	require.Zero(t, epoch, "ordinary billing must not update retired credit metadata")
}

func TestRetiredCreditCannotIssueThroughImportedSecondaryBilling(t *testing.T) {
	ctx := context.Background()
	p := newSiteFollowupPair(t)
	_, err := p.db.ExecContext(ctx, `INSERT INTO auto_credit_config(user_id,enabled,notify_email,threshold,amount,cap) VALUES($1,true,true,200,5,50)`, p.user)
	require.NoError(t, err)
	event := p.bill(t)
	for range 2 {
		result, err := p.primary.Deliver(ctx, p.peer, []site.Event{event})
		require.NoError(t, err)
		require.Empty(t, result.Rejected)
		require.NoError(t, p.local.MarkDelivered(ctx, result))
	}
	p.sync(t)
	p.balance(t, "99.00000000", "99.00000000")
	var entries, epoch int
	require.NoError(t, p.db.QueryRowContext(ctx, `SELECT count(*) FROM auto_credit_ledger WHERE user_id=$1`, p.user).Scan(&entries))
	require.Zero(t, entries)
	require.NoError(t, p.db.QueryRowContext(ctx, `SELECT debit_epoch FROM auto_credit_config WHERE user_id=$1`, p.user).Scan(&epoch))
	require.Zero(t, epoch)
}

func TestRetiredMonitorProjectionRemovesPreviouslyPublishedPause(t *testing.T) {
	ctx := context.Background()
	p := newSiteFollowupPair(t)
	_, err := p.db.ExecContext(ctx, `INSERT INTO account_performance_monitors(account_id,config,paused) VALUES($1,'{"enabled":true}',true)`, p.account)
	require.NoError(t, err)
	// Model the export metadata and installed pause left by the old binary.
	_, err = p.db.ExecContext(ctx, `INSERT INTO site_export_rows(node_id,table_name,row_key,value,revision) SELECT $1,'account_performance_monitors',account_id::text,to_jsonb(m),1 FROM account_performance_monitors m WHERE account_id=$2`, p.peer.ID, p.account)
	require.NoError(t, err)
	_, err = p.db.ExecContext(ctx, `UPDATE site_export_nodes SET fingerprint='legacy-performance-projection' WHERE node_id=$1`, p.peer.ID)
	require.NoError(t, err)
	_, err = p.replica.ExecContext(ctx, `INSERT INTO account_performance_monitors(account_id,config,paused) VALUES($1,'{"enabled":true}',true)`, p.account)
	require.NoError(t, err)
	_, err = p.replica.ExecContext(ctx, `INSERT INTO site_replica_rows(table_name,row_key,value) SELECT 'account_performance_monitors',account_id::text,to_jsonb(m) FROM account_performance_monitors m WHERE account_id=$1`, p.account)
	require.NoError(t, err)
	_, err = p.replica.ExecContext(ctx, `UPDATE accounts SET schedulable=false WHERE id=$1`, p.account)
	require.NoError(t, err)
	_, err = p.replica.ExecContext(ctx, `UPDATE site_replica_rows SET value=jsonb_set(value,'{schedulable}','false') WHERE table_name='accounts' AND row_key=$1::text`, fmt.Sprint(p.account))
	require.NoError(t, err)
	snapshot := p.sync(t)
	require.True(t, snapshot.Full, "changed projection revision must replenish an advanced replica")
	var count int
	require.NoError(t, p.replica.QueryRowContext(ctx, `SELECT count(*) FROM account_performance_monitors WHERE account_id=$1`, p.account).Scan(&count))
	require.Zero(t, count)
	var schedulable bool
	require.NoError(t, p.replica.QueryRowContext(ctx, `SELECT schedulable FROM accounts WHERE id=$1`, p.account).Scan(&schedulable))
	require.True(t, schedulable)
	require.NoError(t, p.db.QueryRowContext(ctx, `SELECT count(*) FROM site_export_rows WHERE node_id=$1 AND table_name='account_performance_monitors' AND value IS NOT NULL`, p.peer.ID).Scan(&count))
	require.Zero(t, count)
}
