//go:build unit

package service

import (
	"context"
	"encoding/json"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/promptcache"
	"github.com/Wei-Shaw/sub2api/internal/site"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func configureTestMaxChannel(t *testing.T) (*OpenAIGatewayService, *Account, *gin.Context, *[]map[string]any) {
	t.Helper()
	s, account, c, events := shadowTestService(t)
	k := getAPIKeyFromContext(c)
	k.UserID = 123
	k.User = &User{ID: k.UserID}
	s.channelService = NewChannelService(&shadowChannelPolicyTestRepository{accounts: []UpstreamChannelPromptCacheShadowAccount{
		{AccountID: account.ID, ChannelID: 12, Revision: 9, Mode: PromptCacheBillingModeMaxCache},
	}}, nil, nil, nil, nil)
	s.channelService.refreshPromptCacheShadowChannels(context.Background())
	return s, account, c, events
}

func TestCacheBillingRealLookupAndRawReceipt(t *testing.T) {
	s, acct, c, events := configureTestMaxChannel(t)
	s.cfg.Gateway.PromptCacheShadow.Enabled = false
	body := shadowTestBody()
	raw := OpenAIUsage{InputTokens: 10000, OutputTokens: 7, CacheReadKnown: true, CacheCreationInputTokens: 200, CacheCreation5mTokens: 200}
	samples := []int{0, 9728}
	for i, want := range samples {
		ctx, a := s.beginPromptCacheShadow(context.Background(), c, acct)
		require.NotNil(t, a)
		calls := 0
		a.billing.price = func(_ context.Context, r *OpenAIForwardResult, d *CacheBillingDecision) string { calls++; return "" }
		a.captureWire(body, "http", "upstream_wire", promptcache.ProtocolResponses, nil)
		a.lookupForTest(t)
		r := &OpenAIForwardResult{Usage: raw, UpstreamTerminalEvent: "json"}
		d := decideCacheBilling(ctx, raw, r)
		require.NotNil(t, d)
		require.Equal(t, i == 1, d.Applied)
		require.Equal(t, want, d.Effective.CacheReadInputTokens)
		require.Equal(t, raw, d.Upstream)
		require.Equal(t, 200, d.Effective.billingUsageTokens().CacheCreationTokens)
		require.Equal(t, raw.InputTokens, d.Effective.CacheReadInputTokens+d.Effective.billingUsageTokens().InputTokens+200)
		require.Same(t, d, decideCacheBilling(ctx, raw, r))
		a.finishForTest(t, r, nil)
		require.Same(t, d, r.CacheBilling)
		require.Equal(t, raw, r.Usage)
		require.Equal(t, i, calls)
	}
	require.Empty(t, *events)
}

func TestOpenAICacheReadPredictionUsesProviderBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		tokens, input, maxRead int
		want                   int
	}{
		{name: "below minimum", tokens: 1023, input: 10000, maxRead: 10000, want: 0},
		{name: "minimum", tokens: 1024, input: 5000, maxRead: 5000, want: 1024},
		{name: "round down", tokens: 1151, input: 5000, maxRead: 5000, want: 1024},
		{name: "next boundary", tokens: 1152, input: 5000, maxRead: 5000, want: 1152},
		{name: "exclude final input token", tokens: 5000, input: 1024, maxRead: 1024, want: 0},
		{name: "one token above minimum", tokens: 5000, input: 1025, maxRead: 1025, want: 1024},
		{name: "creation tokens reduce read ceiling", tokens: 5000, input: 5000, maxRead: 4000, want: 3968},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, openAICacheReadPrediction(tc.tokens, tc.input, tc.maxRead))
		})
	}
}

func TestCacheBillingPendingIsFinalWithoutWaiting(t *testing.T) {
	s, acct, c, _ := configureTestMaxChannel(t)
	ctx, a := s.beginPromptCacheShadow(context.Background(), c, acct)
	release, entered := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	a.capturePrepared("http", "upstream_wire", shadowWireScope{}, func() ([]byte, error) { close(entered); <-release; return shadowTestBody(), nil })
	awaitShadowSignal(t, entered)
	r := shadowTestResult()
	decided := make(chan struct{})
	go func() { decideCacheBilling(ctx, r.Usage, r); close(decided) }()
	awaitShadowSignal(t, decided)
	require.Equal(t, "prediction_pending", r.CacheBilling.FallbackReason)
	d := r.CacheBilling
	unblock()
	a.lookupForTest(t)
	disableCacheBilling(ctx, "too_late")
	require.Same(t, d, decideCacheBilling(ctx, r.Usage, r))
	a.finishForTest(t, r, nil)
}

