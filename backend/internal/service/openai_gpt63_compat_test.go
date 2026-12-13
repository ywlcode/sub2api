//go:build unit

package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGPT63AstraCompatibilityContract(t *testing.T) {
	for _, model := range []string{
		"gpt-6.3-astra", "openai/GPT_6.3_ASTRA", "gpt-6.3-astra-max",
		"gpt-6.3-astra-openai-compact", "gpt-6.3-astra-2026-12-11",
	} {
		require.Equal(t, "gpt-6.3-astra", normalizeKnownOpenAICodexModel(model), model)
		require.Equal(t, "gpt-6.3-astra", normalizeCodexModel(model), model)
		if model == "gpt-6.3-astra-2026-12-11" {
			require.Equal(t, model, NormalizeOpenAICompatRequestedModel(model))
		} else {
			require.Equal(t, "gpt-6.3-astra", NormalizeOpenAICompatRequestedModel(model), model)
		}
		require.True(t, shouldAutoInjectPromptCacheKeyForCompat(model), model)
		require.True(t, openai.RequiresResponsesForToolCalls(model), model)
		require.True(t, configuredCodexSupportsPriorityServiceTier(model), model)
		require.False(t, openAIModelSupportsUltrafast(model), model)
		require.Equal(t, "max", normalizeOpenAIReasoningEffortForModel("max", model), model)
	}

	for _, effort := range []string{"none", "minimal"} {
		require.ErrorContains(t, validateGPT61CompatRequest([]byte(`{"reasoning":{"effort":"`+effort+`"}}`), "gpt-6.3-astra"), "does not support reasoning effort")
	}
}

func TestGPT63AstraAnthropicNormalization(t *testing.T) {
	for _, tc := range []struct {
		model, wantEffort string
	}{
		{"openai/gpt-6.3-astra-max", "max"},
		{"gpt-6.3-astra-high", "high"},
		{"gpt-6.3-astra-2026-12-11", ""},
		{"gpt-6.3-astra-openai-compact", ""},
	} {
		req := &apicompat.AnthropicRequest{Model: tc.model}
		applyOpenAICompatModelNormalization(req)
		if tc.model == "gpt-6.3-astra-2026-12-11" {
			require.Equal(t, tc.model, req.Model)
		} else {
			require.Equal(t, "gpt-6.3-astra", req.Model, tc.model)
		}
		if tc.wantEffort == "" {
			require.Nil(t, req.OutputConfig, tc.model)
		} else {
			require.Equal(t, tc.wantEffort, req.OutputConfig.Effort, tc.model)
		}
	}

	req := &apicompat.AnthropicRequest{
		Model:        "gpt-6.3-astra-max",
		OutputConfig: &apicompat.AnthropicOutputConfig{Effort: "max"},
	}
	applyOpenAICompatModelNormalization(req)
	converted, err := apicompat.AnthropicToResponses(req)
	require.NoError(t, err)
	require.Equal(t, "max", converted.Reasoning.Effort)
}

func TestGPT63AstraResponsesNormalizationPreservesUnknownFields(t *testing.T) {
	body := []byte(`{
		"model":"gpt-6.3-astra",
		"temperature":0.7,
		"top_p":0.9,
		"logprobs":true,
		"top_logprobs":3,
		"include":["reasoning.encrypted_content","message.output_text.logprobs"],
		"reasoning":{"effort":"max","experimental":{"persistent":true}},
		"input":[{"role":"user","content":[{"type":"input_text","text":"hi","future_field":{"keep":true}}]}]
	}`)

	normalized, changed, err := normalizeGPT6ResponsesSampling(body, "gpt-6.3-astra")
	require.NoError(t, err)
	require.True(t, changed)
	for _, path := range []string{"temperature", "top_p", "logprobs", "top_logprobs"} {
		require.False(t, gjson.GetBytes(normalized, path).Exists(), path)
	}
	require.Equal(t, "reasoning.encrypted_content", gjson.GetBytes(normalized, "include.0").String())
	require.True(t, gjson.GetBytes(normalized, "reasoning.experimental.persistent").Bool())
	require.True(t, gjson.GetBytes(normalized, "input.0.content.0.future_field.keep").Bool())
}

func TestGPT63AstraCatalogAndServiceTiers(t *testing.T) {
	descriptor := newConfiguredCodexModelDescriptor("gpt-6.3-astra")
	require.Equal(t, "GPT-6.3 Astra", descriptor.DisplayName)
	require.EqualValues(t, 272_000, descriptor.ContextWindow)
	require.EqualValues(t, 872_000, descriptor.MaxContextWindow)
	levels := make([]string, 0, len(descriptor.SupportedReasoningLevels))
	for _, level := range descriptor.SupportedReasoningLevels {
		levels = append(levels, level.Effort)
	}
	require.Equal(t, []string{"low", "medium", "high", "xhigh", "max", "ultra", "persistent"}, levels)
	require.Len(t, descriptor.ServiceTiers, 1)
	require.Equal(t, "priority", descriptor.ServiceTiers[0].ID)

	account := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"base_url": "https://api.openai.com/v1"}}
	caps := accountCodexToolCapabilities(account, "gpt-6.3-astra")
	require.NotContains(t, string(caps["service_tiers"]), "ultrafast")

	group := &Group{ID: 1, Platform: PlatformOpenAI, Status: StatusActive, Hydrated: true, ForceOpenAIFast: true, ForceOpenAIUltrafast: true}
	ctx := context.WithValue(context.Background(), ctxkey.Group, group)
	require.Equal(t, OpenAIFastTierPriority, openAIGroupForcedServiceTier(ctx, account, "gpt-6.3-astra"))
}

func TestGPT63AstraResponsesToChatFallbackDropsSampling(t *testing.T) {
	account := passthroughArgsFallbackAccount()
	account.Credentials["model_mapping"] = map[string]any{"public": "gpt-6.3-astra"}
	body := []byte(`{"model":"public","input":"hi","temperature":0.3,"top_p":0.8,"reasoning":{"effort":"max"}}`)
	captured := &httpUpstreamRecorder{err: errors.New("capture outbound request")}
	svc := &OpenAIGatewayService{cfg: passthroughArgsTestConfig(), httpUpstream: captured}
	_, err := svc.forwardResponsesViaRawChatCompletions(context.Background(), adaptiveProtocolTestContext("/v1/responses", body), account, body, time.Now())
	require.Error(t, err)
	var outbound map[string]any
	require.NoError(t, json.Unmarshal(captured.lastBody, &outbound))
	require.Equal(t, "gpt-6.3-astra", outbound["model"])
	require.Equal(t, "max", outbound["reasoning_effort"])
	require.NotContains(t, outbound, "temperature")
	require.NotContains(t, outbound, "top_p")
}
