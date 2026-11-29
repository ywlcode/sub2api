//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/promptcache"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// The wire fixtures with 2048 input tokens should project a 1152-token read.
const cacheBillingWirePrediction = 1200

// Exercise the production attempt, its once-only decision and finish handoff.
// Only the frozen lookup and pricing I/O are replaced in wire tests.
type cacheBillingWireTestDecision struct {
	Calls   int
	Raw     OpenAIUsage
	Result  *OpenAIForwardResult
	Reason  string
	attempt *promptCacheShadowAttempt
}

func cacheBillingWireTestContext(t *testing.T, predictedRead int) (context.Context, *cacheBillingWireTestDecision) {
	t.Helper()
	engine, err := promptcache.New(promptcache.Options{MaxEntries: 32})
	require.NoError(t, err)
	ready := make(chan struct{})
	close(ready)
	state := &promptCacheShadowState{}
	a := &promptCacheShadowAttempt{
		promptCacheShadowSample: promptCacheShadowSample{state: state, engine: engine, upstreamChannelID: 11, suppressLog: true},
		billing:                 &cacheBillingAttempt{revision: 1, service: &OpenAIGatewayService{cfg: &config.Config{}}},
		job: &shadowLookupJob{state: state, ready: ready, end: make(chan shadowEnd, 1), forBilling: true,
			predict: func(int) promptcache.ObservedEstimate {
				return promptcache.ObservedEstimate{Known: true, Tokens: predictedRead}
			}},
	}
	rec := &cacheBillingWireTestDecision{attempt: a}
	a.billing.price = func(_ context.Context, result *OpenAIForwardResult, decision *CacheBillingDecision) string {
		rec.Calls++
		rec.Result = result
		rec.Raw = decision.Upstream
		return ""
	}
	return context.WithValue(context.Background(), promptCacheShadowContextKey{}, a), rec
}

func (rec *cacheBillingWireTestDecision) finish(result *OpenAIForwardResult) {
	rec.attempt.finish(result, nil)
	rec.Reason = result.CacheBilling.FallbackReason
}

func TestCacheBillingWireUsesClientLifetimeAndActualAttempt(t *testing.T) {
	pricing, rec := cacheBillingWireTestContext(t, 12)
	upstream, release := context.WithCancel(pricing)
	release()
	client, disconnect := context.WithCancel(context.Background())
	defer disconnect()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequestWithContext(client, "POST", "/v1/messages", nil)
	resp := &http.Response{StatusCode: 200, Request: c.Request.WithContext(upstream)}
	ctx := cacheBillingResponseContext(c, resp)
	require.Same(t, rec.attempt, cacheBillingAttemptFromContext(ctx))
	require.NoError(t, ctx.Err())
	require.NoError(t, context.Cause(ctx))
	disconnect()
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.ErrorIs(t, context.Cause(ctx), context.Canceled)
	// A retried upstream can belong to a channel without max billing.
	c.Request = c.Request.WithContext(pricing)
	resp.Request = resp.Request.WithContext(context.Background())
	require.False(t, cacheBillingProjectionEnabled(cacheBillingResponseContext(c, resp)))
}

func TestCacheBillingWireEarlyResponsesUsage(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		early         bool
	}{
		{"root_null_then_value", `{"usage":null,"usage":{"cached_tokens":2}}`, true},
		{"root_value_then_null", `{"usage":{"cached_tokens":2},"usage":null}`, true},
		{"nested_null_then_value", `{"response":{"usage":null,"usage":{"cached_tokens":2}}}`, true},
		{"nested_value_then_null", `{"response":{"usage":{"cached_tokens":2},"usage":null}}`, true},
		{"duplicate_response_first_null", `{"response":{"usage":null},"response":{"usage":{"cached_tokens":2}}}`, true},
		{"duplicate_response_last_null", `{"response":{"usage":{"cached_tokens":2}},"response":{"usage":null}}`, true},
		{"null_response_then_object", `{"response":null,"response":{"usage":null}}`, true},
		{"object_response_then_null", `{"response":{"usage":null},"response":null}`, true},
		{"two_empty_responses", `{"response":{},"response":{}}`, true},
		{"escaped_duplicate_key", `{"response":{"usage":null,"u\u0073age":{"cached_tokens":2}}}`, true},
		{"escaped_single_key", `{"response":{"u\u0073age":{"cached_tokens":0}}}`, true},
		{"ambiguous_nested_envelope", `{"response":{"status":"failed","status":"in_progress","usage":null}}`, true},
		{"duplicate_cache_detail", `{"usage":{"input_tokens_details":{"cached_tokens":0,"cached_tokens":2}}}`, true},
		{"malformed_response_envelope", `{"response":[{"usage":null},{"usage":{"cached_tokens":2}}]}`, true},
		{"clean_placeholders", `{"response":{"usage":null},"usage":null}`, false},
		{"single_null_response", `{"response":null,"usage":null}`, false},
		{"no_usage_fields", `{"response":{}}`, false},
		{"output_item_tool_argument", `{"type":"response.output_item.added","item":{"type":"function_call","arguments":{"usage":null,"usage":{"cached_tokens":0}}}}`, false},
		{"successful_terminal", `{"type":"response.completed","response":{"usage":{"input_tokens":20}}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.early, cacheWireEarlyResponsesUsage([]byte(tc.payload), ""))
		})
	}
}

func TestCacheBillingWireSourceTotals(t *testing.T) {
	raw := OpenAIUsage{InputTokens: 20, OutputTokens: 3, CacheReadKnown: true}
	for _, tc := range []struct{ protocol, fields string }{
		{APIProtocolResponses, `"input_tokens":20,"output_tokens":3,"input_tokens_details":{"cached_tokens":0}`},
		{APIProtocolChatCompletions, `"prompt_tokens":20,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":0}`},
		{APIProtocolAnthropic, `"input_tokens":20,"output_tokens":3,"cache_read_input_tokens":0`},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			object := func(extra string) gjson.Result { return gjson.Parse("{" + tc.fields + extra + "}") }
			require.Equal(t, tc.protocol == APIProtocolAnthropic, cacheWireUsageMatches(object(""), tc.protocol, raw, true))
			require.True(t, cacheWireUsageMatches(object(""), tc.protocol, raw, false))
			require.True(t, cacheWireUsageMatches(object(`,"total_tokens":23`), tc.protocol, raw, true))
			for _, bad := range []string{"null", "22", "23.5", `"23"`, "-1"} {
				require.False(t, cacheWireUsageMatches(object(`,"total_tokens":`+bad), tc.protocol, raw, true), bad)
			}
		})
	}
}

