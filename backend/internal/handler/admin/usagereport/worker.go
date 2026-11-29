package usagereport

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"iter"
	"time"

	"github.com/google/uuid"
)

const (
	workerLockNamespace = 19077014
	workerLockID        = 1
	maxShardAttempts    = 3
	maxAggregateTries   = 3
	shardLeaseDuration  = 2 * time.Minute
	aggregateLease      = 5 * time.Minute
	shardRunTimeout     = 75 * time.Second
	aggregateTimeout    = 3 * time.Minute
)

var errWorkerStorage = errors.New("usage report worker storage operation failed")

type shardWork struct {
	id          int64
	jobID       int64
	shardIndex  int
	leaseToken  string
	spec        json.RawMessage
	start       time.Time
	end         time.Time
	fingerprint string
}

type aggregateWork struct {
	jobID       int64
	leaseToken  string
	spec        json.RawMessage
	start       time.Time
	end         time.Time
	total       int
	fingerprint string
}

// work holds the cluster-wide slot only for one shard or one aggregate. The
// session lock and all work transactions share the same physical connection.
func (e *Engine) work(ctx context.Context) (bool, error) {
	if e.db == nil {
		return false, errWorkerStorage
	}
	conn, err := e.db.Conn(ctx)
	if err != nil {
		return false, workerError(ctx, err)
	}
	defer func() { _ = conn.Close() }()

	var acquired bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1, $2)", workerLockNamespace, workerLockID).Scan(&acquired); err != nil {
		// PostgreSQL might have acquired the lock before the reply was lost.
		// Closing a sql.Conn normally returns its session to the application pool.
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return false, workerError(ctx, err)
	}
	if !acquired {
		return false, nil
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		var unlocked bool
		if err := conn.QueryRowContext(unlockCtx, "SELECT pg_advisory_unlock($1, $2)", workerLockNamespace, workerLockID).Scan(&unlocked); err != nil || !unlocked {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()

	shard, aggregate, terminalChanged, err := e.claim(ctx, conn)
	if err != nil {
		return false, workerError(ctx, err)
	}
	if terminalChanged {
		return true, nil
	}
	if shard != nil {
		return e.runShard(ctx, conn, shard)
	}
	if aggregate != nil {
		return e.runAggregate(ctx, conn, aggregate)
	}
	return false, nil
}

// Storage errors go only to the rate-limited server log; public jobs contain no SQL diagnostics.
func workerError(ctx context.Context, cause error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.Join(errWorkerStorage, cause)
}

// claim makes only short state changes. No shard or job row lock survives
// this transaction while a report callback scans usage_logs.
func (e *Engine) claim(ctx context.Context, conn *sql.Conn) (*shardWork, *aggregateWork, bool, error) {
	claimCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := conn.BeginTx(claimCtx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, nil, false, err
	}
	defer func() { _ = tx.Rollback() }()

	fingerprint, err := reportFingerprint(claimCtx, tx)
	if err != nil {
		return nil, nil, false, err
	}

	shard, err := claimShard(claimCtx, tx, fingerprint)
	if err != nil {
		return nil, nil, false, err
	}
	if shard != nil {
		// Like a first-time registration, a retry must see source writes
		// that started while the shard was pending. We already hold its row
		// lock, so never wait for a writer that could need that same row.
		// A miss rolls back the claim (including its attempt increment).
		var fenced bool
		if err := tx.QueryRowContext(claimCtx, `SELECT pg_try_advisory_xact_lock(19077013,
			hashint8((extract(epoch FROM $1::timestamptz)/3600)::bigint))`, shard.start.UTC().Truncate(time.Hour)).Scan(&fenced); err != nil {
			return nil, nil, false, err
		}
		if !fenced {
			return nil, nil, false, nil
		}
		if err := setJobRunning(claimCtx, tx, shard.jobID, fingerprint); err != nil {
			return nil, nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return nil, nil, false, err
		}
		return shard, nil, false, nil
	}

	changed, err := failExhaustedShard(claimCtx, tx, fingerprint)
	if err != nil {
		return nil, nil, false, err
	}
	if changed {
		if err := tx.Commit(); err != nil {
			return nil, nil, false, err
		}
		return nil, nil, true, nil
	}

	aggregate, err := claimAggregate(claimCtx, tx, fingerprint)
	if err != nil {
		return nil, nil, false, err
	}
	if aggregate != nil {
		if err := tx.Commit(); err != nil {
			return nil, nil, false, err
		}
		return nil, aggregate, false, nil
	}

	changed, err = failExhaustedAggregate(claimCtx, tx, fingerprint)
	if err != nil {
		return nil, nil, false, err
	}
	if changed {
		if err := tx.Commit(); err != nil {
			return nil, nil, false, err
		}
		return nil, nil, true, nil
	}

	shard, err = registerShard(claimCtx, tx, fingerprint)
	if err != nil {
		return nil, nil, false, err
	}
	if shard != nil {
		if err := tx.Commit(); err != nil {
			return nil, nil, false, err
		}
		return shard, nil, false, nil
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, false, err
	}
	return nil, nil, false, nil
}

func claimShard(ctx context.Context, tx *sql.Tx, fingerprint string) (*shardWork, error) {
	leaseToken := uuid.NewString()
	var task shardWork
	var spec []byte
	err := tx.QueryRowContext(ctx, `
WITH candidate AS MATERIALIZED (
	SELECT s.id
	FROM admin_usage_report_job_shards s
	JOIN admin_usage_report_jobs j ON j.id=s.job_id
	WHERE j.partition_fingerprint=$1
	  AND j.expires_at>clock_timestamp()
	  AND j.status IN ('pending','running')
	  AND (s.status='running'
	       OR (s.status='pending' AND s.attempts<$2
	           AND s.next_attempt_at<=clock_timestamp()))
	ORDER BY j.created_at,j.id,s.shard_index
	FOR UPDATE OF s SKIP LOCKED
	LIMIT 1
)
UPDATE admin_usage_report_job_shards s
SET status='running', attempts=s.attempts + CASE WHEN s.status='pending' THEN 1 ELSE 0 END,
	lease_token=$3::uuid, lease_until=clock_timestamp()+$4::interval,
	error_message=NULL, updated_at=clock_timestamp()
FROM candidate c, admin_usage_report_jobs j
WHERE s.id=c.id AND j.id=s.job_id
RETURNING s.id,s.job_id,s.shard_index,s.range_start,s.range_end,
	       j.spec,j.partition_fingerprint`,
		fingerprint, maxShardAttempts, leaseToken, shardLeaseDuration.String()).Scan(
		&task.id, &task.jobID, &task.shardIndex, &task.start, &task.end, &spec, &task.fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	task.leaseToken = leaseToken
	task.spec = append(json.RawMessage(nil), spec...)
	task.start, task.end = task.start.UTC(), task.end.UTC()
	return &task, nil
}

func setJobRunning(ctx context.Context, tx *sql.Tx, jobID int64, fingerprint string) error {
	result, err := tx.ExecContext(ctx, `UPDATE admin_usage_report_jobs
	SET status='running',updated_at=clock_timestamp()
	WHERE id=$1 AND partition_fingerprint=$2 AND expires_at>clock_timestamp()
	  AND status IN ('pending','running')`, jobID, fingerprint)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return sql.ErrNoRows
	}
	return nil
}

func failExhaustedShard(ctx context.Context, tx *sql.Tx, fingerprint string) (bool, error) {
	var jobID int64
	err := tx.QueryRowContext(ctx, `
WITH candidate AS MATERIALIZED (
	SELECT s.id,s.job_id
	FROM admin_usage_report_job_shards s
	JOIN admin_usage_report_jobs j ON j.id=s.job_id
	WHERE j.partition_fingerprint=$1 AND j.expires_at>clock_timestamp()
	  AND j.status IN ('pending','running') AND s.status='pending'
	  AND s.attempts >= $2 AND s.next_attempt_at<=clock_timestamp()
	ORDER BY j.created_at,j.id,s.shard_index
	FOR UPDATE OF s SKIP LOCKED
	LIMIT 1
)
UPDATE admin_usage_report_job_shards s
SET status='failed',result=NULL,error_message='Shard retry limit reached',
	lease_token=NULL,lease_until=NULL,updated_at=clock_timestamp()
FROM candidate c
WHERE s.id=c.id
RETURNING c.job_id`, fingerprint, maxShardAttempts).Scan(&jobID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE admin_usage_report_jobs
	SET status='failed',result=NULL,error_message='Could not finish the usage report. Retry to resume.',
	    aggregate_token=NULL,aggregate_lease_until=NULL,updated_at=clock_timestamp()
	WHERE id=$1 AND partition_fingerprint=$2 AND status IN ('pending','running')`, jobID, fingerprint); err != nil {
		return false, err
	}
	return true, nil
}

func claimAggregate(ctx context.Context, tx *sql.Tx, fingerprint string) (*aggregateWork, error) {
	leaseToken := uuid.NewString()
	var task aggregateWork
	var spec []byte
	err := tx.QueryRowContext(ctx, `
WITH candidate AS MATERIALIZED (
	SELECT j.id
	FROM admin_usage_report_jobs j
	WHERE j.partition_fingerprint=$1 AND j.expires_at>clock_timestamp()
	  AND j.status IN ('pending','running') AND j.completed=j.total
	  AND (j.aggregate_token IS NOT NULL OR j.aggregate_attempts<$2)
	  AND j.aggregate_next_at<=clock_timestamp()
	  AND (SELECT count(*) FROM admin_usage_report_job_shards s
	       WHERE s.job_id=j.id AND s.status='ready')=j.total
	ORDER BY j.created_at,j.id
	FOR UPDATE OF j SKIP LOCKED
	LIMIT 1
)
UPDATE admin_usage_report_jobs j
SET status='running',aggregate_attempts=j.aggregate_attempts + CASE WHEN j.aggregate_token IS NULL THEN 1 ELSE 0 END,
	aggregate_token=$3::uuid,aggregate_lease_until=clock_timestamp()+$4::interval,
	updated_at=clock_timestamp()
FROM candidate c
WHERE j.id=c.id
RETURNING j.id,j.spec,j.start_at,j.end_at,j.total,j.partition_fingerprint`,
		fingerprint, maxAggregateTries, leaseToken, aggregateLease.String()).Scan(
		&task.jobID, &spec, &task.start, &task.end, &task.total, &task.fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	task.leaseToken = leaseToken
	task.spec = append(json.RawMessage(nil), spec...)
	task.start, task.end = task.start.UTC(), task.end.UTC()
	return &task, nil
}

func failExhaustedAggregate(ctx context.Context, tx *sql.Tx, fingerprint string) (bool, error) {
	result, err := tx.ExecContext(ctx, `UPDATE admin_usage_report_jobs j
	SET status='failed',result=NULL,error_message='Could not finish the usage report. Retry to resume.',
	    aggregate_token=NULL,aggregate_lease_until=NULL,updated_at=clock_timestamp()
	WHERE j.id=(
		SELECT candidate.id FROM admin_usage_report_jobs candidate
		WHERE candidate.partition_fingerprint=$1 AND candidate.expires_at>clock_timestamp()
		  AND candidate.status IN ('pending','running') AND candidate.completed=candidate.total
		  AND candidate.aggregate_token IS NULL
		  AND candidate.aggregate_attempts >= $2 AND candidate.aggregate_next_at<=clock_timestamp()
		  AND (SELECT count(*) FROM admin_usage_report_job_shards s
		       WHERE s.job_id=candidate.id AND s.status='ready')=candidate.total
		ORDER BY candidate.created_at,candidate.id
		FOR UPDATE SKIP LOCKED LIMIT 1
	) RETURNING j.id`, fingerprint, maxAggregateTries)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n != 0, err
}

func registerShard(ctx context.Context, tx *sql.Tx, fingerprint string) (*shardWork, error) {
	var candidate struct {
		jobID       int64
		index       int
		start       time.Time
		end         time.Time
		fingerprint string
	}
	// Every completed shard advances its job's updated_at. Rotate among the
	// bounded active queue only after checking for reclaimable work and merges.
	err := tx.QueryRowContext(ctx, `
SELECT j.id,j.next_shard_index,j.start_at,j.end_at,j.partition_fingerprint
FROM admin_usage_report_jobs j
WHERE j.partition_fingerprint=$1 AND j.expires_at>clock_timestamp()
  AND j.status IN ('pending','running') AND j.next_shard_index<j.total
ORDER BY j.updated_at,j.created_at,j.id
LIMIT 1`, fingerprint).Scan(&candidate.jobID, &candidate.index, &candidate.start, &candidate.end, &candidate.fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	candidate.start, candidate.end = candidate.start.UTC(), candidate.end.UTC()
	bucket := candidate.start.Truncate(time.Hour).Add(time.Duration(candidate.index) * time.Hour)
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(19077013,
	hashint8((extract(epoch FROM $1::timestamptz)/3600)::bigint))`, bucket); err != nil {
		return nil, err
	}

	// The hourly exclusive fence comes before any job row lock. Invalidation
	// takes the shared hourly fence before locking shards and then their job.
	var locked struct {
		spec        []byte
		start       time.Time
		end         time.Time
		total       int
		fingerprint string
	}
	err = tx.QueryRowContext(ctx, `SELECT spec,start_at,end_at,total,partition_fingerprint
	FROM admin_usage_report_jobs
	WHERE id=$1 AND partition_fingerprint=$2 AND expires_at>clock_timestamp()
	  AND status IN ('pending','running') AND next_shard_index=$3 AND next_shard_index<total
	FOR UPDATE SKIP LOCKED`, candidate.jobID, fingerprint, candidate.index).Scan(
		&locked.spec, &locked.start, &locked.end, &locked.total, &locked.fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var currentFingerprint string
	if err := tx.QueryRowContext(ctx, "SELECT usage_report_partition_fingerprint()").Scan(&currentFingerprint); err != nil {
		return nil, err
	}
	if currentFingerprint != fingerprint {
		return nil, nil
	}
	locked.start, locked.end = locked.start.UTC(), locked.end.UTC()
	currentIndex := candidate.index

	bucket = locked.start.Truncate(time.Hour).Add(time.Duration(currentIndex) * time.Hour)
	rangeStart := locked.start
	if rangeStart.Before(bucket) {
		rangeStart = bucket
	}
	rangeEnd := bucket.Add(time.Hour)
	if rangeEnd.After(locked.end) {
		rangeEnd = locked.end
	}
	leaseToken := uuid.NewString()
	var shardID int64
	err = tx.QueryRowContext(ctx, `INSERT INTO admin_usage_report_job_shards
	(job_id,shard_index,bucket_start,range_start,range_end,status,attempts,lease_token,lease_until)
	VALUES ($1,$2,$3,$4,$5,'running',1,$6::uuid,clock_timestamp()+$7::interval)
	RETURNING id`, candidate.jobID, currentIndex, bucket, rangeStart, rangeEnd, leaseToken, shardLeaseDuration.String()).Scan(&shardID)
	if err != nil {
		return nil, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE admin_usage_report_jobs
	SET status='running',next_shard_index=GREATEST(next_shard_index,$2+1),updated_at=clock_timestamp()
	WHERE id=$1 AND partition_fingerprint=$3 AND expires_at>clock_timestamp()
	  AND status IN ('pending','running')`, candidate.jobID, currentIndex, fingerprint)
	if err != nil {
		return nil, err
	}
	if rows, err := result.RowsAffected(); err != nil || rows != 1 {
		if err != nil {
			return nil, err
		}
		return nil, sql.ErrNoRows
	}
	return &shardWork{
		id: shardID, jobID: candidate.jobID, shardIndex: currentIndex,
		leaseToken: leaseToken, spec: append(json.RawMessage(nil), locked.spec...),
		start: rangeStart, end: rangeEnd, fingerprint: locked.fingerprint,
	}, nil
}

func (e *Engine) runShard(ctx context.Context, conn *sql.Conn, work *shardWork) (bool, error) {
	if e.run == nil {
		return false, errWorkerStorage
	}
	runCtx, cancel := context.WithTimeout(ctx, shardRunTimeout)
	defer cancel()
	tx, err := conn.BeginTx(runCtx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, workerError(ctx, err)
	}
	result, runErr := e.run(runCtx, tx, work.spec, work.start, work.end)
	if runErr == nil {
		runErr = runCtx.Err()
	}
	if runErr != nil || !json.Valid(result) {
		_ = tx.Rollback()
		changed, persistErr := persistShardFailure(ctx, conn, work)
		if persistErr != nil {
			return false, workerError(ctx, persistErr)
		}
		return changed, nil
	}

	fingerprint, err := reportFingerprint(runCtx, tx)
	if err != nil {
		_ = tx.Rollback()
		return false, workerError(ctx, err)
	}
	if fingerprint != work.fingerprint {
		_ = tx.Rollback()
		return true, nil
	}
	var jobID int64
	var shardIndex int
	err = tx.QueryRowContext(runCtx, `UPDATE admin_usage_report_job_shards s
	SET status='ready',result=$3::jsonb,error_message=NULL,lease_token=NULL,lease_until=NULL,
	    updated_at=clock_timestamp()
	FROM admin_usage_report_jobs j
	WHERE s.id=$1 AND s.job_id=j.id AND s.status='running' AND s.lease_token=$2::uuid
	  AND j.status IN ('pending','running') AND j.partition_fingerprint=$4
	  AND j.expires_at>clock_timestamp()
	RETURNING s.job_id,s.shard_index`, work.id, work.leaseToken, string(result), work.fingerprint).Scan(&jobID, &shardIndex)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return true, nil
	}
	if err != nil {
		_ = tx.Rollback()
		return false, workerError(ctx, err)
	}
	update, err := tx.ExecContext(runCtx, `UPDATE admin_usage_report_jobs
	SET completed=completed+1,next_shard_index=GREATEST(next_shard_index,$2+1),
	    status='running',updated_at=clock_timestamp()
	WHERE id=$1 AND partition_fingerprint=$3 AND expires_at>clock_timestamp()
	  AND status IN ('pending','running') AND completed<total`, jobID, shardIndex, work.fingerprint)
	if err != nil {
		_ = tx.Rollback()
		return false, workerError(ctx, err)
	}
	if rows, err := update.RowsAffected(); err != nil || rows != 1 {
		_ = tx.Rollback()
		if err != nil {
			return false, workerError(ctx, err)
		}
		return true, nil
	}
	if err := tx.Commit(); err != nil {
		return false, workerError(ctx, err)
	}
	return true, nil
}

func persistShardFailure(ctx context.Context, conn *sql.Conn, work *shardWork) (bool, error) {
	failCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := conn.BeginTx(failCtx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var jobID int64
	var status string
	err = tx.QueryRowContext(failCtx, `UPDATE admin_usage_report_job_shards
	SET status=CASE WHEN attempts >= $3 THEN 'failed' ELSE 'pending' END,
	    next_attempt_at=clock_timestamp()+CASE attempts WHEN 1 THEN interval '15 seconds'
	      WHEN 2 THEN interval '1 minute' ELSE interval '5 minutes' END,
	    error_message='Shard computation failed',lease_token=NULL,lease_until=NULL,
	    updated_at=clock_timestamp()
	WHERE id=$1 AND status='running' AND lease_token=$2::uuid
	RETURNING job_id,status`, work.id, work.leaseToken, maxShardAttempts).Scan(&jobID, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if status == "failed" {
		if _, err := tx.ExecContext(failCtx, `UPDATE admin_usage_report_jobs
		SET status='failed',error_message='Could not finish the usage report. Retry to resume.',
		    aggregate_token=NULL,aggregate_lease_until=NULL,updated_at=clock_timestamp()
		WHERE id=$1 AND partition_fingerprint=$2 AND status IN ('pending','running')`, jobID, work.fingerprint); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

func (e *Engine) runAggregate(ctx context.Context, conn *sql.Conn, work *aggregateWork) (bool, error) {
	if e.merge == nil {
		return false, errWorkerStorage
	}
	mergeCtx, cancel := context.WithTimeout(ctx, aggregateTimeout)
	defer cancel()
	tx, err := conn.BeginTx(mergeCtx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, workerError(ctx, err)
	}
	merged, mergeErr := mergeRows(mergeCtx, tx, e.merge, work)
	if mergeErr == nil {
		mergeErr = mergeCtx.Err()
	}
	if mergeErr != nil || !json.Valid(merged) {
		_ = tx.Rollback()
		changed, persistErr := persistAggregateFailure(ctx, conn, work)
		if persistErr != nil {
			return false, workerError(ctx, persistErr)
		}
		return changed, nil
	}

	fingerprint, err := reportFingerprint(mergeCtx, tx)
	if err != nil {
		_ = tx.Rollback()
		return false, workerError(ctx, err)
	}
	if fingerprint != work.fingerprint {
		_ = tx.Rollback()
		return true, nil
	}
	result, err := tx.ExecContext(mergeCtx, `UPDATE admin_usage_report_jobs j
	SET status='ready',result=$3::jsonb,error_message=NULL,aggregate_token=NULL,
	    aggregate_lease_until=NULL,updated_at=clock_timestamp()
	WHERE j.id=$1 AND j.aggregate_token=$2::uuid AND j.status='running'
	  AND j.partition_fingerprint=$4 AND j.expires_at>clock_timestamp()
	  AND j.completed=j.total
	  AND (SELECT count(*) FROM admin_usage_report_job_shards s
	       WHERE s.job_id=j.id AND s.status='ready')=j.total`,
		work.jobID, work.leaseToken, string(merged), work.fingerprint)
	if err != nil {
		_ = tx.Rollback()
		return false, workerError(ctx, err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		_ = tx.Rollback()
		return false, workerError(ctx, err)
	}
	if rows != 1 {
		_ = tx.Rollback()
		return true, nil
	}
	if err := tx.Commit(); err != nil {
		return false, workerError(ctx, err)
	}
	return true, nil
}

func mergeRows(
	ctx context.Context,
	tx *sql.Tx,
	merge func(iter.Seq2[json.RawMessage, error]) (json.RawMessage, error),
	work *aggregateWork,
) (json.RawMessage, error) {
	rows, err := tx.QueryContext(ctx, `SELECT s.result::text
	FROM admin_usage_report_job_shards s
	WHERE s.job_id=$1 AND s.status='ready'
	ORDER BY s.shard_index`, work.jobID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var yielded int
	var scanErr error
	var started, stoppedEarly, iteratedAgain bool
	sequence := iter.Seq2[json.RawMessage, error](func(yield func(json.RawMessage, error) bool) {
		if started {
			iteratedAgain = true
			if !yield(nil, errors.New("usage report merge input can only be consumed once")) {
				return
			}
			return
		}
		started = true
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				scanErr = err
				if !yield(nil, err) {
					stoppedEarly = true
				}
				return
			}
			yielded++
			if !yield(json.RawMessage(append([]byte(nil), raw...)), nil) {
				stoppedEarly = true
				return
			}
		}
		if err := rows.Err(); err != nil {
			scanErr = err
			if !yield(nil, err) {
				stoppedEarly = true
			}
		}
	})
	merged, mergeErr := merge(sequence)
	closeErr := rows.Close()
	if mergeErr != nil {
		return nil, mergeErr
	}
	if scanErr != nil {
		return nil, scanErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if !started || stoppedEarly || iteratedAgain || yielded != work.total {
		return nil, errors.New("usage report merge did not consume all shard results")
	}
	return merged, nil
}

func persistAggregateFailure(ctx context.Context, conn *sql.Conn, work *aggregateWork) (bool, error) {
	failCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	result, err := conn.ExecContext(failCtx, `UPDATE admin_usage_report_jobs
	SET status=CASE WHEN aggregate_attempts >= $3 THEN 'failed' ELSE 'running' END,
	    error_message=CASE WHEN aggregate_attempts >= $3
	      THEN 'Could not finish the usage report. Retry to resume.' ELSE NULL END,
	    aggregate_next_at=clock_timestamp()+CASE aggregate_attempts WHEN 1 THEN interval '15 seconds'
	      WHEN 2 THEN interval '1 minute' ELSE interval '5 minutes' END,
	    aggregate_token=NULL,aggregate_lease_until=NULL,updated_at=clock_timestamp()
	WHERE id=$1 AND status='running' AND aggregate_token=$2::uuid
	  AND partition_fingerprint=$4 AND expires_at>clock_timestamp()`,
		work.jobID, work.leaseToken, maxAggregateTries, work.fingerprint)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n != 0, err
}
