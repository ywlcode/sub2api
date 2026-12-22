package service

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func subagentThreadRequest(t *testing.T, svc *OpenAIGatewayService, thread, body string) (*gin.Context, *http.Request) {
	t.Helper()
	c, _ := newTurnStateTestContext(t, 715, "fixture-session")
	c.Set("api_key", &APIKey{ID: 715, GroupID: int64Ptr(715)})
	c.Request.Header.Set(codexParentThreadIDHeader, "fixture-session")
	if thread != "" {
		c.Request.Header.Set("thread-id", thread)
	}
	ctx := svc.WithOpenAIAgentMessageRecovery(c.Request.Context(), c, []byte(body), "fixture-session", "gpt-6-astra")
	c.Request = c.Request.WithContext(ctx)
	req, err := http.NewRequest(http.MethodPost, "https://native.example/v1/responses", bytes.NewBufferString(body))
	require.NoError(t, err)
	return c, req
}

func TestOpenAISubagentConcurrentInheritedHistory(t *testing.T) {
	for _, storage := range []string{"local", "shared"} {
		t.Run(storage, func(t *testing.T) {
			svc := &OpenAIGatewayService{cfg: &config.Config{}}
			reader := svc
			if storage == "shared" {
				svc.cache = &issue758RetainingOwners{issue715SharedOwners: &issue715SharedOwners{}}
				reader = &OpenAIGatewayService{cfg: svc.cfg, cache: svc.cache}
			}
			var shared []string
			for i := range 16 {
				shared = append(shared, fmt.Sprintf(`{"type":"agent_message","encrypted_content":"history-%d"}`, i))
			}
			// All five children pass their final wire checks before any finishes.
			// Learning only "unknown" inputs would still poison all 16 records.
			accounts := []int64{120, 120, 123, 123, 123}
			var finishes []func(bool)
			var bodies []string
			for i, id := range accounts {
				body := fmt.Sprintf(`{"model":"gpt-6-astra","input":[%s,{"type":"agent_message","encrypted_content":"task-%d"}]}`, strings.Join(shared, ","), i)
				bodies = append(bodies, body)
				c, req := subagentThreadRequest(t, svc, fmt.Sprintf("child-%d", i), body)
				account := &Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
				finish, err := svc.prepareOpenAIAgentRecoveryAttempt(c.Request.Context(), account, req)
				require.NoError(t, err)
				finishes = append(finishes, finish)
			}
			var wg sync.WaitGroup
			for _, finish := range finishes {
				wg.Go(func() { finish(true) })
			}
			wg.Wait()
			for i, id := range accounts {
				c, req := subagentThreadRequest(t, reader, fmt.Sprintf("child-%d", i), bodies[i])
				ctx := c.Request.Context()
				r := openAIAgentRecoveryFromContext(ctx)
				require.False(t, r.conflict)
				require.False(t, r.mixedOwners)
				require.Len(t, r.known, 17)
				require.Equal(t, id, r.owner.accountID)
				require.NoError(t, reader.retainOpenAIAgentRecovery(ctx, r, time.Hour))
				account := &Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
				finish, err := reader.prepareOpenAIAgentRecoveryAttempt(ctx, account, req)
				require.NoError(t, err)
				finish(true)
				account.ID++
				require.Error(t, reader.checkOpenAIAgentRecoveryAccount(ctx, account))
			}
			c, _ := subagentThreadRequest(t, reader, "new-child", bodies[0])
			r := openAIAgentRecoveryFromContext(c.Request.Context())
			require.Empty(t, r.known)
			require.False(t, r.conflict)
		})
	}
}

func TestOpenAISubagentConsumerThreadIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, header, turn, body, want string
	}{
		{"session_only", "", "", `{}`, ""},
		{"parent", "parent", "", `{}`, ""},
		{"header", "child", "", `{}`, "child"},
		{"turn_only", "", `{"thread_id":"child","turn_id":"changing"}`, `{}`, "child"},
		{"desktop", "", "", `{"client_metadata":{"x-codex-turn-metadata":"{\"thread_id\":\"child\"}"}}`, "child"},
		{"frame", "", "", `{"type":"response.create","response":{"client_metadata":{"thread_id":"child"}}}`, "child"},
		{"disagreement", "one", `{"thread_id":"two"}`, `{}`, ""},
		{"ambiguous_turn", "", `{"thread_id":"one","thread_id":"two"}`, `{}`, ""},
		{"malformed", "one", "", `{"client_metadata":{"thread_id":42}}`, ""},
		{"invalid", "", "", `{"client_metadata":{"thread_id":"bad\u0000id"}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := newTurnStateTestContext(t, 715, "fixture-session")
			c.Request.Header.Set(codexParentThreadIDHeader, "parent")
			if tc.header != "" {
				c.Request.Header.Set("thread-id", tc.header)
			}
			if tc.turn != "" {
				c.Request.Header.Set(codexTurnMetadataHeader, tc.turn)
			}
			require.Equal(t, tc.want, openAIAgentConsumerThread(c, []byte(tc.body)))
		})
	}
}

func TestOpenAISubagentLegacyRecordRefresh(t *testing.T) {
	cache := &issue758RetainingOwners{issue715SharedOwners: &issue715SharedOwners{}}
	svc := &OpenAIGatewayService{cfg: &config.Config{}, cache: cache}
	account := &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	issue715LearnRoute(t, svc, account, issue715OpaqueBody)
	c, req := subagentThreadRequest(t, svc, "child", issue715OpaqueBody)
	req.Header.Set("Authorization", "Bearer fixture")
	ctx := c.Request.Context()
	require.True(t, openAIAgentRecoveryFromContext(ctx).ownerBindingRequired())
	finish, err := svc.prepareOpenAIAgentRecoveryAttempt(ctx, account, req)
	require.NoError(t, err)
	// Simulate a failed producer delivery racing the child's completion.
	for key := range cache.values {
		cache.values[key] = "failed"
	}
	finish(true)
	require.Equal(t, 1, cache.calls)
	require.Len(t, cache.values, 1)
	for _, raw := range cache.values {
		require.Equal(t, "failed", raw)
	}
	c, _ = subagentThreadRequest(t, svc, "child", issue715OpaqueBody)
	require.Error(t, openAIAgentRecoveryFromContext(c.Request.Context()).lookupErr)
}

func TestOpenAISubagentConsumerConflictStaysInThread(t *testing.T) {
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	var finishes []func(bool)
	for _, id := range []int64{1, 2} {
		c, req := subagentThreadRequest(t, svc, "same", issue715OpaqueBody)
		account := &Account{ID: id, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
		finish, err := svc.prepareOpenAIAgentRecoveryAttempt(c.Request.Context(), account, req)
		require.NoError(t, err)
		finishes = append(finishes, finish)
	}
	for _, finish := range finishes {
		finish(true)
	}
	c, _ := subagentThreadRequest(t, svc, "same", issue715OpaqueBody)
	require.True(t, openAIAgentRecoveryFromContext(c.Request.Context()).conflict)
	c, _ = subagentThreadRequest(t, svc, "sibling", issue715OpaqueBody)
	require.False(t, openAIAgentRecoveryFromContext(c.Request.Context()).conflict)
}

func TestOpenAISubagentEchoAndProducerFence(t *testing.T) {
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	c, req := subagentThreadRequest(t, svc, "first", issue715OpaqueBody)
	child := &Account{ID: 2, Platform: PlatformOpenAI, Type: AccountTypeAPIKey}
	finish, err := svc.prepareOpenAIAgentRecoveryAttempt(c.Request.Context(), child, req)
	require.NoError(t, err)
	item := gjson.Get(issue715OpaqueBody, "input.0").Raw
	terminal := []byte(`{"status":"completed","output":[` + item + `]}`)
	require.NoError(t, observeOpenAIAgentRecoveryOutput(c, []byte(`{"type":"response.output_item.done","item":`+item+`}`), true))
	require.NoError(t, observeOpenAIAgentRecoveryOutput(c, terminal, false))
	require.Empty(t, openAIAgentRecoveryFromContext(c.Request.Context()).delivery.keys)
	finish(true)

	// A genuine producer appears after the child was admitted. Its pending
	// fence must stop the actual write, and its commit must win on re-read.
	c, req = subagentThreadRequest(t, svc, "first", issue715OpaqueBody)
	require.Equal(t, child.ID, openAIAgentRecoveryFromContext(c.Request.Context()).owner.accountID)
	_, parent, commit := issue715OutputAttempt(t, svc, context.Background())
	require.NoError(t, observeOpenAIAgentRecoveryOutput(parent, terminal, false))
	_, err = svc.prepareOpenAIAgentRecoveryAttempt(c.Request.Context(), child, req)
	require.Error(t, err)
	commit(true)
	for _, thread := range []string{"first", "second", ""} {
		c, _ = subagentThreadRequest(t, svc, thread, issue715OpaqueBody)
		r := openAIAgentRecoveryFromContext(c.Request.Context())
		require.False(t, r.conflict)
		require.Equal(t, int64(1), r.owner.accountID)
	}
}

func TestOpenAISubagentHTTPInheritedHistory(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			upstream := &httpUpstreamRecorder{}
			svc := newOpenAIRejectedFieldTestService(upstream)
			for i, id := range []int64{1, 2, 1, 2} {
				account := newOpenAIRejectedFieldTestAccount()
				account.ID = id
				body := []byte(fmt.Sprintf(`{"model":"gpt-6-astra","stream":%t,"client_metadata":{"thread_id":"child-%d","x-openai-subagent":"thread_spawn"},"input":[{"type":"agent_message","encrypted_content":"shared"}]}`, stream, id))
				c := newOpenAIRejectedFieldTestContext(body)
				c.Set("api_key", &APIKey{ID: 715, AllowLongContext: true})
				c.Request.Header.Set("session-id", "parent")
				SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
				ctx := svc.WithOpenAIAgentMessageRecovery(c.Request.Context(), c, body, svc.GenerateSessionHash(c, body), "gpt-6-astra")
				c.Request = c.Request.WithContext(ctx)
				r := openAIAgentRecoveryFromContext(ctx)
				if i < 2 {
					require.Nil(t, r.owner)
				} else {
					require.NotNil(t, r.owner)
					require.Equal(t, id, r.owner.accountID)
				}
				response := fmt.Sprintf(`{"id":"resp_child_%d","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`, i)
				if stream {
					response = "data: " + `{"type":"response.completed","response":` + response + "}\n\n"
				}
				upstream.resp = newOpenAIRejectedFieldTestResponse(http.StatusOK, response)
				if stream {
					upstream.resp.Header.Set("Content-Type", "text/event-stream")
				}
				_, err := svc.Forward(ctx, c, account, body)
				require.NoError(t, err)
				require.Len(t, upstream.bodies, i+1)
				require.JSONEq(t, gjson.GetBytes(body, "input").Raw, gjson.GetBytes(upstream.bodies[i], "input").Raw)
			}
		})
	}
}

func TestOpenAISubagentWSInheritedHistory(t *testing.T) {
	svc := &OpenAIGatewayService{cfg: &config.Config{}}
	for i, id := range []int64{1, 2, 1, 2} {
		manager, c, account := issue715WSManager(t, svc, context.Background())
		account.ID = id
		c.Request.Header.Set(codexTurnMetadataHeader, fmt.Sprintf(`{"parent_thread_id":"parent","thread_id":"child-%d"}`, id))
		require.NoError(t, issue715WSBegin(t, manager, account, issue715OpaqueBody, "ctx_pool"))
		terminal := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_child_%d","status":"completed","output":[]}}`, i)
		require.NoError(t, manager.write([]byte(terminal), func() error { return nil }))
		require.NoError(t, issue715WSBegin(t, manager, account, issue715OpaqueBody, "ctx_pool"))
		require.NotNil(t, manager.request.owner)
		require.Equal(t, id, manager.request.owner.accountID)
		manager.abort()
	}
}
