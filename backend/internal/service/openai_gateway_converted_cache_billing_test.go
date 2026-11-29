//go:build unit

package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai_compat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// All three providers report 2048 prompt tokens, 2 cache reads and 3 output
// tokens. Messages splits its mutually exclusive input buckets across events.
func convertedBillingProviderBody(source string, stream bool) string {
	frames := func(payloads ...string) string {
		return "data: " + strings.Join(payloads, "\n\ndata: ") + "\n\n"
	}
	switch source {
	case "responses":
		return frames(
			`{"type":"response.created","response":{"id":"resp_1","object":"response","model":"provider-model","status":"in_progress","output":[]}}`,
			`{"type":"response.output_text.delta","output_index":0,"content_index":0,"item_id":"msg_1","delta":"hello"}`,
			`{"type":"response.completed","response":{"id":"resp_1","object":"response","model":"provider-model","service_tier":"default","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello"}]}],"usage":{"input_tokens":2048,"input_tokens_details":{"cached_tokens":2},"output_tokens":3,"total_tokens":2051}}}`,
			"[DONE]",
		)
	case "messages":
		return frames(
			`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"provider-model","content":[],"usage":{"input_tokens":2046,"cache_read_input_tokens":2,"cache_creation_input_tokens":0,"output_tokens":1,"speed":"standard"}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`,
			`{"type":"message_stop"}`,
		)
	default:
		const usage = `"usage":{"prompt_tokens":2048,"prompt_tokens_details":{"cached_tokens":2},"completion_tokens":3,"total_tokens":2051}`
		if !stream {
			return `{"id":"chatcmpl-1","object":"chat.completion","model":"provider-model","service_tier":"default","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],` + usage + `}`
		}
		return frames(
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","model":"provider-model","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}`,
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","model":"provider-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`{"id":"chatcmpl-1","object":"chat.completion.chunk","model":"provider-model","service_tier":"default","choices":[],`+usage+`}`,
			"[DONE]",
		)
	}
}

// Install the frozen lookup at the transport boundary, after the gateway's
// channel admission step. The response retains all values of the sent request.
type convertedBillingUpstream struct {
	httpUpstreamRecorder
	attempt *promptCacheShadowAttempt
}

func (u *convertedBillingUpstream) Do(req *http.Request, proxy string, accountID int64, concurrency int) (*http.Response, error) {
	resp, err := u.httpUpstreamRecorder.Do(req, proxy, accountID, concurrency)
	if err == nil {
		resp.Request = req.WithContext(context.WithValue(req.Context(), promptCacheShadowContextKey{}, u.attempt))
	}
	return resp, err
}

func (u *convertedBillingUpstream) DoWithTLS(req *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return u.Do(req, proxy, accountID, concurrency)
}

func forwardConvertedBillingTest(t *testing.T, source, client string, stream bool, wire string) (*OpenAIForwardResult, *cacheBillingWireTestDecision, string) {
	t.Helper()
	_, decision := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
	type forwardedContextKey struct{}
	ctx := context.WithValue(context.Background(), forwardedContextKey{}, t.Name())
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	body := fmt.Appendf(nil, `{"model":"gpt-5.4","stream":%t,"max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`, stream)
	if client == "responses" {
		body = fmt.Appendf(nil, `{"model":"gpt-5.4","stream":%t,"input":"hi"}`, stream)
	}
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/"+client, bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	contentType := "text/event-stream"
	if source == "chat/completions" && !stream {
		contentType = "application/json"
	}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {contentType}, "X-Request-Id": {"receipt-1"}},
		Body:       io.NopCloser(strings.NewReader(wire)),
	}
	upstream := &convertedBillingUpstream{httpUpstreamRecorder: httpUpstreamRecorder{resp: resp}, attempt: decision.attempt}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	account := rawChatCompletionsTestAccount()
	wantRequestPath := "/v1/" + source
	switch source {
	case "messages":
		account = nativeAnthropicTestAccount()
		wantRequestPath = "/anthropic/v1/messages"
	case "chat/completions":
		account = forceChatMessagesFallbackAccount()
	case "responses":
		account.Extra = map[string]any{openai_compat.ExtraKeyResponsesSupported: true}
	}
	var result *OpenAIForwardResult
	var err error
	switch client {
	case "messages":
		result, err = svc.ForwardAsAnthropic(ctx, c, account, body, "", "")
	case "responses":
		result, err = svc.Forward(ctx, c, account, body)
	case "chat/completions":
		result, err = svc.ForwardAsChatCompletions(ctx, c, account, body, "", "")
	}
	require.NoError(t, err)
	require.NotNil(t, result)
	require.NotNil(t, upstream.lastReq)
	require.Equal(t, wantRequestPath, upstream.lastReq.URL.Path)
	require.Equal(t, t.Name(), cacheBillingResponseContext(c, upstream.resp).Value(forwardedContextKey{}))
	require.Equal(t, http.StatusOK, rec.Code)
	decision.finish(result)
	require.NotNil(t, result.CacheBilling)
	if decision.Result != nil {
		require.Same(t, decision.Result.CacheBilling, result.CacheBilling)
	}
	return result, decision, rec.Body.String()
}

