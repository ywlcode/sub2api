//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestClientFacingProviderErrors(t *testing.T) {
	for _, msg := range []string{
		"dial tcp 10.1.2.3:9443: connection refused",
		"connect [fd00:abcd::1]:8443", "Post https://billing.private.svc.cluster.local/api",
		"lookup provider-internal.svc on localhost", "ACCOUNT_POOL_EMPTY",
		"dial tcp fd00::42:443", "NO_HEALTHY_UPSTREAM", "剩余额度不足", "insufficient_account_balance",
	} {
		require.Equal(t, ClientFacingUpstreamUnavailableMessage, ClientFacingUpstreamMessage(msg), msg)
	}
	for _, msg := range []string{"Invalid parameter input[112].action.type", "See https://docs.example.org/errors", "Try again in 20 seconds", "Invalid item [12]", "image quota exceeded"} {
		require.Equal(t, msg, ClientFacingUpstreamMessage(msg))
	}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	raw := []byte(`{"error":{"message":"failed","code":"INSUFFICIENT_BALANCE","param":"a.internal:8777"}}`)
	WriteOpenAIUpstreamClientError(c, 400, raw, "failed")
	require.Equal(t, 400, rec.Code)
	require.JSONEq(t, `{"error":{"type":"upstream_error","code":"upstream_error","message":"Upstream service temporarily unavailable"}}`, rec.Body.String())
	require.Contains(t, string(raw), "INSUFFICIENT_BALANCE")
	require.NotContains(t, string(buildOpenAIWSHTTPBridgeErrorEvent(400, "failed", raw)), "INSUFFICIENT_BALANCE")
	require.NotContains(t, buildOpenAIResponseFailedSSE("resp_1", "model", 1, raw, "failed"), "a.internal")
}

func TestClientFacingUpstreamFramePreservesProtocol(t *testing.T) {
	raw := `{"type":"response.failed","sequence_number":9007199254740993,"response":{"id":"resp_2","model":"m","status":"failed","created_at":42,"error":{"message":"failed","detail":[{"address":"http:\/\/10.9.8.7:443"}]}},"cause":"remaining_quota"}`
	frame := []byte(raw)
	safe := clientFacingUpstreamFrame(frame)
	require.Equal(t, raw, string(frame))
	require.Equal(t, "response.failed", gjson.GetBytes(safe, "type").String())
	require.Equal(t, "9007199254740993", gjson.GetBytes(safe, "sequence_number").Raw)
	require.Equal(t, "resp_2", gjson.GetBytes(safe, "response.id").String())
	require.Equal(t, "42", gjson.GetBytes(safe, "response.created_at").Raw)
	require.Equal(t, ClientFacingUpstreamUnavailableMessage, gjson.GetBytes(safe, "response.error.message").String())
	require.NotContains(t, string(safe), "10.9.8.7")
	require.NotContains(t, string(safe), "remaining_quota")
	flat := clientFacingUpstreamFrame([]byte(`{"type":"error","status":403,"code":"insufficient_balance","message":"no available account"}`))
	require.JSONEq(t, `{"type":"error","status":403,"code":"upstream_error","message":"Upstream service temporarily unavailable"}`, string(flat))
	for _, ordinary := range []string{
		`{"type":"response.output_text.delta","delta":"insufficient balance"}`,
		`{"type":"response.completed","response":{"error":null,"output":["10.22.33.44"]}}`,
		`{"type":"error","error":{"code":"invalid_value","param":"tools[2]","message":"Invalid parameter"}}`,
	} {
		require.Equal(t, ordinary, string(clientFacingUpstreamFrame([]byte(ordinary))))
		require.Equal(t, ordinary, string(clientFacingUpstreamJSON([]byte(ordinary))))
	}
}

func TestClientFacingForbiddenRulesMatchOriginal(t *testing.T) {
	for _, pass := range []bool{true, false} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		const source = `{"type":"error","status":403,"error":{"message":"Insufficient account balance","code":"INSUFFICIENT_BALANCE","param":"internal.local"}}`
		custom := "Please retry later"
		svc := &ErrorPassthroughService{}
		svc.setLocalCache([]*model.ErrorPassthroughRule{{
			ID: 1, Enabled: true, ErrorCodes: []int{403}, Keywords: []string{"Insufficient account balance"},
			MatchMode: model.MatchModeAll, PassthroughCode: true, PassthroughBody: pass, CustomMessage: &custom,
		}})
		BindErrorPassthroughService(c, svc)
		client, status, matched := rewriteOpenAIForbiddenErrorForClient(c, &Account{Platform: PlatformOpenAI}, []byte(source), 403)
		require.True(t, matched)
		require.Equal(t, 403, status)
		expected := custom
		if pass {
			expected = ClientFacingUpstreamUnavailableMessage
		}
		require.Equal(t, expected, gjson.GetBytes(client, "error.message").String())
		require.NotContains(t, string(client), "INSUFFICIENT_BALANCE")
		require.NotContains(t, string(client), "internal.local")
	}
}