func TestCacheBillingDecisionBudgetDoesNotHoldAttemptMutex(t *testing.T) {
	ctx, rec := cacheBillingWireTestContext(t, 2048)
	result := shadowTestResult()
	result.Usage.InputTokens = 5000
	result.Usage.CacheReadInputTokens = 3
	entered := make(chan struct{})
	rec.attempt.billing.price = func(ctx context.Context, _ *OpenAIForwardResult, _ *CacheBillingDecision) string {
		close(entered)
		<-ctx.Done()
		return cacheBillingTimeoutReason
	}
	decided := make(chan *CacheBillingDecision, 1)
	started := time.Now()
	go func() { decided <- decideCacheBilling(ctx, result.Usage, result) }()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("billing work did not start")
	}
	// Cleanup can still mark a concurrent attempt while pricing is blocked.
	disableCacheBilling(ctx, "late_cleanup")
	select {
	case d := <-decided:
		require.Less(t, time.Since(started), time.Second)
		require.Same(t, d, result.CacheBilling)
		require.Equal(t, cacheBillingTimeoutReason, d.FallbackReason)
		require.False(t, d.Applied)
		require.Equal(t, d.Upstream, d.Effective)
		require.Same(t, d, decideCacheBilling(ctx, result.Usage, result))
	case <-time.After(time.Second):
		t.Fatal("terminal decision exceeded its bounded wait")
	}
}

func TestCacheBillingHistoryRequiresCompleteTextUsage(t *testing.T) {
	for _, terminal := range []string{"json", "[DONE]", "message_stop", "chat.completion", "response.completed", "response.done"} {
		r := shadowTestResult()
		r.UpstreamTerminalEvent = terminal
		require.True(t, shadowReceiptFor(r, nil).complete, terminal)
		r.ClientDisconnect = true
		require.False(t, shadowReceiptFor(r, nil).complete, terminal)
	}
	s, acct, c, _ := configureTestMaxChannel(t)
	body := shadowTestBody()
	media := append(append([]byte{}, body[:len(body)-1]...), []byte(`,"modalities":["audio"]}`)...)
	ctx, a := s.beginPromptCacheShadow(context.Background(), c, acct)
	a.captureWire(media, "http", "upstream_wire", promptcache.ProtocolResponses, nil)
	require.Equal(t, "ineligible_request", a.lookupForTest(t).SkipReason)
	a.finishForTest(t, shadowTestResult(), nil)

	ctx, a = s.beginPromptCacheShadow(ctx, c, acct)
	a.captureWire(body, "http", "upstream_wire", promptcache.ProtocolResponses, nil)
	a.lookupForTest(t)
	r := shadowTestResult()
	r.Usage.CacheReadInputTokens = 0
	d := decideCacheBilling(ctx, r.Usage, r)
	require.False(t, d.Applied)
	require.NotNil(t, d.SimulatedCacheReadTokens)
	require.Zero(t, *d.SimulatedCacheReadTokens)
	a.finishForTest(t, r, nil)
}

func TestCacheBillingUnknownMeasuredZeroAndCreationRoundTrip(t *testing.T) {
	for _, known := range []bool{false, true} {
		u := OpenAIUsage{InputTokens: 400, OutputTokens: 2, CacheReadKnown: known, CacheCreation5mTokens: 7, CacheCreation1hTokens: 8}
		d := CacheBillingDecision{Version: 1, Policy: PromptCacheBillingModeMaxCache, ChannelID: 11, ChannelRevision: 1, AccountID: 2, Algorithm: promptCacheShadowSimulationAlgorithm, Upstream: u, Effective: u}
		b, err := json.Marshal(d)
		require.NoError(t, err)
		var fields struct {
			Upstream, Effective map[string]any
			UpstreamBaseCost    *float64 `json:"upstream_base_cost"`
		}
		require.NoError(t, json.Unmarshal(b, &fields))
		for _, side := range []map[string]any{fields.Upstream, fields.Effective} {
			require.Equal(t, known, side["cache_read_known"])
			require.EqualValues(t, 15, side["cache_creation_tokens"])
			require.Contains(t, side, "cache_read_tokens")
			if known {
				require.EqualValues(t, 0, side["cache_read_tokens"])
			} else {
				require.Nil(t, side["cache_read_tokens"])
			}
		}
		require.Nil(t, fields.UpstreamBaseCost)
		var again CacheBillingDecision
		require.NoError(t, json.Unmarshal(b, &again))
		for _, u := range []OpenAIUsage{again.Upstream, again.Effective} {
			require.Equal(t, known, u.CacheReadKnown)
			require.Equal(t, 7, u.CacheCreation5mTokens)
			require.Equal(t, 15, u.billingUsageTokens().CacheCreationTokens)
		}
	}
}

func TestCacheBillingConflictingReceiptPreservesProviderFieldsWithoutCertifyingPrice(t *testing.T) {
	s, acct, c, _ := configureTestMaxChannel(t)
	ctx, a := s.beginPromptCacheShadow(context.Background(), c, acct)
	disableCacheBilling(ctx, "conflicting_upstream_usage")
	r := shadowTestResult()
	original := r.Usage
	a.finishForTest(t, r, nil)
	require.Equal(t, original, r.Usage)
	require.Equal(t, original, r.CacheBilling.Upstream)
	require.Equal(t, original, r.CacheBilling.Effective)
	raw, err := json.Marshal(r.CacheBilling)
	require.NoError(t, err)
	var saved CacheBillingDecision
	require.NoError(t, json.Unmarshal(raw, &saved))
	require.True(t, saved.Upstream.CacheReadKnown)
	require.Equal(t, original.CacheReadInputTokens, saved.Upstream.CacheReadInputTokens)
	require.False(t, provenCacheBillingRaw(&saved, original))
	require.False(t, saved.Applied)
}

