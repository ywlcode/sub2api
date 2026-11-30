package routes

import (
	"github.com/Wei-Shaw/sub2api/internal/handler"
	adminhandler "github.com/Wei-Shaw/sub2api/internal/handler/admin"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"testing"
)

func TestRetiredVipCreditRoutesAreUnavailable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/admin")
	g.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 20})
		c.Set(string(middleware.ContextKeyUserRole), service.RoleUser)
		c.Next()
	})
	registerUserManagementRoutes(g, &handler.Handlers{Admin: &handler.AdminHandlers{User: &adminhandler.UserHandler{}, UserAttribute: &adminhandler.UserAttributeHandler{}}})
	for _, x := range []struct{ method, path string }{{"GET", "/admin/users/1/auto-credit"}, {"PUT", "/admin/users/1/auto-credit"}, {"POST", "/admin/users/1/auto-credit/2/settle"}} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(x.method, x.path, nil))
		require.Equal(t, 404, w.Code, x.path)
	}
}

func TestRetiredPerformanceRoutesAreUnavailable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	g := r.Group("/admin")
	h := &handler.Handlers{Admin: &handler.AdminHandlers{
		Account: &adminhandler.AccountHandler{},
		Setting: &adminhandler.SettingHandler{},
	}}
	stepUp := middleware.StepUpAuthMiddleware(func(c *gin.Context) { c.Next() })
	registerAccountRoutes(g, h, stepUp)
	registerSettingsRoutes(g, h, stepUp)
	for _, request := range []struct{ method, path string }{
		{"POST", "/admin/accounts/performance"},
		{"PUT", "/admin/accounts/1/performance"},
		{"POST", "/admin/accounts/1/performance/release"},
		{"GET", "/admin/accounts/1/performance/events"},
		{"GET", "/admin/settings/account-performance"},
		{"PUT", "/admin/settings/account-performance"},
	} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(request.method, request.path, nil))
		require.Equal(t, 404, w.Code, request.path)
	}
}
