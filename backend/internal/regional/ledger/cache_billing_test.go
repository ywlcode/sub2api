package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/regional"
	"github.com/stretchr/testify/require"
)

func TestCacheBillingEventEnforcesBothQuotes(t *testing.T) {
	p := textPrice()
	makeEvent := func() Event {
		return Event{Usage: regional.UsageEvent{SchemaVersion: CacheBillingEventVersion}, Model: p.Model, PricingVersion: CachePricingVersion(p.Version()), InputTokens: 68, CacheReadTokens: 30, CacheCreationTokens: 2, OutputTokens: 5,
			CacheBilling: &CacheBilling{CachePolicy: CachePolicy{EventVersion: 2, Version: 1, Policy: "max_cache", Algorithm: "anchor_latest_v1", ChannelID: 7, ChannelRevision: 11},
				CacheReadKnown: true, SimulatedCacheReadTokens: 99, EffectiveCacheReadTokens: 98, CacheCreation30mTokens: 1, CacheCreation12hTokens: 1}}
	}
	e := makeEvent()
	raw, customer, err := e.CacheCharges(p)
	require.NoError(t, err)
	require.Equal(t, regional.Amount(87_000), raw)
	require.Equal(t, regional.Amount(25_800), customer)
	ordinary, read := e.EffectiveInput()
	require.Zero(t, ordinary)
	require.EqualValues(t, 98, read)
	zero := makeEvent()
	zero.InputTokens, zero.CacheReadTokens = 98, 0
	_, zeroCustomer, err := zero.CacheCharges(p)
	require.NoError(t, err, "a reported zero is valid raw evidence")
	require.Equal(t, customer, zeroCustomer)
	for name, mutate := range map[string]func(*Event){
		"version":           func(e *Event) { e.Usage.SchemaVersion = 1 },
		"future decision":   func(e *Event) { e.CacheBilling.Version++ },
		"future capability": func(e *Event) { e.CacheBilling.EventVersion++ },
		"foreign lease":     func(e *Event) { e.Usage.LeaseID = "lease" },
		"missing policy":    func(e *Event) { e.CacheBilling.Policy = "" }, "unknown algorithm": func(e *Event) { e.CacheBilling.Algorithm = "other" },
		"negative revision":     func(e *Event) { e.CacheBilling.ChannelRevision = -1 },
		"missing read evidence": func(e *Event) { e.CacheBilling.CacheReadKnown = false },
		"less than real":        func(e *Event) { e.CacheBilling.SimulatedCacheReadTokens = 20 },
		"above total":           func(e *Event) { e.CacheBilling.SimulatedCacheReadTokens = 101 },
		"consumes creation":     func(e *Event) { e.CacheBilling.EffectiveCacheReadTokens = 99 },
		"unexplained discount":  func(e *Event) { e.CacheBilling.EffectiveCacheReadTokens = 64 },
		"partial lifetimes":     func(e *Event) { e.CacheBilling.CacheCreation12hTokens = 0 },
		"overflowing lifetime":  func(e *Event) { e.CacheBilling.CacheCreation30mTokens = math.MaxInt64 },
		"overflowing raw total": func(e *Event) { e.CacheReadTokens = math.MaxInt64 },
		"negative raw input":    func(e *Event) { e.InputTokens = -1 },
		"output exceeds window": func(e *Event) { e.OutputTokens = p.MaxOutput + 1 },
		"other price":           func(e *Event) { e.PricingVersion = "wrong" },
	} {
		t.Run(name, func(t *testing.T) {
			e := makeEvent()
			mutate(&e)
			_, _, err := e.CacheCharges(p)
			require.Error(t, err)
		})
	}
	expensive := p
	expensive.CacheRead = p.Input + 1
	e.PricingVersion = CachePricingVersion(expensive.Version())
	_, _, err = e.CacheCharges(expensive)
	require.Error(t, err)
	e = makeEvent()
	p.CacheRead = p.Input
	e.PricingVersion = CachePricingVersion(p.Version())
	raw, customer, err = e.CacheCharges(p)
	require.NoError(t, err)
	require.Equal(t, raw, customer)
	// A v1 primary ignores unknown JSON fields but compares pricing_version
	// verbatim, even when its raw amount coincides exactly with the v2 charge.
	var old struct {
		PricingVersion string `json:"pricing_version"`
	}
	wire, err := json.Marshal(e)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(wire, &old))
	require.NotEqual(t, p.Version(), old.PricingVersion)
	e.Usage.RegionID = "us"
	e.Usage.EventID = "req"
	e.Usage.Charge = customer
	e.CacheBilling.UpstreamCharge = raw
	r := Reservation{RequestID: "req", RegionID: "us", CachePolicy: &e.CacheBilling.CachePolicy, Maximum: raw, CacheOutputLimit: 4}
	require.ErrorIs(t, e.validateCacheReservation(r), ErrConflict, "the price model allows more output than this request")
	r.CacheOutputLimit = 5
	require.NoError(t, e.validateCacheReservation(r))
}

