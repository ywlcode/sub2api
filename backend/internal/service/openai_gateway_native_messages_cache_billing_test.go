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

const nativeMessagesTestUsage = `{"input_tokens":2043, "output_tokens":3,"cache_creation_input_tokens":3,"cache_read_input_tokens":2,"speed":"standard"}`
const nativeMessagesTestJSON = `{"id":"msg_one","type":"message","model":"provider","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":` + nativeMessagesTestUsage + `}`
const nativeMessagesTestStart = "event: message_start\ndata: " + `{"type":"message_start","message":{"id":"msg_one","model":"provider","usage":{"input_tokens":0,"cache_read_input_tokens":0,"output_tokens":0,"speed":"standard"}}}` + "\n\n"
const nativeMessagesTestText = "event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}` + "\n\n"
const nativeMessagesTestDelta = "event: message_delta\ndata:\t" + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":` + nativeMessagesTestUsage + `}` + "\n\n"
const nativeMessagesTestStop = "event: message_stop\ndata: " + `{"type":"message_stop"}` + "\n\n"

func serveNativeMessagesBilling(ctx context.Context, w http.ResponseWriter, reader io.ReadCloser, stream bool) (*OpenAIForwardResult, error) {
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Header("Content-Length", "98765")
	contentType := "application/json"
	if stream {
		contentType = "text/event-stream"
	}
	resp := &http.Response{StatusCode: http.StatusOK, Request: c.Request.WithContext(ctx), Body: reader, Header: http.Header{"Content-Type": {contentType}, "Content-Length": {"98765"}}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig()}
	account := nativeAnthropicTestAccount()
	if stream {
		return svc.handleNativeAnthropicStreamingResponse(context.Background(), resp, c, account, "client", "billed", "upstream", nil, time.Now())
	}
	return svc.handleNativeAnthropicBufferedResponse(context.Background(), resp, c, account, "client", "billed", "upstream", nil, time.Now())
}

func TestNativeMessagesCacheBillingReceipt(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run("stream="+strconv.FormatBool(stream), func(t *testing.T) {
			ctx, rec := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
			expectProjection := strings.NewReplacer(`"input_tokens":2043`, `"input_tokens":893`, `"cache_read_input_tokens":2`, `"cache_read_input_tokens":1152`)
			wire := nativeMessagesTestJSON
			terminal := "json"
			if stream {
				wire = nativeMessagesTestStart + nativeMessagesTestText + nativeMessagesTestDelta + nativeMessagesTestStop
				terminal = "message_stop"
			}
			writer := httptest.NewRecorder()
			r, err := serveNativeMessagesBilling(ctx, writer, io.NopCloser(strings.NewReader(wire)), stream)
			require.NoError(t, err)
			rec.finish(r)
			require.Equal(t, expectProjection.Replace(wire), writer.Body.String())
			if stream {
				require.Empty(t, writer.Result().Header.Get("Content-Length"))
			} else {
				require.Equal(t, strconv.Itoa(writer.Body.Len()), writer.Result().Header.Get("Content-Length"))
			}
			require.Equal(t, 1, rec.Calls)
			require.Empty(t, rec.Reason)
			require.True(t, rec.Raw.CacheReadKnown)
			require.Equal(t, 2048, rec.Raw.InputTokens)
			require.Equal(t, 3, rec.Raw.OutputTokens)
			require.Equal(t, 3, rec.Raw.CacheCreationInputTokens)
			require.Equal(t, 2, rec.Raw.CacheReadInputTokens)
			protectedUsage := rec.Raw
			protectedUsage.CacheReadKnown = false
			require.Equal(t, protectedUsage, r.Usage)
			require.True(t, rec.attempt.nativeCacheKnown)
			require.Equal(t, 2, rec.attempt.nativeCacheTokens)
			require.Same(t, r.CacheBilling, rec.Result.CacheBilling)
			require.Equal(t, "billed", rec.Result.BillingModel)
			require.Equal(t, "upstream", rec.Result.UpstreamModel)
			require.Equal(t, "provider", rec.Result.UpstreamResponseModel)
			require.Equal(t, "standard", rec.Result.UpstreamResponseServiceTier)
			require.Equal(t, "msg_one", rec.Result.ResponseID)
			require.Equal(t, terminal, rec.Result.UpstreamTerminalEvent)
		})
	}
}

