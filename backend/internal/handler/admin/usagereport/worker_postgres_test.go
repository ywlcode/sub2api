//go:build integration

package usagereport

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"iter"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestWorkerSourceChangeDuringRunInvalidatesPublication(t *testing.T) {
	db := postgresJobsFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	start := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	seedID := "seed-" + uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO usage_logs(created_at,request_id) VALUES ($1,$2)`, start.Add(10*time.Minute), seedID); err != nil {
		t.Fatal(err)
	}

	readSnapshot := make(chan json.RawMessage, 1)
	releaseRun := make(chan struct{})
	var calls atomic.Int32
	run := func(runCtx context.Context, tx *sql.Tx, _ json.RawMessage, from, to time.Time) (json.RawMessage, error) {
		var result string
		err := tx.QueryRowContext(runCtx, `SELECT COALESCE(jsonb_agg(request_id ORDER BY request_id),'[]'::jsonb)::text
			FROM usage_logs WHERE created_at >= $1 AND created_at < $2`, from, to).Scan(&result)
		if err != nil {
			return nil, err
		}
		payload := json.RawMessage(result)
		if calls.Add(1) == 1 {
			readSnapshot <- append(json.RawMessage(nil), payload...)
			select {
			case <-releaseRun:
			case <-runCtx.Done():
				return nil, runCtx.Err()
			}
		}
		return payload, nil
	}
	merge := func(parts iter.Seq2[json.RawMessage, error]) (json.RawMessage, error) {
		var result json.RawMessage
		for part, err := range parts {
			if err != nil {
				return nil, err
			}
			result = append(result[:0], part...)
		}
		if result == nil {
			return nil, errors.New("merge received no shard results")
		}
		return result, nil
	}

	engine := NewEngine(db, run, merge)
	owner := int64(880001)
	job, err := engine.Start(ctx, owner, uuid.NewString(), json.RawMessage(`{}`), start, end)
	if err != nil {
		t.Fatal(err)
	}

	workerDone := make(chan error, 1)
	go func() {
		workerDone <- runWorkerPostgresStep(ctx, engine)
	}()

	select {
	case snapshot := <-readSnapshot:
		var ids []string
		if err := json.Unmarshal(snapshot, &ids); err != nil {
			t.Fatal(err)
		}
		if len(ids) != 1 || ids[0] != seedID {
			t.Fatalf("first callback snapshot = %v, want only the seed row", ids)
		}
	case err := <-workerDone:
		t.Fatalf("worker finished before entering the blocked callback: %v", err)
	case <-ctx.Done():
		t.Fatal("worker did not reach the source read within the deadline")
	}

	writeCtx, writeCancel := context.WithTimeout(ctx, 5*time.Second)
	defer writeCancel()
	tx, err := db.BeginTx(writeCtx, nil)
	if err != nil {
		t.Fatal(err)
	}
	replacementID := "replacement-" + uuid.NewString()
	if _, err := tx.ExecContext(writeCtx, `INSERT INTO usage_logs(created_at,request_id) VALUES ($1,$2)`, start.Add(20*time.Minute), replacementID); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(writeCtx, `DELETE FROM usage_logs WHERE request_id=$1`, seedID); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("source write and cleanup did not commit while run callback was blocked: %v", err)
	}

	close(releaseRun)
	select {
	case err := <-workerDone:
		if err != nil {
			t.Fatalf("worker could not finish the stale callback path: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("worker did not finish after the blocked callback was released")
	}

	var shardStatus string
	var shardResult sql.NullString
	var completed int
	if err := db.QueryRowContext(ctx, `SELECT s.status,s.result::text,j.completed
		FROM admin_usage_report_job_shards s JOIN admin_usage_report_jobs j ON j.id=s.job_id
		WHERE s.job_id=$1`, mustParseJobID(t, job.ID)).Scan(&shardStatus, &shardResult, &completed); err != nil {
		t.Fatal(err)
	}
	if shardStatus != "pending" || shardResult.Valid || completed != 0 {
		t.Fatalf("stale callback published after invalidation: shard=%q result=%v completed=%d", shardStatus, shardResult, completed)
	}

	if err := runWorkerPostgresStep(ctx, engine); err != nil {
		t.Fatalf("recompute invalidated shard: %v", err)
	}
	if err := runWorkerPostgresStep(ctx, engine); err != nil {
		t.Fatalf("aggregate recomputed shard: %v", err)
	}
	ready, err := engine.Get(ctx, owner, mustParseJobID(t, job.ID))
	if err != nil {
		t.Fatal(err)
	}
	if ready.Status != "ready" {
		t.Fatalf("job status = %q, want ready", ready.Status)
	}
	var finalIDs []string
	if err := json.Unmarshal(ready.Result, &finalIDs); err != nil {
		t.Fatal(err)
	}
	if len(finalIDs) != 1 || finalIDs[0] != replacementID {
		t.Fatalf("recomputed result = %v, want only %q", finalIDs, replacementID)
	}
}

func TestWorkerReclaimsRunningShardAndAggregateBeforeLeaseExpiry(t *testing.T) {
	db := postgresJobsFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	start := time.Date(2026, 10, 12, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)
	var fingerprint string
	if err := db.QueryRowContext(ctx, "SELECT usage_report_partition_fingerprint()").Scan(&fingerprint); err != nil {
		t.Fatal(err)
	}
	leaseToken := uuid.NewString()
	var jobID int64
	err := db.QueryRowContext(ctx, `INSERT INTO admin_usage_report_jobs
		(owner_id,request_key,spec,partition_fingerprint,start_at,end_at,total,next_shard_index,status,expires_at)
		VALUES ($1,$2,'{}'::jsonb,$3,$4,$5,1,1,'running',clock_timestamp()+interval '1 day') RETURNING id`,
		880002, uuid.NewString(), fingerprint, start, end).Scan(&jobID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO admin_usage_report_job_shards
		(job_id,shard_index,bucket_start,range_start,range_end,status,attempts,lease_token,lease_until)
		VALUES ($1,0,$2,$3,$4,'running',$5,$6::uuid,clock_timestamp()+interval '1 hour')`,
		jobID, start, start, end, maxShardAttempts, leaseToken)
	if err != nil {
		t.Fatal(err)
	}

	var ranShard atomic.Bool
	shardEngine := NewEngine(db, func(context.Context, *sql.Tx, json.RawMessage, time.Time, time.Time) (json.RawMessage, error) {
		ranShard.Store(true)
		return json.RawMessage(`{"value":1}`), nil
	}, nil)
	if err := runWorkerPostgresStep(ctx, shardEngine); err != nil {
		t.Fatalf("worker waited for the running shard lease or exhausted its attempts: %v", err)
	}
	if !ranShard.Load() {
		t.Fatal("worker did not rerun the orphaned shard")
	}
	var shardStatus string
	var attempts int
	if err := db.QueryRowContext(ctx, `SELECT status,attempts FROM admin_usage_report_job_shards WHERE job_id=$1`, jobID).Scan(&shardStatus, &attempts); err != nil {
		t.Fatal(err)
	}
	if shardStatus != "ready" || attempts != maxShardAttempts {
		t.Fatalf("reclaimed shard state = (%q,%d), want (ready,%d)", shardStatus, attempts, maxShardAttempts)
	}

	aggregateToken := uuid.NewString()
	if _, err := db.ExecContext(ctx, `UPDATE admin_usage_report_jobs
		SET aggregate_attempts=$2,aggregate_next_at=clock_timestamp()-interval '1 hour',
		    aggregate_token=$3::uuid,aggregate_lease_until=clock_timestamp()+interval '1 hour'
		WHERE id=$1`, jobID, maxAggregateTries, aggregateToken); err != nil {
		t.Fatal(err)
	}
	var merged atomic.Bool
	aggregateEngine := NewEngine(db, nil, func(parts iter.Seq2[json.RawMessage, error]) (json.RawMessage, error) {
		var last json.RawMessage
		for part, err := range parts {
			if err != nil {
				return nil, err
			}
			last = append(last[:0], part...)
		}
		if last == nil {
			return nil, errors.New("aggregate received no shard results")
		}
		merged.Store(true)
		return json.RawMessage(`{"merged":true}`), nil
	})
	if err := runWorkerPostgresStep(ctx, aggregateEngine); err != nil {
		t.Fatalf("worker waited for the running aggregate lease or exhausted its attempts: %v", err)
	}
	if !merged.Load() {
		t.Fatal("worker did not rerun the orphaned aggregate")
	}
	var status string
	var aggregateAttempts int
	var result string
	if err := db.QueryRowContext(ctx, `SELECT status,aggregate_attempts,result::text FROM admin_usage_report_jobs WHERE id=$1`, jobID).Scan(&status, &aggregateAttempts, &result); err != nil {
		t.Fatal(err)
	}
	if status != "ready" || aggregateAttempts != maxAggregateTries || result != `{"merged": true}` {
		t.Fatalf("reclaimed aggregate state = (%q,%d,%s), want (ready,%d,{\"merged\":true})", status, aggregateAttempts, result, maxAggregateTries)
	}
}

func runWorkerPostgresStep(ctx context.Context, engine *Engine) error {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		more, err := engine.work(ctx)
		if err != nil {
			return err
		}
		if more {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func mustParseJobID(t *testing.T, value string) int64 {
	t.Helper()
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		t.Fatalf("parse job ID: %v", err)
	}
	return id
}
