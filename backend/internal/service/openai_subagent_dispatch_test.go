package service

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

func TestOpenAISubagentDispatchNativeWire(t *testing.T) {
	const initial = `{"type":"agent_message","author":"parent","recipient":"child","encrypted_content":"opaque-first-task"}`
	const followup = `{"type":"agent_message","content":[{"type":"encrypted_content","encrypted_content":"opaque-next-task"}]}`
	const parentHistory = `{"role":"user","content":"earlier unrelated parent task"}`
	for _, tc := range []struct{ name, model, input string }{
		{"first", "gpt-6.2-sol", initial},
		{"followup", "gpt-6.2-sol", initial + `,{"role":"assistant","content":"waiting"},` + followup},
		{"alternate_model", "gpt-5.6-sol", followup},
		{"full_history", "gpt-6.2-astra", parentHistory + "," + initial},
		{"readable_dispatch", "gpt-6.2-sol", `{"type":"agent_message","content":[{"type":"input_text","text":"current assignment"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`{"instructions":"Generic environment instructions","model":"` + tc.model + `","input":[` + tc.input + `]}`)
			upstream := &httpUpstreamRecorder{resp: newOpenAIRejectedFieldTestResponse(http.StatusOK, `{"id":"resp_subagent","status":"completed","output":[],"usage":{"input_tokens":1,"output_tokens":1}}`)}
			svc := newOpenAIRejectedFieldTestService(upstream)
			svc.settingService = NewSettingService(&codexPolicyMigrationRepoStub{values: map[string]string{SettingKeyOpenAI409OmitEncryptedHistoryEnabled: "true"}}, nil)
			svc.cfg.Gateway.OpenAIWS.LossyHistoryRestartEnabled = tc.name == "followup"
			c := newOpenAIRejectedFieldTestContext(body)
			c.Request.Header.Set(codexParentThreadIDHeader, "parent")
			c.Set("api_key", &APIKey{ID: 715, AllowLongContext: true})
			preparedInput, err := svc.PrepareOpenAIAgentReplayBody(c, body)
			require.NoError(t, err)
			ctx := svc.WithOpenAIAgentMessageRecovery(context.Background(), c, preparedInput, "child-thread", tc.model)
			ctx, prepared, changed, err := svc.PrepareOpenAI409ReadableContinuation(ctx, c, preparedInput, "child-thread", tc.model)
			require.NoError(t, err)
			require.False(t, changed)
			require.True(t, OpenAIAgentRecoveryNoReplay(ctx))
			account := newOpenAIRejectedFieldTestAccount()
			c.Request = c.Request.WithContext(ctx)
			result, err := svc.Forward(ctx, c, account, prepared)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Len(t, upstream.bodies, 1)
			require.Equal(t, "/v1/responses", upstream.lastReq.URL.Path)
			require.JSONEq(t, gjson.GetBytes(body, "input").Raw, gjson.GetBytes(upstream.bodies[0], "input").Raw)
			_, _, changed, err = svc.TryRebuildOpenAI409History(ctx, c, body, "child-thread", tc.model, openAIAgentRecoveryError("owner_unavailable"))
			require.NoError(t, err)
			require.False(t, changed)
		})
	}
}

// Match the production failure's history shape with synthetic data. The
// expected wire is built independently of the gateway namespace normalizer.
func TestOpenAISubagentDispatchHTTPReplayNamespaces(t *testing.T) {
	const model = "gpt-6.1-sol"
	for _, tc := range []struct {
		name                       string
		oauth, passthrough         bool
		declared, callNS, outputNS bool
		keepCallNS                 bool
	}{
		{name: "apikey_undeclared_call", callNS: true},
		{name: "apikey_declared_call_and_output", declared: true, callNS: true, outputNS: true, keepCallNS: true},
		{name: "apikey_declared_call_only", declared: true, callNS: true, keepCallNS: true},
		{name: "apikey_no_namespace"},
		{name: "apikey_passthrough_uses_native_dispatch", passthrough: true, callNS: true, outputNS: true},
		{name: "oauth_preserves_call_and_strips_output", oauth: true, declared: true, callNS: true, outputNS: true, keepCallNS: true},
		{name: "oauth_keeps_undeclared_call_namespace", oauth: true, callNS: true, outputNS: true, keepCallNS: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var source, expected []string
			for i := range 8 {
				item := fmt.Sprintf(`{"type":"agent_message","author":"fixture-parent","recipient":"fixture-child","encrypted_content":%q}`, fmt.Sprintf("fixture-opaque-%d-%s", i, strings.Repeat("x", 128<<10)))
				source, expected = append(source, item), append(expected, item)
			}
			for i := range 49 {
				id := fmt.Sprintf("call_%d", i)
				call := fmt.Sprintf(`{"type":"function_call","name":"lookup_record","call_id":%q,"arguments":"{\"n\":9007199254740993}"}`, id)
				output := fmt.Sprintf(`{"type":"function_call_output","call_id":%q,"output":"recorded"}`, id)
				callWithNS := strings.TrimSuffix(call, "}") + `,"namespace":"fixture_tools"}`
				if tc.keepCallNS {
					expected = append(expected, callWithNS, output)
				} else {
					expected = append(expected, call, output)
				}
				if tc.callNS {
					call = callWithNS
				}
				if tc.outputNS {
					output = strings.TrimSuffix(output, "}") + `,"namespace":"fixture_tools"}`
				}
				source = append(source, call, output)
			}
			tools := `[{"type":"function","name":"lookup_record","parameters":{"type":"object"}}]`
			if tc.declared {
				tools = `[{"type":"namespace","name":"fixture_tools","tools":` + tools + `}]`
			}
			body := []byte(`{"model":"` + model + `","stream":true,"instructions":"Fixture task","tools":` + tools + `,"input":[` + strings.Join(source, ",") + `]}`)
			unchanged := bytes.Clone(body)
			response := newOpenAIRejectedFieldTestResponse(http.StatusOK, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_fixture\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
			response.Header.Set("Content-Type", "text/event-stream")
			upstream := &httpUpstreamRecorder{resp: response}
			svc := newOpenAIRejectedFieldTestService(upstream)
			c := newOpenAIRejectedFieldTestContext(body)
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
			c.Request.Header.Set(codexParentThreadIDHeader, "fixture-parent")
			c.Set("api_key", &APIKey{ID: 715, AllowLongContext: true})
			prepared, err := svc.PrepareOpenAIAgentReplayBody(c, body)
			require.NoError(t, err)
			ctx := svc.WithOpenAIAgentMessageRecovery(c.Request.Context(), c, prepared, "fixture-child", model)
			ctx, prepared, rebuilt, err := svc.PrepareOpenAI409ReadableContinuation(ctx, c, prepared, "fixture-child", model)
			require.NoError(t, err)
			require.False(t, rebuilt)
			require.True(t, OpenAIAgentRecoveryNoReplay(ctx))
			account := newOpenAIRejectedFieldTestAccount()
			if tc.oauth {
				account = newOpenAIOAuthNamespaceTestAccount()
			}
			if tc.passthrough {
				account.Extra["openai_passthrough"] = true
			}
			c.Request = c.Request.WithContext(ctx)
			result, err := svc.Forward(ctx, c, account, prepared)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Len(t, upstream.requests, 1)
			forwarded := gjson.ParseBytes(upstream.bodies[0])
			require.True(t, bytes.Equal(unchanged, body), "the source request changed")
			require.True(t, bytes.Equal(unchanged, openAIAgentRecoveryFromContext(ctx).replaySource), "the frozen source changed")
			items := forwarded.Get("input").Array()
			require.Len(t, items, len(expected))
			for i, item := range items {
				// Keep failures concise even for the 1 MiB synthetic history.
				if i < 8 {
					require.True(t, item.Get("encrypted_content").String() == gjson.Get(expected[i], "encrypted_content").String(), "ciphertext changed at %d", i)
					require.Equal(t, "fixture-parent", item.Get("author").String())
					require.Equal(t, "fixture-child", item.Get("recipient").String())
					continue
				}
				require.JSONEq(t, expected[i], item.Raw, "tool history item %d", i)
			}
			require.JSONEq(t, tools, forwarded.Get("tools").Raw)
		})
	}
}

func TestOpenAISubagentDispatchHTTPNamespaceProjectionRejectsTampering(t *testing.T) {
	const model = "gpt-6.1-sol"
	const raw = `{"model":"gpt-6.1-sol","tools":[{"type":"namespace","name":"fixture_tools","tools":[{"type":"function","name":"lookup_record","parameters":{"type":"object"}}]}],"input":[{"type":"agent_message","encrypted_content":"fixture-opaque"},{"type":"function_call","namespace":"fixture_tools","name":"lookup_record","call_id":"call_0","arguments":"{}"},{"type":"function_call_output","namespace":"fixture_tools","call_id":"call_0","output":"original"}]}`
	for _, tc := range []struct{ name, path, value string }{
		{"source_output_namespace", "input.2.namespace", "other"},
		{"source_tool_catalog", "tools.0.name", "other"},
		{"opaque_item_namespace", "input.0.namespace", "protected"},
		{"wire_output_namespace", "input.2.namespace", "fixture_tools"},
		{"wire_call_namespace", "input.1.namespace", "other"},
		{"wire_ciphertext", "input.0.encrypted_content", "changed"},
		{"wire_tool_result", "input.2.output", "changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(raw)
			upstream := &httpUpstreamRecorder{}
			svc := newOpenAIRejectedFieldTestService(upstream)
			if tc.name == "opaque_item_namespace" {
				var err error
				body, err = sjson.SetBytes(body, tc.path, tc.value)
				require.NoError(t, err)
			}
			c := newOpenAIRejectedFieldTestContext(body)
			SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
			c.Request.Header.Set(codexParentThreadIDHeader, "fixture-parent")
			c.Set("api_key", &APIKey{ID: 715, AllowLongContext: true})
			ctx := svc.WithOpenAIAgentMessageRecovery(c.Request.Context(), c, body, "fixture-child", model)
			c.Request = c.Request.WithContext(ctx)
			account := newOpenAIRejectedFieldTestAccount()
			var err error
			if tc.name == "opaque_item_namespace" {
				_, err = svc.Forward(ctx, c, account, body)
			} else if strings.HasPrefix(tc.name, "source_") {
				altered, setErr := sjson.SetBytes(body, tc.path, tc.value)
				require.NoError(t, setErr)
				_, err = svc.Forward(ctx, c, account, altered)
			} else {
				projectedCtx, projected, prepErr := svc.prepareOpenAIAgentNativeReplay(ctx, account, body, true)
				require.NoError(t, prepErr)
				require.True(t, gjson.GetBytes(projected, "input.1.namespace").Exists())
				require.False(t, gjson.GetBytes(projected, "input.2.namespace").Exists())
				altered, setErr := sjson.SetBytes(projected, tc.path, tc.value)
				require.NoError(t, setErr)
				req, reqErr := http.NewRequestWithContext(projectedCtx, http.MethodPost, "https://compat.example/v1/responses", bytes.NewReader(altered))
				require.NoError(t, reqErr)
				_, err = svc.prepareOpenAIAgentRecoveryAttempt(projectedCtx, account, req)
			}
			var refusal *OpenAIAgentRecoveryError
			require.ErrorAs(t, err, &refusal)
			require.Equal(t, "encrypted_agent_recovery_wire_changed", refusal.ClientCode())
			require.NotNil(t, refusal.diagnostic)
			require.Equal(t, "input_integrity", refusal.diagnostic.subreason)
			require.Empty(t, upstream.requests)
			require.Equal(t, body, openAIAgentRecoveryFromContext(ctx).replaySource)
		})
	}
}

func TestOpenAISubagentDispatchRefusesAlteredWire(t *testing.T) {
	svc := newOpenAIRejectedFieldTestService(nil)
	body := []byte(`{"model":"gpt-6.2-sol","client_metadata":{"x-openai-subagent":"thread_spawn"},"input":[{"type":"agent_message","encrypted_content":"token"}]}`)
	c := newOpenAIRejectedFieldTestContext(body)
	c.Set("api_key", &APIKey{ID: 715, AllowLongContext: true})
	ctx := svc.WithOpenAIAgentMessageRecovery(context.Background(), c, body, "child", "gpt-6.2-sol")
	modified, err := sjson.DeleteBytes(body, "input.0.encrypted_content")
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, "https://compat.example/v1/responses", bytes.NewReader(modified))
	require.NoError(t, err)
	_, err = svc.prepareOpenAIAgentRecoveryAttempt(ctx, newOpenAIRejectedFieldTestAccount(), req)
	require.Error(t, err)
	req.GetBody = nil
	_, err = svc.prepareOpenAIAgentRecoveryAttempt(ctx, newOpenAIRejectedFieldTestAccount(), req)
	require.Error(t, err)
}

func TestOpenAISubagentDispatchUpstreamRefusal(t *testing.T) {
	const source = `{"model":"gpt-6.2-sol","instructions":"environment only","input":[{"type":"agent_message","encrypted_content":"current-task"}]}`
	for _, tc := range []struct {
		name      string
		chatOnly  bool
		wantSends int
	}{
		{"incompatible_adapter", true, 0},
		{"invalid_encrypted_content", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := &httpUpstreamRecorder{responses: []*http.Response{newOpenAIRejectedFieldTestResponse(400, `{"error":{"code":"invalid_encrypted_content","message":"Invalid encrypted content"}}`)}}
			svc := newOpenAIRejectedFieldTestService(upstream)
			svc.settingService = NewSettingService(&codexPolicyMigrationRepoStub{values: map[string]string{SettingKeyOpenAI400OmitEncryptedHistoryEnabled: "true", SettingKeyOpenAI409OmitEncryptedHistoryEnabled: "true"}}, nil)
			body := []byte(source)
			c := newOpenAIRejectedFieldTestContext(body)
			c.Request.Header.Set(openAISubagentHeader, "thread_spawn")
			c.Set("api_key", &APIKey{ID: 715, AllowLongContext: true})
			ctx := svc.WithOpenAIAgentMessageRecovery(context.Background(), c, body, "child", "gpt-6.2-sol")
			c.Request = c.Request.WithContext(ctx)
			account := newOpenAIRejectedFieldTestAccount()
			if tc.chatOnly {
				account.Extra["openai_responses_mode"] = "force_chat_completions"
			}
			require.Equal(t, !tc.chatOnly, svc.openAI409AccountRouteSupported(ctx, account, "gpt-6.2-sol"))
			_, err := svc.Forward(ctx, c, account, body)
			require.Error(t, err)
			require.Len(t, upstream.bodies, tc.wantSends)
			for _, sent := range upstream.bodies {
				require.JSONEq(t, gjson.Get(source, "input").Raw, gjson.GetBytes(sent, "input").Raw)
			}
		})
	}
}

func TestOpenAISubagentDispatchRetainsKnownOwner(t *testing.T) {
	svc := newOpenAIRejectedFieldTestService(nil)
	svc.settingService = NewSettingService(&codexPolicyMigrationRepoStub{values: map[string]string{SettingKeyOpenAI409OmitEncryptedHistoryEnabled: "true"}}, nil)
	const model = "gpt-6.2-sol"
	body := []byte(`{"model":"gpt-6.2-sol","input":[{"type":"agent_message","encrypted_content":"first"}]}`)
	c := newOpenAIRejectedFieldTestContext(body)
	c.Request.Header.Set(openAISubagentHeader, "thread_spawn")
	c.Set("api_key", &APIKey{ID: 715, AllowLongContext: true})
	ctx := svc.WithOpenAIAgentMessageRecovery(context.Background(), c, body, "child", model)
	account := newOpenAIRejectedFieldTestAccount()
	req, err := http.NewRequest(http.MethodPost, "https://compat.example/v1/responses", bytes.NewReader(body))
	require.NoError(t, err)
	finish, err := svc.prepareOpenAIAgentRecoveryAttempt(ctx, account, req)
	require.NoError(t, err)
	finish(true)
	nextBody, err := sjson.SetRawBytes(body, "input.-1", []byte(`{"type":"agent_message","encrypted_content":"followup"}`))
	require.NoError(t, err)
	ctx = svc.WithOpenAIAgentMessageRecovery(context.Background(), c, nextBody, "child", model)
	require.True(t, openAIAgentRecoveryFromContext(ctx).ownerBindingRequired())
	require.NoError(t, svc.checkOpenAIAgentRecoveryAccount(ctx, account))
	other := *account
	other.ID++
	err = svc.checkOpenAIAgentRecoveryAccount(ctx, &other)
	require.Error(t, err)
	_, actual, changed, rebuildErr := svc.TryRebuildOpenAI409History(ctx, c, nextBody, "child", model, err)
	require.NoError(t, rebuildErr)
	require.False(t, changed)
	require.Equal(t, nextBody, actual)
}

func TestOpenAISubagentDispatchWebSocket(t *testing.T) {
	svc := newOpenAIRejectedFieldTestService(nil)
	manager, c, account := issue715WSManager(t, svc, context.Background())
	defer manager.abort()
	c.Request.Header.Set(openAISubagentHeader, "thread_spawn")
	source := []byte(`{"type":"response.create","model":"gpt-6-astra","instructions":"common guidance","input":[{"type":"agent_message","encrypted_content":"ws-assignment"},{"type":"function_call","namespace":"fixture_tools","name":"lookup_record","call_id":"call_ws","arguments":"{}"},{"type":"function_call_output","namespace":"fixture_tools","call_id":"call_ws","output":"done"}]}`)
	prepared, err := manager.prepareReadable(account, source)
	require.NoError(t, err)
	require.JSONEq(t, gjson.GetBytes(source, "input").Raw, gjson.GetBytes(prepared, "input").Raw)
	require.NoError(t, manager.beginSocket(account, source, prepared, "wss://native.example/v1/responses", http.Header{"Authorization": {"Bearer fixture"}}, "ctx_pool"))
	altered, err := sjson.DeleteBytes(prepared, "input.0.encrypted_content")
	require.NoError(t, err)
	require.Error(t, manager.beginSocket(account, source, altered, "wss://native.example/v1/responses", http.Header{"Authorization": {"Bearer fixture"}}, "ctx_pool"))
}
