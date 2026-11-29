package service

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"time"
)

// Usage remains the provider receipt. Only this decision can reclassify billed
// input, and the same decision is shared by the client writer and settlement.
type CacheBillingDecision struct {
	Version                  int         `json:"version"`
	Policy                   string      `json:"policy"`
	ChannelID                int64       `json:"channel_id"`
	ChannelRevision          int64       `json:"channel_revision"`
	AccountID                int64       `json:"account_id,omitempty"`
	Algorithm                string      `json:"algorithm"`
	Upstream, Effective      OpenAIUsage `json:"-"`
	SimulatedCacheReadTokens *int        `json:"simulated_cache_read_tokens"`
	Applied                  bool        `json:"applied"`
	FallbackReason           string      `json:"fallback_reason,omitempty"`
	UpstreamBaseCost         *float64    `json:"upstream_base_cost"`
	quote                    *cacheBillingQuote
	prepared                 *preparedCacheBilling
}

// OpenAIUsage is a protocol type: its normal JSON intentionally omits evidence
// bits. Give persisted billing data its own versioned representation instead.
type cacheBillingBuckets struct {
	Total          int  `json:"total_input_tokens"`
	Read           *int `json:"cache_read_tokens"`
	ReadKnown      bool `json:"cache_read_known"`
	Create         int  `json:"cache_creation_tokens"`
	Output         int  `json:"output_tokens"`
	Create5        int  `json:"cache_creation_5m_tokens,omitempty"`
	Create1        int  `json:"cache_creation_1h_tokens,omitempty"`
	Create30       int  `json:"cache_creation_30m_tokens,omitempty"`
	Create12       int  `json:"cache_creation_12h_tokens,omitempty"`
	CreateReported bool `json:"cache_creation_reported,omitempty"`
	ImageInput     int  `json:"image_input_tokens,omitempty"`
	ImageRead      int  `json:"image_cache_read_tokens,omitempty"`
	ImageOutput    int  `json:"image_output_tokens,omitempty"`
	MediaObserved  bool `json:"media_observed,omitempty"`
}

func snapshotBuckets(u OpenAIUsage) cacheBillingBuckets {
	b := cacheBillingBuckets{Total: u.InputTokens, ReadKnown: u.CacheReadKnown,
		Create: u.billingUsageTokens().CacheCreationTokens, Output: u.OutputTokens,
		Create5: u.CacheCreation5mTokens, Create1: u.CacheCreation1hTokens, Create30: u.CacheCreation30mInputTokens, Create12: u.CacheCreation12hInputTokens,
		CreateReported: u.cacheCreationInputTokensPresent, ImageInput: u.ImageInputTokens, ImageRead: u.ImageCacheReadTokens, ImageOutput: u.ImageOutputTokens, MediaObserved: u.cacheReadMediaObserved}
	if u.CacheReadKnown {
		n := u.CacheReadInputTokens
		b.Read = &n
	}
	return b
}

func (b cacheBillingBuckets) usage() (OpenAIUsage, error) {
	u := OpenAIUsage{InputTokens: b.Total, OutputTokens: b.Output, CacheCreationInputTokens: b.Create, CacheCreation5mTokens: b.Create5, CacheCreation1hTokens: b.Create1,
		CacheCreation30mInputTokens: b.Create30, CacheCreation12hInputTokens: b.Create12, cacheCreationInputTokensPresent: b.CreateReported,
		ImageInputTokens: b.ImageInput, ImageCacheReadTokens: b.ImageRead, ImageOutputTokens: b.ImageOutput, cacheReadMediaObserved: b.MediaObserved}
	if b.ReadKnown != (b.Read != nil) {
		return u, errors.New("cache billing: inconsistent cache-read presence")
	}
	if b.Read != nil {
		u.CacheReadKnown, u.CacheReadInputTokens = true, *b.Read
	}
	return u, nil
}

type cacheBillingDecisionFields CacheBillingDecision
type cacheBillingEnvelope struct {
	*cacheBillingDecisionFields
	Upstream  *cacheBillingBuckets `json:"upstream"`
	Effective *cacheBillingBuckets `json:"effective"`
}

func (d CacheBillingDecision) MarshalJSON() ([]byte, error) {
	u, e := snapshotBuckets(d.Upstream), snapshotBuckets(d.Effective)
	return json.Marshal(cacheBillingEnvelope{(*cacheBillingDecisionFields)(&d), &u, &e})
}

func (d *CacheBillingDecision) UnmarshalJSON(b []byte) error {
	var next CacheBillingDecision
	wire := cacheBillingEnvelope{cacheBillingDecisionFields: (*cacheBillingDecisionFields)(&next)}
	if err := json.Unmarshal(b, &wire); err != nil {
		return err
	}
	if next.Version != 1 || next.Policy != PromptCacheBillingModeMaxCache || wire.Upstream == nil || wire.Effective == nil {
		return errors.New("cache billing: unsupported or incomplete snapshot")
	}
	var err error
	if next.Upstream, err = wire.Upstream.usage(); err != nil {
		return err
	}
	if next.Effective, err = wire.Effective.usage(); err != nil {
		return err
	}
	if err := next.validateSnapshot(); err != nil {
		return err
	}
	*d = next
	return nil
}

