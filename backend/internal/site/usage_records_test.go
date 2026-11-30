package site

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestUsageRecordsSecondaryForwardsPrimaryLedgerAndHonorsLease(t *testing.T) {
	query := "start_time=1&end_time=2&cursor=signed%2Bcursor&format=csv"
	var calls int
	allowed := true
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		require.Equal(t, "/v1/usage/records", r.URL.Path)
		require.Equal(t, query, r.URL.RawQuery)
		require.Equal(t, "Bearer fixture-key", r.Header.Get("Authorization"))
		if !allowed {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("X-Next-Cursor", "next-page")
		w.Header().Set("X-Has-More", "true")
		_, _ = w.Write([]byte("primary-ledger"))
	}))
	defer primary.Close()
	manager, err := New(Config{Mode: Secondary, ID: "office", PrimaryURL: primary.URL, Token: strings.Repeat("x", 32), AllowHTTP: true}, &testStore{}, 1<<20)
	require.NoError(t, err)
	defer manager.Stop()
	now := time.Now()
	manager.now = func() time.Time { return now }
	manager.current.Store(&lease{expires: now.Add(ReplicaTTL)})
	router := gin.New()
	router.Use(manager.Ingress())
	router.GET("/v1/usage/records", func(c *gin.Context) { t.Error("secondary must not query its partial ledger"); c.Status(500) })
	request := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "/v1/usage/records?"+query, nil)
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		r = r.WithContext(ctx)
		r.Header.Set("Authorization", "Bearer fixture-key")
		router.ServeHTTP(w, r)
		return w
	}
	response := request()
	require.Equal(t, http.StatusOK, response.Code)
	require.Equal(t, "primary-ledger", response.Body.String())
	require.Equal(t, "next-page", response.Header().Get("X-Next-Cursor"))
	allowed = false
	require.Equal(t, http.StatusForbidden, request().Code, "primary revocation cannot fall back to a local snapshot")
	now = now.Add(ReplicaTTL)
	require.Equal(t, http.StatusServiceUnavailable, request().Code)
	require.Equal(t, 2, calls, "an expired lease must block forwarding")
}
