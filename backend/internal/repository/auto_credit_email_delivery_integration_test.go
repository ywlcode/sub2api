//go:build vipcreditintegration

package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func emailCredit(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	uid := creditUser(t, db, "0")
	configureCredit(t, db, uid, "50", "300", "500")
	_, err := NewAutoCreditRepository(db).Save(context.Background(), uid, uid, service.AutoCreditPatch{Version: 1, NotifyEmail: boolPtr(true)})
	require.NoError(t, err)
	return uid
}

func emailReceiptCount(t *testing.T, db *sql.DB, uid int64) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM auto_credit_email_outbox o JOIN auto_credit_ledger l ON l.id=o.ledger_id WHERE l.user_id=$1`, uid).Scan(&n))
	return n
}

func TestVipCreditEmailNoIssueAndRollback(t *testing.T) {
	ctx := context.Background()
	db := creditDB(t)
	uid := emailCredit(t, db)
	repo := NewAutoCreditRepository(db)
	require.Zero(t, emailReceiptCount(t, db, uid), "saving opt-in must not send")
	var key int64
	require.NoError(t, db.QueryRow(`INSERT INTO api_keys(user_id,key,name,status) VALUES($1,$2,'denied fixture','inactive') RETURNING id`, uid, fmt.Sprintf("sk-denied-email-%d", uid)).Scan(&key))
	r, err := repo.EvaluateAdmission(ctx, uid, key)
	require.NoError(t, err)
	require.False(t, r.Issued)
	require.Zero(t, emailReceiptCount(t, db, uid))
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	balance, status, err := lockAutoCreditUser(ctx, tx, uid)
	require.NoError(t, err)
	r, err = evaluateAutoCredit(ctx, tx, uid, balance, status)
	require.NoError(t, err)
	require.True(t, r.Issued)
	require.Zero(t, emailReceiptCount(t, db, uid), "uncommitted outbox must be invisible")
	require.NoError(t, tx.Rollback())
	require.Zero(t, emailReceiptCount(t, db, uid))
	state, err := repo.Get(ctx, uid, "all")
	require.NoError(t, err)
	require.Empty(t, state.Entries)
	_, err = repo.Save(ctx, uid, uid, service.AutoCreditPatch{Version: state.Config.Version, Enabled: boolPtr(false), Threshold: creditJSON("null"), Amount: creditJSON("null"), Cap: creditJSON("null")})
	require.NoError(t, err)
	r, err = repo.Evaluate(ctx, uid)
	require.NoError(t, err)
	require.False(t, r.Issued)
	require.Zero(t, emailReceiptCount(t, db, uid))
	legacy := creditUser(t, db, "0")
	configureCredit(t, db, legacy, "50", "300", "500")
	r, err = repo.Evaluate(ctx, legacy)
	require.NoError(t, err)
	require.True(t, r.Issued)
	require.Zero(t, emailReceiptCount(t, db, legacy), "legacy opt-out must not enqueue")
}

func TestVipCreditRetiredEmailFailureCannotBlockOrdinaryDebit(t *testing.T) {
	ctx := context.Background()
	db := creditDB(t)
	uid := emailCredit(t, db)
	name := fmt.Sprintf("email_enqueue_failure_%d", uid)
	_, err := db.Exec(fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF EXISTS(SELECT 1 FROM auto_credit_ledger WHERE id=NEW.ledger_id AND user_id=%d) THEN RAISE EXCEPTION 'fixture enqueue failure'; END IF; RETURN NEW; END $$; CREATE TRIGGER %s BEFORE INSERT ON auto_credit_email_outbox FOR EACH ROW EXECUTE FUNCTION %s()`, name, uid, name, name))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, e := db.Exec(fmt.Sprintf(`DROP TRIGGER %s ON auto_credit_email_outbox; DROP FUNCTION %s()`, name, name))
		require.NoError(t, e)
	})
	_, err = NewAutoCreditRepository(db).Evaluate(ctx, uid)
	require.ErrorContains(t, err, "fixture enqueue failure")
	_, err = NewUsageBillingRepository(nil, db).Apply(ctx, &service.UsageBillingCommand{RequestID: fmt.Sprintf("email-fail-%d", uid), APIKeyID: uid, UserID: uid, BalanceCost: 1})
	require.NoError(t, err, "ordinary debits no longer enqueue retired credit emails")
	var balance string
	require.NoError(t, db.QueryRow(`SELECT balance::text FROM users WHERE id=$1`, uid).Scan(&balance))
	require.Equal(t, "-1.00000000", balance)
	s, err := NewAutoCreditRepository(db).Get(ctx, uid, "all")
	require.NoError(t, err)
	require.Empty(t, s.Entries)
	require.Zero(t, emailReceiptCount(t, db, uid))
}

type emailFixtureSender func(context.Context, service.NotificationEmailSendInput) error

func (f emailFixtureSender) Send(ctx context.Context, in service.NotificationEmailSendInput) error {
	return f(ctx, in)
}