func (d *CacheBillingDecision) validateSnapshot() error {
	if d.UpstreamBaseCost != nil && (math.IsNaN(*d.UpstreamBaseCost) || math.IsInf(*d.UpstreamBaseCost, 0) || *d.UpstreamBaseCost < 0) {
		return errors.New("cache billing: invalid upstream cost")
	}
	u, e := snapshotBuckets(d.Upstream), snapshotBuckets(d.Effective)
	read0, read1 := d.Upstream.CacheReadInputTokens, d.Effective.CacheReadInputTokens
	u.Read, e.Read = nil, nil
	if u != e || d.SimulatedCacheReadTokens != nil && *d.SimulatedCacheReadTokens < 0 {
		return errors.New("cache billing: inconsistent usage buckets")
	}
	if !d.Applied {
		if read1 != read0 {
			return errors.New("cache billing: changed usage without discount")
		}
		return nil
	}
	if d.FallbackReason != "" || d.ChannelID <= 0 || d.ChannelRevision <= 0 || d.SimulatedCacheReadTokens == nil || !d.Upstream.CacheReadKnown || !validCacheBillingBuckets(d.Upstream) || *d.SimulatedCacheReadTokens > d.Upstream.InputTokens || read1 <= read0 || read1 != min(*d.SimulatedCacheReadTokens, d.Upstream.InputTokens-u.Create) {
		return errors.New("cache billing: invalid discount")
	}
	return nil
}

type CacheBillingRequestPricing struct {
	APIKey       *APIKey
	Subscription *UserSubscription
	ChannelUsageFields
	PricingAt            time.Time
	HeaderTimeoutRetries int
	// Called only for an otherwise payable discount, while the handler is live.
	RecordMetadata func(*OpenAIForwardResult) OpenAIRecordUsageInput
}
type cacheBillingPricingKey struct{}

func WithCacheBillingPricing(ctx context.Context, p CacheBillingRequestPricing) context.Context {
	return context.WithValue(ctx, cacheBillingPricingKey{}, p)
}
func cacheBillingPricingFromContext(ctx context.Context) (CacheBillingRequestPricing, bool) {
	p, ok := ctx.Value(cacheBillingPricingKey{}).(CacheBillingRequestPricing)
	return p, ok
}

type cacheBillingAttempt struct {
	mu       sync.Mutex
	service  *OpenAIGatewayService
	revision int64
	disabled string
	decision *CacheBillingDecision
	deciding chan struct{}
	price    func(context.Context, *OpenAIForwardResult, *CacheBillingDecision) string
}

const (
	cacheBillingDecisionBudget = 500 * time.Millisecond
	cacheBillingTimeoutReason  = "billing_stage_timeout"
)

// awaitLocked waits without holding the attempt mutex, so a slow price lookup
// or durable write cannot block response cleanup and fallback bookkeeping.
func (b *cacheBillingAttempt) awaitLocked() {
	for b.deciding != nil {
		done := b.deciding
		b.mu.Unlock()
		<-done
		b.mu.Lock()
	}
}

func cacheBillingAttemptFromContext(ctx context.Context) *promptCacheShadowAttempt {
	if ctx == nil {
		return nil
	}
	a, _ := ctx.Value(promptCacheShadowContextKey{}).(*promptCacheShadowAttempt)
	if a == nil || a.billing == nil {
		return nil
	}
	return a
}

func disableCacheBilling(ctx context.Context, reason string) {
	if a := cacheBillingAttemptFromContext(ctx); a != nil {
		b := a.billing
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.decision == nil && b.deciding == nil && b.disabled == "" {
			b.disabled = reason
		}
	}
}

func attachCacheBilling(ctx context.Context, r *OpenAIForwardResult) {
	if a := cacheBillingAttemptFromContext(ctx); a != nil {
		a.attachBilling(r)
	}
}
func (a *promptCacheShadowAttempt) attachBilling(r *OpenAIForwardResult) {
	if r == nil || a == nil || a.billing == nil {
		return
	}
	b := a.billing
	b.mu.Lock()
	defer b.mu.Unlock()
	b.awaitLocked()
	if b.decision == nil {
		reason := b.disabled
		if reason == "" {
			reason = "client_usage_not_projected"
		}
		b.decision = a.rawBillingDecision(r.Usage, reason)
	}
	r.CacheBilling = b.decision
}

func (a *promptCacheShadowAttempt) rawBillingDecision(raw OpenAIUsage, reason string) *CacheBillingDecision {
	a.mu.Lock()
	raw.CacheReadKnown = raw.CacheReadKnown || a.nativeCacheKnown && a.nativeCacheTokens == raw.CacheReadInputTokens
	a.mu.Unlock()
	return &CacheBillingDecision{Version: 1, Policy: PromptCacheBillingModeMaxCache, ChannelID: a.upstreamChannelID, ChannelRevision: a.billing.revision, AccountID: a.scope.AccountID, Algorithm: promptCacheShadowSimulationAlgorithm,
		Upstream: raw, Effective: raw, FallbackReason: reason}
}

