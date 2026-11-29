//go:build integration

package usagereport

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

func TestJobAdmissionAccessExpiryAndCleanup(t *testing.T) {
	db := postgresJobsFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	e := NewEngine(db, nil, nil) // GET and Retry must not require a live worker.
	end := time.Date(2026, 11, 1, 4, 15, 0, 0, time.UTC)
	start := end.AddDate(0, 0, -90)
	spec := json.RawMessage(`{"version":1}`)
	var jobs [2]*Job
	var errs [2]error
	var wg sync.WaitGroup
	for i := range jobs {
		wg.Go(func() { jobs[i], errs[i] = e.Start(ctx, 19, "same", spec, start, end) })
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, jobs[0].ID, jobs[1].ID)
	id, err := strconv.ParseInt(jobs[0].ID, 10, 64)
	require.NoError(t, err)
	var count int
	var ttlSeconds float64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT extract(epoch FROM expires_at-created_at) FROM admin_usage_report_jobs WHERE id=$1`, id).Scan(&ttlSeconds))
	require.InDelta(t, 24*time.Hour.Seconds(), ttlSeconds, 1)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM admin_usage_report_job_shards").Scan(&count))
	require.Zero(t, count)
	for _, read := range []func(context.Context, int64, int64) (*Job, error){e.Get, e.Retry} {
		j, err := read(ctx, 21, id)
		require.ErrorIs(t, err, ErrNotFound)
		require.Nil(t, j)
	}
	otherOwner, err := e.Start(ctx, 21, "same", spec, start, end)
	require.NoError(t, err)
	require.NotEqual(t, jobs[0].ID, otherOwner.ID)
	_, err = e.Start(ctx, 19, "second", spec, start, end)
	require.NoError(t, err)
	_, err = e.Start(ctx, 19, "third", spec, start, end)
	require.ErrorIs(t, err, ErrBusy)
	// Expiry is checked before returning a ready body and before admission;
	// neither path needs to wait for the periodic physical delete.
	_, err = db.ExecContext(ctx, `UPDATE admin_usage_report_jobs SET status='ready',completed=total,
		result='{"private":true}',expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, id)
	require.NoError(t, err)
	for _, read := range []func(context.Context, int64, int64) (*Job, error){e.Get, e.Retry} {
		j, err := read(ctx, 19, id)
		require.Error(t, err)
		require.Nil(t, j)
	}
	j, err := e.Find(ctx, 19, "same")
	require.ErrorIs(t, err, ErrNotFound)
	require.Nil(t, j)
	replacement, err := e.Start(ctx, 19, "same", spec, start, end)
	require.NoError(t, err)
	require.NotEqual(t, jobs[0].ID, replacement.ID)
	require.NoError(t, e.cleanup(ctx))
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM admin_usage_report_jobs WHERE id=$1", id).Scan(&count))
	require.Zero(t, count)
}

func TestWorkerDiscardsSessionWhenLockOwnershipIsUncertain(t *testing.T) {
	for _, mode := range []string{"acquire_error", "unlock_error", "unlock_false"} {
		t.Run(mode, func(t *testing.T) {
			db := postgresJobsFixture(t)
			db.SetMaxOpenConns(1)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			var schema string
			var before int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT current_schema(),pg_backend_pid()").Scan(&schema, &before))
			// Isolate this fault injection from real workers in the shared CI
			// database. The fault leaves an actual PG session advisory lock held.
			_, err := db.ExecContext(ctx, "SET search_path TO "+pq.QuoteIdentifier(schema)+",pg_catalog")
			require.NoError(t, err)
			acquire := "RETURN true;"
			if mode == "acquire_error" {
				acquire = "RAISE EXCEPTION 'lost acquire reply';"
			}
			release := "RETURN false;"
			if mode == "unlock_error" {
				release = "RAISE EXCEPTION 'lost unlock reply';"
			}
			_, err = db.ExecContext(ctx, fmt.Sprintf(`CREATE FUNCTION pg_try_advisory_lock(integer,integer)
				RETURNS boolean LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_catalog.pg_advisory_lock(%d, $2); %s END $$;
				CREATE FUNCTION pg_advisory_unlock(integer,integer)
				RETURNS boolean LANGUAGE plpgsql AS $$ BEGIN %s END $$`, before, acquire, release))
			require.NoError(t, err)
			e := NewEngine(db, nil, nil)
			_, err = e.work(ctx)
			if mode == "acquire_error" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			var after int
			var available bool
			require.NoError(t, db.QueryRowContext(ctx, "SELECT pg_backend_pid(),pg_catalog.pg_try_advisory_xact_lock($1,1)", before).Scan(&after, &available))
			require.NotEqual(t, before, after, "session with uncertain ownership returned to the SQL pool")
			require.True(t, available, "the real lock remained held")
		})
	}
}
