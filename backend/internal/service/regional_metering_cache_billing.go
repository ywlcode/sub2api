package service

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/regional"
	"github.com/Wei-Shaw/sub2api/internal/regional/ledger"
	"github.com/tidwall/gjson"
)

type regionalTerminalUsage struct {
	usage         OpenAIUsage
	cacheEligible bool
}

// The v1 parser accepts compatibility aliases. An ambiguous receipt can still
// follow v1 rules but must never authorize a new discount.
func (a *regionalMeterAttempt) strictTerminal(body []byte, terminal string, u OpenAIUsage) bool {
	root := gjson.ParseBytes(body)
	protocol := APIProtocolResponses
	if choices := root.Get("choices"); choices.IsArray() {
		protocol = APIProtocolChatCompletions
		if a.streamRequested && (root.Get("object").String() == "chat.completion.chunk" || !choices.Get("0").Exists()) {
			// Raw chat captures its usage chunk only when [DONE] arrives.
			terminal = "chat.completion.chunk"
		}
	}
	usage, ok := cacheWireUsageNode(body, protocol, terminal)
	if !ok || !cacheWireUsageMatches(usage, protocol, u, true) {
		return false
	}
	response := root
	if nested := root.Get("response"); nested.IsObject() {
		response = nested
	}
	if m := response.Get("model"); m.Exists() && (m.Type != gjson.String || m.Str != a.price.Model) {
		return false
	}
	if tier := response.Get("service_tier"); tier.Exists() && (tier.Type != gjson.String || tier.Str != "default") {
		return false
	}
	// The bounded native adapters only decode the 30m/12h breakdown. Refuse
	// other creation shapes rather than pricing a possibly incomplete total.
	if usage.Get("cache_creation").Exists() {
		return false
	}
	for _, name := range []string{"cache_creation_5m_tokens", "cache_creation_1h_tokens", "cache_creation_5m_input_tokens", "cache_creation_1h_input_tokens", "image_input_tokens", "image_output_tokens", "image_cache_read_tokens"} {
		if _, valid := cacheWireCountsMatch(usage, 0, name); !valid {
			return false
		}
	}
	for _, path := range []string{"input_tokens_details.cache_write_tokens_details", "prompt_tokens_details.cache_write_tokens_details"} {
		if details := usage.Get(path); details.Exists() && (!details.Get("ttl_30m_tokens").Exists() || !details.Get("ttl_12h_tokens").Exists() ||
			u.CacheCreation30mInputTokens+u.CacheCreation12hInputTokens != u.CacheCreationInputTokens) {
			return false
		}
	}
	return true
}

// regionalCacheBillingGate is called with the current turn context before the
// first client-visible projection. handled also covers regional configurations
// whose adapter lost the context; they cannot fall through to ordinary pricing.
func regionalCacheBillingGate(ctx context.Context, s *OpenAIGatewayService, raw OpenAIUsage, result *OpenAIForwardResult, d *CacheBillingDecision) (handled bool, fallbackReason string) {
	a := regionalMeterAttemptFrom(ctx)
	if s != nil && s.cfg.IsSecondary() {
		return true, "regional_cache_billing_unsupported"
	}
	if a == nil {
		if s != nil && (s.regionalMetering != nil || s.cfg != nil && (s.cfg.Runtime.RegionalAuthFile != "" || s.cfg.Runtime.RegionalFundsFile != "" || s.cfg.Runtime.RegionalSchedulerFile != "" || s.cfg.Runtime.RegionalConcurrencyFile != "")) {
			return true, "regional_meter_context_missing"
		}
		return false, ""
	}
	if s == nil {
		return true, "regional_meter_context_missing"
	}
	preparer, ok := a.ledger.(ledger.CacheBillingPreparer)
	if !ok || a.reservation.LeaseID != "" || a.reservation.CachePolicy == nil || !preparer.SupportsCacheBilling(ledger.CacheBillingEventVersion) {
		return true, "regional_cache_billing_unsupported"
	}
	if d == nil || !d.Applied {
		return true, ""
	}
	a.billingMu.Lock()
	defer a.billingMu.Unlock()
	proof := a.finalUsage.Load()
	if !a.sent.Load() || proof == nil || !proof.cacheEligible || a.terminalConflict.Load() ||
		proof.usage != raw || d.Upstream != raw || !cacheBillingTextResult(result, raw) ||
		result.Usage != raw || !a.boundedResult(result, raw) ||
		result.UpstreamResponseModel != "" && result.UpstreamResponseModel != a.price.Model ||
		result.UpstreamResponseServiceTier != "" && result.UpstreamResponseServiceTier != "default" {
		return true, "regional_terminal_evidence_mismatch"
	}
	if d.AccountID != a.reservation.AccountID || d.SimulatedCacheReadTokens == nil || d.FallbackReason != "" ||
		raw.CacheCreation5mTokens != 0 || raw.CacheCreation1hTokens != 0 || raw.cacheCreationInputTokensPresent {
		return true, "regional_cache_decision_invalid"
	}
	effective := raw
	effective.CacheReadInputTokens = d.Effective.CacheReadInputTokens
	if effective != d.Effective {
		return true, "regional_cache_decision_invalid"
	}
	e, err := a.rawEvent(raw)
	if err != nil {
		return true, "regional_usage_outside_bounds"
	}
	e.Usage.SchemaVersion = ledger.CacheBillingEventVersion
	e.PricingVersion = ledger.CachePricingVersion(a.reservation.PricingVersion)
	e.CacheBilling = &ledger.CacheBilling{
		CachePolicy:    ledger.CachePolicy{EventVersion: ledger.CacheBillingEventVersion, Version: d.Version, Policy: d.Policy, ChannelID: d.ChannelID, ChannelRevision: d.ChannelRevision, Algorithm: d.Algorithm},
		CacheReadKnown: raw.CacheReadKnown, SimulatedCacheReadTokens: int64(*d.SimulatedCacheReadTokens),
		EffectiveCacheReadTokens: int64(effective.CacheReadInputTokens), CacheCreation30mTokens: int64(raw.CacheCreation30mInputTokens), CacheCreation12hTokens: int64(raw.CacheCreation12hInputTokens),
	}
	if e.CacheBilling.CachePolicy != *a.reservation.CachePolicy {
		return true, "regional_cache_policy_mismatch"
	}
	upstream, customer, err := e.CacheCharges(a.price)
	if err != nil || upstream > a.reservation.Maximum || customer > upstream {
		return true, "regional_cache_quote_invalid"
	}
	e.CacheBilling.UpstreamCharge, e.Usage.Charge = upstream, customer
	if a.prepared != nil {
		if *a.prepared.CacheBilling != *e.CacheBilling {
			return true, "regional_cache_decision_conflict"
		}
	} else {
		if a.unconfirmed != nil || a.finalEvent != nil {
			return true, "regional_cache_prepare_unconfirmed"
		}
		deadline, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := preparer.PrepareCacheBilling(deadline, e); err != nil {
			// A lost prepare ACK cannot charge a discount. Keep its exact ID
			// and contents so finish can explicitly settle the raw quote.
			a.unconfirmed = &e
			return true, "regional_cache_prepare_unconfirmed"
		}
		a.prepared = &e
	}
	basis := float64(upstream) / 1e9
	d.UpstreamBaseCost = &basis
	frozen := *d
	simulated := *d.SimulatedCacheReadTokens
	frozen.SimulatedCacheReadTokens = &simulated
	frozenBasis := basis
	frozen.UpstreamBaseCost = &frozenBasis
	a.decision = &frozen
	return true, ""
}