func convertedBillingDeliveredUsage(t *testing.T, client string, stream bool, body string) gjson.Result {
	t.Helper()
	if !stream {
		return gjson.Get(body, "usage")
	}
	var usages []gjson.Result
	starts := 0
	for _, line := range strings.Split(body, "\n") {
		payload, ok := strings.CutPrefix(line, "data: ")
		if !ok || payload == "[DONE]" {
			continue
		}
		event := gjson.Parse(payload)
		var usage gjson.Result
		switch client {
		case "responses":
			if event.Get("type").Str == "response.completed" {
				usage = event.Get("response.usage")
			}
		case "messages":
			switch event.Get("type").Str {
			case "message_start":
				starts++
				for _, key := range []string{"input_tokens", "cache_read_input_tokens", "output_tokens"} {
					value := event.Get("message.usage." + key)
					require.Equal(t, gjson.Number, value.Type)
					require.Zero(t, value.Int())
				}
			case "message_delta":
				usage = event.Get("usage")
			}
		case "chat/completions":
			usage = event.Get("usage")
		}
		if usage.IsObject() {
			usages = append(usages, usage)
		}
	}
	if client == "messages" {
		require.Equal(t, 1, starts)
	}
	require.Len(t, usages, 1)
	return usages[0]
}

func TestConvertedCacheBillingHTTPDelivery(t *testing.T) {
	for _, source := range []string{"chat/completions", "responses", "messages"} {
		for _, client := range []string{"chat/completions", "responses", "messages"} {
			if source == client {
				continue
			}
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s_to_%s/stream_%t", source, client, stream), func(t *testing.T) {
					result, decision, body := forwardConvertedBillingTest(t, source, client, stream, convertedBillingProviderBody(source, stream))
					require.Contains(t, body, "hello")
					require.Empty(t, decision.Reason)
					require.Equal(t, 1, decision.Calls)
					require.Equal(t, 2048, decision.Raw.InputTokens)
					require.Equal(t, 3, decision.Raw.OutputTokens)
					require.Equal(t, 2, decision.Raw.CacheReadInputTokens)
					require.True(t, decision.Raw.CacheReadKnown)
					require.Equal(t, 2048, result.Usage.InputTokens)
					require.Equal(t, 3, result.Usage.OutputTokens)
					require.Equal(t, 2, result.Usage.CacheReadInputTokens)
					require.Equal(t, source != "messages", result.Usage.CacheReadKnown)
					require.NotNil(t, decision.Result)
					require.Equal(t, "/v1/"+source, decision.Result.UpstreamEndpoint)
					require.Equal(t, result.Model, decision.Result.Model)
					require.Equal(t, result.BillingModel, decision.Result.BillingModel)
					require.Equal(t, result.UpstreamModel, decision.Result.UpstreamModel)
					require.Equal(t, result.ReasoningEffort, decision.Result.ReasoningEffort)
					require.Equal(t, result.ServiceTier, decision.Result.ServiceTier)
					require.Equal(t, "provider-model", decision.Result.UpstreamResponseModel)
					tier, terminal := "default", "response.completed"
					switch source {
					case "messages":
						tier, terminal = "standard", "message_stop"
					case "chat/completions":
						terminal = "json"
						if stream {
							terminal = "[DONE]"
						}
					}
					require.Equal(t, tier, decision.Result.UpstreamResponseServiceTier)
					require.Equal(t, terminal, decision.Result.UpstreamTerminalEvent)
					require.Equal(t, stream, decision.Result.Stream)
					usage := convertedBillingDeliveredUsage(t, client, stream, body)
					switch client {
					case "messages":
						require.EqualValues(t, 896, usage.Get("input_tokens").Int())
						require.EqualValues(t, 1152, usage.Get("cache_read_input_tokens").Int())
						require.EqualValues(t, 3, usage.Get("output_tokens").Int())
					case "responses":
						require.EqualValues(t, 2048, usage.Get("input_tokens").Int())
						require.EqualValues(t, 1152, usage.Get("input_tokens_details.cached_tokens").Int())
						require.EqualValues(t, 2051, usage.Get("total_tokens").Int())
					case "chat/completions":
						require.EqualValues(t, 2048, usage.Get("prompt_tokens").Int())
						require.EqualValues(t, 1152, usage.Get("prompt_tokens_details.cached_tokens").Int())
						require.EqualValues(t, 2051, usage.Get("total_tokens").Int())
					}
				})
			}
		}
	}
}

