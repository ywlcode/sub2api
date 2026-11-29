package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/handler/admin/usagereport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestAdminReportNormalizedCohort(t *testing.T) {
	now := time.Date(2026, 11, 29, 10, 15, 0, 0, time.UTC)
	q := usageReportRequest{StartDate: "2026-10-31", EndDate: "2026-11-01", Timezone: "America/New_York", RequestType: "STREAM",
		Model: " A ", BillingMode: " image ", APIKeyID: 4, AccountID: 7, GroupID: 8, UserID: 3}
	spec, key, err := q.normalize(now)
	require.NoError(t, err)
	require.Equal(t, 49*time.Hour, spec.End.Sub(spec.Start))
	require.Equal(t, "2026-11-02T05:00:00Z", spec.End.Format(time.RFC3339))
	require.Equal(t, "A", spec.Filters.Model)
	require.Equal(t, "requested", spec.Filters.ModelFilterSource)
	require.Equal(t, "image", spec.Filters.BillingMode)
	no := false
	q.Stream = &no
	q.Model = "A"
	q.RequestType = "stream"
	_, same, err := q.normalize(now)
	require.NoError(t, err)
	require.Equal(t, key, same)
	for _, mutate := range []func(*usageReportRequest){
		func(r *usageReportRequest) { r.BillingMode = "token" }, func(r *usageReportRequest) { r.UpstreamModelMismatch = &no },
		func(r *usageReportRequest) { r.NativeCompactionV2 = &no }, func(r *usageReportRequest) { r.AccountID = 9 },
		func(r *usageReportRequest) { r.AsOf = "2026-11-01T03:41:12Z" }, func(r *usageReportRequest) { r.Platform = "unknown" },
		func(r *usageReportRequest) { r.Granularity = "day" }, func(r *usageReportRequest) { r.RequestID = "abc" },
		func(r *usageReportRequest) { r.Timezone = "America/Detroit" }, // same instants, different persisted calendar
	} {
		other := q
		mutate(&other)
		_, changed, err := other.normalize(now)
		require.NoError(t, err)
		require.NotEqual(t, key, changed)
	}
	q.EndDate = "2027-01-01"
	q.AsOf = now.Add(-time.Minute).Format(time.RFC3339)
	s, _, err := q.normalize(now)
	require.NoError(t, err)
	require.Equal(t, now.Add(-time.Minute), s.End)
	q.AsOf = "bad"
	_, _, err = q.normalize(now)
	require.Error(t, err)
	q.AsOf = ""
	q.StartDate = "2025-01-01"
	_, _, err = q.normalize(now)
	require.ErrorContains(t, err, "366")
	q.StartDate = "2026-11-28"
	q.AsOf = now.Add(time.Second).Format(time.RFC3339)
	s, k, err := q.normalize(now)
	require.NoError(t, err)
	require.Equal(t, now.Add(time.Second), s.End)
	_, replay, err := q.normalize(now.Add(time.Minute))
	require.NoError(t, err)
	require.Equal(t, k, replay)
	q.Timezone = "Local"
	_, _, err = q.normalize(now)
	require.ErrorContains(t, err, "timezone")
	q.Timezone = ""
	s, _, err = q.normalize(now)
	require.NoError(t, err)
	require.NotEmpty(t, s.Timezone)
	require.NotEqual(t, "Local", s.Timezone)
}

type coldReportReader struct{ service.AdminUsageReportReader }

func (coldReportReader) AdminReportCovered(context.Context, *sql.Tx, time.Time, time.Time, string) (bool, error) {
	return false, nil
}

type coldReportQueue struct{ reportJobs }

func (coldReportQueue) Find(context.Context, int64, string) (*usagereport.Job, error) {
	return nil, usagereport.ErrNotFound
}

func (coldReportQueue) Start(ctx context.Context, _ int64, _ string, _ json.RawMessage, _, _ time.Time) (*usagereport.Job, error) {
	if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > 8*time.Second {
		return nil, errors.New("unbounded enqueue")
	}
	return &usagereport.Job{Status: "pending"}, nil
}

func TestAdminReportColdSubmitSkipsAggregationAndPhaseCache(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	mock.ExpectBegin()
	mock.ExpectExec("SELECT set_config").WithArgs("America/New_York").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectRollback()
	r := adminUsageReports{db: db, reader: coldReportReader{}, jobs: coldReportQueue{},
		phases: func(context.Context, usagestats.UsageLogFilters) usagestats.RequestPhaseAverages {
			t.Fatal("cold POST reached the slow diagnostics path")
			return usagestats.RequestPhaseAverages{}
		}}
	end := time.Now()
	job, err := r.start(context.Background(), 19, "key", usageReportSpec{End: end, Start: end.AddDate(0, 0, -90), Timezone: "America/New_York"})
	require.NoError(t, err)
	require.Equal(t, "pending", job.Status)
	require.NoError(t, mock.ExpectationsWereMet())
}

type reportAccessJobs struct {
	reportJobs
	owner int64
	id    int64
	gets  int
}

