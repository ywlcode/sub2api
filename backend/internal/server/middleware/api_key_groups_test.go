//go:build unit

package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type multiGroupFailureProbe struct {
	groups    []int64
	diagnosis service.ModelAvailabilityDiagnosis
}

func (p *multiGroupFailureProbe) ProbeAPIKeyGroup(_ context.Context, group *service.Group, _, _ string) (service.APIKeyGroupAvailability, error) {
	p.groups = append(p.groups, group.ID)
	return service.APIKeyGroupAvailability{DiagnoseModel: func() service.ModelAvailabilityDiagnosis { return p.diagnosis }}, nil
}

func TestMultiGroupExhaustedSubscriptionErrorResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{RunMode: config.RunModeStandard}
	now := time.Now()
	limit := 10.0
	groups := map[int64]*service.Group{
		1: {ID: 1, Status: service.StatusActive, Platform: service.PlatformComposite, SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: &limit},
		2: {ID: 2, Status: service.StatusActive, Platform: service.PlatformComposite},
	}
	subs := &stubUserSubscriptionRepo{getActive: func(context.Context, int64, int64) (*service.UserSubscription, error) {
		return &service.UserSubscription{ID: 20, UserID: 7, GroupID: 1, Status: service.SubscriptionStatusActive, ExpiresAt: now.Add(time.Hour),
			DailyWindowStart: &now, WeeklyWindowStart: &now, MonthlyWindowStart: &now, DailyUsageUSD: limit}, nil
	}}
	subscriptions := service.NewSubscriptionService(nil, subs, nil, nil, cfg)
	t.Cleanup(subscriptions.Stop)
	for _, tc := range []struct {
		path    string
		balance float64
		status  int
		code    string
	}{
		{"/v1/chat/completions", 10, 404, "model_not_found"},
		{"/v1/responses", 10, 404, "model_not_found"},
		{"/v1/messages", 10, 404, "not_found_error"},
		{"/v1beta/models/missing:generateContent", 10, 404, "NOT_FOUND"},
		{"/v1/responses", 10, 503, "NO_AVAILABLE_API_KEY_GROUP"},
		{"/v1/responses", 0, 429, "DAILY_LIMIT_EXCEEDED"},
	} {
		t.Run(tc.path+"/"+tc.code, func(t *testing.T) {
			key := &service.APIKey{ID: 10, Key: "group-error-test", UserID: 7, Status: service.StatusActive, GroupIDs: []int64{1, 2},
				GroupID: &groups[1].ID, Group: groups[1], User: &service.User{ID: 7, Status: service.StatusActive, Balance: tc.balance}}
			keys := service.NewAPIKeyService(&stubApiKeyRepo{getByKey: func(context.Context, string) (*service.APIKey, error) {
				return key, nil
			}}, nil, modelListGroupRepo{groups: groups}, subs, nil, nil, cfg)
			probe := &multiGroupFailureProbe{diagnosis: service.ModelAvailabilityDiagnosis{Complete: true, HasAccountsInPool: true, HasModelSupport: tc.status == 503}}
			keys.SetGroupRouter(probe)
			auth := gin.HandlerFunc(NewAPIKeyAuthMiddleware(keys, subscriptions, cfg))
			pattern := tc.path
			if strings.HasPrefix(tc.path, "/v1beta/") {
				auth = APIKeyAuthWithSubscriptionGoogle(keys, subscriptions, cfg)
				pattern = "/v1beta/models/*modelAction"
			}
			r := gin.New()
			r.POST(pattern, func(c *gin.Context) {
				c.Next()
				if tc.status == 404 {
					require.Equal(t, service.OpsClientBusinessLimitedReasonLocalModelConfiguration, service.OpsClientBusinessLimitedReason(c))
				}
			}, auth, func(*gin.Context) { t.Fatal("rejected request reached inference handler") })
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"model":"missing","stream":true}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+key.Key)
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			require.True(t, json.Valid(w.Body.Bytes()), w.Body.String())
			require.Contains(t, w.Body.String(), `"`+tc.code+`"`)
			if tc.balance == 0 {
				require.Empty(t, probe.groups)
			} else {
				require.Equal(t, []int64{2}, probe.groups)
			}

			if tc.path != "/v1/responses" || tc.balance == 0 {
				return // With no entitlement, authentication fails before the WS upgrade.
			}
			checkedFrame := false
			r.GET(tc.path, auth, func(c *gin.Context) {
				require.True(t, ResponsesWebSocketGroupPending(c))
				_, err := ResolveResponsesWebSocketGroup(c, []byte(`{"type":"response.create","model":"missing"}`))
				require.Error(t, err)
				reason, retryable := ResponsesWebSocketGroupFailure(c, err)
				require.Equal(t, tc.status == 503, retryable)
				require.Contains(t, reason, map[int]string{404: "model is not supported", 503: "currently available"}[tc.status])
				require.False(t, c.Writer.Written(), "do not write HTTP errors after the upgrade")
				checkedFrame = true
			})
			ws := httptest.NewRequest(http.MethodGet, tc.path, nil)
			ws.Header.Set("Upgrade", "websocket")
			ws.Header.Set("Connection", "Upgrade")
			ws.Header.Set("Authorization", "Bearer "+key.Key)
			r.ServeHTTP(httptest.NewRecorder(), ws)
			require.True(t, checkedFrame)
		})
	}
}

