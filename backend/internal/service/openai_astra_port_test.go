//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAstraPersistentUsageAndFixedKey(t *testing.T) {
	for _, tc := range []struct{ name, reasoning, input string }{
		{"deadline", `{"experimental":{"persistent":{"deadline":"24h"},"other":true}}`, `[]`},
		{"codex", `{"effort":"disabled"}`, `[]`},
		{"active update", `{"effort":"low"}`, `[{"type":"configuration_update","reasoning":{"effort":"high"}},{"type":"configuration_update","reasoning":{"effort":"disabled"}},{"type":"configuration_update","text":{"verbosity":"low"}}]`},
		{"public update", `{"effort":"low"}`, `[{"type":"configuration_update","reasoning":{"effort":"high"}},{"type":"configuration_update","reasoning":{"experimental":{"persistent":{"deadline":"24h"},"other":true}}}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const model = "gpt-6.3-astra"
			raw := []byte(fmt.Sprintf(`{"model":%q,"input":%s,"reasoning":%s}`, model, tc.input, tc.reasoning))
			var m map[string]any
			require.NoError(t, json.Unmarshal(raw, &m))
			for _, eff := range []*string{CanonicalRequestedReasoningEffort(raw), CanonicalRequestedReasoningEffortFromReqBody(m), extractOpenAIReasoningEffortFromBody(raw, model), extractOpenAIReasoningEffort(m, model)} {
				require.NotNil(t, eff)
				require.Equal(t, "persistent", *eff)
			}
			fixed, changed, err := ApplyAPIKeyOpenAIReasoningEffortPolicy(raw, "high", "medium", nil, "downgrade")
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, "medium", gjson.GetBytes(fixed, "reasoning.effort").String())
			require.NotContains(t, string(fixed), `"persistent"`)
			require.Equal(t, "medium", *extractOpenAIReasoningEffortFromBody(fixed, model))
			if tc.input != "[]" {
				require.Equal(t, "high", gjson.GetBytes(fixed, "input.0.reasoning.effort").String())
				require.Equal(t, "medium", gjson.GetBytes(fixed, "input.1.reasoning.effort").String())
			}
			if strings.Contains(string(raw), `"other"`) {
				require.Contains(t, string(fixed), `"other":true`)
			}
			frame := []byte(`{"type":"response.create","response":` + string(raw) + `,"event_id":"keep"}`)
			hooks := &OpenAIWSIngressHooks{MaxReasoningEffort: "max", MaxReasoningEffortOverLimit: "deny"}
			_, err = enforceOpenAIWSGPT63PersistentCeiling(frame, model, hooks)
			require.True(t, IsReasoningEffortPolicyDenied(err))
			hooks.MaxReasoningEffortOverLimit = "downgrade"
			out, err := enforceOpenAIWSGPT63PersistentCeiling(frame, model, hooks)
			require.NoError(t, err)
			require.Equal(t, "keep", gjson.GetBytes(out, "event_id").String())
			require.NotContains(t, string(out), `"persistent"`)
			require.NotContains(t, string(out), `"disabled"`)
			meta := newOpenAIWSPassthroughUsageMeta("public", frame)
			meta.captureRequestedReasoningEffort(frame, model)
			meta.initFromFirstFrame(out, model)
			require.Equal(t, "persistent", *meta.requestedReasoningEffort.Load())
			require.Equal(t, "max", *meta.reasoningEffort.Load())
		})
	}
}

func TestAstraPersistentNativeWireAndPassthroughModel(t *testing.T) {
	for _, mode := range []string{"key", "passthrough", "oauth", "oauth-passthrough"} {
		for _, stream := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/%t", mode, stream), func(t *testing.T) {
				account := newOpenAIRejectedFieldTestAccount()
				if strings.HasPrefix(mode, "oauth") {
					account = newOpenAIOAuthNamespaceTestAccount()
				}
				if strings.Contains(mode, "passthrough") {
					account.Extra = map[string]any{"openai_passthrough": true}
				}
				body := []byte(fmt.Sprintf(`{"model":"gpt-6.3-astra","stream":%t,"instructions":"fixture","tools":[{"type":"clock"}],"reasoning":{"experimental":{"persistent":{"deadline":"24h"}}},"input":[{"role":"user","content":"hello"},{"type":"reasoning_deadline","id":"rd_1","deadline":"2026-12-14T00:00:00Z"},{"type":"current_time_reminder","id":"ctr_1"},{"type":"clock_call","call_id":"call_1"},{"type":"clock_call_output","call_id":"call_1","output":"date"}]}`, stream))
				c := newOpenAIRejectedFieldTestContext(body)
				c.Request.Header.Set("User-Agent", "codex_cli_rs/0.177.3")
				reply := newOpenAIRejectedFieldTestResponse(200, "data: "+`{"type":"response.completed","response":{"id":"resp_astra","model":"gpt-6.3-astra","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":12,"output_tokens":5}}}`+"\n\n")
				reply.Header.Set("Content-Type", "text/event-stream")
				rec := &httpUpstreamRecorder{resp: reply}
				result, err := newOpenAIRejectedFieldTestService(rec).Forward(c.Request.Context(), c, account, body)
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Len(t, rec.bodies, 1)
				require.Equal(t, "gpt-6.3-astra", result.UpstreamModel)
				require.Equal(t, "clock", gjson.GetBytes(rec.lastBody, "tools.0.type").String())
				require.Equal(t, "24h", gjson.GetBytes(rec.lastBody, persistentReasoningPath+".deadline").String())
				require.JSONEq(t, gjson.GetBytes(body, "input.#.type").Raw, gjson.GetBytes(rec.lastBody, "input.#.type").Raw)
				require.NotNil(t, result.ReasoningEffort)
				require.Equal(t, "persistent", *result.ReasoningEffort)
				require.Equal(t, 12, result.Usage.InputTokens)
				require.Equal(t, 5, result.Usage.OutputTokens)
			})
		}
	}
}

func TestAstraPersistentAliasAndGuard(t *testing.T) {
	const model = "gpt-6.3-astra"
	ctx := context.WithValue(t.Context(), ctxkey.Group, &Group{ID: 5, Platform: PlatformComposite, Status: StatusActive, Hydrated: true, MaxReasoningEffort: "high", MaxReasoningEffortOverLimit: "deny"})
	a := newOpenAIRejectedFieldTestAccount()
	a.Credentials["model_mapping"] = map[string]any{"alias": model}
	rec := &httpUpstreamRecorder{}
	svc := newOpenAIRejectedFieldTestService(rec)
	b := []byte(`{"model":"alias","input":"q","reasoning":{"experimental":{"persistent":{"deadline":"1h"}}}}`)
	c := newOpenAIRejectedFieldTestContext(b)
	_, err := svc.Forward(ctx, c, a, b)
	require.True(t, IsReasoningEffortPolicyDenied(err))
	require.Equal(t, 403, c.Writer.Status())
	require.Empty(t, rec.bodies)
	invalid := []byte(`{"model":"gpt-6.3-astra","input":"q","reasoning":{"experimental":{"persistent":{"deadline":"1h"}},"effort":"low"}}`)
	_, err = normalizeGPT63ResponsesRequest(invalid, model)
	require.Error(t, err)
	_, err = normalizeGPT63ResponsesRequest([]byte(`{"input":[{"type":"configuration_update","reasoning":{"effort":"persistent"}}]}`), model)
	require.ErrorContains(t, err, "does not support reasoning effort")
	_, err = svc.forwardAsRawChatCompletions(t.Context(), c, a, []byte(`{"model":"alias","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"disabled"}`), "")
	require.ErrorContains(t, err, "Responses-capable")
	require.Empty(t, rec.bodies)
	svc.cfg.Gateway.OpenAIFirstOutputTimeoutSeconds = 30
	svc.cfg.Gateway.OpenAIHighEffortFirstOutputTimeoutSeconds = 300
	require.Equal(t, 300*time.Second, svc.openAIFirstOutputTimeout("persistent"))
}

func TestAstraPersistentEncryptedAliasProjection(t *testing.T) {
	const model = "gpt-6.3-astra"
	body := []byte(`{"instructions":"test","model":"public","input":[{"type":"agent_message","author":"parent","recipient":"child","encrypted_content":"opaque-input"},{"type":"configuration_update","reasoning":{"effort":"disabled"}}]}`)
	rec := &httpUpstreamRecorder{resp: newOpenAIRejectedFieldTestResponse(http.StatusOK, `{"id":"resp_child","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)}
	svc := newOpenAIRejectedFieldTestService(rec)
	c := newOpenAIRejectedFieldTestContext(body)
	c.Request.Header.Set(codexParentThreadIDHeader, "parent")
	c.Set("api_key", &APIKey{ID: 715, AllowLongContext: true})
	a := newOpenAIRejectedFieldTestAccount()
	a.Credentials["model_mapping"] = map[string]any{"public": model}
	prepared, err := svc.PrepareOpenAIAgentReplayBody(c, body)
	require.NoError(t, err)
	ctx := context.WithValue(t.Context(), ctxkey.Group, &Group{ID: 10, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true, MaxReasoningEffort: "high"})
	ctx = svc.WithOpenAIAgentMessageRecovery(ctx, c, prepared, "child", "public")
	c.Request = c.Request.WithContext(ctx)
	require.True(t, OpenAIAgentRecoveryNoReplay(ctx))
	result, err := svc.Forward(ctx, c, a, prepared)
	require.NoError(t, err)
	require.Len(t, rec.bodies, 1)
	require.Equal(t, "high", gjson.GetBytes(rec.lastBody, "input.1.reasoning.effort").String())
	require.JSONEq(t, gjson.GetBytes(body, "input.0").Raw, gjson.GetBytes(rec.lastBody, "input.0").Raw)
	require.Equal(t, "high", *result.ReasoningEffort)
	require.Equal(t, "persistent", *result.RequestedReasoningEffort)
}