func TestNativeMessagesCacheBillingForwardAsAnthropic(t *testing.T) {
	ctx, rec := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
	const body = `{"model":"k3","max_tokens":32,"stream":false,"messages":[{"role":"user","content":"hi"}]}`
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	upstream := &httpUpstreamRecorder{resp: &http.Response{
		Request: c.Request.WithContext(ctx), StatusCode: http.StatusOK,
		Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(nativeMessagesTestJSON)),
	}}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: upstream}
	r, err := svc.ForwardAsAnthropic(context.Background(), c, nativeAnthropicTestAccount(), []byte(body), "", "")
	require.NoError(t, err)
	require.Equal(t, "/anthropic/v1/messages", upstream.lastReq.URL.Path)
	require.Equal(t, "/v1/messages", r.UpstreamEndpoint)
	rec.finish(r)
	require.Equal(t, 1, rec.Calls)
	require.Equal(t, 2, r.Usage.CacheReadInputTokens)
	require.Contains(t, w.Body.String(), `"cache_read_input_tokens":1152`)
}

func TestNativeMessagesCacheBillingJSONFallback(t *testing.T) {
	for _, tc := range []struct{ name, old, new, reason string }{
		{"missing_stop", `"stop_reason":"end_turn",`, "", "unsuccessful_terminal"},
		{"truncated", `"end_turn"`, `"max_tokens"`, "unsuccessful_terminal"},
		{"foreign_stop", `"end_turn"`, `"stop"`, "unsuccessful_terminal"},
		{"unknown_read", `"cache_read_input_tokens":2,`, "", "invalid_upstream_usage"},
		{"duplicate", `"input_tokens":2043`, `"input_tokens":2043,"input_tokens":2043`, "invalid_upstream_usage"},
		{"inconsistent_total", `"input_tokens":2043`, `"input_tokens":2043,"total_tokens":2048`, "invalid_upstream_usage"},
		{"server_tool", `"speed":"standard"`, `"server_tool_use":{"web_search_requests":1}`, "ineligible_result"},
		{"image", `"type":"text"`, `"type":"image"`, "ineligible_result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, rec := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
			wire := strings.Replace(nativeMessagesTestJSON, tc.old, tc.new, 1)
			writer := httptest.NewRecorder()
			r, err := serveNativeMessagesBilling(ctx, writer, io.NopCloser(strings.NewReader(wire)), false)
			require.NoError(t, err)
			rec.finish(r)
			require.Zero(t, rec.Calls)
			require.Equal(t, tc.reason, rec.Reason)
			require.Equal(t, wire, writer.Body.String())
		})
	}
}

