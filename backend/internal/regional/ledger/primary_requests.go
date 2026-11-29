package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// PrimaryRequests coordinates main-site request holds with Primary.Issue by
// immediately debiting users.balance in the same transaction as request identity.
// Authorize must lock and reserve every additional key/subscription/account/
// platform budget. An absent callback fails closed; snapshots are insufficient.
// SettleScope consumes/refunds those budgets in this transaction and must write
// canonical usage. Existing asynchronous balance billing MUST NOT run as well.
type PrimaryRequests struct {
	Funding          func(context.Context, *sql.Tx, int64, int64) (bool, error)
	DB               *sql.DB
	Authorize        func(context.Context, *sql.Tx, Reservation) error
	SettleScope      VerifyEvent
	SettleCacheScope VerifyEvent
	CancelScope      func(context.Context, *sql.Tx, Reservation) error
}

// CacheBillingPreparer is a capability of the local primary, never of a
// lease-backed ledger. A version without a matching verifier is unsupported.
type CacheBillingPreparer interface {
	SupportsCacheBilling(int) bool
	PrepareCacheBilling(context.Context, Event) error
	CompleteRawAfterPrepareError(context.Context, Event, Event) error
}

func (p *PrimaryRequests) SupportsCacheBilling(version int) bool {
	return p != nil && p.DB != nil && p.SettleCacheScope != nil && version == CacheBillingEventVersion
}

func (p *PrimaryRequests) Reserve(ctx context.Context, r Reservation) (bool, error) {
	if p.Authorize == nil || p.SettleScope == nil || p.CancelScope == nil {
		return false, errors.New("atomic budget scope required")
	}
	if r.RequestID == "" || r.UserID <= 0 || r.Maximum <= 0 || !validDigest(r.PayloadSHA256) || r.Model == "" || r.PricingVersion == "" {
		return false, ErrConflict
	}
	if r.CachePolicy == nil && r.CacheOutputLimit != 0 {
		return false, ErrConflict
	}
	if policy := r.CachePolicy; policy != nil && (r.LeaseID != "" || r.RegionID == "" || r.APIKeyID <= 0 || r.AccountID <= 0 ||
		r.AdmittedAt.IsZero() || r.CacheOutputLimit <= 0 || !p.SupportsCacheBilling(policy.EventVersion) || !policy.Valid()) {
		return false, ErrConflict
	}
	amount, err := USD(r.Maximum)
	if err != nil {
		return false, err
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return false, err
	}
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(72422,hashtext($1))", r.RequestID); err != nil {
		return false, err
	}
	var old []byte
	err = tx.QueryRowContext(ctx, "SELECT request FROM regional_primary_requests WHERE request_id=$1", r.RequestID).Scan(&old)
	if err == nil {
		if !sameJSON(raw, old) {
			return false, ErrConflict
		}
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if r.CachePolicy != nil {
		price, err := loadPrice(ctx, tx, r.PricingVersion, r.Model)
		if err != nil {
			return false, err
		}
		maximum, err := price.Maximum(r.CacheOutputLimit)
		if err != nil || maximum != r.Maximum || price.CacheRead > price.Input {
			return false, ErrConflict
		}
	}
	funded := true
	if p.Funding != nil {
		funded, err = p.Funding(ctx, tx, r.UserID, r.APIKeyID)
		if err != nil {
			return false, err
		}
	}
	if funded {
		result, err := tx.ExecContext(ctx, "UPDATE users SET balance=balance-$2::numeric,updated_at=NOW() WHERE id=$1 AND deleted_at IS NULL AND status='active' AND balance >= $2::numeric", r.UserID, amount)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		if n != 1 {
			return false, ErrExhausted
		}
	}
	if err = p.Authorize(ctx, tx, r); err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO regional_primary_requests(request_id,user_id,request,maximum,state,balance_funded) VALUES($1,$2,$3,$4,'reserved',$5)", r.RequestID, r.UserID, string(raw), int64(r.Maximum), funded)
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}
func (p *PrimaryRequests) Start(ctx context.Context, id string) error {
	result, err := p.DB.ExecContext(ctx, "UPDATE regional_primary_requests SET state='started' WHERE request_id=$1 AND state='reserved'", id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrAlreadyDispatched
	}
	return nil
}
func (p *PrimaryRequests) CancelBeforeStart(ctx context.Context, id string) error {
	return p.finish(ctx, id, nil, nil)
}
func (p *PrimaryRequests) Complete(ctx context.Context, e Event) error {
	return p.finish(ctx, e.Usage.EventID, &e, nil)
}

// A prepare is a quote, not a debit. If both the write and its confirmation
// lost their ACK, only the originating attempt can explicitly choose the raw
// quote. A normal replay cannot replace an accepted v2 event with v1.
func (p *PrimaryRequests) CompleteRawAfterPrepareError(ctx context.Context, raw, proposed Event) error {
	if !raw.legacyUsage() || proposed.CacheBilling == nil || raw.Usage.EventID != proposed.Usage.EventID ||
		raw.InputTokens != proposed.InputTokens || raw.OutputTokens != proposed.OutputTokens ||
		raw.CacheCreationTokens != proposed.CacheCreationTokens || raw.CacheReadTokens != proposed.CacheReadTokens ||
		raw.Usage.Charge != proposed.CacheBilling.UpstreamCharge {
		return ErrConflict
	}
	return p.finish(ctx, raw.Usage.EventID, &raw, &proposed)
}

