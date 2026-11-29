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

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const nativeBillingReceipt = `{"object":"response","id":"resp_one","created_at":1,"model":"provider","service_tier":"default","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello"}]}],"usage":{"input_tokens":2048,"output_tokens":3,"total_tokens":2051,"input_tokens_details":{"cached_tokens":2}}}`

func nativeBillingEvent(event, response string) string {
	return "event: " + event + "\n" + "data: " + `{"type":"` + event + `","response":` + response + "}\n\n"
}

// Invoke the actual response writer, including the upstream-model observer,
// and return the provider receipt retained for the forwarding result.
func deliverNativeBilling(ctx context.Context, c *gin.Context, resp *http.Response, passthrough, stream bool) (OpenAIUsage, error) {
	s := &OpenAIGatewayService{cfg: &config.Config{}, toolCorrector: NewCodexToolCorrector()}
	account := &Account{ID: 17, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	if stream {
		if passthrough {
			r, err := s.handleStreamingResponsePassthroughWithImage(ctx, resp, c, account, time.Now(), "client", "upstream", "")
			if r != nil {
				return *r.usage, err
			}
			return OpenAIUsage{}, err
		}
		r, err := s.handleStreamingResponse(ctx, resp, c, account, time.Now(), "client", "upstream")
		if r != nil {
			return *r.usage, err
		}
		return OpenAIUsage{}, err
	}
	if passthrough {
		r, err := s.handleNonStreamingResponsePassthrough(ctx, resp, c, account, "client", "upstream")
		if r != nil {
			return *r.usage, err
		}
		return OpenAIUsage{}, err
	}
	r, err := s.handleNonStreamingResponse(ctx, resp, c, account, "client", "upstream")
	if r != nil {
		return *r.usage, err
	}
	return OpenAIUsage{}, err
}

func nativeBillingHTTP(t *testing.T, passthrough, stream, buffered, compact bool, wire string, mediaType ...string) (string, OpenAIUsage, *cacheBillingWireTestDecision) {
	t.Helper()
	ctx, decision := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
	tier := "priority"
	ctx = withResponsesBillingModels(ctx, "billed", "upstream", &tier, nil)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	if compact {
		MarkOpenAICompactClientStream(c)
	}
	contentType := "application/json"
	if stream || buffered {
		contentType = "text/event-stream"
	}
	if len(mediaType) != 0 {
		contentType = mediaType[0]
	}
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {contentType}, "Content-Length": {"123456"}}, Body: io.NopCloser(strings.NewReader(wire)), Request: c.Request.WithContext(ctx)}
	usage, err := deliverNativeBilling(ctx, c, resp, passthrough, stream)
	require.NoError(t, err)
	result := &OpenAIForwardResult{Usage: usage}
	decision.finish(result)
	if decision.Calls > 0 {
		require.Same(t, decision.Result.CacheBilling, result.CacheBilling)
	} else {
		require.Equal(t, usage.CacheReadInputTokens, result.CacheBilling.Upstream.CacheReadInputTokens)
		require.Equal(t, usage.CacheReadInputTokens, result.CacheBilling.Effective.CacheReadInputTokens)
	}
	if passthrough && !stream && !compact {
		require.Equal(t, strconv.Itoa(rec.Body.Len()), rec.Result().Header.Get("Content-Length"))
	} else {
		require.Empty(t, rec.Result().Header.Get("Content-Length"))
	}
	return rec.Body.String(), usage, decision
}

func TestNativeResponsesCacheBillingEarlyClientUsage(t *testing.T) {
	const earlyUsage = `{"input_tokens":2048,"output_tokens":1,"total_tokens":2049,"input_tokens_details":{"cached_tokens":1}}`
	const first = "data: " + `{"type":"response.output_text.delta","delta":"hello"}` + "\n\n"
	for _, tc := range []struct {
		name, payload string
		applies       bool
	}{
		{"nested", `{"response":{"created_at":1,"usage":` + earlyUsage + `}}`, false},
		{"top_level", `{"usage":` + earlyUsage + `}`, false},
		{"duplicate", `{"usage":null,"usage":` + earlyUsage + `}`, false},
		{"multiline", "{\ndata: " + `"usage":` + earlyUsage + `}`, false},
		{"null", `{"response":{"created_at":1,"usage":null},"usage":null}`, true},
	} {
		for _, pass := range []bool{false, true} {
			t.Run(tc.name+"/passthrough="+strconv.FormatBool(pass), func(t *testing.T) {
				early := "event: response.in_progress\ndata: " + tc.payload + "\n\n"
				wire := first + early + nativeBillingEvent("response.completed", nativeBillingReceipt)
				out, raw, decision := nativeBillingHTTP(t, pass, true, false, false, wire)
				require.Contains(t, out, first+early)
				require.Equal(t, 2, raw.CacheReadInputTokens)
				terminal, ok := extractCodexFinalResponse(out)
				require.True(t, ok)
				cached := gjson.GetBytes(terminal, "usage.input_tokens_details.cached_tokens").Int()
				if tc.applies {
					require.Equal(t, 1, decision.Calls)
					require.EqualValues(t, 1152, cached)
				} else {
					require.Zero(t, decision.Calls)
					require.NotEmpty(t, decision.Reason)
					require.EqualValues(t, 2, cached)
				}
			})
		}
	}
}