func TestConvertedCacheBillingRejectsIncompleteEvidence(t *testing.T) {
	for _, tc := range []struct {
		name, source, client, from, to, reason string
		stream                                 bool
	}{
		{"responses_conflicting_model", "responses", "messages", `"model":"provider-model","status":"in_progress"`, `"model":"another-model","status":"in_progress"`, "ineligible_result", false},
		{"chat_missing_total", "chat/completions", "messages", `,"total_tokens":2051`, "", "invalid_upstream_usage", false},
		{"responses_missing_output", "responses", "chat/completions", `,"output_tokens":3`, "", "invalid_upstream_usage", true},
		{"messages_missing_final_output", "messages", "responses", `"usage":{"output_tokens":3}`, `"usage":{}`, "missing_terminal_usage", true},
		{"messages_conflicting_cache", "messages", "chat/completions", `"usage":{"output_tokens":3}`, `"usage":{"output_tokens":3,"cached_tokens":7}`, "invalid_upstream_usage", false},
		{"chat_missing_done", "chat/completions", "responses", "data: [DONE]\n\n", "", "missing_upstream_terminal", true},
		{"messages_duplicate_usage_key", "messages", "responses", `"output_tokens":3`, `"output_tokens":2,"output_tokens":3`, "invalid_upstream_usage", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := convertedBillingProviderBody(tc.source, tc.stream)
			wire := strings.ReplaceAll(original, tc.from, tc.to)
			require.NotEqual(t, original, wire)
			_, decision, body := forwardConvertedBillingTest(t, tc.source, tc.client, tc.stream, wire)
			require.Contains(t, body, "hello")
			require.Zero(t, decision.Calls)
			require.Equal(t, tc.reason, decision.Reason)
			require.NotContains(t, body, `"cached_tokens":1152`)
			require.NotContains(t, body, `"cache_read_input_tokens":1152`)
		})
	}
}