type modelListGroupRepo struct {
	service.GroupRepository
	groups map[int64]*service.Group
}

func (r modelListGroupRepo) GetByIDLite(_ context.Context, id int64) (*service.Group, error) {
	if group := r.groups[id]; group != nil {
		return group, nil
	}
	return nil, service.ErrGroupNotFound
}

type modelListGroupProbe struct {
	calls int
}

func (p *modelListGroupProbe) ProbeAPIKeyGroup(context.Context, *service.Group, string, string) (service.APIKeyGroupAvailability, error) {
	p.calls++
	return service.APIKeyGroupAvailability{}, nil
}

func TestAPIKeyModelListGroupSelection(t *testing.T) {
	gin.SetMode(gin.TestMode)
	paths := []string{"/v1/models", "/models", "/backend-api/codex/models"}
	for _, path := range paths {
		for _, scenario := range []string{
			"active subscription",
			"fallback after expired subscription",
			"fallback after inactive group",
			"all groups unauthorized",
			"invalid credential",
			"subscription quota does not block discovery",
		} {
			t.Run(path+"/"+scenario, func(t *testing.T) {
				now := time.Now()
				limit := 200.0
				primary := &service.Group{
					ID: 1, Platform: service.PlatformComposite, Status: service.StatusActive, Hydrated: true,
					SubscriptionType: service.SubscriptionTypeSubscription, DailyLimitUSD: &limit,
				}
				fallback := &service.Group{
					ID: 2, Platform: service.PlatformComposite, Status: service.StatusActive, Hydrated: true,
					SubscriptionType: service.SubscriptionTypeStandard,
				}
				key := &service.APIKey{
					ID: 10, UserID: 7, Key: "model-list-test-key", Status: service.StatusActive,
					GroupID: &primary.ID, GroupIDs: []int64{primary.ID, fallback.ID}, Group: primary,
					User: &service.User{ID: 7, Role: service.RoleUser, Status: service.StatusActive},
				}
				sub := &service.UserSubscription{
					ID: 20, UserID: key.UserID, GroupID: primary.ID, Status: service.SubscriptionStatusActive,
					ExpiresAt: now.Add(time.Hour), DailyUsageUSD: 100,
					DailyWindowStart: &now, WeeklyWindowStart: &now, MonthlyWindowStart: &now,
				}
				wantStatus, wantGroup := http.StatusOK, primary.ID
				credential := key.Key
				switch scenario {
				case "fallback after expired subscription":
					sub.ExpiresAt = now.Add(-time.Hour)
					key.User.Balance = 10
					wantGroup = fallback.ID
				case "fallback after inactive group":
					primary.Status = "inactive"
					key.User.Balance = 10
					wantGroup = fallback.ID
				case "all groups unauthorized":
					sub.ExpiresAt = now.Add(-time.Hour)
					fallback.IsExclusive = true
					wantStatus = http.StatusForbidden
				case "invalid credential":
					credential = "invalid-key"
					wantStatus = http.StatusUnauthorized
				case "subscription quota does not block discovery":
					sub.DailyUsageUSD = limit + 1
				}

				cfg := &config.Config{RunMode: config.RunModeStandard}
				keyRepo := &stubApiKeyRepo{getByKey: func(_ context.Context, credential string) (*service.APIKey, error) {
					if credential != key.Key {
						return nil, service.ErrAPIKeyNotFound
					}
					return key, nil
				}}
				subRepo := &stubUserSubscriptionRepo{getActive: func(context.Context, int64, int64) (*service.UserSubscription, error) {
					return sub, nil
				}}
				keys := service.NewAPIKeyService(keyRepo, nil, modelListGroupRepo{groups: map[int64]*service.Group{
					primary.ID: primary, fallback.ID: fallback,
				}}, subRepo, nil, nil, cfg)
				probe := &modelListGroupProbe{}
				keys.SetGroupRouter(probe)
				subscriptions := service.NewSubscriptionService(nil, subRepo, nil, nil, cfg)
				t.Cleanup(subscriptions.Stop)
				router := gin.New()
				router.Use(gin.HandlerFunc(NewAPIKeyAuthMiddleware(keys, subscriptions, cfg)))
				router.GET(path, func(c *gin.Context) {
					selected, ok := GetAPIKeyFromContext(c)
					require.True(t, ok)
					require.Equal(t, wantGroup, *selected.GroupID)
					c.Status(http.StatusOK)
				})

				w := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, path+"?client_version=0.164.0", nil)
				req.Header.Set("Authorization", "Bearer "+credential)
				router.ServeHTTP(w, req)

				require.Equal(t, wantStatus, w.Code, "%s", w.Body.String())
				require.Zero(t, probe.calls, "model lists must not depend on live inference accounts")
				require.Equal(t, primary.ID, *key.GroupID, "selection must not mutate the shared auth key")
			})
		}
	}
}

