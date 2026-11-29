package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

var errReportHourChanged = errors.New("usage report hour changed during rebuild")

func usageReportInsertSQL() string {
	var names, sums []string
	for _, m := range usageReportMeasures {
		names = append(names, m.name)
		sums = append(sums, "SUM("+m.name+")")
	}
	ids, dims := strings.Join(usageReportIdentities, ", "), strings.Join(usageReportDimensions, ", ")
	// GROUPING SETS creates two separately selectable (never additive) views
	// with one scan of the source rows. Keep NULL on all-unknown supplier costs.
	return `INSERT INTO usage_report_facts(bucket_start,detailed,` + ids + "," + dims + "," + strings.Join(names, ", ") + `)
	SELECT $1::timestamptz, GROUPING(user_id)=0, ` + ids + "," + dims + "," + strings.Join(sums, ", ") + `
	FROM (SELECT ` + usageReportRawProjection() + ` FROM usage_logs u WHERE u.created_at>=$1 AND u.created_at<$2) inputs
	GROUP BY GROUPING SETS ((` + ids + "," + dims + `),(` + dims + `))`
}

// Only registration competes for the writers' shared advisory lock. Never hold
// the exclusive lock during the actual aggregation. A late upload or cleanup
// can cancel our token while we scan; failed publication rolls back all facts.
func rebuildUsageReportHour(ctx context.Context, db *sql.DB, hour time.Time) (bool, error) {
	hour = hour.UTC()
	if !hour.Equal(hour.Truncate(time.Hour)) {
		return false, fmt.Errorf("report hour is not aligned: %v", hour)
	}
	token := uuid.NewString()
	registered, err := registerUsageReportHour(ctx, db, hour, token)
	if err != nil || !registered {
		return false, err
	}
	return buildRegisteredUsageReportHour(ctx, db, hour, token)
}

func buildRegisteredUsageReportHour(ctx context.Context, db *sql.DB, hour time.Time, token string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, `SET LOCAL max_parallel_workers_per_gather=0; SET LOCAL jit=off; SET LOCAL lock_timeout='2s'; SET LOCAL statement_timeout='35s'`); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM usage_report_facts WHERE bucket_start=$1`, hour); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, usageReportInsertSQL(), hour, hour.Add(time.Hour)); err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE usage_report_hours SET ready=true,build_token=NULL,build_started_at=NULL
	 WHERE bucket_start=$1 AND build_token=$2 AND bucket_start >= (SELECT discard_before FROM usage_report_policy WHERE id)
	 AND bucket_start >= (SELECT expired_before FROM usage_group_rollup_state WHERE id=1)`, hour, token)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n != 1 {
		return false, errReportHourChanged
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func registerUsageReportHour(ctx context.Context, db *sql.DB, hour time.Time, token string) (bool, error) {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var locked bool
	if err = tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(19077013,hashint8((extract(epoch FROM $1::timestamptz)/3600)::bigint))`, hour).Scan(&locked); err != nil || !locked {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO usage_report_hours(bucket_start,ready,build_token,build_started_at)
	 SELECT $1::timestamptz,false,$2,clock_timestamp() WHERE $1::timestamptz + interval '1 hour' <= clock_timestamp()
	 AND $1::timestamptz >= (SELECT discard_before FROM usage_report_policy WHERE id)
	 AND $1::timestamptz >= (SELECT expired_before FROM usage_group_rollup_state WHERE id=1)
	 ON CONFLICT(bucket_start) DO UPDATE SET build_token=EXCLUDED.build_token,build_started_at=EXCLUDED.build_started_at
	 WHERE NOT usage_report_hours.ready AND (usage_report_hours.build_token IS NULL OR usage_report_hours.build_started_at < clock_timestamp()-interval '2 minutes')`, hour, token)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	return true, tx.Commit()
}

func reportPendingHours(ctx context.Context, db *sql.DB, start, end time.Time, limit int, includeDirtyHistory bool) ([]time.Time, error) {
	// A catalog change outside normal partition maintenance hides old facts
	// immediately. The next scheduled/manual pass registers them for repair.
	repairCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	_, repairErr := db.ExecContext(repairCtx, "SELECT usage_report_reconcile_tree()")
	cancel()
	if repairErr != nil {
		return nil, fmt.Errorf("check usage report source partitions: %w", repairErr)
	}
	rows, err := db.QueryContext(ctx, `WITH bounds AS (SELECT greatest($1::timestamptz,(SELECT discard_before FROM usage_report_policy WHERE id),
	 (SELECT expired_before FROM usage_group_rollup_state WHERE id=1)) lo,least($2::timestamptz,date_trunc('hour',now(),'UTC')) hi), candidates AS (
	 SELECT h FROM bounds CROSS JOIN LATERAL generate_series(date_trunc('hour',lo,'UTC'),hi-interval '1 hour',interval '1 hour') h WHERE h>=lo
	 UNION ALL SELECT bucket_start FROM usage_report_hours,bounds WHERE $4 AND bucket_start < lo AND bucket_start<hi AND NOT ready
	 AND bucket_start >= (SELECT discard_before FROM usage_report_policy WHERE id) AND bucket_start >= (SELECT expired_before FROM usage_group_rollup_state WHERE id=1))
	 SELECT h FROM candidates LEFT JOIN usage_report_hours p ON p.bucket_start=h WHERE NOT COALESCE(p.ready,false)
	 AND (p.build_token IS NULL OR p.build_started_at<now()-interval '2 minutes') ORDER BY h DESC LIMIT $3`, start, end, limit, includeDirtyHistory)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var hours []time.Time
	for rows.Next() {
		var h time.Time
		if err = rows.Scan(&h); err != nil {
			return nil, err
		}
		hours = append(hours, h.UTC())
	}
	return hours, rows.Err()
}

