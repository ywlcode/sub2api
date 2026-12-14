package migrations

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

const upstreamChannelPromptCacheShadowMigration = "396_upstream_channel_prompt_cache_shadow.sql"

func TestUpstreamChannelPromptCacheShadowMigration(t *testing.T) {
	content, err := FS.ReadFile(upstreamChannelPromptCacheShadowMigration)
	require.NoError(t, err)
	statement := strings.Join(strings.Fields(string(content)), " ")
	require.Contains(t, statement, "prompt_cache_shadow_enabled BOOLEAN NOT NULL DEFAULT false")
	require.Contains(t, statement, "COMMENT ON TABLE upstream_channels")
	require.Contains(t, statement, "COMMENT ON COLUMN upstream_channels.prompt_cache_shadow_enabled")
	require.Contains(t, statement, "observation only")
	require.Contains(t, statement, "billing or routing")
	require.NotContains(t, strings.ToLower(statement), "usage_logs")
}

// This uses only session-local temporary tables on an explicitly supplied test
// server. It never starts Docker or modifies an application schema.
func channelMigrationTestDB(t *testing.T) (context.Context, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("UPSTREAM_CHANNEL_TEST_POSTGRES_DSN")
	if dsn == "" {
		dsn = os.Getenv("SUB2API_TEST_POSTGRES_DSN")
	}
	if dsn == "" {
		t.Skip("set UPSTREAM_CHANNEL_TEST_POSTGRES_DSN to a disposable PostgreSQL fixture")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return ctx, db
}

func TestUpstreamChannelPromptCacheShadowMigrationPostgres(t *testing.T) {
	ctx, db := channelMigrationTestDB(t)
	_, err := db.ExecContext(ctx, `CREATE TEMP TABLE accounts(id BIGINT PRIMARY KEY);
SET search_path TO pg_temp;
CREATE TEMP TABLE usage_logs(id BIGINT PRIMARY KEY, actual_cost NUMERIC, input_tokens BIGINT);
INSERT INTO usage_logs VALUES(1, 0.123456, 1234)`)
	require.NoError(t, err)
	base, err := FS.ReadFile("312_upstream_channel_entities.sql")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, strings.ReplaceAll(string(base), "CREATE TABLE IF NOT EXISTS", "CREATE TEMP TABLE IF NOT EXISTS"))
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO upstream_channels(code,name,revision) VALUES('legacy-a','Legacy A',4),('legacy-b','Legacy B',9)`)
	require.NoError(t, err)
	var usageBefore string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT jsonb_agg(to_jsonb(u) ORDER BY id)::text FROM usage_logs u`).Scan(&usageBefore))
	migration, err := FS.ReadFile(upstreamChannelPromptCacheShadowMigration)
	require.NoError(t, err)

	// The runner's transaction must roll back both the column and the backfill.
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(ctx, string(migration))
	require.NoError(t, err)
	var enabled bool
	var revision int64
	require.NoError(t, tx.QueryRowContext(ctx, `SELECT prompt_cache_shadow_enabled,revision FROM upstream_channels WHERE code='legacy-a'`).Scan(&enabled, &revision))
	require.True(t, enabled)
	require.EqualValues(t, 5, revision, "backfill invalidates pre-migration confirmations")
	require.NoError(t, tx.Rollback())
	var columns int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM pg_attribute WHERE attrelid='upstream_channels'::regclass AND attname='prompt_cache_shadow_enabled' AND NOT attisdropped`).Scan(&columns))
	require.Zero(t, columns)

	_, err = db.ExecContext(ctx, string(migration))
	require.NoError(t, err)
	var enabledCount int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM upstream_channels WHERE prompt_cache_shadow_enabled`).Scan(&enabledCount))
	require.Equal(t, 2, enabledCount, "existing channels retain observation")
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO upstream_channels(code,name) VALUES('new','New') RETURNING prompt_cache_shadow_enabled,revision`).Scan(&enabled, &revision))
	require.False(t, enabled)
	require.EqualValues(t, 1, revision)
	_, err = db.ExecContext(ctx, `UPDATE upstream_channels SET prompt_cache_shadow_enabled=false,revision=revision+1 WHERE code='legacy-a'`)
	require.NoError(t, err)

	// Replay must preserve explicit false, the new-row default, and CAS revisions.
	for range 2 {
		_, err = db.ExecContext(ctx, string(migration))
		require.NoError(t, err)
		require.NoError(t, db.QueryRowContext(ctx, `SELECT prompt_cache_shadow_enabled,revision FROM upstream_channels WHERE code='legacy-a'`).Scan(&enabled, &revision))
		require.False(t, enabled)
		require.EqualValues(t, 6, revision)
		require.NoError(t, db.QueryRowContext(ctx, `SELECT prompt_cache_shadow_enabled,revision FROM upstream_channels WHERE code='legacy-b'`).Scan(&enabled, &revision))
		require.True(t, enabled)
		require.EqualValues(t, 10, revision)
		require.NoError(t, db.QueryRowContext(ctx, `SELECT prompt_cache_shadow_enabled,revision FROM upstream_channels WHERE code='new'`).Scan(&enabled, &revision))
		require.False(t, enabled)
		require.EqualValues(t, 1, revision)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO upstream_channels(code,name,prompt_cache_shadow_enabled) VALUES('invalid','Invalid',NULL)`)
	require.ErrorContains(t, err, "null value")
	var tableComment, columnComment string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT obj_description('upstream_channels'::regclass), col_description('upstream_channels'::regclass, attnum) FROM pg_attribute WHERE attrelid='upstream_channels'::regclass AND attname='prompt_cache_shadow_enabled' AND NOT attisdropped`).Scan(&tableComment, &columnComment))
	for _, comment := range []string{tableComment, columnComment} {
		require.Contains(t, comment, "observation only")
		require.Contains(t, comment, "billing or routing")
	}
	var usageAfter string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT jsonb_agg(to_jsonb(u) ORDER BY id)::text FROM usage_logs u`).Scan(&usageAfter))
	require.Equal(t, usageBefore, usageAfter)
}