func TestClientFacingPassthroughAfterOutputPreservesUsage(t *testing.T) {
	first := `data: {"type":"response.output_text.delta","delta":"partial"}` + "\n\n"
	failed := "event: response.failed\n" + `data: {"type":"response.failed","error":{"code":"insufficient_balance","message":"Insufficient account balance"},"usage":{"input_tokens":7,"output_tokens":2,"total_tokens":9}}` + "\n\n"
	result, rec, _, err := runPassthroughFlushTest(t, io.NopCloser(strings.NewReader(first+failed)), -1)
	require.Error(t, err)
	require.NotNil(t, result)
	require.Contains(t, rec.Body.String(), first)
	require.Contains(t, rec.Body.String(), ClientFacingUpstreamUnavailableMessage)
	require.NotContains(t, rec.Body.String(), "balance")
	require.Equal(t, 7, result.usage.InputTokens)
	require.Equal(t, 2, result.usage.OutputTokens)
}

func TestClientFacingRawChatAndMessagesStreams(t *testing.T) {
	const failure = `{"type":"error","error":{"code":"insufficient_balance","message":"Insufficient account balance"}}`
	for _, kind := range []string{"chat", "messages", "messages-multiline"} {
		t.Run(kind, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			req := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`)
			c.Request = httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(string(req)))
			data := "data: " + failure + "\n\n"
			if kind == "messages-multiline" {
				data = "event: error\n" + strings.Replace(data, `,"error"`, ",\ndata: \"error\"", 1)
			}
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(data))}
			if kind == "chat" {
				s := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: &httpUpstreamRecorder{resp: resp}}
				_, _ = s.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), req, "")
			} else {
				s := &GatewayService{}
				_, _ = s.handleStreamingResponseAnthropicAPIKeyPassthrough(context.Background(), resp, c, &Account{ID: 1}, time.Now(), "m")
			}
			require.Contains(t, rec.Body.String(), ClientFacingUpstreamUnavailableMessage)
			require.NotContains(t, rec.Body.String(), "balance")
			require.Equal(t, "Insufficient account balance", c.GetString(OpsUpstreamErrorMessageKey))
		})
	}
}

func TestClientFacingGeminiAndGrokErrors(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/v1beta/models/m:generateContent", nil)
	svc := &GeminiMessagesCompatService{}
	body := []byte(`{"error":{"code":400,"message":"Invalid request","details":[{"balance":0.22,"host":"10.0.0.2"}]}}`)
	err := svc.writeGeminiNativeUpstreamError(c, &Account{ID: 1, Platform: PlatformGemini}, &http.Response{StatusCode: 400, Header: http.Header{}}, body, "id", false)
	require.ErrorContains(t, err, "Invalid request")
	require.Equal(t, 400, rec.Code)
	require.Equal(t, "Invalid request", c.GetString(OpsUpstreamErrorMessageKey))
	require.JSONEq(t, `{"error":{"code":400,"status":"INVALID_ARGUMENT","message":"Upstream service temporarily unavailable"}}`, rec.Body.String())

	rec = httptest.NewRecorder()
	c, _ = gin.CreateTestContext(rec)
	writeGrokMediaErrorResponse(c, 400, "invalid_request_error", "failed", "account_pool_empty")
	require.Equal(t, 400, rec.Code)
	require.NotContains(t, rec.Body.String(), "account_pool")
	require.Contains(t, rec.Body.String(), ClientFacingUpstreamUnavailableMessage)
}

func TestClientFacingMessagesAfterOutput(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	req := []byte(`{"model":"gpt-5.4","max_tokens":32,"messages":[{"role":"user","content":"hello"}],"stream":true}`)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(req)))
	c.Request.Header.Set("Content-Type", "application/json")
	data := `data: {"type":"response.created","response":{"id":"resp_4","object":"response","model":"gpt-5.4","status":"in_progress","output":[]}}` + "\n\n" +
		`data: {"type":"response.output_text.delta","output_index":0,"content_index":0,"delta":"partial"}` + "\n\n" +
		`data: {"type":"error","error":{"type":"server_error","message":"dial tcp 10.7.8.9:8443"}}` + "\n\n" + "data: [DONE]\n\n"
	resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(data))}
	svc := &OpenAIGatewayService{cfg: rawChatCompletionsTestConfig(), httpUpstream: &httpUpstreamRecorder{resp: resp}}
	_, err := svc.ForwardAsAnthropic(context.Background(), c, rawChatCompletionsTestAccount(), req, "", "")
	require.Error(t, err)
	require.Contains(t, rec.Body.String(), "partial")
	require.Contains(t, rec.Body.String(), ClientFacingUpstreamUnavailableMessage)
	require.NotContains(t, rec.Body.String(), "10.7.8.9")
	require.Contains(t, c.GetString(OpsUpstreamErrorMessageKey), "10.7.8.9")
}
