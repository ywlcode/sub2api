package service

import (
	"bytes"
	"context"
	"net/http"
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
	source := []byte(`{"type":"response.create","model":"gpt-6-astra","instructions":"common guidance","input":[{"type":"agent_message","encrypted_content":"ws-assignment"}]}`)
	prepared, err := manager.prepareReadable(account, source)
	require.NoError(t, err)
	require.JSONEq(t, gjson.GetBytes(source, "input").Raw, gjson.GetBytes(prepared, "input").Raw)
	require.NoError(t, manager.beginSocket(account, source, prepared, "wss://native.example/v1/responses", http.Header{"Authorization": {"Bearer fixture"}}, "ctx_pool"))
	altered, err := sjson.DeleteBytes(prepared, "input.0.encrypted_content")
	require.NoError(t, err)
	require.Error(t, manager.beginSocket(account, source, altered, "wss://native.example/v1/responses", http.Header{"Authorization": {"Bearer fixture"}}, "ctx_pool"))
}