func TestUpstreamChannelPromptCacheBillingMigrationPostgres(t *testing.T) {
	ctx, db := channelMigrationTestDB(t)
	_, err := db.ExecContext(ctx, `CREATE TEMP TABLE upstream_channels(
		id bigint PRIMARY KEY, prompt_cache_shadow_enabled boolean NOT NULL DEFAULT false,
		revision bigint NOT NULL DEFAULT 1);
		SET search_path TO pg_temp;
		INSERT INTO upstream_channels VALUES (1,true,4),(2,false,9)`)
	require.NoError(t, err)
	content, err := FS.ReadFile("397_upstream_channel_prompt_cache_billing_mode.sql")
	require.NoError(t, err)
	apply := func() {
		t.Helper()
		_, err := db.ExecContext(ctx, string(content))
		require.NoError(t, err)
	}
	check := func(id, revision int64, observe bool, mode string) {
		t.Helper()
		var rev int64
		var logging bool
		var policy string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT revision,prompt_cache_shadow_enabled,prompt_cache_billing_mode FROM upstream_channels WHERE id=$1`, id).Scan(&rev, &logging, &policy))
		require.Equal(t, revision, rev)
		require.Equal(t, observe, logging)
		require.Equal(t, mode, policy)
	}
	apply()
	check(1, 4, true, "upstream")
	check(2, 9, false, "upstream")
	_, err = db.ExecContext(ctx, `INSERT INTO upstream_channels(id) VALUES(3);
		UPDATE upstream_channels SET prompt_cache_billing_mode='max_cache',revision=revision+1 WHERE id=2;
		UPDATE upstream_channels SET prompt_cache_shadow_enabled=true,revision=revision+1 WHERE id=2`)
	require.NoError(t, err)
	apply()
	check(1, 4, true, "upstream")
	check(2, 11, true, "max_cache")
	check(3, 1, false, "upstream")
	for _, invalid := range []any{nil, "", "MAX_CACHE", "discount"} {
		_, err := db.ExecContext(ctx, `UPDATE upstream_channels SET prompt_cache_billing_mode=$1 WHERE id=2`, invalid)
		require.Error(t, err, "invalid billing mode %v", invalid)
	}
	check(2, 11, true, "max_cache")
}

func TestUpstreamChannelPromptCacheClientPolicyMigrationPostgres(t *testing.T) {
	ctx, db := channelMigrationTestDB(t)
	_, err := db.ExecContext(ctx, `CREATE TEMP TABLE upstream_channels(
		id bigint PRIMARY KEY, revision bigint NOT NULL DEFAULT 1, updated_at timestamptz DEFAULT now(),
		prompt_cache_billing_mode text NOT NULL DEFAULT 'upstream');
		SET search_path TO pg_temp;
		INSERT INTO upstream_channels(id,revision,prompt_cache_billing_mode) VALUES
		(1,4,'upstream'),(2,9,'max_cache')`)
	require.NoError(t, err)
	migration, err := FS.ReadFile("402_upstream_channel_prompt_cache_client_policy.sql")
	require.NoError(t, err)
	apply := func() {
		t.Helper()
		_, err := db.ExecContext(ctx, string(migration))
		require.NoError(t, err)
	}
	check := func(id, wantRevision int, wantPolicy string) {
		t.Helper()
		var revision int
		var policy string
		require.NoError(t, db.QueryRowContext(ctx, `SELECT revision,prompt_cache_client_policy FROM upstream_channels WHERE id=$1`, id).Scan(&revision, &policy))
		require.Equal(t, wantRevision, revision)
		require.JSONEq(t, wantPolicy, policy)
	}
	const defaults = `{"mode":"blacklist","blacklist":["ZCode","claude","Go-http-client","python-httpx"],"whitelist":["codex"]}`
	const custom = `{"mode":"all","blacklist":[],"whitelist":["codex","pi"]}`
	apply()
	check(1, 4, defaults)
	check(2, 10, defaults)
	_, err = db.ExecContext(ctx, `INSERT INTO upstream_channels(id) VALUES(3)`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE upstream_channels SET prompt_cache_client_policy=$1,revision=revision+1 WHERE id=2`, custom)
	require.NoError(t, err)
	apply()
	check(2, 11, custom)
	check(3, 1, defaults)
	for _, invalid := range []any{nil, `null`, `{}`, `{"mode":"invalid","blacklist":[],"whitelist":[]}`, `{"mode":"all","blacklist":null,"whitelist":[]}`} {
		_, err = db.ExecContext(ctx, `UPDATE upstream_channels SET prompt_cache_client_policy=$1 WHERE id=2`, invalid)
		require.Error(t, err)
	}
	check(2, 11, custom)
}