func validCacheBillingBuckets(u OpenAIUsage) bool {
	t, r, w := u.InputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens
	if t <= 0 || r < 0 || r > t || w < 0 || w > t-r || u.OutputTokens < 0 {
		return false
	}
	for _, p := range [][2]int{{u.CacheCreation5mTokens, u.CacheCreation1hTokens}, {u.CacheCreation30mInputTokens, u.CacheCreation12hInputTokens}} {
		if p[0] < 0 || p[1] < 0 || p[0] > t-r || p[1] > t-r-p[0] {
			return false
		}
		sum := p[0] + p[1]
		if (u.cacheCreationInputTokensPresent || w > 0) && sum > w {
			return false
		}
	}
	// The 30m/12h tariff splits the aggregate only when all writes are
	// accounted for. A partial split cannot certify either quote.
	split := u.CacheCreation30mInputTokens + u.CacheCreation12hInputTokens
	return split == 0 || split == w
}

// OpenAI prompt-cache reads start at 1024 tokens, grow in 128-token
// increments, and never include the final input token. Keep simulated billing
// hits inside those provider-visible boundaries even when the local tokenizer
// predicts an exact full-prefix match.
func openAICacheReadPrediction(tokens, inputTokens, maxReadTokens int) int {
	if tokens <= 0 || inputTokens <= 0 || maxReadTokens < 1024 {
		return 0
	}
	limit := min(tokens, min(maxReadTokens, inputTokens-1))
	if limit < 1024 {
		return 0
	}
	return 1024 + (limit-1024)/128*128
}

func cacheBillingTextResult(r *OpenAIForwardResult, u OpenAIUsage) bool {
	return r != nil && !r.UsageUnavailable && !r.ClientDisconnect && !r.ObservedUsageOnError && r.SucceededForScheduling() && !r.UpstreamResponseModelConflict &&
		!r.ImageEndpoint && r.ImageCount == 0 && r.VideoCount == 0 && r.AudioUsage == nil && r.WebSearchCalls == 0 && r.SearchCount == 0 && r.MiniMaxH3BaseCost == nil &&
		!u.cacheReadMediaObserved && u.ImageInputTokens == 0 && u.ImageOutputTokens == 0 && u.ImageCacheReadTokens == 0 && u.NativeToolUsage == nil
}

// Called only at a verified client usage boundary. A late prediction never
// delays the response or replaces the basis already shown to this client.
func decideCacheBilling(ctx context.Context, raw OpenAIUsage, result *OpenAIForwardResult) *CacheBillingDecision {
	a := cacheBillingAttemptFromContext(ctx)
	if a == nil || result == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	b := a.billing
	b.mu.Lock()
	b.awaitLocked()
	if b.decision != nil {
		d := b.decision
		b.mu.Unlock()
		result.CacheBilling = d
		return d
	}
	d := a.rawBillingDecision(raw, b.disabled)
	if d.FallbackReason == "" {
		switch {
		case !cacheBillingTextResult(result, raw):
			d.FallbackReason = "ineligible_result"
		case !validCacheBillingBuckets(raw):
			d.FallbackReason = "invalid_upstream_usage"
		case !d.Upstream.CacheReadKnown:
			d.FallbackReason = "upstream_cache_unknown"
		default:
			p, reason := a.predictBilling(raw.InputTokens)
			if p != nil && reason == "" {
				predicted := openAICacheReadPrediction(*p, raw.InputTokens, raw.InputTokens-raw.billingUsageTokens().CacheCreationTokens)
				d.SimulatedCacheReadTokens = &predicted
				e := predicted
				if e > d.Upstream.CacheReadInputTokens {
					d.Effective.CacheReadInputTokens = e
					d.Applied = true
				}
			} else {
				d.SimulatedCacheReadTokens = p
				d.FallbackReason = reason
			}
		}
	}
	done := make(chan struct{})
	b.deciding = done
	b.mu.Unlock()
	final := (*CacheBillingDecision)(nil)
	defer func() {
		b.mu.Lock()
		if final != nil {
			b.decision = final
		}
		b.deciding = nil
		b.mu.Unlock()
		close(done)
	}()
	budget, cancel := context.WithTimeout(context.WithoutCancel(ctx), cacheBillingDecisionBudget)
	defer cancel()
	if handled, reason := regionalCacheBillingGate(budget, b.service, raw, result, d); handled {
		if reason != "" {
			d.FallbackReason, d.Applied, d.Effective = reason, false, d.Upstream
		}
	} else if d.Applied {
		if b.price == nil {
			d.FallbackReason, d.Applied, d.Effective = "billing_pricing_unavailable", false, d.Upstream
		} else if reason := b.price(budget, result, d); reason != "" {
			d.FallbackReason, d.Applied, d.Effective = reason, false, d.Upstream
		}
	}
	if errors.Is(budget.Err(), context.DeadlineExceeded) && !d.Applied {
		d.FallbackReason, d.Effective = cacheBillingTimeoutReason, d.Upstream
	}
	final, result.CacheBilling = d, d
	return d
}
