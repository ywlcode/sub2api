package repository

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

var _ service.DurableUsageBillingRepository = (*usageBillingRepository)(nil)

// The same predicate verifies an ordinary retry and an ambiguous COMMIT. The
// v2 fingerprint includes the decision and financial fields from the usage row.
const sameStagedUsageBillingSQL = `SELECT schema_version=$5 AND request_fingerprint=$3
	AND ((payload->'command')-'PlatformUsageAt')=(($4::jsonb->'command')-'PlatformUsageAt')
	AND (schema_version=1 OR (payload#>'{usage,cache_billing}')=($4::jsonb#>'{usage,cache_billing}'))
	FROM usage_billing_events WHERE request_id=$1 AND api_key_id=$2`

func (r *usageBillingRepository) StageUsageBilling(ctx context.Context, cmd *service.UsageBillingCommand, usage *service.UsageLog) error {
	if cmd == nil || usage == nil || cmd.RequestID == "" || cmd.APIKeyID <= 0 || cmd.UserID <= 0 ||
		usage.RequestID != cmd.RequestID || usage.APIKeyID != cmd.APIKeyID || usage.UserID != cmd.UserID || usage.AccountID != cmd.AccountID {
		return service.ErrUsageBillingRequestConflict
	}
	version := service.UsageBillingEventLegacy
	if usage.CacheBilling != nil {
		if r.secondary {
			return service.ErrUsageBillingEventVersion
		}
		version = service.UsageBillingEventCache
		if err := cmd.BindCacheBilling(usage); err != nil {
			return err
		}
	}
	cmd.Normalize()
	e := service.UsageBillingEvent{Version: version, Command: *cmd, Usage: *usage}
	e.Usage.User, e.Usage.APIKey, e.Usage.Account, e.Usage.Group, e.Usage.Subscription = nil, nil, nil, nil, nil
	if e.Usage.CreatedAt.IsZero() {
		e.Usage.CreatedAt = time.Now().UTC()
	}
	raw, err := e.MarshalJSON()
	if err != nil {
		return err
	}
	payload := string(raw)
	comparison := payload
	if version == service.UsageBillingEventLegacy {
		// Legacy retries compare only the command. Keep large optional usage
		// diagnostics off the second query on the default path.
		command, err := json.Marshal(struct {
			Command service.UsageBillingCommand `json:"command"`
		}{e.Command})
		if err != nil {
			return err
		}
		comparison = string(command)
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `INSERT INTO usage_billing_events
		(request_id,api_key_id,request_fingerprint,schema_version,payload,observed_at)
		VALUES($1,$2,$3,$4,$5::jsonb,$6) ON CONFLICT(request_id,api_key_id) DO NOTHING`,
		cmd.RequestID, cmd.APIKeyID, cmd.RequestFingerprint, version, payload, e.Usage.CreatedAt)
	if err != nil {
		return err
	}
	// Keep the first immutable usage snapshot. Repeated delivery may observe a
	// later wall clock, but must never change the command, owner or monetary basis.
	var same bool
	err = tx.QueryRowContext(ctx, sameStagedUsageBillingSQL, cmd.RequestID, cmd.APIKeyID, cmd.RequestFingerprint, comparison, version).Scan(&same)
	if err != nil {
		return err
	}
	if !same {
		return service.ErrUsageBillingRequestConflict
	}
	// If the handler has already returned raw usage, this transaction must not
	// create a discounted recovery event after the response has been shown.
	if err = service.BeginUsageBillingCommit(ctx); err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		return nil
	}
	// A lost COMMIT response is not proof of rollback. Check a fresh connection
	// before returning; do not re-run either the model or a monetary operation.
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var stored bool
	checkErr := r.db.QueryRowContext(check, sameStagedUsageBillingSQL, cmd.RequestID, cmd.APIKeyID, cmd.RequestFingerprint, comparison, version).Scan(&stored)
	if checkErr == nil {
		if stored {
			return nil
		}
		return service.ErrUsageBillingRequestConflict
	}
	return errors.Join(service.ErrUsageBillingOutcomeUnknown, err, checkErr)
}