// SyncUsageReportHours repairs dirty history and builds only a few completed
// hours per ordinary dashboard tick. The manual initializer can do a wider,
// paced backfill without starting the web service or a second recurring worker.
func (r *dashboardAggregationRepository) SyncUsageReportHours(ctx context.Context, start, end time.Time) error {
	db, ok := r.sql.(*sql.DB)
	if !r.reportFacts || !ok {
		return nil
	}
	hours, err := reportPendingHours(ctx, db, start.UTC().Truncate(time.Hour), end, 3, true)
	if err != nil {
		return err
	}
	for _, h := range hours {
		if _, err = rebuildUsageReportHour(ctx, db, h); err != nil && !errors.Is(err, errReportHourChanged) {
			return err
		}
	}
	return nil
}

// Invalidate coverage before reclaiming physical rows. Readers can still see
// any surviving raw rows while retention deletes in batches; they never count
// deleted ones. The persistent floor prevents an interrupted backfill from
// resurrecting purged aggregates. Ordinary sync never deletes retained data.
func expireUsageReportFacts(ctx context.Context, q sqlExecutor, cutoff time.Time) error {
	if _, err := q.ExecContext(ctx, `UPDATE usage_report_policy SET discard_before=$1 WHERE id AND discard_before<$1`, cutoff.UTC()); err != nil {
		return fmt.Errorf("advance usage report retention: %w", err)
	}
	for _, table := range []string{"usage_report_hours", "usage_report_facts"} {
		if _, err := deleteHistoryBatches(ctx, q, table, "bucket_start", "", cutoff); err != nil {
			return fmt.Errorf("expire %s: %w", table, err)
		}
	}
	return nil
}

// BackfillUsageReportHours is the manual initializer. Publish one closed UTC
// hour per transaction, newest first. Restarting skips published (including
// empty) hours. An in-flight claim by another worker is not proof of completion.
func BackfillUsageReportHours(ctx context.Context, db *sql.DB, start, end time.Time, pause time.Duration, progress func(time.Time, int, int)) error {
	if db == nil || !end.After(start) || end.Sub(start) > 366*24*time.Hour || !start.Equal(start.Truncate(time.Hour)) || !end.Equal(end.Truncate(time.Hour)) || pause < 100*time.Millisecond {
		return errors.New("invalid usage report backfill range or pacing")
	}
	lastProgress := time.Now()
	rebuilt := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hours, err := reportPendingHours(ctx, db, start, end, 12, false)
		if err != nil {
			return err
		}
		for _, hour := range hours {
			built, buildErr := rebuildUsageReportHour(ctx, db, hour)
			if buildErr != nil && !errors.Is(buildErr, errReportHourChanged) {
				return fmt.Errorf("build report hour %s: %w", hour.Format(time.RFC3339), buildErr)
			}
			if built {
				rebuilt++
				lastProgress = time.Now()
			}
			if err = waitForDatabaseInitializationRetry(ctx, pause); err != nil {
				return err
			}
		}
		var missing int
		err = db.QueryRowContext(ctx, `SELECT count(*) FROM generate_series($1::timestamptz,$2::timestamptz-interval '1 hour',interval '1 hour') h
		 WHERE h >= (SELECT discard_before FROM usage_report_policy WHERE id) AND h >= (SELECT expired_before FROM usage_group_rollup_state WHERE id=1)
		 AND NOT EXISTS (SELECT 1 FROM usage_report_verified_hours m WHERE m.bucket_start=h AND m.ready)`, start, end).Scan(&missing)
		if err != nil {
			return err
		}
		if progress != nil {
			progress(end, rebuilt, missing)
		}
		if missing == 0 {
			return nil
		}
		if time.Since(lastProgress) > 3*time.Minute {
			return fmt.Errorf("%d report hours still missing, rerun to resume", missing)
		}
		if len(hours) == 0 {
			if err = waitForDatabaseInitializationRetry(ctx, time.Second); err != nil {
				return err
			}
		}
	}
}
