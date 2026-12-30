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

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestClientFacingErrorStructuredFields(t *testing.T) {
	for _, body := range []string{
		`{"error":{"message":"Request failed","code":"insufficient_quota"}}`,
		`{"error":{"type":"no_available_accounts","message":"Request failed"}}`,
		`{"error":{"message":"Request failed","param":{"endpoint":"http://192.0.2.1:8080"}}}`,
		`{"message":"Request failed","details":[{"reason":"Insufficient team credit"}]}`,
	} {
		got, changed := redactClientVisibleErrorBody([]byte(body))
		require.True(t, changed)
		require.Equal(t, ClientFacingUpstreamUnavailableMessage, gjson.GetBytes(got, "error.message").String())
	}
	ordinary := ` {"error":{"code":"invalid_request_error","message":"See https://docs.example.com/errors","param":"max_tokens"}} `
	got, changed := redactClientVisibleErrorBody([]byte(ordinary))
	require.False(t, changed)
	require.Equal(t, ordinary, string(got))
}

func TestClientFacingErrorHTTP400AfterKeepalive(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, started := range []bool{false, true} {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		if started {
			c.Header("Content-Type", "text/event-stream")
			c.SSEvent("ping", gin.H{"type": "ping"})
			c.Writer.Flush()
		}
		raw := `{"error":{"message":"Request failed","code":"insufficient_quota"}}`
		svc := &GatewayService{cfg: &config.Config{}}
		_, err := svc.handleErrorResponse(context.Background(), &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(raw))}, c, &Account{ID: 1, Platform: PlatformAnthropic})
		require.Error(t, err)
		require.Contains(t, rec.Body.String(), ClientFacingUpstreamUnavailableMessage)
		require.NotContains(t, rec.Body.String(), "insufficient_quota")
		if started {
			require.Equal(t, 200, rec.Code)
			require.Contains(t, rec.Body.String(), "event:error")
		} else {
			require.Equal(t, 400, rec.Code)
		}
	}
}

func TestClientFacingErrorStreamAndBufferedBoundaries(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, route := range []string{"messages", "chat", "responses", "buffered-chat", "buffered-responses"} {
		t.Run(route, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			raw := `{"type":"error","error":{"type":"permission_error","message":"Request failed","code":"insufficient_quota"}}`
			payload := compatMessageStartEvent + compatTextBlockEvents + "event: error\ndata: " + raw + "\n\n"
			resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(payload))}
			svc := &GatewayService{cfg: &config.Config{}}
			var err error
			switch route {
			case "messages":
				_, err = svc.handleStreamingResponse(context.Background(), resp, c, &Account{ID: 1, Platform: PlatformAnthropic}, time.Now(), "m", "m", false)
			case "chat":
				_, err = svc.handleCCStreamingFromAnthropic(resp, c, "m", "m", nil, time.Now())
			case "responses":
				_, err = svc.handleResponsesStreamingResponse(resp, c, "m", "m", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
			case "buffered-chat":
				_, err = svc.handleCCBufferedFromAnthropic(resp, c, "m", "m", nil, time.Now())
			case "buffered-responses":
				_, err = svc.handleResponsesBufferedStreamingResponse(resp, c, "m", "m", nil, time.Now(), apicompat.ResponsesClientToolMapping{})
			}
			var semantic *sseStreamErrorEventError
			require.ErrorAs(t, err, &semantic)
			require.Equal(t, raw, semantic.RawData)
			require.NotContains(t, rec.Body.String(), "insufficient_quota")
			switch route {
			case "chat", "responses":
				require.Contains(t, rec.Body.String(), ClientFacingUpstreamUnavailableMessage)
				recorded, ok := GetOpsStreamError(c)
				require.True(t, ok)
				require.Equal(t, "Request failed", recorded.Message)
			case "buffered-chat", "buffered-responses":
				// The handler can still switch accounts until response data is written.
				require.Empty(t, rec.Body.String())
			}
		})
	}
}