func validateUsageBillingEvent(e *service.UsageBillingEvent, key service.UsageBillingEventKey, fingerprint string) error {
	if err := e.ValidateVersion(); err != nil {
		return err
	}
	c, u := &e.Command, &e.Usage
	if c.RequestID != key.RequestID || c.APIKeyID != key.APIKeyID || c.RequestFingerprint != fingerprint ||
		u.RequestID != c.RequestID || u.APIKeyID != c.APIKeyID || u.UserID != c.UserID || u.AccountID != c.AccountID ||
		u.CreatedAt.IsZero() || u.User != nil || u.APIKey != nil || u.Account != nil || u.Group != nil || u.Subscription != nil {
		return service.ErrUsageBillingRequestConflict
	}
	return nil
}

func (r *usageBillingRepository) ApplyStagedUsageBilling(ctx context.Context, key service.UsageBillingEventKey) (_ *service.UsageBillingRecovery, err error) {
	defer func() {
		if err == nil {
			return
		}
		code, state := "apply_failed", "pending"
		if errors.Is(err, service.ErrUsageBillingRequestConflict) || errors.Is(err, service.ErrUsageBillingEventVersion) {
			code, state = "identity_or_version_conflict", "blocked"
		}
		retry, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		// No monetary mutation here. Only schedule a still-pending event; never
		// overwrite an applied/complete result after an ambiguous commit.
		_, _ = r.db.ExecContext(retry, `UPDATE usage_billing_events SET state=$3,failure_code=$4,
			attempts=attempts+1,next_attempt_at=NOW()+INTERVAL '30 seconds'
			WHERE request_id=$1 AND api_key_id=$2 AND state='pending'`, key.RequestID, key.APIKeyID, state, code)
	}()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var raw, resultRaw []byte
	if r.secondary {
		if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, siteFence); err != nil {
			return nil, err
		}
	}
	var state, fingerprint string
	var version int
	if err = tx.QueryRowContext(ctx, `SELECT schema_version,payload,state,result,request_fingerprint
		FROM usage_billing_events WHERE request_id=$1 AND api_key_id=$2 FOR UPDATE`, key.RequestID, key.APIKeyID).
		Scan(&version, &raw, &state, &resultRaw, &fingerprint); err != nil {
		return nil, err
	}
	recovered := &service.UsageBillingRecovery{}
	if version != service.UsageBillingEventLegacy && (r.secondary || version != service.UsageBillingEventCache) {
		return nil, service.ErrUsageBillingEventVersion
	}
	if err = recovered.Event.UnmarshalJSON(raw); err != nil {
		return nil, errors.Join(service.ErrUsageBillingRequestConflict, err)
	}
	if version != recovered.Event.Version {
		return nil, service.ErrUsageBillingEventVersion
	}
	if err = validateUsageBillingEvent(&recovered.Event, key, fingerprint); err != nil {
		return nil, err
	}
	if state == "applied" || state == "complete" || state == "legacy" {
		if len(resultRaw) > 0 {
			if err = json.Unmarshal(resultRaw, &recovered.Result); err != nil {
				return nil, err
			}
		}
		recovered.Result.Applied = false
		recovered.NeedsCache = state == "applied"
		return recovered, nil
	}
	if state != "pending" {
		return nil, service.ErrUsageBillingRequestConflict
	}
	cmd := &recovered.Event.Command
	applied, err := r.claimUsageBillingKey(ctx, tx, cmd)
	if err != nil {
		return nil, err
	}
	if !applied {
		// An old hot/archive claim may predate this journal. Do not reconstruct
		// or alter historical usage or reapply its post-commit monetary effects.
		_, err = tx.ExecContext(ctx, `UPDATE usage_billing_events SET state='legacy',completed_at=NOW(),result='{}'
			WHERE request_id=$1 AND api_key_id=$2`, key.RequestID, key.APIKeyID)
		if err != nil {
			return nil, err
		}
		return recovered, tx.Commit()
	}
	var existing bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_logs WHERE request_id=$1 AND api_key_id=$2)`, key.RequestID, key.APIKeyID).Scan(&existing); err != nil {
		return nil, err
	}
	if existing {
		// A pre-existing usage row without our committed claim is not authority
		// to back-charge an old failed/zero-cost request automatically.
		return nil, service.ErrUsageBillingRequestConflict
	}
	recovered.Result.Applied = true
	if r.secondary {
		err = replaySiteDebit(ctx, tx, &recovered.Event)
	} else {
		err = r.applyUsageBillingEffects(ctx, tx, cmd, &recovered.Result)
	}
	if err != nil {
		return nil, err
	}
	if err = insertUsageBillingQuote(ctx, tx, cmd); err != nil {
		return nil, err
	}
	if err = execUsageLogInsertNoResult(ctx, tx, prepareUsageLogInsert(&recovered.Event.Usage)); err != nil {
		return nil, err
	}
	encodedResult, err := json.Marshal(recovered.Result)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE usage_billing_events SET state='applied',result=$3::jsonb,
		applied_at=NOW(),failure_code=NULL,next_attempt_at=NOW() WHERE request_id=$1 AND api_key_id=$2`,
		key.RequestID, key.APIKeyID, string(encodedResult))
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(); err == nil {
		recovered.NeedsCache = true
		return recovered, nil
	}
	// Inspect durable evidence before any replay. A later retry takes the row
	// lock again, so even a transaction still resolving here cannot double debit.
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var committedState string
	var committedResult []byte
	checkErr := r.db.QueryRowContext(check, `SELECT state,result FROM usage_billing_events
		WHERE request_id=$1 AND api_key_id=$2`, key.RequestID, key.APIKeyID).Scan(&committedState, &committedResult)
	if checkErr == nil && (committedState == "applied" || committedState == "complete") {
		if checkErr = json.Unmarshal(committedResult, &recovered.Result); checkErr == nil {
			recovered.NeedsCache = committedState == "applied"
			return recovered, nil
		}
	}
	return nil, errors.Join(service.ErrUsageBillingOutcomeUnknown, err, checkErr)
}

