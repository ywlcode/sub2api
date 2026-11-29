// Package usagereport stores full-administrator reports in the application's
// PostgreSQL database. Polling never starts work.
package usagereport

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"iter"
	"log/slog"
	"sync"
	"time"
)

var (
	ErrNotFound = errors.New("usage report not found")
	ErrExpired  = errors.New("usage report expired")
	ErrInvalid  = errors.New("invalid usage report")
	ErrBusy     = errors.New("usage report queue full")
)

type Job struct {
	ID           string          `json:"id,omitempty"`
	Status       string          `json:"status"`
	Completed    int             `json:"completed"`
	Total        int             `json:"total"`
	Start        time.Time       `json:"start"`
	End          time.Time       `json:"end"`
	Result       json.RawMessage `json:"result,omitempty"`
	Error        string          `json:"error,omitempty"`
	RetainedFrom *time.Time      `json:"retained_from,omitempty"`
}

type Engine struct {
	db    *sql.DB
	run   func(context.Context, *sql.Tx, json.RawMessage, time.Time, time.Time) (json.RawMessage, error)
	merge func(iter.Seq2[json.RawMessage, error]) (json.RawMessage, error)

	wake   chan struct{}
	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

func NewEngine(db *sql.DB, run func(context.Context, *sql.Tx, json.RawMessage, time.Time, time.Time) (json.RawMessage, error), merge func(iter.Seq2[json.RawMessage, error]) (json.RawMessage, error)) *Engine {
	return &Engine{db: db, run: run, merge: merge, wake: make(chan struct{}, 1)}
}

func (e *Engine) notify() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// A new READ COMMITTED statement after the ACCESS SHARE lock sees changes
// committed by DDL while waiting. Ordinary usage inserts/updates are compatible.
func reportFingerprint(ctx context.Context, tx *sql.Tx) (string, error) {
	if _, err := tx.ExecContext(ctx, "SELECT usage_report_lock_partition_tree()"); err != nil {
		return "", err
	}
	var fp string
	err := tx.QueryRowContext(ctx, "SELECT usage_report_partition_fingerprint()").Scan(&fp)
	return fp, err
}

// Keep queue admission independent of both the worker slot and fact fences.
// Only concurrent submissions/retries serialize on this short transaction.
func lockAdmissions(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(19077014, 2)")
	return err
}

func checkCapacity(ctx context.Context, tx *sql.Tx, owner int64, fp string) error {
	var total, owned int
	err := tx.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER(WHERE owner_id=$1)
		FROM admin_usage_report_jobs WHERE status IN ('pending','running')
		AND expires_at>statement_timestamp() AND partition_fingerprint=$2`, owner, fp).Scan(&total, &owned)
	if err == nil && (total >= 100 || owned >= 2) {
		return ErrBusy
	}
	return err
}

// expired_before is the raw retention watermark; the facts discard_before
// only selects the storage source. This is an advisory, never a WHERE bound
// on the source rows: retained rows below the watermark still count.
const rawRetention = `SELECT expired_before FROM usage_group_rollup_state
	WHERE id=1 AND isfinite(expired_before) AND expired_before > `

func RetainedFrom(ctx context.Context, tx *sql.Tx, start time.Time) (*time.Time, error) {
	var retained *time.Time
	err := tx.QueryRowContext(ctx, "SELECT ("+rawRetention+"$1)", start).Scan(&retained)
	return retained, err
}

const jobSelect = `SELECT id::text,status,completed,total,start_at,end_at,result,(` + rawRetention + `start_at) FROM admin_usage_report_jobs
	WHERE owner_id=$1 AND expires_at>clock_timestamp() AND partition_fingerprint=$2 AND `

func loadJob(ctx context.Context, tx *sql.Tx, owner int64, fp, predicate string, arg any) (*Job, error) {
	var j Job
	var payload []byte
	err := tx.QueryRowContext(ctx, jobSelect+predicate, owner, fp, arg).Scan(&j.ID, &j.Status, &j.Completed, &j.Total, &j.Start, &j.End, &payload, &j.RetainedFrom)
	if errors.Is(err, sql.ErrNoRows) {
		if predicate == byID {
			var owned bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM admin_usage_report_jobs WHERE owner_id=$1 AND id=$2)", owner, arg).Scan(&owned); err != nil {
				return nil, err
			}
			if owned {
				return nil, ErrExpired
			}
		}
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	j.Start, j.End = j.Start.UTC(), j.End.UTC()
	if j.Status == "ready" {
		j.Result = payload
	}
	if j.Status == "failed" {
		j.Error = "Could not finish the usage report. Retry to resume."
	}
	return &j, nil
}

const byKey = "request_key=$3 ORDER BY created_at DESC, id DESC LIMIT 1"
const byID = "id=$3"

func (e *Engine) read(ctx context.Context, owner int64, predicate string, arg any) (*Job, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := e.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	fp, err := reportFingerprint(ctx, tx)
	if err != nil {
		return nil, err
	}
	j, err := loadJob(ctx, tx, owner, fp, predicate, arg)
	if err != nil {
		return nil, err
	}
	return j, tx.Commit()
}

func (e *Engine) Find(ctx context.Context, owner int64, key string) (*Job, error) {
	if owner <= 0 || key == "" || len(key) > 200 {
		return nil, ErrInvalid
	}
	return e.read(ctx, owner, byKey, key)
}

func (e *Engine) Get(ctx context.Context, owner, id int64) (*Job, error) {
	if owner <= 0 || id <= 0 {
		return nil, ErrNotFound
	}
	return e.read(ctx, owner, byID, id)
}

func (e *Engine) Start(ctx context.Context, owner int64, key string, spec json.RawMessage, start, end time.Time) (*Job, error) {
	start, end = start.UTC().Truncate(time.Microsecond), end.UTC().Truncate(time.Microsecond)
	if owner <= 0 || key == "" || len(key) > 200 || !json.Valid(spec) || !start.Before(end) || end.Sub(start) > 367*24*time.Hour {
		return nil, ErrInvalid
	}
	// End is exclusive. Count only occupied UTC buckets, even at DST or
	// an exact hour boundary. Registration is lazy; POST inserts one row.
	total := int(end.Add(-time.Microsecond).Truncate(time.Hour).Sub(start.Truncate(time.Hour))/time.Hour) + 1
	tx, err := e.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockAdmissions(ctx, tx); err != nil {
		return nil, err
	}
	fp, err := reportFingerprint(ctx, tx)
	if err != nil {
		return nil, err
	}
	if j, err := loadJob(ctx, tx, owner, fp, byKey, key); err == nil {
		return j, tx.Commit()
	} else if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	if err := checkCapacity(ctx, tx, owner, fp); err != nil {
		return nil, err
	}
	var j Job
	err = tx.QueryRowContext(ctx, `INSERT INTO admin_usage_report_jobs
		(owner_id,request_key,spec,partition_fingerprint,start_at,end_at,total,expires_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,clock_timestamp()+interval '24 hours') RETURNING id::text,(`+rawRetention+`start_at)`,
		owner, key, string(spec), fp, start, end, total).Scan(&j.ID, &j.RetainedFrom)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	j.Start, j.End, j.Status, j.Total = start, end, "pending", total
	e.notify()
	return &j, nil
}

func (e *Engine) Retry(ctx context.Context, owner, id int64) (*Job, error) {
	if owner <= 0 || id <= 0 {
		return nil, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := e.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockAdmissions(ctx, tx); err != nil {
		return nil, err
	}
	fp, err := reportFingerprint(ctx, tx)
	if err != nil {
		return nil, err
	}
	j, err := loadJob(ctx, tx, owner, fp, byID, id)
	if err != nil {
		return nil, err
	}
	if j.Status != "failed" {
		return j, tx.Commit()
	}
	if err := checkCapacity(ctx, tx, owner, fp); err != nil {
		return nil, err
	}
	// Same lock order as source invalidation: shards before the parent job.
	if _, err := tx.ExecContext(ctx, `UPDATE admin_usage_report_job_shards SET status='pending',
		attempts=0, next_attempt_at=clock_timestamp(), error_message=NULL, updated_at=clock_timestamp()
		WHERE job_id=$1 AND status='failed'`, id); err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE admin_usage_report_jobs SET status='pending', error_message=NULL,
		aggregate_attempts=0,aggregate_next_at=clock_timestamp(),updated_at=clock_timestamp()
		WHERE id=$1 AND owner_id=$2 AND partition_fingerprint=$3 AND expires_at>clock_timestamp() AND status='failed'`, id, owner, fp)
	if err != nil {
		return nil, err
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, err
	} else if n != 1 {
		return nil, ErrExpired
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	j.Status, j.Error = "pending", ""
	e.notify()
	return j, nil
}

func (e *Engine) cleanup(ctx context.Context) error {
	// A topology change retires the public handle immediately. Physical removal
	// at TTL uses the same shard-before-job lock order as source writes.
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var locked bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock(19077014,3)").Scan(&locked); err != nil || !locked {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM admin_usage_report_jobs
		WHERE expires_at<=statement_timestamp() ORDER BY expires_at,id LIMIT 8`)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, "DELETE FROM admin_usage_report_job_shards WHERE job_id=$1", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM admin_usage_report_jobs WHERE id=$1", id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (e *Engine) StartWorkers(parent context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	e.cancel, e.done = cancel, make(chan struct{})
	go e.loop(ctx, e.done)
}

func (e *Engine) loop(ctx context.Context, done chan struct{}) {
	defer close(done)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var cleaned, warned time.Time
	for ctx.Err() == nil {
		if time.Since(cleaned) >= time.Minute {
			cleanCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := e.cleanup(cleanCtx)
			cancel()
			cleaned = time.Now()
			if err != nil && ctx.Err() == nil {
				slog.Warn("admin usage report cleanup", "error", err)
			}
		}
		more, err := e.work(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil && time.Since(warned) >= time.Minute {
			slog.Warn("admin usage report worker", "error", err)
			warned = time.Now()
		}
		if more && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
		case <-e.wake:
		case <-tick.C:
		}
	}
}

func (e *Engine) Shutdown(ctx context.Context) error {
	e.mu.Lock()
	cancel, done := e.cancel, e.done
	e.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-done:
		e.mu.Lock()
		if e.done == done {
			e.cancel = nil
		}
		e.mu.Unlock()
		return nil
	}
}
