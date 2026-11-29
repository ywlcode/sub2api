package repository

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/requesttiming"
	"github.com/Wei-Shaw/sub2api/internal/service"
)

// The discounted row can be recovered before the request finishes. Fill its
// timings at most once without touching any tokens, amounts or event data.
func (r *usageLogRepository) RecordCacheBillingTiming(ctx context.Context, u *service.UsageLog) error {
	var queue any
	if u.QueueTiming != nil {
		raw, err := json.Marshal(u.QueueTiming)
		if err != nil {
			return err
		}
		queue = string(raw)
	}
	_, err := r.sql.ExecContext(ctx, `UPDATE usage_logs SET duration_ms=$3, first_token_ms=$4, queue_wait_ms=$5, queue_timing=$6::jsonb
WHERE api_key_id=$1 AND request_id=$2 AND duration_ms IS NULL AND cache_billing IS NOT NULL`,
		u.APIKeyID, u.RequestID, u.DurationMs, u.FirstTokenMs, u.QueueWaitMs, queue)
	return err
}

type timingWrite struct {
	requestID string
	apiKeyID  int64
	data      requesttiming.Snapshot
}

// RecordRequestTiming is called after usage persistence has settled. Each real
// HTTP request has its own server-generated trace ID, including idempotent
// client retries sharing a single billed usage row.
func (r *usageLogRepository) RecordRequestTiming(ctx context.Context, requestID string, apiKeyID int64) {
	c := requesttiming.From(ctx)
	if c == nil || r.db == nil || requestID == "" {
		return
	}
	r.timingOnce.Do(func() { r.timingQueue = make(chan timingWrite, 512); go r.runTimingWriter() })
	c.WhenFinished(func(data requesttiming.Snapshot) {
		select {
		case r.timingQueue <- timingWrite{requestID, apiKeyID, data}:
		default:
			logger.LegacyPrintf("request_timing", "diagnostic queue full; detail dropped")
		}
	})
}

// OpsCleanupService owns timing-detail retention, including orphaned details.
// Keep maintenance off this writer so it can continuously drain diagnostics.
func (r *usageLogRepository) runTimingWriter() {
	for job := range r.timingQueue {
		// All errors remain diagnostic-only. A short bounded retry handles transient
		// SQL failures; it never retries billing or a model request.
		for attempt := 0; attempt < 3; attempt++ {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			err := r.writeTiming(ctx, job)
			cancel()
			if err == nil {
				break
			}
			if attempt == 2 {
				logger.LegacyPrintf("request_timing", "detail persistence failed: %v", err)
			}
		}
	}
}
func (r *usageLogRepository) writeTiming(ctx context.Context, job timingWrite) error {
	derived := requesttiming.DeriveLatency(job.data)
	job.data.Latency = &derived
	raw, err := json.Marshal(job.data)
	if err != nil {
		return err
	}
	if len(raw) > 128*1024 {
		return fmt.Errorf("timing payload exceeds bound")
	}
	result, err := r.db.ExecContext(ctx, `INSERT INTO request_timing_details(usage_log_id,trace_id,detail)
 SELECT id,$1,$2::jsonb FROM usage_logs WHERE request_id=$3 AND api_key_id=$4
 ON CONFLICT (usage_log_id,trace_id) DO UPDATE SET detail=EXCLUDED.detail`, job.data.TraceID, string(raw), job.requestID, job.apiKeyID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return fmt.Errorf("usage row unavailable")
	}
	return err
}
func (r *usageLogRepository) RequestTimings(ctx context.Context, id int64) ([]json.RawMessage, error) {
	rows, err := r.sql.QueryContext(ctx, `SELECT detail FROM request_timing_details WHERE usage_log_id=$1 ORDER BY created_at DESC,trace_id LIMIT 20`, id)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []json.RawMessage{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		out = append(out, json.RawMessage(raw))
	}
	return out, rows.Err()
}