func TestNativeResponsesCacheBillingUnsupportedContentType(t *testing.T) {
	for _, pass := range []bool{false, true} {
		t.Run("buffered/passthrough="+strconv.FormatBool(pass), func(t *testing.T) {
			wire := nativeBillingEvent("response.completed", nativeBillingReceipt)
			out, raw, decision := nativeBillingHTTP(t, pass, false, true, false, wire, "text/event-stream; broken")
			require.EqualValues(t, 2, gjson.Get(out, "usage.input_tokens_details.cached_tokens").Int())
			require.Equal(t, 2, raw.CacheReadInputTokens)
			require.Zero(t, decision.Calls)
			require.Equal(t, "unsupported_content_type", decision.Reason)
		})
		for _, stream := range []bool{false, true} {
			wire := nativeBillingReceipt
			if stream {
				wire = nativeBillingEvent("response.completed", wire)
			}
			for _, mediaType := range []string{"text/plain", "", "application/json; broken"} {
				t.Run("passthrough="+strconv.FormatBool(pass)+"/stream="+strconv.FormatBool(stream)+"/"+mediaType, func(t *testing.T) {
					out, raw, decision := nativeBillingHTTP(t, pass, stream, false, false, wire, mediaType)
					require.Contains(t, out, `"cached_tokens":2`)
					require.Equal(t, 2, raw.CacheReadInputTokens)
					require.Zero(t, decision.Calls)
					require.Equal(t, "unsupported_content_type", decision.Reason)
				})
			}
		}
	}
}

func TestNativeResponsesCacheBillingDelivery(t *testing.T) {
	for _, mode := range []struct {
		name                      string
		stream, buffered, compact bool
		event                     string
	}{
		{"json", false, false, false, "json"},
		{"sse", true, false, false, "response.completed"},
		{"buffered", false, true, false, "response.done"},
		{"compact_stream", false, false, true, "json"},
	} {
		for _, pass := range []bool{false, true} {
			t.Run(mode.name+"/passthrough="+strconv.FormatBool(pass), func(t *testing.T) {
				wire := nativeBillingReceipt
				if mode.stream || mode.buffered {
					wire = nativeBillingEvent(mode.event, wire)
				}
				body, raw, decision := nativeBillingHTTP(t, pass, mode.stream, mode.buffered, mode.compact, wire)
				if mode.stream || mode.compact {
					final, ok := extractCodexFinalResponse(body)
					require.True(t, ok)
					body = string(final)
				}
				require.EqualValues(t, 1152, gjson.Get(body, "usage.input_tokens_details.cached_tokens").Int())
				require.EqualValues(t, 2048, gjson.Get(body, "usage.input_tokens").Int())
				require.Equal(t, 2, raw.CacheReadInputTokens)
				require.Equal(t, raw, decision.Raw)
				require.Equal(t, 1, decision.Calls)
				require.Equal(t, "billed", decision.Result.BillingModel)
				require.Equal(t, "upstream", decision.Result.UpstreamModel)
				require.Equal(t, "provider", decision.Result.UpstreamResponseModel)
				require.Equal(t, "default", decision.Result.UpstreamResponseServiceTier)
				require.Equal(t, "priority", *decision.Result.ServiceTier)
				require.Equal(t, "resp_one", decision.Result.ResponseID)
				require.Equal(t, mode.event, decision.Result.UpstreamTerminalEvent)
			})
		}
	}
}

func TestNativeResponsesCacheBillingFirstVisibleFlush(t *testing.T) {
	for _, pass := range []bool{false, true} {
		t.Run("passthrough="+strconv.FormatBool(pass), func(t *testing.T) {
			ctx, decision := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
			rec := newOpenAIResponseFlushRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
			reader, writer := io.Pipe()
			defer reader.Close()
			defer writer.Close()
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader, Request: c.Request.WithContext(ctx)}
			done := make(chan error, 1)
			go func() { _, err := deliverNativeBilling(ctx, c, resp, pass, true); done <- err }()
			first := "data: " + `{"type":"response.output_text.delta","delta":"hello"}` + "\n\n"
			_, err := io.WriteString(writer, first)
			require.NoError(t, err)
			waitOpenAIResponseFlushCount(t, rec, 1)
			body, _ := rec.snapshot()
			require.Equal(t, first, body)
			terminal := nativeBillingEvent("response.completed", nativeBillingReceipt)
			_, err = io.WriteString(writer, strings.TrimSuffix(terminal, "\n"))
			require.NoError(t, err)
			body, _ = rec.snapshot()
			require.NotContains(t, body, `"cached_tokens":1152`)
			_, err = io.WriteString(writer, "\n")
			require.NoError(t, err)
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(3 * time.Second):
				t.Fatal("terminal boundary did not complete delivery while the upstream connection stayed open")
			}
			require.Equal(t, 1, decision.Calls)
		})
	}
}

