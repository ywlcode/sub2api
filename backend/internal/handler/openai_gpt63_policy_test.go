//go:build unit

package handler

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGPT63ResponsesInvalidEffortWritesOneClientError(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, effort, heartbeat string
		stream                  bool
	}{
		{"non_stream", "none", "", false},
		{"stream_before_first_byte", "persistent", "", true},
		{"slot_wait_heartbeat", "none", "slot", true},
		{"compact_heartbeat", "persistent", "compact", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupOpsErrorLogTestQueue(t, 2)
			upstream := newAstraProCapturedUpstream()
			h := newOpenAIResponsesFailoverTestHandler(t, upstream, service.Account{
				ID: 1, Platform: service.PlatformOpenAI, Type: service.AccountTypeAPIKey,
				Status: service.StatusActive, Schedulable: true,
				Credentials: map[string]any{"api_key": "fixture"},
				Extra:       map[string]any{"openai_responses_supported": true},
			})
			body := fmt.Sprintf(`{"model":"gpt-6.3-astra","input":"hello","stream":%t,"reasoning":{"effort":%q}}`, tc.stream, tc.effort)
			fixture, rec := newAstraProFailoverContext(t, body)
			router := gin.New()
			router.Use(OpsErrorLoggerMiddleware(service.NewOpsService(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)))
			router.POST("/v1/responses", func(c *gin.Context) {
				for key, value := range fixture.Keys {
					c.Set(key, value)
				}
				switch tc.heartbeat {
				case "slot":
					c.Header("Content-Type", "text/event-stream; charset=utf-8")
					_, err := c.Writer.WriteString(": keepalive\n\n")
					require.NoError(t, err)
					c.Writer.Flush()
				case "compact":
					service.MarkOpenAICompactClientStream(c)
					stop := service.StartOpenAICompactSSEKeepalive(c, time.Millisecond)
					defer stop()
					require.Eventually(t, c.Writer.Written, time.Second, time.Millisecond)
				}
				h.Responses(c)
			})
			router.ServeHTTP(rec, fixture.Request)
			urls, _, _ := upstream.snapshot()
			require.Empty(t, urls)
			message := fmt.Sprintf(`gpt-6.3-astra does not support reasoning effort %q; use low, medium, high, xhigh or max`, tc.effort)
			if tc.heartbeat == "" {
				require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
				require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
				require.JSONEq(t, fmt.Sprintf(`{"error":{"type":"invalid_request_error","message":%q}}`, message), rec.Body.String())
			} else {
				require.Equal(t, http.StatusOK, rec.Code)
				require.Contains(t, rec.Header().Get("Content-Type"), "text/event-stream")
				frames := strings.Split(strings.TrimSuffix(rec.Body.String(), "\n\n"), "\n\n")
				require.GreaterOrEqual(t, len(frames), 2)
				for _, frame := range frames[:len(frames)-1] {
					require.Equal(t, ": keepalive", frame)
				}
				payload, ok := strings.CutPrefix(frames[len(frames)-1], "event: response.failed\ndata: ")
				require.True(t, ok)
				require.True(t, json.Valid([]byte(payload)), payload)
				require.Equal(t, "response.failed", gjson.Get(payload, "type").String())
				require.Equal(t, "failed", gjson.Get(payload, "response.status").String())
				require.Equal(t, "invalid_request_error", gjson.Get(payload, "response.error.code").String())
				require.Equal(t, message, gjson.Get(payload, "response.error.message").String())
			}
			require.Equal(t, int64(1), OpsErrorLogQueueLength())
			entry := (<-opsErrorLogQueue).entry
			require.Equal(t, http.StatusBadRequest, entry.StatusCode)
			require.Equal(t, "invalid_request_error", entry.ErrorType)
			require.Equal(t, message, entry.ErrorMessage)
			require.Equal(t, "request", entry.ErrorPhase)
			require.Equal(t, "client", entry.ErrorOwner)
			require.Equal(t, "client_request", entry.ErrorSource)
			require.True(t, entry.IsBusinessLimited)
			require.Nil(t, entry.AccountID)
			require.Nil(t, entry.UpstreamStatusCode)
			require.Nil(t, entry.UpstreamErrorMessage)
			require.Empty(t, entry.UpstreamErrors)
		})
	}
}

func TestEnsureForwardErrorResponseSkipsCommittedPolicyDeniedResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &OpenAIGatewayHandler{}

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{}`))

	// Simulate post-mapping policy denial writing a 403 JSON response with
	// MarkResponseCommitted(c) set. ensureForwardErrorResponse must NOT append a
	// fallback SSE response.failed frame onto the JSON body.
	service.MarkResponseCommitted(c)
	c.JSON(http.StatusForbidden, gin.H{
		"error": gin.H{
			"type":    "permission_error",
			"message": `reasoning effort "disabled" exceeds this group's limit of "high"`,
		},
	})

	wroteFallback := h.ensureForwardErrorResponse(c, false)
	require.False(t, wroteFallback)
	require.Equal(t, http.StatusForbidden, recorder.Code)
	require.NotContains(t, recorder.Body.String(), "event: response.failed")
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(recorder.Body.Bytes(), &decoded))
}
