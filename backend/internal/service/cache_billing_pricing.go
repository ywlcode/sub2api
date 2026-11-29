package service

import (
	"context"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// Keep only settlement evidence. Request bodies, credentials, the Gin context and
// price resolvers must not outlive the synchronous quote.
type cacheBillingQuote struct {
	upstream  *openAIUsageSettlement
	effective *openAIUsageSettlement

	accountID     int64
	key           APIKey
	subscription  *UserSubscription
	fields        ChannelUsageFields
	pricingAt     time.Time
	quotaPlatform string

	model           string
	upstreamModel   string
	responseModel   string
	serviceTier     *string
	reasoningEffort *string
	requestedEffort *string
	tierResolution  ServiceTierBillingResolution
}

var errCacheBillingTariff = errors.New("cache billing: unsupported token tariff")

const cacheBillingLookupLimit = 5 * time.Second

// Price resolution can touch database-backed credentials and model pricing.
// Let bounded background work finish warming shared caches without making the
// response wait past its decision budget.
func awaitCacheBillingWork(ctx context.Context, limit time.Duration, work func(context.Context)) string {
	if ctx.Err() != nil {
		return cacheBillingTimeoutReason
	}
	done := make(chan bool, 1)
	go func() {
		workCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
		defer cancel()
		defer func() {
			if recover() != nil {
				done <- false
			}
		}()
		work(workCtx)
		done <- true
	}()
	select {
	case ok := <-done:
		if !ok {
			return "billing_internal_error"
		}
		return ""
	case <-ctx.Done():
		return cacheBillingTimeoutReason
	}
}

func validCacheBillingAmount(v float64) bool {
	return v >= 0 && !math.IsInf(v, 0)
}

// A plausible aggregate from one of two contradictory receipts is not a
// measured upstream sample. The ordinary adapter still owns its raw result.
func cacheBillingReceiptUnambiguous(reason string) bool {
	if strings.HasPrefix(reason, "conflicting_") {
		return false
	}
	switch reason {
	case "upstream_cache_unknown", "invalid_upstream_usage", "ambiguous_chat_usage_sequence", "additional_upstream_usage",
		"missing_terminal_usage", "missing_cumulative_message_usage", "nonterminal_client_usage", "nonterminal_chat_usage":
		return false
	}
	return true
}

func provenCacheBillingRaw(d *CacheBillingDecision, observed OpenAIUsage) bool {
	raw := d.Upstream
	return cacheBillingReceiptUnambiguous(d.FallbackReason) && raw.CacheReadKnown && validCacheBillingBuckets(raw) && validCacheBillingBuckets(observed) &&
		raw.InputTokens == observed.InputTokens && raw.billingUsageTokens() == observed.billingUsageTokens()
}

func certifiedCacheTokenCost(cost *CostBreakdown) bool {
	if cost == nil || cost.missingTokenRates || !cost.cacheReadAtMostInput || cost.BillingMode != "" && cost.BillingMode != string(BillingModeToken) {
		return false
	}
	for _, v := range [...]float64{cost.InputCost, cost.OutputCost, cost.CacheReadCost, cost.CacheCreationCost,
		cost.TotalCost, cost.ActualCost} {
		if !validCacheBillingAmount(v) {
			return false
		}
	}
	return true
}

// Numeric price cards historically use zero for both free and absent. Keep
// the distinction for a quote without changing ordinary monetary arithmetic.
type cacheBillingZeroRates struct{ input, output, read, write, write1h bool }

func explicitZeroRate(price *float64) bool { return price != nil && *price == 0 }

func (p *ModelPricing) cacheBillingRatesKnown(t UsageTokens, input, output, read, write float64) bool {
	known := func(n int, price float64, free bool) bool {
		return n == 0 || validCacheBillingAmount(price) && (price > 0 || free)
	}
	z := p.zeroTokenRates
	z.write = z.write || p.CacheCreationPriceExplicit
	if !known(t.InputTokens, input, z.input) || !known(t.OutputTokens, output, z.output) || !known(t.CacheReadTokens, read, z.read) {
		return false
	}
	if t.CacheCreationTokens == 0 {
		return true
	}
	if a, b := t.CacheCreation30mTokens, t.CacheCreation12hTokens; a >= 0 && b >= 0 && a <= t.CacheCreationTokens && b == t.CacheCreationTokens-a {
		if p.CacheCreation12hPricePerToken != nil {
			return known(a, write, z.write) && known(b, *p.CacheCreation12hPricePerToken, true)
		}
	} else if p.SupportsCacheBreakdown && (p.CacheCreation5mPrice > 0 || p.CacheCreation1hPrice > 0) {
		a, b := allocateCacheCreationBillingTokens(t)
		return known(a, p.CacheCreation5mPrice, z.write) && known(b, p.CacheCreation1hPrice, z.write1h)
	}
	return known(t.CacheCreationTokens, write, z.write)
}

// One calculation may use a fallback model, a response model and the Standard
// card for Free Fast. Bind every candidate once, including missing candidates,
// so both bucket sets see exactly the same cards even during a price refresh.
type cacheBillingPriceBookKey struct{}
type cacheBillingPriceBook map[string]cacheBillingModelPrice
type cacheBillingModelPrice struct {
	resolved *ResolvedPricing
	direct   *ModelPricing
	err      error
}

func (b cacheBillingPriceBook) get(ctx context.Context, s *OpenAIGatewayService, key *APIKey, model string, at time.Time) cacheBillingModelPrice {
	if price, ok := b[model]; ok {
		return price
	}
	var price cacheBillingModelPrice
	if s.resolver != nil && key.Group != nil {
		price.resolved = s.resolver.Resolve(ctx, PricingInput{Model: model, Group: key.Group, GroupID: key.GroupID})
	} else {
		price.direct, price.err = s.billingService.getModelPricingAt(model, at)
	}
	b[model] = price
	return price
}

func (s *OpenAIGatewayService) freezeCacheBillingQuote(ctx context.Context, c *gin.Context, account *Account, result *OpenAIForwardResult, d *CacheBillingDecision) string {
	if d == nil {
		return "missing_cache_decision"
	}
	if q := d.quote; q != nil {
		if !d.Applied || account == nil || account.ID != q.accountID || result == nil || !q.matchesUsage(result.Usage, d) {
			return "frozen_quote_mismatch"
		}
		return ""
	}
	if s == nil || s.billingService == nil || ctx == nil || s.cfg.IsSecondary() || s.regionalMetering != nil ||
		account == nil || account.ID <= 0 || account.Platform != PlatformOpenAI || result == nil || result.RegionalMetered {
		return "pricing_unavailable"
	}
	binding, ok := cacheBillingPricingFromContext(ctx)
	key := binding.APIKey
	if !ok || key == nil || key.ID <= 0 || binding.PricingAt.IsZero() || strings.TrimSpace(binding.OriginalModel) == "" ||
		strings.TrimSpace(result.Model) == "" || binding.HeaderTimeoutRetries < 0 ||
		(binding.ChannelMappingApplied && strings.TrimSpace(binding.ChannelMappedModel) == "") ||
		(key.GroupID == nil) != (key.Group == nil) || key.GroupID != nil && (*key.GroupID <= 0 || key.Group.ID != *key.GroupID) {
		return "missing_pricing_context"
	}
	if s.resolver == nil && key.Group != nil && (len(key.Group.ModelPricing) > 0 || s.channelService != nil) {
		return "group_pricing_unavailable"
	}
	userID := key.UserID
	if key.User != nil {
		if userID > 0 && userID != key.User.ID {
			return "pricing_identity_mismatch"
		}
		userID = key.User.ID
	}
	if userID <= 0 || d.AccountID != 0 && d.AccountID != account.ID {
		return "pricing_identity_mismatch"
	}
	if sub := binding.Subscription; sub != nil && (sub.ID <= 0 || sub.UserID != 0 && sub.UserID != userID ||
		sub.GroupID != 0 && (key.GroupID == nil || sub.GroupID != *key.GroupID)) {
		return "pricing_identity_mismatch"
	}
	if result.UpstreamEndpoint == "/basispoints/api/responses" || GetActualOpenAIUpstreamEndpoint(c) == "/basispoints/api/responses" {
		return "bps_billing"
	}
	if IsForceCacheBilling(ctx) || GetOpsCyberPolicy(c) != nil || !cacheBillingTextResult(result, result.Usage) || !cacheBillingTextResult(result, d.Upstream) {
		return "ineligible_result"
	}
	raw, effective := d.Upstream, d.Effective
	// A protocol adapter can have stronger evidence of an explicit zero than
	// the protection sampler. Compare billed counters independently of that bit.
	if !d.Applied || !provenCacheBillingRaw(d, result.Usage) || !validCacheBillingBuckets(effective) ||
		effective.CacheReadInputTokens <= raw.CacheReadInputTokens {
		return "invalid_upstream_usage"
	}
	comparison := effective
	comparison.CacheReadInputTokens = raw.CacheReadInputTokens
	if comparison != raw {
		return "invalid_effective_usage"
	}

	if account.IsShadow() && s.accountRepo == nil {
		return "credential_pricing_unavailable"
	}
	wire := *result
	wire.HeaderTimeoutRetries = binding.HeaderTimeoutRetries
	var quote *cacheBillingQuote
	var quoteReason string
	if reason := awaitCacheBillingWork(ctx, cacheBillingLookupLimit, func(workCtx context.Context) {
		quote, quoteReason = s.lookupCacheBillingQuote(workCtx, binding, key, userID, account, &wire, raw, effective)
	}); reason != "" {
		return reason
	}
	if quoteReason != "" {
		return quoteReason
	}
	d.quote = quote
	base := quote.upstream.cost.TotalCost
	d.UpstreamBaseCost = &base
	return ""
}

func (s *OpenAIGatewayService) lookupCacheBillingQuote(ctx context.Context, binding CacheBillingRequestPricing, key *APIKey, userID int64,
	account *Account, wire *OpenAIForwardResult, raw, effective OpenAIUsage) (*cacheBillingQuote, string) {
	credential, err := resolveCredentialAccount(ctx, s.accountRepo, account)
	if err != nil {
		return nil, "credential_pricing_unavailable"
	}
	tier := ApplyOpenAIServiceTierBillingResolution(credential, wire)
	input := &OpenAIRecordUsageInput{Result: wire, APIKey: key, User: &User{ID: userID}, Account: account,
		Subscription: binding.Subscription, PricingAt: binding.PricingAt, ChannelUsageFields: binding.ChannelUsageFields}
	ctx = context.WithValue(ctx, cacheBillingPriceBookKey{}, make(cacheBillingPriceBook))
	p := s.newOpenAIUsagePricer(ctx, input, credential)
	up, err := p.quote(raw, true)
	if err != nil {
		return nil, cacheBillingQuoteFailure(err)
	}
	eff, err := p.quote(effective, true)
	if err != nil {
		return nil, cacheBillingQuoteFailure(err)
	}
	if !certifiedCacheTokenCost(up.cost) || !certifiedCacheTokenCost(eff.cost) ||
		!validCacheBillingAmount(eff.rateMultiplier) || !validCacheBillingAmount(eff.accountRateMultiplier) ||
		!validCacheBillingAmount(up.cost.TotalCost*eff.accountRateMultiplier) {
		return nil, "invalid_cache_quote"
	}
	if eff.cost.ActualCost > up.cost.ActualCost || eff.cost.TotalCost > up.cost.TotalCost {
		return nil, "cache_quote_increased"
	}
	// Normalized creation is the aggregate exposed in the usage row even if
	// a legacy upstream supplied only the 5m/1h counters.
	eff.usage.CacheCreationInputTokens = effective.billingUsageTokens().CacheCreationTokens
	eff.accountStatsCost = p.accountStatsCost(raw.billingUsageTokens(), up, true)
	up.accountStatsCost = eff.accountStatsCost
	q := &cacheBillingQuote{
		upstream: up, effective: eff, accountID: account.ID,
		key:    APIKey{ID: key.ID, UserID: userID, Quota: key.Quota, RateLimit5h: key.RateLimit5h, RateLimit1d: key.RateLimit1d, RateLimit7d: key.RateLimit7d},
		fields: binding.ChannelUsageFields, pricingAt: binding.PricingAt, quotaPlatform: QuotaPlatform(ctx, key),
		model: wire.Model, upstreamModel: wire.UpstreamModel, responseModel: wire.UpstreamResponseModel,
		serviceTier: cloneGroupValuePointer(wire.ServiceTier), tierResolution: tier,
		reasoningEffort: cloneGroupValuePointer(wire.ReasoningEffort), requestedEffort: cloneGroupValuePointer(wire.RequestedReasoningEffort),
	}
	if key.Group != nil {
		q.key.Group = &Group{ID: key.Group.ID, Platform: key.Group.Platform, SubscriptionType: key.Group.SubscriptionType}
		q.key.GroupID = &q.key.Group.ID
	}
	if sub := binding.Subscription; sub != nil {
		q.subscription = &UserSubscription{ID: sub.ID}
	}
	mapping := ChannelMappingResult{Mapped: q.fields.ChannelMappingApplied, MappedModel: q.fields.ChannelMappedModel}
	if q.fields.ModelMappingChain == "" || q.fields.ModelMappingChain == mapping.BuildModelMappingChain(q.fields.OriginalModel, "") {
		q.fields.ModelMappingChain = mapping.BuildModelMappingChain(q.fields.OriginalModel, wire.UpstreamModel)
	}
	return q, ""
}

func (q *cacheBillingQuote) matchesUsage(raw OpenAIUsage, d *CacheBillingDecision) bool {
	if q == nil || q.upstream == nil || q.effective == nil || d == nil || d.UpstreamBaseCost == nil ||
		*d.UpstreamBaseCost != q.upstream.cost.TotalCost || d.AccountID != 0 && q.accountID != d.AccountID ||
		!provenCacheBillingRaw(d, raw) || q.upstream.usage.billingUsageTokens() != d.Upstream.billingUsageTokens() {
		return false
	}
	return q.selected(d).usage.billingUsageTokens() == d.Effective.billingUsageTokens()
}

func (q *cacheBillingQuote) selected(d *CacheBillingDecision) *openAIUsageSettlement {
	if d.Applied {
		return q.effective
	}
	return q.upstream
}

func cacheBillingQuoteFailure(err error) string {
	if errors.Is(err, errCacheBillingTariff) {
		return "unsupported_cache_tariff"
	}
	return "pricing_unavailable"
}

// Once the client can see the effective buckets, a missing or mismatched quote
// is a settlement error. Repricing here could silently debit a different amount.
func (q *cacheBillingQuote) forSettlement(input *OpenAIRecordUsageInput, d *CacheBillingDecision) (*openAIUsageSettlement, *OpenAIRecordUsageInput, error) {
	if !q.matchesUsage(input.Result.Usage, d) || input.User == nil || input.User.ID != q.key.UserID ||
		input.Account == nil || input.Account.ID != q.accountID || input.APIKey == nil || input.APIKey.ID != q.key.ID {
		return nil, nil, errors.New("cache billing: settlement does not match the quoted request")
	}
	record := *input
	key := q.key
	key.Key = input.APIKey.Key // used only for the existing post-charge cache invalidation.
	record.APIKey, record.Subscription = &key, q.subscription
	record.ChannelUsageFields, record.PricingAt = q.fields, q.pricingAt
	if q.quotaPlatform != "" {
		record.QuotaPlatform = q.quotaPlatform
	}
	result := *input.Result
	result.Model, result.UpstreamModel, result.UpstreamResponseModel = q.model, q.upstreamModel, q.responseModel
	result.ServiceTier, result.ReasoningEffort = q.serviceTier, q.reasoningEffort
	if q.requestedEffort != nil {
		result.RequestedReasoningEffort = q.requestedEffort
	}
	record.Result = &result
	logServiceTierBillingDowngrade("service.openai_gateway", input.Account, result.RequestID, q.tierResolution)
	return q.selected(d), &record, nil
}
