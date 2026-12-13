//go:build unit

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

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