func TestAPIKeyModelListExceptionDoesNotBypassOtherRoutes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/v1/responses", `{"model":"gpt-test"}`},
		{http.MethodGet, "/v1/responses", ""},
		{http.MethodGet, "/responses", ""},
		{http.MethodGet, "/backend-api/codex/responses", ""},
		{http.MethodPost, "/v1/models", `{"model":"gpt-test"}`},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			groups := map[int64]*service.Group{
				1: {ID: 1, Status: service.StatusActive, Platform: service.PlatformComposite, Hydrated: true},
				2: {ID: 2, Status: service.StatusActive, Platform: service.PlatformComposite, Hydrated: true},
			}
			key := &service.APIKey{
				ID: 10, UserID: 7, Key: "test-key", Status: service.StatusActive,
				GroupID: &groups[1].ID, GroupIDs: []int64{1, 2}, Group: groups[1],
				User: &service.User{ID: 7, Status: service.StatusActive, Balance: 10},
			}
			cfg := &config.Config{RunMode: config.RunModeStandard}
			keys := service.NewAPIKeyService(&stubApiKeyRepo{getByKey: func(context.Context, string) (*service.APIKey, error) {
				return key, nil
			}}, nil, modelListGroupRepo{groups: groups}, nil, nil, nil, cfg)
			probe := &modelListGroupProbe{}
			keys.SetGroupRouter(probe)
			router := gin.New()
			router.Use(gin.HandlerFunc(NewAPIKeyAuthMiddleware(keys, nil, cfg)))
			router.Handle(tc.method, tc.path, func(c *gin.Context) { c.Status(http.StatusOK) })
			req := httptest.NewRequest(tc.method, strings.ReplaceAll(tc.path, ":model", "gpt-test"), strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+key.Key)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, http.StatusServiceUnavailable, w.Code, "%s", w.Body.String())
			require.Contains(t, w.Body.String(), "NO_AVAILABLE_API_KEY_GROUP")
			require.Equal(t, 2, probe.calls, "non-catalog routes must still probe both groups")
		})
	}
}