func (r *usageBillingRepository) PendingUsageBilling(ctx context.Context, limit int) ([]service.UsageBillingEventKey, error) {
	if limit < 1 || limit > 256 {
		return nil, errors.New("invalid usage recovery batch size")
	}
	rows, err := r.db.QueryContext(ctx, `SELECT request_id,api_key_id FROM usage_billing_events
		WHERE state IN ('pending','applied') AND next_attempt_at<=NOW()
		ORDER BY CASE WHEN state='pending' THEN 0 ELSE 1 END,next_attempt_at,staged_at LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var keys []service.UsageBillingEventKey
	for rows.Next() {
		var key service.UsageBillingEventKey
		if err := rows.Scan(&key.RequestID, &key.APIKeyID); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func (r *usageBillingRepository) AcknowledgeUsageBillingCache(ctx context.Context, key service.UsageBillingEventKey) error {
	_, err := r.db.ExecContext(ctx, `UPDATE usage_billing_events SET state='complete',completed_at=NOW(),failure_code=NULL
		WHERE request_id=$1 AND api_key_id=$2 AND state='applied'`, key.RequestID, key.APIKeyID)
	return err
}

func (r *usageBillingRepository) DeferUsageBillingCache(ctx context.Context, key service.UsageBillingEventKey) error {
	_, err := r.db.ExecContext(ctx, `UPDATE usage_billing_events SET next_attempt_at=NOW()+INTERVAL '30 seconds',
		attempts=attempts+1,failure_code='cache_invalidation_failed' WHERE request_id=$1 AND api_key_id=$2 AND state='applied'`, key.RequestID, key.APIKeyID)
	return err
}
