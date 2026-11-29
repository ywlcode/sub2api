//go:build integration

package usagereport

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/google/uuid"
	"github.com/lib/pq"
)

func postgresJobsFixture(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("SUB2API_TEST_POSTGRES_DSN")
	if dsn == "" {
		dsn = os.Getenv("PROMPT_AUDIT_TEST_POSTGRES_DSN")
	}
	if dsn == "" {
		t.Skip("requires SUB2API_TEST_POSTGRES_DSN or PROMPT_AUDIT_TEST_POSTGRES_DSN")
	}

	ctx := context.Background()
	root, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	root.SetMaxOpenConns(4)
	t.Cleanup(func() { _ = root.Close() })

	schema := "admin_report_jobs_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := root.ExecContext(ctx, "CREATE SCHEMA "+pq.QuoteIdentifier(schema)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = root.ExecContext(context.Background(), "DROP SCHEMA "+pq.QuoteIdentifier(schema)+" CASCADE")
	})

	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		parsed, err := url.Parse(dsn)
		if err != nil {
			t.Fatal(err)
		}
		query := parsed.Query()
		query.Set("search_path", schema)
		parsed.RawQuery = query.Encode()
		dsn = parsed.String()
	} else {
		dsn += " search_path=" + pq.QuoteIdentifier(schema)
	}

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(8)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.ExecContext(ctx, `
CREATE TABLE usage_group_rollup_state(id integer PRIMARY KEY, expired_before timestamptz NOT NULL);
INSERT INTO usage_group_rollup_state VALUES (1, '-infinity');
CREATE TABLE usage_logs(created_at timestamptz NOT NULL, request_id text) PARTITION BY RANGE (created_at);
CREATE TABLE usage_logs_history PARTITION OF usage_logs FOR VALUES FROM (MINVALUE) TO ('2026-11-01 00:00:00+00');
CREATE TABLE usage_logs_current PARTITION OF usage_logs FOR VALUES FROM ('2026-11-01 00:00:00+00') TO (MAXVALUE);
`)
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"399_usage_report_hour_facts.sql", "400_admin_usage_reports.sql"} {
		sqlText, err := migrations.FS.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, string(sqlText)); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
	}
	return db
}

func TestPartitionCatalogFenceBlocksDropAndDetectsRemoval(t *testing.T) {
	db := postgresJobsFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var before string
	if err := db.QueryRowContext(ctx, "SELECT usage_report_partition_fingerprint()").Scan(&before); err != nil {
		t.Fatal(err)
	}

	fenceConn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fenceConn.Close() }()
	fenceTx, err := fenceConn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fenceTx.ExecContext(ctx, "SELECT usage_report_lock_partition_tree()"); err != nil {
		t.Fatal(err)
	}

	dropConn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dropConn.Close() }()
	if _, err := dropConn.ExecContext(ctx, "SET lock_timeout = '300ms'"); err != nil {
		t.Fatal(err)
	}
	_, err = dropConn.ExecContext(ctx, "DROP TABLE usage_logs_history")
	var pgErr *pq.Error
	if !errors.As(err, &pgErr) || string(pgErr.Code) != "55P03" {
		t.Fatalf("DROP TABLE should time out behind the catalog fence, got %v", err)
	}
	if err := fenceTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if _, err := dropConn.ExecContext(ctx, "SET lock_timeout = '5s'"); err != nil {
		t.Fatal(err)
	}
	if _, err := dropConn.ExecContext(ctx, "DROP TABLE usage_logs_history"); err != nil {
		t.Fatal(err)
	}

	var after string
	if err := db.QueryRowContext(ctx, "SELECT usage_report_partition_fingerprint()").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before == after {
		t.Fatal("partition removal did not change the catalog fingerprint")
	}
}

func TestRangeInvalidationAfterFloorAdvanceBeforePartitionDrop(t *testing.T) {
	db := postgresJobsFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := start.Add(3 * time.Hour)
	var fingerprint string
	if err := db.QueryRowContext(ctx, "SELECT usage_report_partition_fingerprint()").Scan(&fingerprint); err != nil {
		t.Fatal(err)
	}
	var jobID int64
	err := db.QueryRowContext(ctx, `
INSERT INTO admin_usage_report_jobs(owner_id, request_key, spec, partition_fingerprint, start_at, end_at, total, expires_at)
VALUES (7, 'drop-range', '{}'::jsonb, $1, $2, $3, 3, clock_timestamp() + interval '1 day')
RETURNING id`, fingerprint, start, end).Scan(&jobID)
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 3; index++ {
		bucketStart := start.Add(time.Duration(index) * time.Hour)
		_, err := db.ExecContext(ctx, `
INSERT INTO admin_usage_report_job_shards(job_id, shard_index, bucket_start, range_start, range_end, status, result)
VALUES ($1, $2, $3::timestamptz, $3::timestamptz, $3::timestamptz + interval '1 hour', 'ready', '{}'::jsonb)`, jobID, index, bucketStart)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `
UPDATE admin_usage_report_jobs SET status='running', completed=3, next_shard_index=3 WHERE id=$1`, jobID); err != nil {
		t.Fatal(err)
	}

	// The watermark moves first. It invalidates exactly the two registered
	// slices before the new floor and leaves the final ready slice intact.
	floor := start.Add(90 * time.Minute)
	if _, err := db.ExecContext(ctx, "UPDATE usage_report_policy SET discard_before=$1 WHERE id=true", floor); err != nil {
		t.Fatal(err)
	}
	assertShardStatuses(t, ctx, db, jobID, []string{"pending", "pending", "ready"})

	// The scheduled DROP invalidation and DDL share one transaction. The
	// catalog fence coexists with the transaction's own DROP lock upgrade.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "SELECT usage_report_lock_partition_tree()"); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "SELECT usage_report_invalidate_job_range($1, $2)", time.Time{}, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "DROP TABLE usage_logs_history"); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	assertShardStatuses(t, ctx, db, jobID, []string{"pending", "pending", "pending"})

	var completed int
	var status string
	var result sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT completed, status, result::text FROM admin_usage_report_jobs WHERE id=$1", jobID).Scan(&completed, &status, &result); err != nil {
		t.Fatal(err)
	}
	if completed != 0 || status != "pending" || result.Valid {
		t.Fatalf("job retained stale aggregate after partition drop: completed=%d status=%q result=%v", completed, status, result)
	}

	if _, err := db.ExecContext(ctx, "SELECT usage_report_invalidate_job_range($1, $2)", end, start); err != nil {
		t.Fatalf("empty range should be a no-op: %v", err)
	}
}

func assertShardStatuses(t *testing.T, ctx context.Context, db *sql.DB, jobID int64, expected []string) {
	t.Helper()
	rows, err := db.QueryContext(ctx, `SELECT status FROM admin_usage_report_job_shards WHERE job_id=$1 ORDER BY shard_index`, jobID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var status string
		if err := rows.Scan(&status); err != nil {
			t.Fatal(err)
		}
		got = append(got, status)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != fmt.Sprint(expected) {
		t.Fatalf("shard statuses = %v, want %v", got, expected)
	}
}
