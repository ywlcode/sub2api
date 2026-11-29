package repository

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// 100 total input, 10 cache writes and 20 actual reads. Billing reclassifies
// 50 ordinary input tokens, without changing total input, duration buckets or output.
func cacheBillingTestDecision() *service.CacheBillingDecision {
	upstream := service.OpenAIUsage{
		InputTokens: 100, OutputTokens: 4, CacheReadKnown: true, CacheReadInputTokens: 20,
		CacheCreationInputTokens: 10, CacheCreation30mInputTokens: 3, CacheCreation12hInputTokens: 7,
	}
	effective := upstream
	effective.CacheReadInputTokens = 70
	simulated, rawBase := 70, 2.0
	return &service.CacheBillingDecision{
		Version: 1, Policy: "max_cache", ChannelID: 9, ChannelRevision: 17, Algorithm: "anchor_latest_v1",
		Upstream: upstream, Effective: effective, SimulatedCacheReadTokens: &simulated, Applied: true, UpstreamBaseCost: &rawBase,
	}
}

func setCacheBillingTestUsage(c *service.UsageBillingCommand, u *service.UsageLog) {
	u.CacheBilling = cacheBillingTestDecision()
	u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheCreationTokens = 20, 4, 70, 10
	u.CacheCreation30mTokens, u.CacheCreation12hTokens = 3, 7
	c.InputTokens, c.OutputTokens, c.CacheReadTokens, c.CacheCreationTokens = u.InputTokens, u.OutputTokens, u.CacheReadTokens, u.CacheCreationTokens
}

