//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const (
	cacheChatUsage     = `{"prompt_tokens":2048,"completion_tokens":3,"total_tokens":2051,"prompt_tokens_details":{"cached_tokens":0},"prompt_cache_hit_tokens":0,"prompt_cache_miss_tokens":2048}`
	cacheChatEffective = `{"prompt_tokens":2048,"completion_tokens":3,"total_tokens":2051,"prompt_tokens_details":{"cached_tokens":1152},"prompt_cache_hit_tokens":1152,"prompt_cache_miss_tokens":896}`
	cacheChatJSON      = `{"id":"chat_1","object":"chat.completion","model":"provider","service_tier":"default","choices":[{"index":0,"message":{"role":"assistant","content":"usage: cached_tokens=0"},"finish_reason":"stop"}],"usage":` + cacheChatUsage + "}"
	cacheChatFirst     = `data: {"id":"chat_1","object":"chat.completion.chunk","model":"provider","choices":[{"index":0,"delta":{"content":"usage: cached_tokens=0"}}],"usage":null}` + "\n\n"
	cacheChatStop      = `data: {"id":"chat_1","model":"provider","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	cacheChatLast      = `data:    {"id":"chat_1","object":"chat.completion.chunk","service_tier":"default","choices":[],"usage":` + cacheChatUsage + "}\n\n"
	cacheChatDone      = "data:[DONE]\n\n"
)

// Keep a separate, unmodified regional observer on the incoming request so its
// actual retained proof can be compared to the client bytes and quote receipt.
func deliverCacheChat(ctx context.Context, meter *regionalMeterAttempt, writer http.ResponseWriter, body io.ReadCloser, stream bool) (*OpenAIForwardResult, error) {
	c, _ := gin.CreateTestContext(writer)
	c.Request = httptest.NewRequestWithContext(context.WithValue(context.Background(), regionalMeterKey{}, meter), "POST", grokChatRawEndpoint, nil)
	kind := "application/json"
	if stream {
		kind = "text/event-stream"
	}
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {kind}, "Content-Length": {"11"}, "X-Request-Id": {"req_1"}}, Body: body, Request: c.Request.WithContext(ctx)}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	tier := "priority"
	if stream {
		return svc.streamRawChatCompletions(c, resp, rawChatCompletionsTestAccount(), "client", "bill", "upstream", nil, &tier, time.Now(), 100)
	}
	return svc.bufferRawChatCompletions(c, resp, rawChatCompletionsTestAccount(), "client", "bill", "upstream", nil, &tier, time.Now())
}

func TestNativeChatCacheBillingWire(t *testing.T) {
	streamBody := cacheChatFirst + cacheChatStop + cacheChatLast + cacheChatDone
	for _, tc := range []struct {
		name    string
		stream  bool
		body    string
		applied bool
	}{
		{"json", false, cacheChatJSON, true},
		{"sse", true, streamBody, true},
		{"sse_crlf", true, strings.ReplaceAll(streamBody, "\n", "\r\n"), true},
		{"unterminated_data_line", true, strings.TrimSuffix(streamBody, "\n\n"), false},
		{"json_missing_total", false, strings.Replace(cacheChatJSON, `"total_tokens":2051,`, "", 1), false},
		{"json_conflicting_total", false, strings.Replace(cacheChatJSON, `"total_tokens":2051`, `"total_tokens":2050`, 1), false},
		{"json_missing_cache", false, strings.Replace(cacheChatJSON, `,"prompt_tokens_details":{"cached_tokens":0},"prompt_cache_hit_tokens":0`, "", 1), false},
		{"duplicate_usage_keys", false, strings.Replace(cacheChatJSON, `"cached_tokens":0`, `"cached_tokens":0,"cached_tokens":0`, 1), false},
		{"conflicting_alias", true, strings.Replace(streamBody, `"prompt_cache_hit_tokens":0`, `"prompt_cache_hit_tokens":2`, 1), false},
		{"no_sentinel", true, strings.TrimSuffix(streamBody, cacheChatDone), false},
		{"unterminated_sentinel", true, strings.TrimSuffix(streamBody, "\n"), false},
		{"no_finish_reason", true, cacheChatFirst + cacheChatLast + cacheChatDone, false},
		{"multiple_usage_frames", true, cacheChatFirst + cacheChatStop + cacheChatLast + cacheChatLast + cacheChatDone, false},
		{"early_usage", true, cacheChatLast + cacheChatFirst + cacheChatStop + cacheChatLast + cacheChatDone, false},
		{"late_content", true, cacheChatFirst + cacheChatStop + cacheChatLast + cacheChatFirst + cacheChatDone, false},
		{"response_id_changed", true, cacheChatFirst + cacheChatStop + strings.Replace(cacheChatLast, "chat_1", "chat_2", 1) + cacheChatDone, false},
		{"unrecognized_stop", true, strings.Replace(streamBody, `"stop"`, `"content_filter"`, 1), false},
		{"multiline_usage_event", true, cacheChatFirst + cacheChatStop + strings.TrimSuffix(cacheChatLast, "\n") + "data: {}\n\n" + cacheChatDone, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, quote := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
			meter := &regionalMeterAttempt{}
			rec := httptest.NewRecorder()
			result, err := deliverCacheChat(ctx, meter, rec, io.NopCloser(strings.NewReader(tc.body)), tc.stream)
			require.NoError(t, err)
			quote.finish(result)
			want := strings.ReplaceAll(tc.body, `"model":"provider"`, `"model":"client"`)
			if tc.applied {
				want = strings.Replace(want, cacheChatUsage, cacheChatEffective, 1)
				require.Equal(t, 1, quote.Calls)
				require.Same(t, quote.Result.CacheBilling, result.CacheBilling)
				require.Equal(t, "bill", quote.Result.BillingModel)
				require.Equal(t, "provider", quote.Result.UpstreamResponseModel)
				require.Equal(t, "default", quote.Result.UpstreamResponseServiceTier)
				require.Equal(t, "priority", *quote.Result.ServiceTier)
				require.Equal(t, "chat_1", quote.Result.ResponseID)
				require.Equal(t, "req_1", quote.Result.RequestID)
				require.True(t, quote.Raw.CacheReadKnown)
				require.Equal(t, result.Usage, quote.Raw)
				proof := meter.finalUsage.Load()
				require.NotNil(t, proof)
				require.Equal(t, result.Usage, proof.usage)
				require.Equal(t, 0, result.Usage.CacheReadInputTokens)
			} else {
				require.Zero(t, quote.Calls)
				require.NotEmpty(t, quote.Reason)
				require.Equal(t, result.Usage, result.CacheBilling.Upstream)
			}
			require.Equal(t, tc.applied, result.CacheBilling.Applied)
			require.Equal(t, want, rec.Body.String())
			if tc.stream {
				require.Empty(t, rec.Result().Header.Get("Content-Length"))
			} else {
				require.Equal(t, strconv.Itoa(len(want)), rec.Result().Header.Get("Content-Length"))
			}
		})
	}
}

func TestNativeChatCacheBillingFirstFlushAndOpenTerminal(t *testing.T) {
	ctx, quote := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
	writer := newOpenAIResponseFlushRecorder()
	reader, pipe := io.Pipe()
	defer reader.Close()
	defer pipe.Close()
	done := make(chan error, 1)
	go func() {
		_, err := deliverCacheChat(ctx, &regionalMeterAttempt{}, writer, reader, true)
		done <- err
	}()
	_, err := io.WriteString(pipe, cacheChatFirst)
	require.NoError(t, err)
	waitOpenAIResponseFlushCount(t, writer, 1)
	got, _ := writer.snapshot()
	require.Equal(t, strings.Replace(cacheChatFirst, `"model":"provider"`, `"model":"client"`, 1), got)
	_, err = io.WriteString(pipe, cacheChatStop+cacheChatLast+strings.TrimSuffix(cacheChatDone, "\n"))
	require.NoError(t, err)
	_, err = io.WriteString(pipe, "\n")
	require.NoError(t, err)
	select {
	case err = <-done:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("completed Chat remained blocked on an open provider socket")
	}
	got, _ = writer.snapshot()
	require.Contains(t, got, cacheChatEffective)
	require.Equal(t, 1, quote.Calls)
}