func TestCacheBillingRejectsInvalidBucketsAndUnpricedRequests(t *testing.T) {
	for _, r := range []OpenAIUsage{
		{InputTokens: 5, CacheReadInputTokens: 6}, {InputTokens: 6, CacheReadInputTokens: 4, CacheCreationInputTokens: 3},
		{InputTokens: math.MaxInt, CacheCreation5mTokens: math.MaxInt, CacheCreation1hTokens: 1},
		{InputTokens: 20, CacheCreationInputTokens: 5, CacheCreation12hInputTokens: 3},
		{InputTokens: 8, cacheCreationInputTokensPresent: true, CacheCreation5mTokens: 1},
		{InputTokens: 8, CacheCreation30mInputTokens: 1}, {InputTokens: 0}, {InputTokens: 2, OutputTokens: -1},
	} {
		require.False(t, validCacheBillingBuckets(r), "%+v", r)
	}
	s, acct, c, _ := configureTestMaxChannel(t)
	ctx, a := s.beginPromptCacheShadow(context.Background(), c, acct)
	a.captureWire(shadowTestBody(), "http", "upstream_wire", promptcache.ProtocolResponses, nil)
	a.lookupForTest(t)
	r := &OpenAIForwardResult{Usage: OpenAIUsage{InputTokens: 122}}
	d := decideCacheBilling(ctx, r.Usage, r)
	require.False(t, d.Applied)
	require.Equal(t, "upstream_cache_unknown", d.FallbackReason)
	require.Nil(t, d.UpstreamBaseCost)
	require.False(t, d.Effective.CacheReadKnown)
	a.finishForTest(t, r, nil)
	s.cfg.Site.Mode = site.Secondary
	_, a = s.beginPromptCacheShadow(context.Background(), c, acct)
	require.Nil(t, a)
}

func TestCacheBillingRetryOrNextTurnCannotUsePreviousAccount(t *testing.T) {
	s, acct, c, _ := configureTestMaxChannel(t)
	ctx, a := s.beginPromptCacheShadow(context.Background(), c, acct)
	frozen := a.billing.revision
	s.channelService = NewChannelService(&shadowChannelPolicyTestRepository{}, nil, nil, nil, nil)
	s.channelService.refreshPromptCacheShadowChannels(context.Background())
	nested, b := s.beginPromptCacheShadow(ctx, c, acct)
	require.Nil(t, b)
	require.Same(t, a, cacheBillingAttemptFromContext(nested))
	require.Equal(t, frozen, a.billing.revision)
	other := *acct
	other.ID++
	unobserved, _ := s.beginPromptCacheShadow(ctx, c, &other)
	require.Nil(t, cacheBillingAttemptFromContext(unobserved))
	a.finish(nil, context.Canceled)
	next, _ := s.beginPromptCacheShadow(ctx, c, acct)
	require.Nil(t, cacheBillingAttemptFromContext(next))
}

func TestCacheBillingBridgeFirstLookupBindsOnlyItsTurn(t *testing.T) {
	s, acct, c, _ := configureTestMaxChannel(t)
	h, closeHooks := s.wrapPromptCacheShadowHooks(c, acct, &OpenAIWSIngressHooks{CacheBillingContext: func(ctx context.Context, turn int) context.Context {
		return WithCacheBillingPricing(ctx, CacheBillingRequestPricing{HeaderTimeoutRetries: turn})
	}})
	defer closeHooks()
	ctx := h.CacheBillingContext(context.Background(), 1)
	a := cacheBillingAttemptFromContext(ctx)
	require.NotNil(t, a)
	require.Same(t, a, cacheBillingAttemptFromContext(h.CacheBillingContext(context.Background(), 1)))
	pricing, ok := cacheBillingPricingFromContext(ctx)
	require.True(t, ok)
	require.Equal(t, 1, pricing.HeaderTimeoutRetries)
	// Emulate a terminal decision already sent on turn one, followed by a
	// new admitted send before the previous completion callback.
	d := &CacheBillingDecision{Applied: true}
	a.billing.decision = d
	next := h.CacheBillingContext(context.Background(), 2)
	require.NotSame(t, a, cacheBillingAttemptFromContext(next))
	require.Nil(t, cacheBillingAttemptFromContext(h.CacheBillingContext(next, 1)))
	r := shadowTestResult()
	h.AfterTurn(1, r, nil)
	require.Same(t, d, r.CacheBilling)
	h.AfterTurn(2, shadowTestResult(), nil)
	require.Nil(t, cacheBillingAttemptFromContext(h.CacheBillingContext(context.Background(), 2)))
}

func TestMaxBillingNeverSelectsAnAnonymousKey(t *testing.T) {
	s, acct, c, _ := configureTestMaxChannel(t)
	c.Set("api_key", &APIKey{ID: 123})
	_, a := s.beginPromptCacheShadow(context.Background(), c, acct)
	require.Nil(t, a)
}
