//go:build unit

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type gatewayModelStatsRepo struct{ userUsageRepoCapture }

func (*gatewayModelStatsRepo) GetAPIKeyDashboardStats(context.Context, int64) (*usagestats.UserDashboardStats, error) {
	return &usagestats.UserDashboardStats{}, nil
}

func TestGatewayUsagePublicModelStats(t *testing.T) {
	models := []usagestats.ModelStat{{
		Model: "requested-model", Requests: 2, InputTokens: 10, OutputTokens: 20,
		CacheCreationTokens: 3, CacheReadTokens: 4, TotalTokens: 37,
		Cost: 1.25, ActualCost: 0.75, AccountCost: 0.375,
	}}
	for _, tc := range []struct {
		name   string
		key    service.APIKey
		branch string
		models []usagestats.ModelStat
	}{
		{"wallet", service.APIKey{}, "balance", models},
		{"subscription", service.APIKey{Group: &service.Group{SubscriptionType: service.SubscriptionTypeSubscription}}, "subscription", models},
		{"quota", service.APIKey{Quota: 5}, "quota", models},
		{"no model usage", service.APIKey{Quota: 5}, "quota", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.key.ID, tc.key.UserID, tc.key.Status = 17, 42, service.StatusAPIKeyActive
			repo := &gatewayModelStatsRepo{userUsageRepoCapture{modelStats: tc.models}}
			h := &GatewayHandler{
				usageService: service.NewUsageService(repo, nil, nil, nil),
				userService:  service.NewUserService(&userHandlerRepoStub{user: &service.User{ID: tc.key.UserID, Balance: 10}}, nil, nil, nil),
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
			c.Set(string(middleware.ContextKeyAPIKey), &tc.key)
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: tc.key.UserID})
			if tc.key.Group != nil {
				c.Set(string(middleware.ContextKeySubscription), &service.UserSubscription{})
			}
			h.Usage(c)

			require.Equal(t, http.StatusOK, rec.Code)
			var body map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			require.Contains(t, body, tc.branch)
			if len(tc.models) == 0 {
				require.NotContains(t, body, "model_stats")
				return
			}
			require.JSONEq(t, `[{"model":"requested-model","requests":2,"input_tokens":10,"output_tokens":20,
				"cache_creation_tokens":3,"cache_read_tokens":4,"total_tokens":37,"cost":1.25,"actual_cost":0.75}]`, string(body["model_stats"]))
		})
	}
}
