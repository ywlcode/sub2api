package admin

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type accountErrorsCacheRepo struct {
	service.UsageLogRepository
	errorCalls int
}

func (*accountErrorsCacheRepo) GetAccountWindowStatsBatch(context.Context, []int64, time.Time) (map[int64]*usagestats.AccountStats, error) {
	return map[int64]*usagestats.AccountStats{42: {Requests: 3}}, nil
}

func (r *accountErrorsCacheRepo) GetAccountUpstreamErrorCountsBatch(context.Context, []int64, time.Time) (map[int64]int64, error) {
	r.errorCalls++
	return map[int64]int64{42: 7}, nil
}

func (*accountErrorsCacheRepo) GetAccountDailyUpstreamErrorCounts(context.Context, int64, time.Time, time.Time) (map[string]int64, error) {
	panic("daily error query is not used by today stats")
}

func TestAccountTodayStatsCacheHonorsMonitoringToggleAndETag(t *testing.T) {
	previousCache := accountTodayStatsBatchCache
	accountTodayStatsBatchCache = newSnapshotCache(time.Minute)
	t.Cleanup(func() { accountTodayStatsBatchCache = previousCache })
	repo := &accountErrorsCacheRepo{}
	ops := new(service.OpsService)
	ops.SetMonitoringEnabled(true)
	usage := service.ProvideAccountUsageService(nil, repo, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, ops)
	h := &AccountHandler{accountUsageService: usage}
	router := gin.New()
	router.POST("/stats", h.GetBatchTodayStats)
	request := func(etag string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/stats", strings.NewReader(`{"account_ids":[42]}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("If-None-Match", etag)
		router.ServeHTTP(w, r)
		return w
	}
	enabled := request("")
	require.Equal(t, http.StatusOK, enabled.Code)
	require.Contains(t, enabled.Body.String(), `"upstream_errors":7`)
	require.Equal(t, 1, repo.errorCalls)
	require.Equal(t, http.StatusNotModified, request(enabled.Header().Get("ETag")).Code)
	ops.SetMonitoringEnabled(false)
	disabled := request(enabled.Header().Get("ETag"))
	require.Equal(t, http.StatusOK, disabled.Code, "a stale enabled ETag cannot preserve the count")
	require.NotContains(t, disabled.Body.String(), "upstream_errors")
	require.Contains(t, disabled.Body.String(), `"requests":3`)
	require.Equal(t, 1, repo.errorCalls, "disabled monitoring must not query error logs")
	require.Equal(t, http.StatusNotModified, request(disabled.Header().Get("ETag")).Code)
	ops.SetMonitoringEnabled(true)
	reenabled := request(disabled.Header().Get("ETag"))
	require.Equal(t, http.StatusOK, reenabled.Code)
	require.Contains(t, reenabled.Body.String(), `"upstream_errors":7`)
}
