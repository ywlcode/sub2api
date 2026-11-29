package dto

import (
	"encoding/json"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestCacheBillingFullAdminProjection(t *testing.T) {
	predicted := 600
	log := &service.UsageLog{CacheBilling: &service.CacheBillingDecision{
		Version: 1, Policy: "max_cache", ChannelID: 7, ChannelRevision: 3,
		Algorithm: "anchor_latest_v1", Applied: true,
		Upstream: service.OpenAIUsage{
			InputTokens: 1000, CacheReadKnown: true, CacheCreationInputTokens: 50, OutputTokens: 80,
			NativeToolUsage: &service.VolcengineToolUsage{},
		},
		Effective: service.OpenAIUsage{
			InputTokens: 1000, CacheReadKnown: true, CacheReadInputTokens: 600, CacheCreationInputTokens: 50, OutputTokens: 80,
		},
		SimulatedCacheReadTokens: &predicted, UpstreamBaseCost: f64Ptr(0),
	}}
	project := func(row any) map[string]json.RawMessage {
		t.Helper()
		b, err := json.Marshal(row)
		require.NoError(t, err)
		var fields map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(b, &fields))
		return fields
	}
	require.JSONEq(t, `{
		"version":1,"policy":"max_cache","channel_id":7,"channel_revision":3,
		"algorithm":"anchor_latest_v1","applied":true,
		"upstream":{"total_input_tokens":1000,"cache_read_tokens":0,"cache_creation_tokens":50,"output_tokens":80},
		"effective":{"total_input_tokens":1000,"cache_read_tokens":600,"cache_creation_tokens":50,"output_tokens":80},
		"simulated_cache_read_tokens":600,"upstream_base_cost":0
	}`, string(project(UsageLogFromServiceFullAdmin(log))["cache_billing"]))

	for _, projection := range []any{
		UsageLogFromService(log),
		UsageLogFromServiceForUser(log, true),
		UsageLogFromServiceAdmin(log), // Observer list and get-by-ID share this mapper.
	} {
		require.NotContains(t, project(projection), "cache_billing")
	}
	require.NotContains(t, project(UsageLogFromServiceFullAdmin(&service.UsageLog{})), "cache_billing")
}

func TestCacheBillingUnknownIsDistinctFromZero(t *testing.T) {
	d := &service.CacheBillingDecision{
		Policy: "max_cache", FallbackReason: "upstream_cache_unknown",
	}
	row := UsageLogFromServiceFullAdmin(&service.UsageLog{CacheBilling: d})
	require.Nil(t, row.CacheBilling.Effective.CacheReadTokens)
	require.Nil(t, row.CacheBilling.Upstream.CacheReadTokens)
	encoded, err := json.Marshal(row.CacheBilling)
	require.NoError(t, err)
	require.Contains(t, string(encoded), `"cache_read_tokens":null`)
	require.Contains(t, string(encoded), `"simulated_cache_read_tokens":null`)
	require.Contains(t, string(encoded), `"upstream_base_cost":null`)
	require.Contains(t, string(encoded), `"applied":false`)
	require.Contains(t, string(encoded), `"fallback_reason":"upstream_cache_unknown"`)

	zero := 0
	d.SimulatedCacheReadTokens = &zero
	row = UsageLogFromServiceFullAdmin(&service.UsageLog{CacheBilling: d})
	require.Equal(t, &zero, row.CacheBilling.SimulatedCacheReadTokens)
}