func TestConvertedCacheBillingRepeatedChatUsage(t *testing.T) {
	const explicitZero = `{"cached_tokens":0}`
	const shortWrite = `{"cached_tokens":0,"cache_write_tokens":4,"cache_write_tokens_details":{"ttl_30m_tokens":4,"ttl_12h_tokens":0}}`
	const longWrite = `{"cached_tokens":0,"cache_write_tokens":4,"cache_write_tokens_details":{"ttl_30m_tokens":0,"ttl_12h_tokens":4}}`
	for _, tc := range []struct {
		name, first, second string
		wantConflict        bool
	}{
		{"identical", explicitZero, explicitZero, false},
		{"cache_write_ttl_changed", shortWrite, longWrite, true},
		{"explicit_zero_then_unknown", explicitZero, `{}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := convertedBillingProviderBody("chat/completions", true)
			wire = strings.Replace(wire, `{"cached_tokens":2}`, tc.first, 1)
			secondFrame := fmt.Sprintf(`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","model":"provider-model","choices":[],"usage":{"prompt_tokens":2048,"completion_tokens":3,"total_tokens":2051,"prompt_tokens_details":%s}}`, tc.second)
			wire = strings.Replace(wire, "data: [DONE]", secondFrame+"\n\ndata: [DONE]", 1)
			result, decision, body := forwardConvertedBillingTest(t, "chat/completions", "messages", true, wire)
			require.Equal(t, 2048, result.Usage.InputTokens)
			require.Equal(t, 3, result.Usage.OutputTokens)
			require.Zero(t, result.Usage.CacheReadInputTokens)
			if tc.second == longWrite {
				require.Equal(t, 4, result.Usage.CacheCreationInputTokens)
				require.Equal(t, 4, result.Usage.CacheCreation12hInputTokens)
			}
			require.Equal(t, tc.second != `{}`, result.Usage.CacheReadKnown)
			delivered := convertedBillingDeliveredUsage(t, "messages", true, body).Get("cache_read_input_tokens")
			require.Equal(t, gjson.Number, delivered.Type)
			if tc.wantConflict {
				require.Equal(t, "conflicting_upstream_usage", decision.Reason)
				require.Zero(t, decision.Calls)
				require.Zero(t, delivered.Int())
			} else {
				require.Empty(t, decision.Reason)
				require.Equal(t, 1, decision.Calls)
				require.EqualValues(t, 1152, delivered.Int())
			}
		})
	}
}

func TestConvertedCacheBillingDoesNotMintChatUsage(t *testing.T) {
	for _, source := range []string{"responses", "messages"} {
		t.Run(source, func(t *testing.T) {
			wire := convertedBillingProviderBody(source, true)
			reason := "invalid_upstream_usage"
			switch source {
			case "responses":
				wire = strings.Replace(wire, `,"usage":{"input_tokens":2048,"input_tokens_details":{"cached_tokens":2},"output_tokens":3,"total_tokens":2051}`, "", 1)
			case "messages":
				wire = strings.Replace(wire, `,"usage":{"input_tokens":2046,"cache_read_input_tokens":2,"cache_creation_input_tokens":0,"output_tokens":1,"speed":"standard"}`, "", 1)
				wire = strings.Replace(wire, `,"usage":{"output_tokens":3}`, "", 1)
				reason = "missing_terminal_usage"
			}
			_, decision, body := forwardConvertedBillingTest(t, source, "chat/completions", true, wire)
			require.Zero(t, decision.Calls)
			require.Equal(t, reason, decision.Reason)
			require.NotContains(t, body, `"usage":{`)
			require.Contains(t, body, "data: [DONE]")
		})
	}
}

func TestConvertedCacheBillingExplicitZero(t *testing.T) {
	for _, source := range []string{"responses", "messages"} {
		t.Run(source, func(t *testing.T) {
			wire := convertedBillingProviderBody(source, true)
			if source == "messages" {
				wire = strings.Replace(wire, `"input_tokens":2046,"cache_read_input_tokens":2`, `"input_tokens":2048,"cache_read_input_tokens":0`, 1)
			} else {
				wire = strings.Replace(wire, `"cached_tokens":2`, `"cached_tokens":0`, 1)
			}
			result, decision, body := forwardConvertedBillingTest(t, source, "chat/completions", true, wire)
			require.Empty(t, decision.Reason)
			require.Equal(t, 1, decision.Calls)
			require.True(t, decision.Raw.CacheReadKnown)
			require.Zero(t, result.Usage.CacheReadInputTokens)
			require.Equal(t, source != "messages", result.Usage.CacheReadKnown)
			usage := convertedBillingDeliveredUsage(t, "chat/completions", true, body)
			require.EqualValues(t, 1152, usage.Get("prompt_tokens_details.cached_tokens").Int())
		})
	}
}

func TestConvertedCacheBillingMockResponseContext(t *testing.T) {
	ctx, decision := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "http://upstream.example/v1/chat/completions", strings.NewReader("{}"))
	upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	resp, err := svc.doOpenAIUpstream(req, "", rawChatCompletionsTestAccount())
	require.NoError(t, err)
	defer resp.Body.Close()
	require.NotNil(t, resp.Request)
	require.Same(t, decision.attempt, cacheBillingAttemptFromContext(cacheBillingResponseContext(nil, resp)))
}