func (j *reportAccessJobs) Get(_ context.Context, owner int64, id int64) (*usagereport.Job, error) {
	j.gets++
	if owner != j.owner || id != j.id {
		return nil, usagereport.ErrNotFound
	}
	return &usagereport.Job{ID: strconv.FormatInt(id, 10), Status: "running", Completed: 1, Total: 3}, nil
}

func (j *reportAccessJobs) Retry(ctx context.Context, owner int64, id int64) (*usagereport.Job, error) {
	return j.Get(ctx, owner, id)
}

func TestAdminReportReadAndRetryAuthorization(t *testing.T) {
	jobs := &reportAccessJobs{owner: 2, id: 321}
	h := &UsageHandler{reports: &adminUsageReports{jobs: jobs}}
	router := gin.New()
	router.Use(func(c *gin.Context) {
		if c.GetHeader("Authorization") != "" {
			owner := int64(2)
			if c.GetHeader("X-Test-Other") != "" {
				owner = 9
			}
			c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: owner})
			c.Set(string(middleware.ContextKeyUserRole), c.GetHeader("Authorization"))
			if c.GetHeader("X-Test-Scoped") != "" {
				c.Request = c.Request.WithContext(adminaccess.WithPrincipal(c.Request.Context(), &adminaccess.Principal{}))
			}
		}
		c.Next()
	})
	router.POST("/admin/usage/reports", h.CreateReport)
	router.GET("/admin/usage/reports/:id", h.GetReport)
	router.POST("/admin/usage/reports/:id/retry", h.RetryReport)
	jobID := strconv.FormatInt(jobs.id, 10)
	path := "/admin/usage/reports/" + jobID
	for _, tt := range []struct {
		role, scoped string
		want         int
	}{{"", "", 401}, {service.RoleObserver, "", 403}, {service.RoleUser, "", 403}, {service.RoleAdmin, "yes", 403}} {
		for _, endpoint := range []struct{ method, path string }{{"GET", path}, {"POST", path + "/retry"}, {"POST", "/admin/usage/reports"}} {
			req := httptest.NewRequest(endpoint.method, endpoint.path, strings.NewReader("{}"))
			req.Header.Set("Authorization", tt.role)
			req.Header.Set("X-Test-Scoped", tt.scoped)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, tt.want, w.Code)
		}
	}
	require.Zero(t, jobs.gets)
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", service.RoleAdmin)
	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, 202, w.Code)
		require.Contains(t, w.Header().Get("Cache-Control"), "no-store")
		require.NotContains(t, w.Body.String(), "result")
	}
	require.Equal(t, 2, jobs.gets)
	req.Header.Set("X-Test-Other", "1")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, 404, w.Code)
	require.Contains(t, w.Body.String(), "USAGE_REPORT_NOT_FOUND")
	require.NotContains(t, w.Body.String(), jobID)
	retry := httptest.NewRequest(http.MethodPost, path+"/retry", nil)
	retry.Header = req.Header.Clone()
	w = httptest.NewRecorder()
	router.ServeHTTP(w, retry)
	require.Equal(t, 404, w.Code)
	require.NotContains(t, w.Body.String(), jobID)
	for _, invalid := range []string{"abc", "0", "-1", "9223372036854775808"} {
		for _, route := range []struct{ method, suffix string }{{"GET", ""}, {"POST", "/retry"}} {
			badID := httptest.NewRequest(route.method, "/admin/usage/reports/"+invalid+route.suffix, nil)
			badID.Header.Set("Authorization", service.RoleAdmin)
			w = httptest.NewRecorder()
			router.ServeHTTP(w, badID)
			require.Equal(t, 404, w.Code)
			require.Contains(t, w.Body.String(), "USAGE_REPORT_NOT_FOUND")
		}
	}
	require.Equal(t, 4, jobs.gets)
	// A caller cannot override the authenticated owner through the POST body.
	req = httptest.NewRequest(http.MethodPost, "/admin/usage/reports", strings.NewReader(`{"owner":2}`))
	req.Header.Set("Authorization", service.RoleAdmin)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, 400, w.Code)
}

func TestAdminReportMergeRejectsIncompleteOrUnknownParts(t *testing.T) {
	for _, parts := range [][]json.RawMessage{nil, {json.RawMessage(`{"version":1,"rows":[]}`)}, {json.RawMessage(`{"version":2,"rows":[],"phases":{}}`)}, {json.RawMessage(`{"version":1,"rows":[{"kind":"unknown"}],"phases":{}}`)}} {
		_, err := mergeUsageReportParts(func(yield func(json.RawMessage, error) bool) {
			for _, part := range parts {
				if !yield(part, nil) {
					return
				}
			}
		})
		require.Error(t, err)
	}
}

func TestAdminReportMergePropagatesStreamFailureAfterValidPart(t *testing.T) {
	readErr := errors.New("lost database cursor before its final row")
	result, err := mergeUsageReportParts(func(yield func(json.RawMessage, error) bool) {
		if yield(json.RawMessage(`{"version":1,"rows":[],"phases":{}}`), nil) {
			require.False(t, yield(nil, readErr))
		}
	})
	require.ErrorIs(t, err, readErr)
	require.Nil(t, result)
}