func TestCacheBillingPrepareLostCommitAck(t *testing.T) {
	p := textPrice()
	admitted := time.Now().UTC().Truncate(time.Microsecond)
	r := Reservation{RequestID: "req", RegionID: "us", UserID: 1, APIKeyID: 2, AccountID: 3, AdmittedAt: admitted, Maximum: 500_000, Model: p.Model, PricingVersion: p.Version(), CachePolicy: &CachePolicy{EventVersion: 2, Version: 1, Policy: "max_cache", ChannelID: 7, ChannelRevision: 1, Algorithm: "anchor_latest_v1"}, CacheOutputLimit: 5}
	e := Event{Usage: regional.UsageEvent{SchemaVersion: 2, EventID: r.RequestID, RegionID: r.RegionID, UserID: r.UserID, APIKeyID: r.APIKeyID, AccountID: r.AccountID, AdmittedAt: admitted, CompletedAt: admitted}, Model: p.Model, PricingVersion: CachePricingVersion(p.Version()), InputTokens: 20, OutputTokens: 3, CacheBilling: &CacheBilling{CachePolicy: *r.CachePolicy, CacheReadKnown: true, SimulatedCacheReadTokens: 10, EffectiveCacheReadTokens: 10}}
	var err error
	e.CacheBilling.UpstreamCharge, e.Usage.Charge, err = e.CacheCharges(p)
	require.NoError(t, err)
	request, err := json.Marshal(r)
	require.NoError(t, err)
	event, err := json.Marshal(e)
	require.NoError(t, err)
	price, err := json.Marshal(p)
	require.NoError(t, err)
	lost := errors.New("lost commit acknowledgement")
	for _, tc := range []struct {
		name      string
		confirmed bool
	}{{"matched", true}, {"unconfirmed", false}} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() }) // sqlmock rejects Close unless an explicit ExpectClose is installed.
			holds := &PrimaryRequests{DB: db, SettleCacheScope: func(context.Context, *sql.Tx, Event) error { t.Fatal("prepare must not debit"); return nil }}
			mock.ExpectBegin()
			mock.ExpectQuery("SELECT request,state,event").WithArgs(r.RequestID).WillReturnRows(sqlmock.NewRows([]string{"request", "state", "event"}).AddRow(request, "started", nil))
			mock.ExpectQuery("SELECT price FROM regional_prices").WithArgs(r.PricingVersion).WillReturnRows(sqlmock.NewRows([]string{"price"}).AddRow(price))
			mock.ExpectExec("UPDATE regional_primary_requests").WithArgs(r.RequestID, string(event)).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectCommit().WillReturnError(lost)
			mock.ExpectQuery("SELECT COALESCE").WithArgs(r.RequestID, string(event), false).WillReturnRows(sqlmock.NewRows([]string{"matches"}).AddRow(tc.confirmed))
			err = holds.PrepareCacheBilling(context.Background(), e)
			if tc.confirmed {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, lost)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestCacheBillingLegacyEventAndLeaseRejectExtensions(t *testing.T) {
	const legacy = `{"usage":{"schema_version":1,"usage_event_id":"request","lease_id":"lease","region_id":"us","user_id":1,"api_key_id":2,"account_id":3,"admitted_at":"2026-01-01T00:00:00Z","completed_at":"2026-01-01T00:00:01Z","charge_nano_usd":"10"},"model":"m","pricing_version":"p","payload_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","input_tokens":8,"output_tokens":1,"cache_creation_tokens":0,"cache_read_tokens":2}`
	var e Event
	require.NoError(t, json.Unmarshal([]byte(legacy), &e))
	l := regional.Lease{SchemaVersion: regional.SchemaVersion, LeaseID: "lease", RegionID: "us", UserID: 1, Granted: 100, IssuedAt: e.Usage.AdmittedAt, ExpiresAt: e.Usage.AdmittedAt.Add(time.Hour)}
	require.NoError(t, e.Validate(l))
	b, err := json.Marshal(e)
	require.NoError(t, err)
	require.Equal(t, legacy, string(b))
	r := Reservation{RequestID: "request", LeaseID: "lease", RegionID: "us", UserID: 1, APIKeyID: 2, AccountID: 3, AdmittedAt: e.Usage.AdmittedAt, Maximum: 100, Model: e.Model, PricingVersion: e.PricingVersion, PayloadSHA256: e.PayloadSHA256}
	require.NoError(t, r.Validate(l))
	r.CachePolicy = &CachePolicy{EventVersion: 2, Version: 1, Policy: "max_cache", Algorithm: "anchor_latest_v1", ChannelID: 1, ChannelRevision: 2}
	require.ErrorIs(t, r.Validate(l), ErrConflict)
	for _, v := range []int{1, 2, 3} {
		e.Usage.SchemaVersion = v
		e.CacheBilling = &CacheBilling{CachePolicy: *r.CachePolicy}
		require.Error(t, e.Validate(l))
		require.False(t, e.legacyUsage())
	}
	_, remoteCapable := any(&Local{}).(CacheBillingPreparer)
	require.False(t, remoteCapable)
	require.False(t, (&PrimaryRequests{}).SupportsCacheBilling(2))
}
