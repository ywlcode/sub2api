//go:build unit

package repository

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestUsageBillingDeliveryCommitUnknownChecksReceiptBeforeReplay(t *testing.T) {
	t.Run("legacy", func(t *testing.T) { checkUsageBillingLostReceipt(t, service.UsageBillingEventLegacy) })
	t.Run("cache", func(t *testing.T) { checkUsageBillingLostReceipt(t, service.UsageBillingEventCache) })
}

func checkUsageBillingLostReceipt(t *testing.T, version int) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	cmd := service.UsageBillingCommand{RequestID: "unknown", APIKeyID: 2, UserID: 1, AccountID: 3, BalanceCost: 1}
	e := service.UsageBillingEvent{Version: version, Usage: service.UsageLog{
		RequestID: "unknown", APIKeyID: 2, UserID: 1, AccountID: 3, ActualCost: 1, Model: "mock", CreatedAt: time.Now(),
	}}
	if version == service.UsageBillingEventCache {
		setCacheBillingTestUsage(&cmd, &e.Usage)
		require.NoError(t, cmd.BindCacheBilling(&e.Usage))
	}
	cmd.Normalize()
	e.Command = cmd
	payload, err := json.Marshal(e)
	require.NoError(t, err)
	result := service.UsageBillingApplyResult{Applied: true}
	storedResult, err := json.Marshal(result)
	require.NoError(t, err)
	mock.ExpectBegin()
	mock.ExpectQuery("SELECT schema_version,payload,state,result,request_fingerprint").WillReturnRows(
		sqlmock.NewRows([]string{"schema_version", "payload", "state", "result", "request_fingerprint"}).AddRow(version, payload, "pending", nil, cmd.RequestFingerprint))
	mock.ExpectQuery("INSERT INTO usage_billing_dedup").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(1))
	mock.ExpectQuery("SELECT request_fingerprint.*FROM usage_billing_dedup_archive").WillReturnRows(sqlmock.NewRows([]string{"request_fingerprint"}))
	mock.ExpectQuery("SELECT EXISTS.*FROM usage_logs").WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(false))
	mock.ExpectQuery(conditionalBalanceDeductSQL).WillReturnRows(sqlmock.NewRows([]string{"balance"}).AddRow(99))
	mock.ExpectQuery("SELECT balance::text,status FROM users").WithArgs(int64(1)).WillReturnRows(sqlmock.NewRows([]string{"balance", "status"}).AddRow("99.00000000", "active"))
	mock.ExpectQuery("UPDATE auto_credit_config SET debit_epoch").WillReturnRows(sqlmock.NewRows([]string{"debit_epoch"}))
	mock.ExpectExec("INSERT INTO usage_logs").WillReturnResult(sqlmock.NewResult(1, 1))
	mock.ExpectExec("UPDATE usage_billing_events SET state='applied'").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit().WillReturnError(errors.New("lost commit response"))
	mock.ExpectQuery("SELECT state,result FROM usage_billing_events").WillReturnRows(sqlmock.NewRows([]string{"state", "result"}).AddRow("applied", storedResult))
	recovered, err := (&usageBillingRepository{db: db}).ApplyStagedUsageBilling(context.Background(), service.UsageBillingEventKey{RequestID: "unknown", APIKeyID: 2})
	require.NoError(t, err)
	require.True(t, recovered.NeedsCache)
	require.Equal(t, e.Usage.CacheBilling, recovered.Event.Usage.CacheBilling)
	require.NoError(t, mock.ExpectationsWereMet(), "only one money UPDATE is allowed")
}

func TestUsageBillingStageCommitUnknownChecksStoredCommand(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version int
		matches bool
	}{
		{"legacy", service.UsageBillingEventLegacy, true},
		{"cache", service.UsageBillingEventCache, true},
		{"conflicting-cache-receipt", service.UsageBillingEventCache, false},
	} {
		t.Run(tc.name, func(t *testing.T) { checkUsageBillingLostStage(t, tc.version, tc.matches) })
	}
}

func checkUsageBillingLostStage(t *testing.T, version int, matches bool) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	cmd := service.UsageBillingCommand{RequestID: "stage-unknown", APIKeyID: 2, UserID: 1, AccountID: 3}
	usage := service.UsageLog{RequestID: cmd.RequestID, APIKeyID: 2, UserID: 1, AccountID: 3, CreatedAt: time.Now()}
	if version == service.UsageBillingEventCache {
		setCacheBillingTestUsage(&cmd, &usage)
	}
	want := cmd
	require.NoError(t, want.BindCacheBilling(&usage))
	want.Normalize()
	payload, err := json.Marshal(service.UsageBillingEvent{Version: version, Command: want, Usage: usage})
	require.NoError(t, err)
	comparison := payload
	if version == service.UsageBillingEventLegacy {
		comparison, err = json.Marshal(map[string]service.UsageBillingCommand{"command": want})
		require.NoError(t, err)
	}
	check := func(same bool) {
		mock.ExpectQuery("SELECT schema_version=\\$5 AND request_fingerprint").
			WithArgs(cmd.RequestID, cmd.APIKeyID, want.RequestFingerprint, string(comparison), version).
			WillReturnRows(sqlmock.NewRows([]string{"same"}).AddRow(same))
	}
	mock.ExpectBegin()
	mock.ExpectExec("INSERT INTO usage_billing_events").WithArgs(cmd.RequestID, cmd.APIKeyID, want.RequestFingerprint, version, string(payload), usage.CreatedAt).WillReturnResult(sqlmock.NewResult(0, 1))
	check(true)
	mock.ExpectCommit().WillReturnError(errors.New("stage commit response lost"))
	check(matches)
	err = (&usageBillingRepository{db: db}).StageUsageBilling(context.Background(), &cmd, &usage)
	if matches {
		require.NoError(t, err)
	} else {
		require.ErrorIs(t, err, service.ErrUsageBillingRequestConflict)
	}
	require.NoError(t, mock.ExpectationsWereMet(), "stage must not execute money effects")
}
