//go:build unit

package handler

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/testutil"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestVolcengineResponsesBoundAgent(t *testing.T) {
	const model = "deepseek-v4-1-flash-261017"
	for _, stream := range []bool{false, true} {
		for _, change := range []string{
			"healthy", "shared_redis", "no_parent_header", "dedicated_group",
			"group_blocks_agents", "unverified_agent_item", "response_pointer",
			"limited", "overloaded", "disabled", "adapter_removed", "credential_changed", "endpoint_changed",
			"partial", "timeout",
		} {
			t.Run(fmt.Sprintf("stream=%t/%s", stream, change), func(t *testing.T) {
				accounts := issue715AccountsOfType(service.AccountTypeAPIKey)
				for i := range accounts {
					accounts[i].Platform = service.PlatformDeepseek
					accounts[i].Credentials["base_url"] = "https://ark.cn-beijing.volces.com/api/v3"
					accounts[i].Credentials[service.DeepSeekVolcengineCompatibilityCredential] = true
					accounts[i].Credentials["model_mapping"] = map[string]any{model: model}
				}
				up := &issue715Upstream{}
				var cache service.GatewayCache
				var otherCache service.GatewayCache
				if change == "shared_redis" {
					newClient := issue805Redis(t)
					cache = testutil.NewRedisGatewayCacheWithClient(newClient())
					otherCache = testutil.NewRedisGatewayCacheWithClient(newClient())
				}
				h := newOpenAIResponsesFailoverTestHandlerWithCache(t, up, cache, accounts...)
				fixture := strings.NewReplacer("gpt-5.1", model, "fixture-task-reference-715", "Process fixture-task-reference-715 once")
				marked, blockAgents := true, false
				send := func(body string) *httptest.ResponseRecorder {
					c, rec := newIssue715Context(t, body)
					key, ok := middleware.GetAPIKeyFromContext(c)
					require.True(t, ok)
					group := key.Group
					group.BlockSubagents = blockAgents
					if change == "dedicated_group" {
						group.Platform = service.PlatformDeepseek
					} else {
						group.Platform = service.PlatformComposite
						c.Request = c.Request.WithContext(service.WithResolvedTargetPlatform(c.Request.Context(), service.PlatformDeepseek))
					}
					c.Request.Header.Set("session_id", "ark-child")
					if marked {
						c.Request.Header.Set("x-codex-parent-thread-id", "ark-parent")
					}
					h.Responses(c)
					return rec
				}
				first := send(fixture.Replace(issue715Body(false, stream)))
				require.Equal(t, 200, first.Code, first.Body.String())
				require.Contains(t, first.Body.String(), "fc_715_once")
				require.Equal(t, []int64{1}, up.ids)
				require.Contains(t, gjson.GetBytes(up.bodies[0], "input.0.content").String(), "Process fixture-task-reference-715 once")
				accounts[0].Priority, accounts[1].Priority = 100, 0
				reset := time.Now().Add(time.Minute)
				wantStatus, wantCode := 200, ""
				body := fixture.Replace(issue715Body(true, stream))
				switch change {
				case "shared_redis":
					h = newOpenAIResponsesFailoverTestHandlerWithCache(t, up, otherCache, accounts...)
				case "no_parent_header", "dedicated_group":
					marked = false
				case "group_blocks_agents":
					marked, blockAgents = false, true
					wantStatus, wantCode = 409, "owner_unavailable"
				case "unverified_agent_item":
					marked = false
					body = strings.Replace(body, `"input":[`, `"input":[{"type":"agent_message","content":"unverified new assignment"},`, 1)
					wantStatus, wantCode = 409, "owner_unavailable"
				case "response_pointer":
					body = strings.Replace(body, `"input":`, `"previous_response_id":"resp_715","input":`, 1)
					wantStatus, wantCode = 409, "owner_unavailable"
				case "limited":
					accounts[0].RateLimitResetAt = &reset
					wantStatus, wantCode = 429, "owner_rate_limited"
				case "overloaded":
					accounts[0].OverloadUntil = &reset
					wantStatus, wantCode = 503, "owner_overloaded"
				case "disabled":
					accounts[0].Schedulable = false
					wantStatus, wantCode = 409, "owner_unavailable"
				case "adapter_removed":
					delete(accounts[0].Credentials, service.DeepSeekVolcengineCompatibilityCredential)
					wantStatus, wantCode = 409, "owner_unavailable"
				case "credential_changed":
					accounts[0].Credentials["api_key"] = "fixture-new-identity"
					wantStatus, wantCode = 409, "route_changed"
				case "endpoint_changed":
					accounts[0].Credentials["api_base_urls"] = map[string]any{
						service.APIProtocolChatCompletions: accounts[0].Credentials["base_url"],
						service.APIProtocolResponses:       "https://changed.example.com/api/v3",
					}
					wantStatus, wantCode = 409, "wire_changed"
				case "partial", "timeout":
					up.mode = change
					next := send(body)
					require.Equal(t, []int64{1, 1}, up.ids, "a submitted tool result must not be replayed")
					require.True(t, next.Code >= 400 || strings.Contains(next.Body.String(), "error"))
					require.NotContains(t, next.Body.String(), "response.completed")
					return
				}
				next := send(body)
				require.Equal(t, wantStatus, next.Code, next.Body.String())
				if wantStatus != 200 {
					require.Equal(t, "encrypted_agent_recovery_"+wantCode, gjson.Get(next.Body.String(), "error.code").String())
					require.Equal(t, []int64{1}, up.ids)
					if change != "limited" && change != "overloaded" {
						return
					}
					require.NotEmpty(t, next.Header().Get("Retry-After"))
					accounts[0].RateLimitResetAt, accounts[0].OverloadUntil = nil, nil
					next = send(body)
					require.Equal(t, 200, next.Code, next.Body.String())
				}
				require.Equal(t, []int64{1, 1}, up.ids)
				require.Contains(t, next.Body.String(), "Same task: ledger balance 18; update already applied once")
				require.NotContains(t, next.Body.String(), `"type":"function_call"`)
				require.Equal(t, "ledger balance 18; applied once", gjson.GetBytes(up.bodies[1], "input.#(type==function_call_output).output").String())
				if stream {
					require.Contains(t, next.Body.String(), "response.completed")
				}
			})
		}
	}
}