func TestNativeResponsesCacheBillingRawTerminalFraming(t *testing.T) {
	receipt := strings.Replace(nativeBillingReceipt, `"model":"provider",`, "", 1)
	frame := "event: response.completed\r\ndata:\t" + `{"type":"response.completed","response":` + receipt + `}`
	for _, tc := range []struct {
		name, wire string
		applies    bool
	}{
		{"crlf", frame + "\r\n\r\n", true},
		{"no_line_end", frame, false},
		{"no_boundary", frame + "\r\n", false},
		{"extra_data", frame + "\r\ndata: {}\r\n\r\n", false},
	} {
		for _, pass := range []bool{false, true} {
			t.Run(tc.name+"/passthrough="+strconv.FormatBool(pass), func(t *testing.T) {
				wire := "data: " + `{"type":"response.output_text.delta","delta":"hello"}` + "\r\n\r\n" + tc.wire
				out, _, decision := nativeBillingHTTP(t, pass, true, false, false, wire)
				if tc.applies {
					require.Equal(t, 1, decision.Calls)
					require.Equal(t, strings.Replace(wire, `"cached_tokens":2`, `"cached_tokens":1152`, 1), out)
				} else {
					require.Zero(t, decision.Calls)
					require.Equal(t, wire, out)
				}
			})
		}
	}
}

func TestNativeResponsesCacheBillingFallbacks(t *testing.T) {
	completed := nativeBillingEvent("response.completed", nativeBillingReceipt)
	first := "data: " + `{"type":"response.output_text.delta","delta":"hello"}` + "\n\n"
	for _, test := range []struct {
		name, wire                string
		stream, buffered, compact bool
	}{
		{"unknown_read", strings.Replace(nativeBillingReceipt, `"cached_tokens":2`, `"other":2`, 1), false, false, false},
		{"invalid_read", strings.Replace(nativeBillingReceipt, `"cached_tokens":2`, `"cached_tokens":"2"`, 1), false, false, false},
		{"missing_total", strings.Replace(nativeBillingReceipt, `"total_tokens":2051,`, "", 1), false, false, false},
		{"invalid_total", strings.Replace(nativeBillingReceipt, `"total_tokens":2051`, `"total_tokens":2052`, 1), false, false, false},
		{"conflicting_alias", strings.Replace(nativeBillingReceipt, `"input_tokens":2048`, `"input_tokens":2048,"prompt_tokens":2047`, 1), false, false, false},
		{"incomplete_status", strings.Replace(nativeBillingReceipt, `"status":"completed"`, `"status":"incomplete"`, 1), false, false, false},
		{"image_tokens", strings.Replace(nativeBillingReceipt, `"cached_tokens":2`, `"cached_tokens":2,"image_tokens":1`, 1), false, false, false},
		{"search", strings.Replace(nativeBillingReceipt, `"type":"message"`, `"type":"web_search_call"`, 1), false, false, false},
		{"unrenderable_compact", strings.Replace(nativeBillingReceipt, `"total_tokens":2051,`, "", 1), false, false, true},
		{"done", first + "data: [DONE]\n\n", true, false, false},
		{"terminal_without_usage", first + nativeBillingEvent("response.done", `{"id":"resp_one","created_at":1,"status":"completed","output":[]}`), true, false, false},
		{"terminal_at_eof", first + strings.TrimSuffix(completed, "\n"), true, false, false},
		{"buffered_at_eof", strings.TrimSuffix(completed, "\n"), false, true, false},
		{"buffered_multiline", strings.Replace(completed, `,"usage"`, ",\ndata: \"usage\"", 1), false, true, false},
		{"two_data_lines", first + strings.TrimSuffix(completed, "\n") + "data: {}\n\n", true, false, false},
		{"conflicting_event", first + strings.Replace(completed, "event: response.completed", "event: response.incomplete", 1), true, false, false},
		{"conflicting_models", first + strings.Replace(completed, `"response":{`, `"model":"conflict","response":{`, 1), true, false, false},
		{"conflicting_tiers", strings.Replace(completed, `"response":{`, `"service_tier":"priority","response":{`, 1), false, true, false},
		{"conflicting_buffered_ids", nativeBillingEvent("response.created", `{"id":"resp_other","created_at":1}`) + completed, false, true, false},
		{"done_before_terminal", "data: [DONE]\n\n" + completed, false, true, false},
	} {
		for _, pass := range []bool{false, true} {
			t.Run(test.name+"/passthrough="+strconv.FormatBool(pass), func(t *testing.T) {
				body, _, decision := nativeBillingHTTP(t, pass, test.stream, test.buffered, test.compact, test.wire)
				require.Zero(t, decision.Calls)
				require.NotEmpty(t, decision.Reason)
				require.NotContains(t, body, `"cached_tokens":1152`)
				if test.name == "done" {
					require.Equal(t, test.wire, body)
				}
				if test.name == "two_data_lines" {
					require.Contains(t, body, "\ndata: {}\n\n")
				}
				if test.name == "unrenderable_compact" {
					require.NotContains(t, body, `"usage"`)
				}
			})
		}
	}
}