func TestVipCreditEmailIndependentNodesAndLifecycle(t *testing.T) {
	ctx := context.Background()
	db := creditDB(t)
	uid := emailCredit(t, db)
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for range 12 {
		wg.Add(1)
		go func() { defer wg.Done(); _, e := NewAutoCreditRepository(db).Evaluate(ctx, uid); errs <- e }()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		require.NoError(t, e)
	}
	require.Equal(t, 1, emailReceiptCount(t, db, uid))
	// Earlier test fixtures may have pending receipts: defer them, never delete
	// history. This fixture owns the entire disposable database during the test.
	_, err := db.Exec(`UPDATE auto_credit_email_outbox SET available_at=NOW()+INTERVAL '1 hour' WHERE ledger_id NOT IN (SELECT id FROM auto_credit_ledger WHERE user_id=$1)`, uid)
	require.NoError(t, err)
	entered := make(chan struct{})
	release := make(chan struct{})
	var sends atomic.Int64
	sender := emailFixtureSender(func(_ context.Context, in service.NotificationEmailSendInput) error {
		sends.Add(1)
		if in.UserID != uid {
			return errors.New("unexpected fixture user")
		}
		close(entered)
		<-release
		return nil
	})
	first := service.NewAutoCreditEmailWorker(NewAutoCreditEmailOutboxRepository(db), sender)
	finished := make(chan error, 1)
	go func() { _, e := first.ProcessNext(ctx); finished <- e }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("sender did not enter")
	}
	second := service.NewAutoCreditEmailWorker(NewAutoCreditEmailOutboxRepository(db), sender)
	found, err := second.ProcessNext(ctx)
	require.NoError(t, err)
	require.False(t, found, "independent node must skip the in-flight ledger")
	close(release)
	require.NoError(t, <-finished)
	found, err = second.ProcessNext(ctx)
	require.NoError(t, err)
	require.False(t, found)
	require.EqualValues(t, 1, sends.Load())

	// Cancellation does not abandon a sender/DB lock; Stop waits for it, then
	// a new worker can retry the persisted failure after restart.
	_, err = db.Exec(`UPDATE auto_credit_email_outbox SET sent_at=NULL,available_at=NOW() WHERE ledger_id IN (SELECT id FROM auto_credit_ledger WHERE user_id=$1)`, uid)
	require.NoError(t, err)
	started := make(chan struct{})
	w := service.NewAutoCreditEmailWorker(NewAutoCreditEmailOutboxRepository(db), emailFixtureSender(func(c context.Context, _ service.NotificationEmailSendInput) error {
		close(started)
		<-c.Done()
		return c.Err()
	}))
	w.Start()
	w.Start()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not start")
	}
	stopped := make(chan struct{})
	go func() { w.Stop(); w.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop")
	}
	w.Start() // stopped instance cannot restart
	var attempts int
	require.NoError(t, db.QueryRow(`SELECT attempts FROM auto_credit_email_outbox WHERE ledger_id IN (SELECT id FROM auto_credit_ledger WHERE user_id=$1)`, uid).Scan(&attempts))
	require.Equal(t, 1, attempts)
	_, err = db.Exec(`UPDATE auto_credit_email_outbox SET available_at=NOW() WHERE ledger_id IN (SELECT id FROM auto_credit_ledger WHERE user_id=$1)`, uid)
	require.NoError(t, err)
	restarted := service.NewAutoCreditEmailWorker(NewAutoCreditEmailOutboxRepository(db), emailFixtureSender(func(context.Context, service.NotificationEmailSendInput) error { return nil }))
	found, err = restarted.ProcessNext(ctx)
	require.NoError(t, err)
	require.True(t, found)
	restarted.Stop() // Stop before Start is safe
}

func TestVipCreditEmailStopWhilePoolSaturated(t *testing.T) {
	db := creditDB(t)
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	w := service.NewAutoCreditEmailWorker(NewAutoCreditEmailOutboxRepository(db), emailFixtureSender(func(context.Context, service.NotificationEmailSendInput) error { return errors.New("must not send") }))
	w.Start()
	require.Eventually(t, func() bool { return db.Stats().WaitCount > 0 }, 5*time.Second, 10*time.Millisecond)
	done := make(chan struct{})
	go func() { w.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop hung behind saturated DB pool")
	}
}

// A historical committed receipt remains stored after retiring its worker.
func TestVipCreditRetiredEmailProviderLeavesHistoricalOutboxUntouched(t *testing.T) {
	ctx := context.Background()
	db := creditDB(t)
	uid := emailCredit(t, db)
	result, err := NewAutoCreditRepository(db).Evaluate(ctx, uid)
	require.NoError(t, err)
	require.True(t, result.Issued)
	require.Equal(t, 1, emailReceiptCount(t, db, uid))
	worker := service.ProvideAutoCreditEmailWorker()
	worker.Start()
	worker.Stop()
	var attempts int
	var sent *time.Time
	require.NoError(t, db.QueryRow(`SELECT attempts,sent_at FROM auto_credit_email_outbox WHERE ledger_id IN (SELECT id FROM auto_credit_ledger WHERE user_id=$1)`, uid).Scan(&attempts, &sent))
	require.Zero(t, attempts)
	require.Nil(t, sent)
	var balance string
	require.NoError(t, db.QueryRow(`SELECT balance::text FROM users WHERE id=$1`, uid).Scan(&balance))
	require.Equal(t, "300.00000000", balance)
}