func matchesPrimaryRequest(e Event, r Reservation) bool {
	u := e.Usage
	return u.EventID == r.RequestID && u.RegionID == r.RegionID && u.LeaseID == r.LeaseID &&
		u.UserID == r.UserID && u.APIKeyID == r.APIKeyID && u.AccountID == r.AccountID &&
		u.Charge >= 0 && u.Charge <= r.Maximum && u.AdmittedAt.Equal(r.AdmittedAt) && !u.CompletedAt.Before(u.AdmittedAt) &&
		e.Model == r.Model && e.basePricingVersion() == r.PricingVersion && e.PayloadSHA256 == r.PayloadSHA256
}

// PrepareCacheBilling saves the exact terminal proof, quote and event ID before
// a writer can emit effective usage. A started row is still a full hold, even
// after a prepare ACK is lost. Only Complete commits a customer charge.
func (p *PrimaryRequests) PrepareCacheBilling(ctx context.Context, e Event) error {
	if !p.SupportsCacheBilling(e.Usage.SchemaVersion) {
		return ErrConflict
	}
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var raw, previous []byte
	var state string
	if err = tx.QueryRowContext(ctx, "SELECT request,state,event FROM regional_primary_requests WHERE request_id=$1 FOR UPDATE", e.Usage.EventID).Scan(&raw, &state, &previous); err != nil {
		return err
	}
	var r Reservation
	if err = json.Unmarshal(raw, &r); err != nil {
		return err
	}
	if !matchesPrimaryRequest(e, r) || e.validateCacheReservation(r) != nil {
		return ErrConflict
	}
	encoded, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if state != "started" && state != "completed" {
		return ErrAlreadyDispatched
	}
	if len(previous) != 0 {
		if !sameJSON(previous, encoded) {
			return ErrConflict
		}
		return nil
	}
	if state != "started" {
		return ErrConflict
	}
	if err = verifyPrice(ctx, tx, e, true); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE regional_primary_requests SET event=$2 WHERE request_id=$1", r.RequestID, string(encoded)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return p.confirmCacheCommit(ctx, r.RequestID, string(encoded), false, err)
	}
	return nil
}

// A lost commit ACK does not reveal whether PostgreSQL applied the change.
// Read the exact quoted event under the same ID using a fresh connection and
// bounded context. If the read cannot establish the outcome, keep the hold.
func (p *PrimaryRequests) confirmCacheCommit(ctx context.Context, id, event string, settled bool, commitErr error) error {
	check, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	var matches bool
	err := p.DB.QueryRowContext(check, `SELECT COALESCE(event=$2::jsonb,false) AND (state='completed' OR (NOT $3::boolean AND state='started')) FROM regional_primary_requests WHERE request_id=$1`, id, event, settled).Scan(&matches)
	if err == nil && matches {
		return nil
	}
	return errors.Join(commitErr, err)
}

func (p *PrimaryRequests) finish(ctx context.Context, id string, e, unconfirmed *Event) error {
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var raw, previous []byte
	var state string
	var funded bool
	if err = tx.QueryRowContext(ctx, "SELECT request,state,event,balance_funded FROM regional_primary_requests WHERE request_id=$1 FOR UPDATE", id).Scan(&raw, &state, &previous, &funded); err != nil {
		return err
	}
	var r Reservation
	if err = json.Unmarshal(raw, &r); err != nil {
		return err
	}
	// Match admission's user -> key/account scope order. The refund below
	// must not request this lock after holding quota rows.
	var lockedUser int64
	if err = tx.QueryRowContext(ctx, "SELECT id FROM users WHERE id=$1 FOR NO KEY UPDATE", r.UserID).Scan(&lockedUser); err != nil {
		return err
	}
	refund := r.Maximum
	next := "canceled"
	var event *string
	if e == nil {
		if state == "canceled" {
			return nil
		}
		if state != "reserved" {
			return ErrAlreadyDispatched
		}
		if p.CancelScope == nil {
			return errors.New("atomic cancellation scope required")
		}
		if err = p.CancelScope(ctx, tx, r); err != nil {
			return err
		}
	} else {
		encoded, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if state == "completed" {
			if !sameJSON(previous, encoded) {
				return ErrConflict
			}
			return nil
		}
		if state != "started" {
			return ErrAlreadyDispatched
		}
		if !matchesPrimaryRequest(*e, r) {
			return ErrConflict
		}
		verify := p.SettleScope
		if e.legacyUsage() && len(previous) != 0 {
			proposal, err := json.Marshal(unconfirmed)
			if err != nil || !sameJSON(previous, proposal) {
				return ErrConflict
			}
		}
		if !e.legacyUsage() {
			if !p.SupportsCacheBilling(e.Usage.SchemaVersion) || e.validateCacheReservation(r) != nil || !sameJSON(previous, encoded) {
				return ErrConflict
			}
			verify = p.SettleCacheScope
		}
		if verify == nil {
			return errors.New("atomic settlement scope required")
		}
		if err = verify(ctx, tx, *e); err != nil {
			return err
		}
		refund -= e.Usage.Charge
		next = "completed"
		value := string(encoded)
		event = &value
	}
	if !funded {
		refund = 0
	}
	amount, err := USD(refund)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE users SET balance=balance+$2::numeric,updated_at=NOW() WHERE id=$1", r.UserID, amount); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE regional_primary_requests SET state=$2,event=$3 WHERE request_id=$1", id, next, event); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil && e != nil && (e.CacheBilling != nil || unconfirmed != nil) {
		return p.confirmCacheCommit(ctx, id, *event, true, err)
	}
	return err
}
