package admin

import (
	"context"
	"database/sql"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/repository" //nolint:depguard // SQL-mocked handler wiring exercises the repository boundary without a live database.
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestUpstreamChannelEntityObserverCannotBindThroughAccountCreation(t *testing.T) {
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Request = c.Request.WithContext(service.WithObserverScope(c.Request.Context(), []int64{1}))
	})
	r.POST("/accounts", (&AccountHandler{}).Create)
	req := httptest.NewRequest("POST", "/accounts", strings.NewReader(`{"name":"test","platform":"anthropic","type":"apikey","credentials":{},"upstream_channel_id":1,"confirm_upstream_channel_binding":true}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, 403, w.Code)
	require.Contains(t, w.Body.String(), "OBSERVER_SCOPE_FORBIDDEN")
}

type channelPolicyNotifications struct{ count int }

func (n *channelPolicyNotifications) NotifyUpdate(context.Context) error {
	n.count++
	return nil
}
func (*channelPolicyNotifications) SubscribeUpdates(context.Context, func()) {}

func TestUpstreamChannelBillingAdmin(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	notifications := &channelPolicyNotifications{}
	svc := service.NewChannelService(repository.NewChannelRepository(db), nil, nil, nil, notifications)
	h := NewChannelHandler(svc, nil, nil)
	r := gin.New()
	r.GET("/channels", h.ListUpstreamChannels)
	r.GET("/channels/:id", h.GetUpstreamChannel)
	r.POST("/channels", h.MutateUpstreamChannel)
	r.PUT("/channels/:id", h.MutateUpstreamChannel)
	request := func(method, path, body string, status int) gjson.Result {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, w.Body.String())
		return gjson.ParseBytes(w.Body.Bytes())
	}
	const policy = `{"mode":"whitelist","blacklist":[],"whitelist":["codex","hapi"]}`
	columns := []string{"id", "code", "name", "remark", "revision", "members", "prompt_cache_shadow_enabled", "prompt_cache_billing_mode", "prompt_cache_client_policy"}
	row := func(rev int) *sqlmock.Rows {
		return sqlmock.NewRows(columns).AddRow(7, "alpha", "Alpha", "", rev, 0, false, "max_cache", policy)
	}
	checkCapability := func(supported bool) {
		t.Helper()
		mock.ExpectBegin()
		mock.ExpectQuery("SELECT count").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectQuery("SELECT c.id").WillReturnRows(sqlmock.NewRows(columns))
		mock.ExpectCommit()
		page := request("GET", "/channels", "", 200).Get("data")
		require.Equal(t, "[]", page.Get("items").Raw)
		mock.ExpectQuery("SELECT c.id").WithArgs(int64(7)).WillReturnRows(row(3))
		detail := request("GET", "/channels/7", "", 200).Get("data")
		require.Equal(t, "max_cache", detail.Get("prompt_cache_billing_mode").String())
		require.JSONEq(t, policy, detail.Get("prompt_cache_client_policy").Raw)
		for _, result := range []gjson.Result{page, detail} {
			flag := result.Get("prompt_cache_billing_supported")
			require.True(t, flag.Exists())
			require.Equal(t, supported, flag.Bool())
		}
	}
	checkCapability(true)
	const create = `{"code":"alpha","name":"Alpha","confirm":true,"prompt_cache_billing_mode":"max_cache","prompt_cache_client_policy":` + policy + `}`
	mock.ExpectQuery("INSERT INTO upstream_channels").WithArgs("alpha", "Alpha", "", false, "max_cache", policy).WillReturnRows(row(1))
	created := request("POST", "/channels", create, 200).Get("data")
	require.True(t, created.Get("prompt_cache_billing_supported").Bool())
	require.False(t, created.Get("prompt_cache_shadow_enabled").Bool())
	require.Equal(t, "max_cache", created.Get("prompt_cache_billing_mode").String())
	require.JSONEq(t, policy, created.Get("prompt_cache_client_policy").Raw)

	const legacyPut = `{"name":"Alpha","revision":3,"confirm":true}`
	mock.ExpectQuery("UPDATE upstream_channels").WithArgs(int64(7), "Alpha", "", int64(3), "", nil, nil, nil).WillReturnRows(row(4))
	saved := request("PUT", "/channels/7", legacyPut, 200).Get("data")
	require.Equal(t, "max_cache", saved.Get("prompt_cache_billing_mode").String())
	require.True(t, saved.Get("prompt_cache_billing_supported").Bool())
	require.JSONEq(t, policy, saved.Get("prompt_cache_client_policy").Raw)
	request("PUT", "/channels/7", `{"name":"Alpha","revision":4,"confirm":true,"prompt_cache_client_policy":{"mode":"invalid","blacklist":[],"whitelist":[]}}`, 400)
	request("PUT", "/channels/7", `{"name":"Alpha","revision":4,"confirm":true,"prompt_cache_billing_mode":"future_mode"}`, 400)
	mock.ExpectQuery("UPDATE upstream_channels").WillReturnError(sql.ErrNoRows)
	request("PUT", "/channels/7", legacyPut, 409)
	require.Equal(t, 2, notifications.count, "only the successful edits invalidated the snapshot")
	mock.ExpectQuery("UPDATE upstream_channels").WillReturnError(io.ErrUnexpectedEOF)
	request("PUT", "/channels/7", legacyPut, 500)
	require.Equal(t, 3, notifications.count, "an uncertain write fences stale billing policies")
	const policyPut = `{"name":"Alpha","revision":4,"confirm":true,"prompt_cache_client_policy":` + policy + `}`
	mock.ExpectQuery("UPDATE upstream_channels").WithArgs(int64(7), "Alpha", "", int64(4), "", nil, nil, policy).WillReturnRows(row(5))
	request("PUT", "/channels/7", policyPut, 200)
	require.Equal(t, 4, notifications.count, "a policy-only edit invalidates pricing snapshots")

	svc.UseSiteReplica()
	checkCapability(false)
	denied := request("POST", "/channels", create, 403)
	require.Equal(t, "UPSTREAM_CHANNEL_BILLING_UNSUPPORTED", denied.Get("reason").String())
	request("PUT", "/channels/7", `{"name":"Alpha","revision":4,"confirm":true,"prompt_cache_billing_mode":"max_cache"}`, 403)
	request("PUT", "/channels/7", policyPut, 403)
	shadow := request("PUT", "/channels/7", `{"name":"Alpha","revision":4,"confirm":true,"prompt_cache_shadow_enabled":true}`, 403)
	require.Equal(t, "UPSTREAM_CHANNEL_BILLING_UNSUPPORTED", shadow.Get("reason").String())
	mock.ExpectQuery("UPDATE upstream_channels").WithArgs(int64(7), "Alpha", "", int64(4), "", nil, nil, nil).WillReturnRows(row(5))
	request("PUT", "/channels/7", `{"name":"Alpha","revision":4,"confirm":true}`, 200)
	require.Equal(t, 5, notifications.count, "replicas can still rename channels")
	require.NoError(t, mock.ExpectationsWereMet())
}
