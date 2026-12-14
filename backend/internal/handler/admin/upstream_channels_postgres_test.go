package admin

import (
	"database/sql"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/repository" //nolint:depguard // PostgreSQL integration fixture verifies handler and repository behavior together.
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/gin-gonic/gin"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Exercise admin writes and cached gateway lookups against the same session-local tables.
func TestUpstreamChannelBillingAdminPostgres(t *testing.T) {
	dsn := os.Getenv("UPSTREAM_CHANNEL_TEST_POSTGRES_DSN")
	if dsn == "" {
		dsn = os.Getenv("SUB2API_TEST_POSTGRES_DSN")
	}
	if dsn == "" {
		t.Skip("set UPSTREAM_CHANNEL_TEST_POSTGRES_DSN to a disposable PostgreSQL fixture")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.SetMaxOpenConns(1)
	ctx := t.Context()
	_, err = db.ExecContext(ctx, `CREATE TEMP TABLE accounts(id BIGINT PRIMARY KEY,name TEXT,platform TEXT,deleted_at TIMESTAMPTZ);
		SET search_path TO pg_temp;
		INSERT INTO accounts VALUES(1,'Test','openai',NULL)`)
	require.NoError(t, err)
	for _, file := range []string{"312_upstream_channel_entities.sql", "396_upstream_channel_prompt_cache_shadow.sql", "397_upstream_channel_prompt_cache_billing_mode.sql", "402_upstream_channel_prompt_cache_client_policy.sql"} {
		migration, err := migrations.FS.ReadFile(file)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, strings.ReplaceAll(string(migration), "CREATE TABLE IF NOT EXISTS", "CREATE TEMP TABLE IF NOT EXISTS"))
		require.NoError(t, err)
	}
	svc := service.NewChannelService(repository.NewChannelRepository(db), nil, nil, nil, nil)
	h := NewChannelHandler(svc, nil, nil)
	router := gin.New()
	router.POST("/upstream-channels", h.MutateUpstreamChannel)
	router.PUT("/upstream-channels/:id", h.MutateUpstreamChannel)
	router.PUT("/upstream-channel-bindings", h.BindUpstreamChannelAccounts)
	write := func(method, path, body string, status int) gjson.Result {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		require.Equal(t, status, w.Code, w.Body.String())
		return gjson.GetBytes(w.Body.Bytes(), "data")
	}
	checkPolicy := func(channelID, version int64, logging bool, policy string) {
		t.Helper()
		// Shorter than the five-second TTL: each write has to invalidate the old snapshot.
		require.Eventually(t, func() bool {
			id, observe, mode, rev := svc.PromptCachePolicyForAccount(ctx, 1)
			return id == channelID && rev == version && observe == logging && mode == policy
		}, time.Second, time.Millisecond)
	}

	maxChannel := write("POST", "/upstream-channels", `{"code":"max","name":"Max","prompt_cache_billing_mode":"max_cache","confirm":true}`, 200)
	maxID := maxChannel.Get("id").Int()
	require.Positive(t, maxID)
	require.Equal(t, "blacklist", maxChannel.Get("prompt_cache_client_policy.mode").String())
	require.Equal(t, "codex", maxChannel.Get("prompt_cache_client_policy.whitelist.0").String())
	initial := write("PUT", "/upstream-channel-bindings", fmt.Sprintf(`{"channel_id":%d,"bindings":[{"account_id":1,"channel_id":0,"revision":0}],"confirm":true}`, maxID), 200).Get("items.0")
	checkPolicy(maxID, initial.Get("channel.revision").Int(), false, "max_cache")
	require.Zero(t, svc.PromptCacheShadowChannelForAccount(ctx, 1))

	// A client predating 397 sends only metadata and a revision.
	path := fmt.Sprintf("/upstream-channels/%d", maxID)
	oldPut := fmt.Sprintf(`{"name":"Renamed","revision":%d,"confirm":true}`, initial.Get("channel.revision").Int())
	updated := write("PUT", path, oldPut, 200)
	require.Equal(t, "max_cache", updated.Get("prompt_cache_billing_mode").String())
	checkPolicy(maxID, updated.Get("revision").Int(), false, "max_cache")
	write("PUT", path, oldPut, 409)

	observe := write("POST", "/upstream-channels", `{"code":"observe","name":"Observe","prompt_cache_shadow_enabled":true,"confirm":true}`, 200)
	observeID := observe.Get("id").Int()
	require.Equal(t, "upstream", observe.Get("prompt_cache_billing_mode").String())
	checkPolicy(maxID, updated.Get("revision").Int(), false, "max_cache")
	moved := write("PUT", "/upstream-channel-bindings", fmt.Sprintf(`{"channel_id":%d,"bindings":[{"account_id":1,"channel_id":%d,"revision":%d}],"confirm":true}`, observeID, maxID, initial.Get("revision").Int()), 200).Get("items.0")
	checkPolicy(observeID, moved.Get("channel.revision").Int(), true, "upstream")
	require.Equal(t, observeID, svc.PromptCacheShadowChannelForAccount(ctx, 1))
}
