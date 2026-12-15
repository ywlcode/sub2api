//go:build unit

package service

import (
	"bytes"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/sjson"
)

func TestSubagentCompactionRechecksFirstUse(t *testing.T) {
	svc := newOpenAIRejectedFieldTestService(nil)
	account := newOpenAIRejectedFieldTestAccount()
	issue715LearnRoute(t, svc, account, issue715OpaqueBody)
	body, err := sjson.SetRaw(issue715OpaqueBody, "input.-1", `{"type":"compaction_trigger"}`)
	require.NoError(t, err)
	body, err = sjson.Set(body, "stream", true)
	require.NoError(t, err)
	c, _ := newTurnStateTestContext(t, 716, "fixture-session")
	c.Set("api_key", &APIKey{ID: 716, GroupID: int64Ptr(715)})
	c.Request.Header.Set(openAISubagentHeader, "thread_spawn")
	MarkOpenAINativeCompactionV2(c)
	ctx := svc.WithOpenAIAgentMessageRecovery(context.Background(), c, []byte(body), "fixture-session", "gpt-6-astra")
	r := openAIAgentRecoveryFromContext(ctx)
	require.Nil(t, r.owner, "a different key cannot inherit an owner")
	require.Len(t, r.keys, 1)
	require.True(t, OpenAIAgentRecoveryNoReplay(ctx))
	attempt := func(wire string) error {
		req, err := http.NewRequest(http.MethodPost, "https://native.example/v1/responses", bytes.NewBufferString(wire))
		require.NoError(t, err)
		complete, err := svc.prepareOpenAIAgentRecoveryAttempt(ctx, account, req)
		complete(err == nil)
		return err
	}
	require.NoError(t, attempt(body))
	require.Nil(t, r.delivery)
	require.NotContains(t, svc.agentMessageRecovery.bindings, r.keys[0])
	for path, value := range map[string]string{
		"input.0.content.0.text":              "different task",
		"input.0.content.1.encrypted_content": "changed",
		"previous_response_id":                "resp_foreign",
		"conversation":                        "conv_foreign",
	} {
		changed, err := sjson.Set(body, path, value)
		require.NoError(t, err)
		require.Error(t, attempt(changed), path)
	}
	// Simulate a concurrent producer between the initial lookup and send.
	for _, binding := range []openAIAgentRecoveryBinding{
		{accountID: account.ID + 1}, {pending: "in-flight"}, {failed: true}, {conflicted: true},
	} {
		binding.expiresAt = time.Now().Add(time.Minute)
		svc.agentMessageRecovery.bindings[r.keys[0]] = binding
		var refusal *OpenAIAgentRecoveryError
		require.ErrorAs(t, attempt(body), &refusal)
		require.Equal(t, "owner_conflict", refusal.Reason)
	}
}

func TestWithoutOpenAIRemoteCompactionV2FeatureKeepsOtherWireIdentity(t *testing.T) {
	header := http.Header{}
	header.Set("Authorization", "Bearer fixture")
	header["x-codex-beta-features"] = []string{"alpha, remote_compaction_v2 ,beta", "remote_compaction_v2"}

	stripped := withoutOpenAIRemoteCompactionV2Feature(header)

	require.Equal(t, []string{"alpha,beta"}, stripped["x-codex-beta-features"])
	require.Equal(t, "Bearer fixture", stripped.Get("Authorization"))
	require.Equal(t, []string{"alpha, remote_compaction_v2 ,beta", "remote_compaction_v2"}, header["x-codex-beta-features"], "the outbound request header must not be modified")

	onlyV2 := http.Header{}
	ensureOpenAIRemoteCompactionV2BetaFeature(onlyV2)
	require.Empty(t, withoutOpenAIRemoteCompactionV2Feature(onlyV2), "an API key compaction turn differs from its ordinary turn only by this token")
}

func TestOpenAIAgentRecoveryCompactionWireToleratesOnlyV2Negotiation(t *testing.T) {
	const url, model = "https://api.openai.com/v1/responses", "gpt-5.1"
	ordinary := http.Header{}
	ordinary.Set("Authorization", "Bearer fixture")
	owner := openAIAgentRecoveryWireDigest(url, ordinary, model)

	compaction := ordinary.Clone()
	ensureOpenAIRemoteCompactionV2BetaFeature(compaction)
	require.NotEqual(t, owner, openAIAgentRecoveryWireDigest(url, compaction, model))
	require.Equal(t, owner, openAIAgentRecoveryWireDigest(url, withoutOpenAIRemoteCompactionV2Feature(compaction), model))

	for name, mutate := range map[string]func(http.Header) (string, string){
		"credential": func(h http.Header) (string, string) { h.Set("Authorization", "Bearer other"); return url, model },
		"feature": func(h http.Header) (string, string) {
			h.Set("x-codex-beta-features", "other,remote_compaction_v2")
			return url, model
		},
		"url":   func(http.Header) (string, string) { return "https://other.example/v1/responses", model },
		"model": func(http.Header) (string, string) { return url, "gpt-5.1-mini" },
	} {
		t.Run(name, func(t *testing.T) {
			changed := compaction.Clone()
			changedURL, changedModel := mutate(changed)
			require.NotEqual(t, owner, openAIAgentRecoveryWireDigest(changedURL, withoutOpenAIRemoteCompactionV2Feature(changed), changedModel))
		})
	}
}