func TestNativeMessagesCacheBillingStreamFallback(t *testing.T) {
	start, delta, stop := nativeMessagesTestStart, nativeMessagesTestDelta, nativeMessagesTestStop
	realStart := strings.Replace(start, `"input_tokens":0`, `"input_tokens":2043`, 1)
	outputOnly := strings.Replace(delta, nativeMessagesTestUsage, `{"output_tokens":3}`, 1)
	for _, tc := range []struct {
		name, wire, reason string
		incomplete         bool
	}{
		{"real_start_split_usage", realStart + outputOnly + stop, "conflicting_message_start_usage", false},
		{"real_start_cumulative", realStart + delta + stop, "conflicting_message_start_usage", false},
		{"cache_in_start", strings.Replace(start, `"cache_read_input_tokens":0`, `"cache_read_input_tokens":2`, 1) + delta + stop, "conflicting_message_start_usage", false},
		{"start_alias", strings.Replace(start, `"input_tokens":0`, `"input_tokens":0,"cache_creation":{"ephemeral_5m_input_tokens":1}`, 1) + delta + stop, "conflicting_message_start_usage", false},
		{"missing_start", delta + stop, "unsuccessful_terminal", false},
		{"conflicting_identity", start + strings.Replace(delta, `"type":"message_delta"`, `"type":"message_delta","message_id":"other"`, 1) + stop, "conflicting_message_identity", false},
		{"visible_content_in_delta", start + strings.Replace(delta, `"stop_reason":"end_turn"`, `"stop_reason":"end_turn","text":"tail"`, 1) + stop, "unsupported_messages_delta", false},
		{"missing_input", start + outputOnly + stop, "invalid_upstream_usage", false},
		{"duplicate_delta", start + delta + delta + stop, "nonfinal_message_delta", false},
		{"interleaved_content", start + delta + nativeMessagesTestText + stop, "nonfinal_message_delta", false},
		{"crlf_real_start", strings.ReplaceAll(realStart+delta+stop, "\n", "\r\n"), "conflicting_message_start_usage", false},
		{"invalid_stop_reason", start + strings.Replace(delta, "end_turn", "max_tokens", 1) + stop, "unsuccessful_terminal", false},
		{"mismatched_event", start + strings.Replace(delta, "event: message_delta", "event: ping", 1) + stop, "invalid_upstream_event", false},
		{"repeated_event_header", start + "event: ping\n" + delta + stop, "unsupported_sse_frame", false},
		{"multiline_delta", start + strings.Replace(delta, `,"delta":`, ",\ndata: \"delta\":", 1) + stop, "unsupported_sse_frame", false},
		{"stop_with_usage", start + delta + strings.Replace(stop, `"message_stop"}`, `"message_stop","usage":{"cache_read_input_tokens":1}}`, 1), "conflicting_upstream_usage", false},
		{"sse_eof", start + delta, "incomplete_stream", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, rec := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
			writer := httptest.NewRecorder()
			r, err := serveNativeMessagesBilling(ctx, writer, io.NopCloser(strings.NewReader(tc.wire)), true)
			if tc.incomplete {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			rec.finish(r)
			require.Zero(t, rec.Calls)
			require.Equal(t, tc.reason, rec.Reason)
			require.Equal(t, tc.wire, writer.Body.String())
		})
	}
}

func TestNativeMessagesCacheBillingInterruptedCandidate(t *testing.T) {
	prefix := nativeMessagesTestStart + nativeMessagesTestText + nativeMessagesTestDelta
	for _, tc := range []struct {
		name     string
		reader   io.ReadCloser
		expected string
	}{
		{"partial_stop", io.NopCloser(strings.NewReader(prefix + strings.TrimSuffix(nativeMessagesTestStop, "\n"))), prefix},
		{"transport_reset", &openAIResponseFlushReadError{payload: []byte(prefix), err: io.ErrUnexpectedEOF}, prefix},
		{"upstream_error", io.NopCloser(strings.NewReader(prefix + "event: error\ndata: " + `{"type":"error","error":{"type":"api_error","message":"stream failed"}}` + "\n\n")), prefix + "event: error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, rec := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
			writer := httptest.NewRecorder()
			r, err := serveNativeMessagesBilling(ctx, writer, tc.reader, true)
			require.Error(t, err)
			rec.finish(r)
			require.Zero(t, rec.Calls)
			require.NotEmpty(t, rec.Reason)
			require.True(t, strings.HasPrefix(writer.Body.String(), tc.expected), writer.Body.String())
			require.NotContains(t, writer.Body.String(), `"cache_read_input_tokens":1152`)
			require.Equal(t, 2, r.Usage.CacheReadInputTokens)
		})
	}
}

