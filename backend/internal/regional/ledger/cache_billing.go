package ledger

import (
	"errors"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/regional"
)

// Old primary request ledgers did not check Usage.SchemaVersion, but they
// always compared pricing_version to the reserved price and looked it up
// verbatim. Even equal or rounded-equal charges must be rejected by v1.
const cachePricePrefix = "cache-v2:"

func CachePricingVersion(raw string) string { return cachePricePrefix + raw }

// A definitive denial during admission rolls back the whole reservation. The
// caller may reserve the same identity with the original raw-only contract.
var ErrCachePolicyUnavailable = errors.New("regional cache policy unavailable at admission")

// The lease/control contract remains v1. V2 is negotiated only with the
// authoritative request ledger in the same process as the predictor.
const (
	CacheBillingEventVersion = 2
	CacheDecisionVersion     = 1
	CacheAlgorithm           = "anchor_latest_v1"
	CachePolicyMax           = "max_cache"
)

// CachePolicy is frozen with the request's account and conservative hold.
// A missing policy has the original v1 reservation encoding.
type CachePolicy struct {
	EventVersion    int    `json:"event_version"`
	Version         int    `json:"version"`
	Policy          string `json:"policy"`
	ChannelID       int64  `json:"channel_id"`
	ChannelRevision int64  `json:"channel_revision"`
	Algorithm       string `json:"algorithm"`
}

func (p CachePolicy) Valid() bool {
	return p.EventVersion == CacheBillingEventVersion && p.Version == CacheDecisionVersion &&
		p.Policy == CachePolicyMax && p.ChannelID > 0 && p.ChannelRevision > 0 && p.Algorithm == CacheAlgorithm
}

// Event's four token counters always describe the raw terminal evidence.
// Only the read and ordinary input buckets may change in the customer view.
type CacheBilling struct {
	CachePolicy
	CacheReadKnown           bool            `json:"cache_read_known"`
	SimulatedCacheReadTokens int64           `json:"simulated_cache_read_tokens"`
	EffectiveCacheReadTokens int64           `json:"effective_cache_read_tokens"`
	CacheCreation30mTokens   int64           `json:"cache_creation_30m_tokens,omitempty"`
	CacheCreation12hTokens   int64           `json:"cache_creation_12h_tokens,omitempty"`
	UpstreamCharge           regional.Amount `json:"upstream_charge_nano_usd"`
}

func (e Event) legacyUsage() bool {
	return e.Usage.SchemaVersion == regional.SchemaVersion && e.CacheBilling == nil
}

// CacheCharges derives both prices independently. Callers compare them to
// the two claimed amounts before changing any budget or writing canonical usage.
func (e Event) CacheCharges(p Price) (upstream, customer regional.Amount, err error) {
	d := e.CacheBilling
	if e.Usage.SchemaVersion != CacheBillingEventVersion || e.Usage.LeaseID != "" ||
		d == nil || !d.CachePolicy.Valid() || !d.CacheReadKnown || p.CacheRead > p.Input ||
		p.Model != e.Model || CachePricingVersion(p.Version()) != e.PricingVersion {
		return 0, 0, ErrConflict
	}
	upstream, err = p.Charge(e.InputTokens, e.OutputTokens, e.CacheCreationTokens, e.CacheReadTokens)
	if err != nil {
		return 0, 0, err
	}
	// Charge has already bounded the sum by MaxInput (at most MaxInt32).
	total := e.InputTokens + e.CacheReadTokens + e.CacheCreationTokens
	if d.SimulatedCacheReadTokens <= e.CacheReadTokens || d.SimulatedCacheReadTokens > total ||
		e.InputTokens == 0 || d.CacheCreation30mTokens < 0 || d.CacheCreation12hTokens < 0 ||
		d.CacheCreation30mTokens > e.CacheCreationTokens || d.CacheCreation12hTokens > e.CacheCreationTokens-d.CacheCreation30mTokens {
		return 0, 0, ErrConflict
	}
	if (d.CacheCreation30mTokens != 0 || d.CacheCreation12hTokens != 0) && d.CacheCreation30mTokens+d.CacheCreation12hTokens != e.CacheCreationTokens {
		return 0, 0, ErrConflict
	}
	extra := min(d.SimulatedCacheReadTokens-e.CacheReadTokens, e.InputTokens)
	if d.EffectiveCacheReadTokens != e.CacheReadTokens+extra {
		return 0, 0, ErrConflict
	}
	customer, err = p.Charge(e.InputTokens-extra, e.OutputTokens, e.CacheCreationTokens, d.EffectiveCacheReadTokens)
	return upstream, customer, err
}

// EffectiveInput is only called for verified events.
func (e Event) EffectiveInput() (ordinary, read int64) {
	if d := e.CacheBilling; d != nil {
		return e.InputTokens - (d.EffectiveCacheReadTokens - e.CacheReadTokens), d.EffectiveCacheReadTokens
	}
	return e.InputTokens, e.CacheReadTokens
}

// validateCacheReservation binds v2 to a primary-local reservation made by
// a capable producer. Never accept cash amounts or policy from a lease.
func (e Event) validateCacheReservation(r Reservation) error {
	d := e.CacheBilling
	if r.LeaseID != "" || r.CachePolicy == nil || !r.CachePolicy.Valid() || d == nil ||
		e.Usage.SchemaVersion != CacheBillingEventVersion || d.CachePolicy != *r.CachePolicy ||
		e.Usage.RegionID != r.RegionID || e.Usage.LeaseID != "" || e.Usage.EventID != r.RequestID ||
		d.UpstreamCharge < e.Usage.Charge || d.UpstreamCharge > r.Maximum ||
		r.CacheOutputLimit <= 0 || e.OutputTokens < 0 || e.OutputTokens > r.CacheOutputLimit {
		return ErrConflict
	}
	return nil
}

func (e Event) basePricingVersion() string {
	if e.Usage.SchemaVersion == CacheBillingEventVersion && e.CacheBilling != nil {
		raw, ok := strings.CutPrefix(e.PricingVersion, cachePricePrefix)
		if !ok {
			return ""
		}
		return raw
	}
	return e.PricingVersion
}
