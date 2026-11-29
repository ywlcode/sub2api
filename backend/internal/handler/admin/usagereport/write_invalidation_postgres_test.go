//go:build integration

package usagereport

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Keep writes after a report's cutoff cheap even in its final, partially
// covered hour. An actually late row in the next statement must still reset it.
func TestUnrelatedUsageWritesDoNotScanAllReportShards(t *testing.T) {
	db := postgresJobsFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(ctx, `
		INSERT INTO admin_usage_report_jobs(owner_id,request_key,spec,partition_fingerprint,start_at,end_at,
			status,total,completed,next_shard_index,result,expires_at)
		SELECT i,'fixture-'||i,'{}',usage_report_partition_fingerprint(),t-interval '30 days',t,'ready',721,721,721,'{}',
			now()+interval '1 day' FROM generate_series(1,20) i, (VALUES(timestamptz '2026-10-25 12:30Z')) v(t)`)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, `INSERT INTO admin_usage_report_job_shards(job_id,shard_index,bucket_start,
		range_start,range_end,status,result,attempts)
		SELECT j.id,i,h,greatest(h,j.start_at),least(h+interval '1 hour',j.end_at),'ready','1',1
		FROM admin_usage_report_jobs j CROSS JOIN generate_series(0,720) i
		CROSS JOIN LATERAL (SELECT date_trunc('hour',j.start_at,'UTC')+i*interval '1 hour' AS h) b;
		ANALYZE admin_usage_report_jobs; ANALYZE admin_usage_report_job_shards;`)
	require.NoError(t, err)
	write := func(late bool) {
		t.Helper()
		when := "2026-10-25T12:30:01Z"
		if late {
			when = "2026-10-25T12:29:59Z"
		}
		_, e := conn.ExecContext(ctx, "INSERT INTO usage_logs(created_at,request_id) VALUES($1,'plan-fixture')", when)
		require.NoError(t, e)
	}
	// Include the generic PL/pgSQL plan, not just a first execution.
	for range 7 {
		write(false)
	}
	scanned := func() int64 {
		t.Helper()
		_, e := conn.ExecContext(ctx, "SELECT pg_stat_force_next_flush()")
		require.NoError(t, e)
		var n int64
		require.NoError(t, conn.QueryRowContext(ctx,
			"SELECT pg_stat_get_tuples_returned('admin_usage_report_job_shards'::regclass)").Scan(&n))
		return n
	}
	before := scanned()
	write(false)
	require.Less(t, scanned()-before, int64(100), "one unrelated write scanned historical report shards")
	var count int
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT count(*) FROM admin_usage_report_jobs WHERE status='ready'").Scan(&count))
	require.Equal(t, 20, count)
	before = scanned()
	write(true)
	require.Less(t, scanned()-before, int64(200), "invalidating twenty matching pieces scanned unrelated report history")
	require.NoError(t, conn.QueryRowContext(ctx, "SELECT count(*) FROM admin_usage_report_jobs WHERE status='pending' AND completed=720 AND result IS NULL").Scan(&count))
	require.Equal(t, 20, count)
}

func TestWorkerCannotReclaimPendingShardDuringUncommittedSourceWrite(t *testing.T) {
	db := postgresJobsFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	start := time.Date(2026, 10, 10, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	var id int64
	require.NoError(t, db.QueryRowContext(ctx, `INSERT INTO admin_usage_report_jobs(owner_id,request_key,spec,partition_fingerprint,
		start_at,end_at,total,next_shard_index,expires_at) VALUES(7,'retry-fixture','{}',usage_report_partition_fingerprint(),$1,$2,1,1,
		now()+interval '24 hours') RETURNING id`, start, end).Scan(&id))
	_, err := db.ExecContext(ctx, `INSERT INTO admin_usage_report_job_shards(job_id,shard_index,bucket_start,range_start,range_end,status)
		VALUES($1,0,$2,$2,$3,'pending')`, id, start, end)
	require.NoError(t, err)
	writer, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = writer.Rollback() }()
	_, err = writer.ExecContext(ctx, "INSERT INTO usage_logs(created_at,request_id) VALUES($1,'late-write')", start.Add(time.Minute))
	require.NoError(t, err)
	var calls int
	engine := NewEngine(db, func(ctx context.Context, tx *sql.Tx, _ json.RawMessage, start, end time.Time) (json.RawMessage, error) {
		calls++
		var n int
		err := tx.QueryRowContext(ctx, "SELECT count(*) FROM usage_logs WHERE created_at >= $1 AND created_at < $2", start, end).Scan(&n)
		if err != nil {
			return nil, err
		}
		return json.Marshal(n)
	}, nil)
	more, err := engine.work(ctx)
	require.NoError(t, err)
	require.False(t, more, "work must be deferred while the source writer owns the hour")
	require.Zero(t, calls, "a retry would read a snapshot missing the uncommitted usage")
	require.NoError(t, writer.Commit())
	require.NoError(t, runWorkerPostgresStep(ctx, engine))
	var result string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT result::text FROM admin_usage_report_job_shards WHERE job_id=$1 AND status='ready' AND attempts=1", id).Scan(&result))
	require.Equal(t, "1", result)
}