func TestCacheBillingJournalVersionAndFingerprint(t *testing.T) {
	c := service.UsageBillingCommand{UserID: 1, APIKeyID: 2, AccountID: 3, RequestID: "req", BalanceCost: .000078125}
	u := service.UsageLog{UserID: 1, APIKeyID: 2, AccountID: 3, RequestID: "req", ActualCost: .00007813, CreatedAt: time.Now()}
	setCacheBillingTestUsage(&c, &u)
	quote := c.BalanceCost
	c.QuotedActualCost = &quote
	c.Normalize()
	legacy := c.RequestFingerprint
	require.Equal(t, "426722623c4b61464d1ad369dd8d9c973b6c5b50c5ae0d158f37d17186867e36", legacy, "pre-upgrade fingerprint including unrounded quote")
	require.NoError(t, c.BindCacheBilling(&u))
	require.NotEqual(t, legacy, c.RequestFingerprint)
	e := service.UsageBillingEvent{Version: 2, Command: c, Usage: u}
	raw, err := json.Marshal(e)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"cache_read_known":true`)
	require.NotContains(t, string(raw), `"CacheBilling"`)
	var decoded service.UsageBillingEvent
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.NoError(t, decoded.ValidateVersion())
	require.Equal(t, u.CacheBilling, decoded.Usage.CacheBilling)
	require.Equal(t, quote, *decoded.Command.QuotedActualCost)

	for _, change := range []func(*service.UsageBillingEvent){
		func(r *service.UsageBillingEvent) { r.Usage.CacheBilling.ChannelRevision++ },
		func(r *service.UsageBillingEvent) { r.Usage.CacheBilling.AccountID = r.Usage.AccountID + 1 },
		func(r *service.UsageBillingEvent) { *r.Usage.CacheBilling.UpstreamBaseCost = 0 },
		func(r *service.UsageBillingEvent) { r.Usage.CacheBilling.Algorithm += "-different" },
		func(r *service.UsageBillingEvent) { r.Usage.TotalCost += .5 },
		func(r *service.UsageBillingEvent) { *r.Command.QuotedActualCost += .0000000001 },
		func(r *service.UsageBillingEvent) { r.Command.PlatformQuotaCost += .00000001 },
		func(r *service.UsageBillingEvent) { r.Usage.InputTokens++ },
		func(r *service.UsageBillingEvent) { r.Version = 1 },
		func(r *service.UsageBillingEvent) { r.Usage.CacheBilling = nil },
	} {
		require.NoError(t, json.Unmarshal(raw, &decoded))
		change(&decoded)
		require.Error(t, decoded.ValidateVersion())
	}
	require.NoError(t, json.Unmarshal(raw, &decoded))
	decoded.Command.PlatformUsageAt = time.Now().Add(time.Hour)
	decoded.Usage.CreatedAt = decoded.Usage.CreatedAt.Add(time.Hour)
	require.NoError(t, decoded.ValidateVersion())

	// The physical record and the journal use the decision's custom JSON. An
	// incidental service JSON response must not contain raw usage or policy.
	plain, err := json.Marshal(u)
	require.NoError(t, err)
	require.NotContains(t, string(plain), "cache_billing")
	require.NotContains(t, string(plain), "upstream_base_cost")
	u.CacheBilling = nil
	require.NoError(t, u.UnmarshalCacheBilling(nil))
	raw, err = u.MarshalCacheBilling()
	require.NoError(t, err)
	require.Nil(t, raw)
	old := service.UsageBillingEvent{Version: 1, Command: c, Usage: u}
	old.Command.RequestFingerprint = legacy
	raw, err = json.Marshal(old)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "cache_billing")
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.NoError(t, decoded.ValidateVersion())
	require.Equal(t, legacy, decoded.Command.RequestFingerprint)
	require.Nil(t, decoded.Usage.CacheBilling)
}

func TestCacheBillingSiteRejectsDecisionOutsideCanonicalField(t *testing.T) {
	event := service.UsageBillingEvent{Version: service.UsageBillingEventLegacy}
	legacy, err := json.Marshal(event)
	require.NoError(t, err)
	for _, loc := range []string{"", "command", "usage"} {
		for _, name := range []string{"cache_billing", "CacheBilling"} {
			var obj map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(legacy, &obj))
			dest := obj
			if loc != "" {
				dest = nil
				require.NoError(t, json.Unmarshal(obj[loc], &dest))
			}
			dest[name] = json.RawMessage(`{"applied":true}`)
			if loc != "" {
				obj[loc], err = json.Marshal(dest)
				require.NoError(t, err)
			}
			data, err := json.Marshal(obj)
			require.NoError(t, err)
			require.ErrorIs(t, validateSiteBillingFields(data), service.ErrUsageBillingEventVersion, "%s.%s", loc, name)
		}
	}
}

func TestCacheBillingRejectsInvalidStorage(t *testing.T) {
	u := service.UsageLog{CacheBilling: cacheBillingTestDecision()}
	u.CacheBilling.Effective.CacheReadInputTokens = 71
	_, err := u.MarshalCacheBilling()
	require.Error(t, err)
	require.Error(t, prepareUsageLogInsert(&u).err)
	for _, raw := range []string{`null`, `{}`, `{"version":99}`, `{"version":1,"policy":"max_cache"}`} {
		require.Error(t, u.UnmarshalCacheBilling([]byte(raw)), raw)
	}
}

func TestCacheBillingStoragePreservesCounterPresenceAndCreationDetails(t *testing.T) {
	for _, known := range []bool{false, true} {
		usage := service.OpenAIUsage{InputTokens: 100, OutputTokens: 4, CacheReadKnown: known, CacheCreationInputTokens: 10,
			CacheCreation5mTokens: 6, CacheCreation1hTokens: 4, CacheCreation30mInputTokens: 3, CacheCreation12hInputTokens: 7}
		log := service.UsageLog{CacheBilling: &service.CacheBillingDecision{Version: 1, Policy: "max_cache", FallbackReason: "no_match", Upstream: usage, Effective: usage}}
		raw, err := log.MarshalCacheBilling()
		require.NoError(t, err)
		var snapshot map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &snapshot))
		require.Equal(t, "null", string(snapshot["upstream_base_cost"]))
		require.Equal(t, "null", string(snapshot["simulated_cache_read_tokens"]))
		for _, name := range []string{"upstream", "effective"} {
			var bucket map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(snapshot[name], &bucket))
			if known {
				require.Equal(t, "true", string(bucket["cache_read_known"]))
				require.Equal(t, "0", string(bucket["cache_read_tokens"]))
			} else {
				require.Equal(t, "false", string(bucket["cache_read_known"]))
				require.Equal(t, "null", string(bucket["cache_read_tokens"]))
			}
			for key, want := range map[string]string{"total_input_tokens": "100", "output_tokens": "4", "cache_creation_tokens": "10",
				"cache_creation_5m_tokens": "6", "cache_creation_1h_tokens": "4", "cache_creation_30m_tokens": "3", "cache_creation_12h_tokens": "7"} {
				require.Equal(t, want, string(bucket[key]), "%s.%s", name, key)
			}
		}
		var decoded service.UsageLog
		require.NoError(t, decoded.UnmarshalCacheBilling(raw))
		require.Equal(t, log.CacheBilling, decoded.CacheBilling)
	}
}