func TestCacheBillingWireShortPromptKeepsProviderRead(t *testing.T) {
	ctx, rec := cacheBillingWireTestContext(t, 12)
	raw := OpenAIUsage{InputTokens: 20, OutputTokens: 3, CacheReadKnown: true, CacheReadInputTokens: 2}
	body := []byte(`{"object":"response","status":"completed","usage":{"input_tokens":20,"output_tokens":3,"total_tokens":23,"input_tokens_details":{"cached_tokens":2}}}`)
	result := &OpenAIForwardResult{Usage: raw, UpstreamTerminalEvent: "json"}

	got := rewriteCacheBillingClientUsage(ctx, body, APIProtocolResponses, raw, result)
	rec.finish(result)
	require.Equal(t, body, got)
	require.Empty(t, rec.Reason)
	require.NotNil(t, result.CacheBilling.SimulatedCacheReadTokens)
	require.Zero(t, *result.CacheBilling.SimulatedCacheReadTokens)
	require.False(t, result.CacheBilling.Applied)
	require.Equal(t, raw, result.CacheBilling.Effective)
	require.Zero(t, rec.Calls)
}

func TestCacheBillingWireUpdatesOnlyRecognizedCounters(t *testing.T) {
	raw := OpenAIUsage{InputTokens: 2048, OutputTokens: 3, CacheReadKnown: true, CacheCreationInputTokens: 4}
	const opaque = `"other":{"input_tokens":20,"cache_read_tokens":0,"usage":{"cached_tokens":0}}`
	for _, tc := range []struct{ protocol, prefix, suffix, rawUsage, effectiveUsage string }{
		{APIProtocolResponses, `{"type":"response.completed","response":{"id":"r","status":"completed","output":[{"type":"function_call","arguments":"{\"usage\":{\"cached_tokens\":0}}"}],"usage":`, "}}",
			`{"input_tokens":2048,"output_tokens":3,"total_tokens":2051,"cache_write_tokens":4,"input_tokens_details":{"cached_tokens":0,"cache_read_tokens":0,"uncached_tokens":2044},"cached_tokens":0,"prompt_cache_miss_tokens":2048,` + opaque + `}`,
			`{"input_tokens":2048,"output_tokens":3,"total_tokens":2051,"cache_write_tokens":4,"input_tokens_details":{"cached_tokens":1152,"cache_read_tokens":1152,"uncached_tokens":892},"cached_tokens":1152,"prompt_cache_miss_tokens":896,` + opaque + `}`},
		{APIProtocolChatCompletions, `{"id":"c","object":"chat.completion","choices":[{"finish_reason":"stop","message":{"content":"usage.cached_tokens = 0"}}],"usage":`, "}",
			`{"prompt_tokens":2048,"completion_tokens":3,"cache_creation_input_tokens":4,"prompt_tokens_details":{"cached_tokens":0,"text_tokens":2048},"cache_miss_tokens":2044,"prompt_cache_hit_tokens":0,` + opaque + `}`,
			`{"prompt_tokens":2048,"completion_tokens":3,"cache_creation_input_tokens":4,"prompt_tokens_details":{"cached_tokens":1152,"text_tokens":2048},"cache_miss_tokens":892,"prompt_cache_hit_tokens":1152,` + opaque + `}`},
		{APIProtocolAnthropic, `{"type":"message","stop_reason":"end_turn","content":[{"type":"tool_use","input":{"usage":{"cached_tokens":0}}}],"usage":`, "}",
			`{"input_tokens":2044,"output_tokens":3,"cache_creation_input_tokens":4,"cache_read_input_tokens":0,"cache_read_tokens":0,` + opaque + `}`,
			`{"input_tokens":892,"output_tokens":3,"cache_creation_input_tokens":4,"cache_read_input_tokens":1152,"cache_read_tokens":1152,` + opaque + `}`},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			ctx, rec := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
			body := []byte(tc.prefix + tc.rawUsage + tc.suffix)
			result := &OpenAIForwardResult{Usage: raw, UpstreamTerminalEvent: "json"}
			got := rewriteCacheBillingClientUsage(ctx, body, tc.protocol, raw, result)
			require.Equal(t, tc.prefix+tc.effectiveUsage+tc.suffix, string(got))
			require.Equal(t, tc.prefix+tc.rawUsage+tc.suffix, string(body))
			finished := &OpenAIForwardResult{Usage: raw}
			rec.finish(finished)
			require.Same(t, result.CacheBilling, finished.CacheBilling)
			require.Equal(t, raw, finished.Usage)
			require.Equal(t, raw, rec.Raw)
			require.Equal(t, 1, rec.Calls)
		})
	}
}
