//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestUsageReportBuildConcurrentChangesAndRetention(t *testing.T) {
	ctx := context.Background()
	db, _ := newImageUpgradeDatabase(t, ctx)
	base := time.Date(2025, 5, 3, 8, 0, 0, 0, time.UTC)
	h := func(offset int) time.Time { return base.Add(time.Duration(offset) * time.Hour) }
	_, err := db.ExecContext(ctx, `
		INSERT INTO users(id,email,password_hash) VALUES (101,'report-build@fixture.test','x');
		INSERT INTO accounts(id,name,platform,type) VALUES (301,'report','openai','apikey');
		INSERT INTO api_keys(id,user_id,key,name) VALUES (201,101,'report-build-key','fixture');`)
	require.NoError(t, err)
	write := func(q sqlExecutor, id int, at time.Time, tokens int) {
		t.Helper()
		_, writeErr := q.ExecContext(ctx, `INSERT INTO usage_logs(id,created_at,user_id,account_id,api_key_id,model,input_tokens,actual_cost)
			VALUES ($1,$2,101,301,201,'fixture',$3,2)`, id, at, tokens)
		require.NoError(t, writeErr)
	}
	built := func(hour int) {
		t.Helper()
		published, buildErr := rebuildUsageReportHour(ctx, db, h(hour))
		require.NoError(t, buildErr)
		require.True(t, published)
	}
	ready := func(hour int) bool {
		t.Helper()
		var found bool
		require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_report_hours WHERE bucket_start=$1 AND ready)`, h(hour)).Scan(&found))
		return found
	}
	read := func(wantRequests, wantTokens int) {
		t.Helper()
		for _, detailed := range []bool{false, true} {
			var seen, tokens int64
			require.NoError(t, db.QueryRowContext(ctx, "SELECT COALESCE(SUM(requests),0), COALESCE(SUM(input_tokens),0) FROM "+usageReportSource("$1", "$2", detailed)+" AS s", h(0), h(5)).Scan(&seen, &tokens))
			require.EqualValues(t, wantRequests, seen)
			require.EqualValues(t, wantTokens, tokens)
		}
	}
	var markers int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM usage_report_hours").Scan(&markers))
	require.Zero(t, markers, "migrating an empty database must not start a historical scan")
	// An insert that began before the first registration holds a shared fence;
	// registration must decline promptly instead of publishing that snapshot.
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	write(tx, 11, h(0).Add(time.Minute), 10)
	registerCtx, cancel := context.WithTimeout(ctx, time.Second)
	registered, err := registerUsageReportHour(registerCtx, db, h(0), uuid.NewString())
	cancel()
	require.NoError(t, err)
	require.False(t, registered)
	require.NoError(t, tx.Commit())
	read(1, 10)
	built(0)
	built(1) // even an empty bucket gets a positive coverage marker
	read(1, 10)
	write(db, 12, h(0).Add(20*time.Minute), 15)
	require.False(t, ready(0))
	read(2, 25)
	token := uuid.NewString()
	registered, err = registerUsageReportHour(ctx, db, h(0), token)
	require.NoError(t, err)
	require.True(t, registered)
	_, err = db.ExecContext(ctx, "UPDATE usage_logs SET input_tokens=31,created_at=$1 WHERE id=11", h(1).Add(time.Minute))
	require.NoError(t, err)
	require.False(t, ready(1))
	published, err := buildRegisteredUsageReportHour(ctx, db, h(0), token)
	require.ErrorIs(t, err, errReportHourChanged)
	require.False(t, published, "a writer canceled this generation")
	read(2, 46)
	built(0)
	built(1)
	tx2, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx2.Rollback() }()
	_, err = tx2.ExecContext(ctx, "DELETE FROM usage_logs WHERE id=12")
	require.NoError(t, err)
	require.NoError(t, tx2.Rollback())
	require.True(t, ready(0))
	read(2, 46)
	_, err = db.ExecContext(ctx, "DELETE FROM usage_logs WHERE id=12")
	require.NoError(t, err)
	require.False(t, ready(0))
	built(0)
	read(1, 31)

	// Expiring hourly aggregates while raw rows are retained must not hide raw
	// usage. Manual or scheduled rebuilds must not resurrect expired facts.
	require.NoError(t, expireUsageReportFacts(ctx, db, h(2)))
	require.False(t, ready(1))
	var oldFacts int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM usage_report_facts WHERE bucket_start<$1", h(2)).Scan(&oldFacts))
	require.Zero(t, oldFacts)
	read(1, 31)
	var missing int
	require.NoError(t, BackfillUsageReportHours(ctx, db, h(0), h(4), 100*time.Millisecond,
		func(_ time.Time, _ int, remaining int) { missing = remaining }))
	require.Zero(t, missing)
	require.False(t, ready(1))
	require.True(t, ready(2))
	require.True(t, ready(3))

	write(db, 13, h(3).Add(time.Minute), 45)
	built(3)
	read(2, 76)
	_, err = db.ExecContext(ctx, "TRUNCATE usage_logs CASCADE")
	require.NoError(t, err)
	require.False(t, ready(3))
	read(0, 0)
}

func TestUsageReportPartitionInvalidation(t *testing.T) {
	ctx := context.Background()
	schema := createGroupUsageRollupTriggerTestSchema(t, ctx, true)
	db := openGroupUsageRollupSchemaDB(t, schema, "Asia/Shanghai")
	for _, name := range []string{"399_usage_report_hour_facts.sql", "400_admin_usage_reports.sql"} {
		b, err := migrations.FS.ReadFile(name)
		require.NoError(t, err)
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, string(b))
		if err != nil {
			_ = tx.Rollback()
			t.Fatalf("apply %s: %v", name, err)
		}
		require.NoError(t, tx.Commit())
	}
	repo := newDashboardAggregationRepositoryWithSQL(db)
	repo.reportFacts = true
	base := time.Date(2025, 5, 31, 16, 0, 0, 0, time.UTC) // local June already
	require.NoError(t, repo.createUsageLogsPartition(ctx, base.Add(12*time.Hour)))
	_, err := db.ExecContext(ctx, "INSERT INTO users VALUES (101),(102)")
	require.NoError(t, err)
	mark := func(at time.Time) {
		_, e := db.ExecContext(ctx, "INSERT INTO usage_report_hours(bucket_start, ready) VALUES ($1,true) ON CONFLICT (bucket_start) DO UPDATE SET ready=true", at)
		require.NoError(t, e)
	}
	isReady := func(at time.Time) bool {
		var value bool
		require.NoError(t, db.QueryRowContext(ctx, "SELECT ready FROM usage_report_hours WHERE bucket_start=$1", at).Scan(&value))
		return value
	}
	for _, row := range []struct {
		table  string
		uid    int
		offset int
	}{
		{"usage_logs", 101, 0}, {"usage_logs_202506", 101, 1}, {"usage_logs_default", 102, -2},
	} {
		at := base.Add(time.Duration(row.offset) * time.Hour)
		mark(at)
		_, err = db.ExecContext(ctx, "INSERT INTO "+row.table+"(id,user_id,actual_cost,created_at) VALUES ($1,$2,1,$3)", 500+row.offset, row.uid, at)
		require.NoError(t, err)
		require.False(t, isReady(at), row.table)
		mark(at)
	}
	earlier := base.Add(-2 * time.Hour)
	_, err = db.ExecContext(ctx, "DELETE FROM users WHERE id=102")
	require.NoError(t, err)
	require.False(t, isReady(earlier), "foreign-key cascade into a child")
	mark(earlier)
	require.NoError(t, repo.dropUsageLogsPartition(ctx, "usage_logs_202506"))
	require.False(t, isReady(base), "the first local June hour is still UTC May")
	require.False(t, isReady(base.Add(time.Hour)))
	require.True(t, isReady(earlier))
	visible := func(at time.Time) bool {
		t.Helper()
		var found bool
		require.NoError(t, db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM usage_report_verified_hours WHERE bucket_start=$1 AND ready)", at).Scan(&found))
		return found
	}
	require.True(t, visible(earlier), "managed DROP preserves unrelated published hours")
	// An external DDL does not fire a statement trigger on usage_logs. It
	// must hide stale facts for fresh reports too, before any worker runs.
	_, err = db.ExecContext(ctx, "ALTER TABLE usage_logs DETACH PARTITION usage_logs_default")
	require.NoError(t, err)
	require.True(t, isReady(earlier), "the old physical marker is still present")
	require.False(t, visible(earlier))
	require.NoError(t, repo.createUsageLogsPartition(ctx, base.AddDate(0, 2, 0)))
	require.False(t, visible(earlier), "later managed creation cannot bless an unknown change")
	_, err = db.ExecContext(ctx, "ALTER TABLE usage_logs ATTACH PARTITION usage_logs_default DEFAULT")
	require.NoError(t, err)
	_, err = reportPendingHours(ctx, db, base, base.Add(time.Hour), 3, true)
	require.NoError(t, err)
	require.False(t, isReady(earlier), "repair atomically invalidates old claims")
	mark(earlier)
	require.True(t, visible(earlier), "newly rebuilt data is visible under the new topology")
}