func TestNativeMessagesCacheBillingVisibleBeforeStop(t *testing.T) {
	ctx, rec := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
	writer := newOpenAIResponseFlushRecorder()
	r, upstream := io.Pipe()
	defer r.Close()
	defer upstream.Close()
	type delivered struct {
		r   *OpenAIForwardResult
		err error
	}
	done := make(chan delivered, 1)
	go func() {
		result, err := serveNativeMessagesBilling(ctx, writer, r, true)
		done <- delivered{result, err}
	}()
	for i, frame := range []string{nativeMessagesTestStart, nativeMessagesTestText} {
		_, err := io.WriteString(upstream, frame)
		require.NoError(t, err)
		waitOpenAIResponseFlushCount(t, writer, i+1)
	}
	body, _ := writer.snapshot()
	require.Equal(t, nativeMessagesTestStart+nativeMessagesTestText, body)
	_, err := io.WriteString(upstream, nativeMessagesTestDelta+nativeMessagesTestStop)
	require.NoError(t, err)
	select {
	case got := <-done:
		require.NoError(t, got.err)
		rec.finish(got.r)
		require.Equal(t, 1, rec.Calls)
	case <-time.After(3 * time.Second):
		t.Fatal("message_stop did not flush and finish while the upstream connection remained open")
	}
}

func TestNativeMessagesCacheBillingZeroReadCRLF(t *testing.T) {
	ctx, rec := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
	rawDelta := strings.Replace(nativeMessagesTestDelta, `"cache_read_input_tokens":2`, `"cache_read_input_tokens":0`, 1)
	wire := strings.ReplaceAll(nativeMessagesTestStart+nativeMessagesTestText+rawDelta+nativeMessagesTestStop, "\n", "\r\n")
	writer := httptest.NewRecorder()
	r, err := serveNativeMessagesBilling(ctx, writer, io.NopCloser(strings.NewReader(wire)), true)
	require.NoError(t, err)
	rec.finish(r)
	require.Equal(t, 1, rec.Calls)
	require.True(t, rec.Raw.CacheReadKnown)
	require.Zero(t, rec.Raw.CacheReadInputTokens)
	clientDelta := strings.NewReplacer(`"input_tokens":2043`, `"input_tokens":891`, `"cache_read_input_tokens":0`, `"cache_read_input_tokens":1152`).Replace(rawDelta)
	require.Equal(t, strings.ReplaceAll(nativeMessagesTestStart+nativeMessagesTestText+clientDelta+nativeMessagesTestStop, "\n", "\r\n"), writer.Body.String())
}

func TestNativeMessagesCacheBillingRegionalFallback(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run("stream="+strconv.FormatBool(stream), func(t *testing.T) {
			ctx, rec := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
			ctx = context.WithValue(ctx, regionalMeterKey{}, &regionalMeterAttempt{})
			wire := nativeMessagesTestJSON
			if stream {
				wire = nativeMessagesTestStart + nativeMessagesTestDelta + nativeMessagesTestStop
			}
			writer := httptest.NewRecorder()
			r, err := serveNativeMessagesBilling(ctx, writer, io.NopCloser(strings.NewReader(wire)), stream)
			require.NoError(t, err)
			rec.finish(r)
			require.Zero(t, rec.Calls)
			require.Equal(t, "regional_cache_billing_unsupported", rec.Reason)
			require.Equal(t, wire, writer.Body.String())
			require.Equal(t, 2, r.Usage.CacheReadInputTokens)
			require.Equal(t, 2, rec.attempt.nativeCacheTokens)
		})
	}
}

func TestNativeMessagesCacheBillingDisconnectBeforeDelta(t *testing.T) {
	ctx, rec := cacheBillingWireTestContext(t, cacheBillingWirePrediction)
	writer := newOpenAIResponseFlushRecorder()
	writer.failAfterWrites = 1
	wire := nativeMessagesTestStart + nativeMessagesTestText + nativeMessagesTestDelta + nativeMessagesTestStop
	r, err := serveNativeMessagesBilling(ctx, writer, io.NopCloser(strings.NewReader(wire)), true)
	require.NoError(t, err)
	require.True(t, r.ClientDisconnect)
	rec.finish(r)
	require.Zero(t, rec.Calls)
	require.Equal(t, "client_disconnected", rec.Reason)
	require.Equal(t, 2, r.Usage.CacheReadInputTokens)
	body, _ := writer.snapshot()
	require.Equal(t, nativeMessagesTestStart, body)
}