func (a *regionalMeterAttempt) boundedResult(r *OpenAIForwardResult, u OpenAIUsage) bool {
	return r.ImageCount == 0 && r.VideoCount == 0 && u.ImageInputTokens == 0 && u.ImageOutputTokens == 0 && int64(u.OutputTokens) <= a.output &&
		!r.UpstreamResponseModelConflict && (r.UpstreamModel == "" || r.UpstreamModel == a.price.Model) &&
		(r.ServiceTier == nil || *r.ServiceTier == "" || *r.ServiceTier == "default")
}

func (a *regionalMeterAttempt) rawEvent(u OpenAIUsage) (ledger.Event, error) {
	input := int64(u.InputTokens) - int64(u.CacheCreationInputTokens) - int64(u.CacheReadInputTokens)
	charge, err := a.price.Charge(input, int64(u.OutputTokens), int64(u.CacheCreationInputTokens), int64(u.CacheReadInputTokens))
	if err != nil {
		return ledger.Event{}, err
	}
	r := a.reservation
	completed := time.Now().UTC()
	if completed.Before(r.AdmittedAt) {
		completed = r.AdmittedAt
	}
	return ledger.Event{
		Usage: regional.UsageEvent{SchemaVersion: regional.SchemaVersion, EventID: r.RequestID, LeaseID: r.LeaseID, RegionID: r.RegionID, UserID: r.UserID, APIKeyID: r.APIKeyID, AccountID: r.AccountID, AdmittedAt: r.AdmittedAt, CompletedAt: completed, Charge: charge},
		Model: r.Model, PricingVersion: r.PricingVersion, PayloadSHA256: r.PayloadSHA256, InputTokens: input, OutputTokens: int64(u.OutputTokens), CacheCreationTokens: int64(u.CacheCreationInputTokens), CacheReadTokens: int64(u.CacheReadInputTokens),
	}, nil
}

func (a *regionalMeterAttempt) finish(ctx context.Context, result *OpenAIForwardResult, forwardErr error) error {
	a.billingMu.Lock()
	defer a.billingMu.Unlock()
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if a.prepared != nil {
		// Even a disconnect after projection uses the exact quote that was
		// durably accepted against raw terminal evidence before projection.
		err := a.ledger.Complete(settle, *a.prepared)
		if result != nil {
			result.CacheBilling = a.decision
			if result.Usage != a.decision.Upstream || a.terminalConflict.Load() {
				return errors.Join(err, errors.New("regional result differs from the prepared terminal proof"))
			}
		}
		return err
	}
	proof := a.finalUsage.Load()
	if forwardErr != nil || result == nil || result.UsageUnavailable || proof == nil {
		return errors.New("regional final usage unavailable; hold retained")
	}
	if a.terminalConflict.Load() || result.CacheBilling != nil && result.CacheBilling.Applied {
		return errors.New("regional terminal decision has no matching evidence")
	}
	measured := proof.usage
	// Preserve v1's compatibility for adapters which do not carry presence
	// flags. Currency is always calculated from the measured counters.
	measured.CacheReadKnown = result.Usage.CacheReadKnown
	measured.cacheReadMediaObserved = result.Usage.cacheReadMediaObserved
	if result.Usage != measured || !a.boundedResult(result, measured) {
		return errors.New("regional usage differs from bounded terminal evidence")
	}
	if a.finalEvent == nil {
		event, err := a.rawEvent(proof.usage)
		if err != nil {
			return err
		}
		a.finalEvent = &event
	}
	if a.unconfirmed != nil {
		preparer, ok := a.ledger.(ledger.CacheBillingPreparer)
		if !ok {
			return errors.New("regional ledger cannot complete cache billing after prepare error")
		}
		return preparer.CompleteRawAfterPrepareError(settle, *a.finalEvent, *a.unconfirmed)
	}
	return a.ledger.Complete(settle, *a.finalEvent)
}
