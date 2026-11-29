//go:build unit

package service

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func cachePricingFloat(v float64) *float64 { return &v }

func cachePricingDecision(raw OpenAIUsage, read int) *CacheBillingDecision {
	eff := raw
	eff.CacheReadInputTokens = read
	return &CacheBillingDecision{Version: 1, Policy: PromptCacheBillingModeMaxCache, ChannelID: 31, ChannelRevision: 9,
		AccountID: 3, Algorithm: "v1", Upstream: raw, Effective: eff, SimulatedCacheReadTokens: &read, Applied: true}
}

type cachePricingFixture struct {
	svc  *OpenAIGatewayService
	logs *openAIRecordUsageLogRepoStub
	in   *OpenAIRecordUsageInput
	bind CacheBillingRequestPricing
	d    *CacheBillingDecision
}

func newCachePricingFixture(t *testing.T) *cachePricingFixture {
	t.Helper()
	logs := &openAIRecordUsageLogRepoStub{inserted: true}
	svc := newOpenAIRecordUsageServiceForTest(logs, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{},
		&openAIUserGroupRateRepoStub{rate: cachePricingFloat(.25)})
	group := newPeakGroup(true, "14:00", "18:00", 3)
	group.ID, group.Platform, group.RateMultiplier, group.FreeOpenAIFast = 23, PlatformOpenAI, .5, true
	group.ModelPricing = []ChannelModelPricing{{Models: []string{"key-price"}, Platform: PlatformOpenAI, BillingMode: BillingModeToken,
		InputPrice: cachePricingFloat(.001000000003), OutputPrice: cachePricingFloat(.002), CacheReadPrice: cachePricingFloat(.0001),
		CacheWritePrice: cachePricingFloat(.0004), CacheWrite12hPrice: cachePricingFloat(.0008), FastMultiplier: cachePricingFloat(2)}}
	svc.resolver = NewModelPricingResolver(nil, svc.billingService)
	user := &User{ID: 2}
	key := &APIKey{ID: 1, UserID: user.ID, User: user, GroupID: &group.ID, Group: group, Quota: 15, RateLimit5h: 20}
	account := &Account{ID: 3, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, RateMultiplier: cachePricingFloat(.7),
		GroupRateMultiplier: cachePricingFloat(2), Extra: map[string]any{"quota_limit": 90.0, "quota_daily_limit": 30.0}}
	raw := OpenAIUsage{InputTokens: 1000, OutputTokens: 50, CacheReadKnown: true, CacheCreationInputTokens: 100,
		CacheCreation30mInputTokens: 40, CacheCreation12hInputTokens: 60}
	tier := "priority"
	result := &OpenAIForwardResult{RequestID: "cache-price", Model: "public-alias", UpstreamModel: "vendor-routed", Usage: raw, ServiceTier: &tier}
	fields := ChannelUsageFields{ChannelID: 18, OriginalModel: "public-alias", ChannelMappedModel: "public-alias",
		APIKeyMappedModel: "key-price", BillingModelSource: BillingModelSourceRequested}
	return &cachePricingFixture{svc: svc, logs: logs, d: cachePricingDecision(raw, 700),
		in: &OpenAIRecordUsageInput{Result: result, APIKey: key, User: user, Account: account, APIKeyService: &openAIRecordUsageAPIKeyQuotaStub{},
			ChannelUsageFields: fields, PricingAt: at(15, 30)},
		bind: CacheBillingRequestPricing{APIKey: key, ChannelUsageFields: fields, PricingAt: at(15, 30), HeaderTimeoutRetries: 1}}
}

func (f *cachePricingFixture) freeze() string {
	return f.svc.freezeCacheBillingQuote(WithCacheBillingPricing(context.Background(), f.bind), nil, f.in.Account, f.in.Result, f.d)
}

// Dropping the in-memory quote through JSON means recovery can use only the
// signed-off amounts and evidence actually carried by the journal.
type cachePricingJournal struct {
	UsageBillingRepository
	DurableUsageBillingRepository
	event UsageBillingEvent
}

func (j *cachePricingJournal) StageUsageBilling(_ context.Context, cmd *UsageBillingCommand, u *UsageLog) error {
	raw, err := json.Marshal(UsageBillingEvent{Version: UsageBillingEventCache, Command: *cmd, Usage: *u})
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &j.event); err != nil {
		return err
	}
	return j.event.ValidateVersion()
}

func (j *cachePricingJournal) ApplyStagedUsageBilling(_ context.Context, key UsageBillingEventKey) (*UsageBillingRecovery, error) {
	if key.APIKeyID != j.event.Command.APIKeyID || key.RequestID != j.event.Command.RequestID {
		return nil, ErrUsageBillingRequestConflict
	}
	return &UsageBillingRecovery{Event: j.event}, nil
}

func TestCacheBillingPricingFrozenSettlement(t *testing.T) {
	for _, durable := range []bool{false, true} {
		for _, subscription := range []bool{false, true} {
			t.Run(fmt.Sprintf("durable=%t/subscription=%t", durable, subscription), func(t *testing.T) {
				f := newCachePricingFixture(t)
				ordinary := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{}}
				journal := &cachePricingJournal{}
				f.svc.usageBillingRepo = ordinary
				if durable {
					f.svc.usageBillingRepo = journal
				}
				if subscription {
					f.bind.Subscription = &UserSubscription{ID: 29, UserID: f.in.User.ID, GroupID: *f.in.APIKey.GroupID}
					f.in.Subscription = f.bind.Subscription
				}
				f.svc.channelService = newTestChannelServiceForStats(t, &Channel{ID: 18, Status: StatusActive, AccountStatsPricingRules: []AccountStatsPricingRule{
					{AccountIDs: []int64{3}, Pricing: []ChannelModelPricing{{Models: []string{"vendor-routed"}, Platform: PlatformOpenAI,
						InputPrice: cachePricingFloat(.004), OutputPrice: cachePricingFloat(.003), CacheReadPrice: cachePricingFloat(.001),
						CacheWritePrice: cachePricingFloat(.001), CacheWrite12hPrice: cachePricingFloat(.002)}}},
				}}, 23, PlatformOpenAI)
				original := f.in.Result.Usage
				require.Empty(t, f.freeze())
				require.Empty(t, f.freeze())
				const writes = 40*.0004 + 60*.0008
				const rawStd = 900*.001000000003 + 50*.002 + writes
				const effectiveStd = 200*.001000000003 + 700*.0001 + 50*.002 + writes
				const rawBase, effectiveBase = rawStd * 2 * 2, effectiveStd * 2 * 2 // served Fast and one earlier attempt
				const actual = effectiveStd * .25 * 2 * 3 * 2                       // Standard, personal rate, account, peak, retry
				require.InDelta(t, rawBase, *f.d.UpstreamBaseCost, 1e-13)
				require.InDelta(t, rawStd*.25*2*3*2, f.d.quote.upstream.cost.ActualCost, 1e-13)
				require.InDelta(t, effectiveBase, f.d.quote.effective.cost.TotalCost, 1e-13)
				require.InDelta(t, actual, f.d.quote.effective.cost.ActualCost, 1e-13)
				f.in.Result.CacheBilling = f.d

				// A different group, quota flags, model, tier, request time, and no
				// pricing service at all must leave the terminal quote unchanged.
				f.in.APIKey.Group, f.in.APIKey.GroupID = nil, nil
				f.in.APIKey.Quota, f.in.APIKey.RateLimit5h = 0, 0
				f.in.Account.GroupRateMultiplier, f.in.Account.RateMultiplier = cachePricingFloat(100), cachePricingFloat(10)
				f.in.Subscription, f.in.PricingAt = nil, at(2, 0)
				f.in.ChannelUsageFields = ChannelUsageFields{}
				f.in.Result.Model, f.in.Result.UpstreamModel, f.in.Result.ServiceTier = "new-alias", "different", nil
				f.svc.billingService, f.svc.resolver, f.svc.channelService = nil, nil, nil
				require.NoError(t, f.svc.RecordUsage(context.Background(), f.in))
				cmd, row := ordinary.lastCmd, f.logs.lastLog
				if durable {
					cmd, row = &journal.event.Command, &journal.event.Usage
					require.Nil(t, row.CacheBilling.quote)
					require.Zero(t, f.logs.calls)
				}
				require.NotNil(t, cmd)
				require.NotNil(t, row)
				require.NotNil(t, row.CacheBilling)
				require.Equal(t, original, f.in.Result.Usage)
				require.True(t, openAIGroupAntiDistillationUsageEligible(f.in.Result))
				require.Zero(t, f.in.Result.Usage.CacheReadInputTokens)
				require.Equal(t, "public-alias", row.Model)
				require.Equal(t, "vendor-routed", *row.UpstreamModel)
				require.Equal(t, "priority", *row.ServiceTier)
				require.Equal(t, int64(23), *row.GroupID)
				require.Equal(t, 1.5, row.RateMultiplier)
				require.Equal(t, .7, *row.AccountRateMultiplier)
				require.Equal(t, [6]int{200, 700, 100, 40, 60, 50}, [6]int{row.InputTokens, row.CacheReadTokens, row.CacheCreationTokens,
					row.CacheCreation30mTokens, row.CacheCreation12hTokens, row.OutputTokens})
				require.Equal(t, original.billingUsageTokens(), row.CacheBilling.Upstream.billingUsageTokens())
				require.InDelta(t, rawBase, *row.CacheBilling.UpstreamBaseCost, 1e-13)
				require.NotNil(t, row.AccountStatsCost)
				require.InDelta(t, 900*.004+50*.003+40*.001+60*.002, *row.AccountStatsCost, 1e-13)
				require.InDelta(t, effectiveBase, row.TotalCost, 1e-13)
				require.Equal(t, QuantizeUsageBillingAmount(actual), row.ActualCost)
				require.NotNil(t, row.CustomerCostDetails)
				require.True(t, row.CustomerCostDetails.FreeFast)
				require.InDelta(t, actual, *cmd.QuotedActualCost, 1e-13)
				require.NotEqual(t, *cmd.QuotedActualCost, row.ActualCost)
				require.Equal(t, row.ActualCost, cmd.APIKeyQuotaCost)
				require.Equal(t, row.ActualCost, cmd.APIKeyRateLimitCost)
				require.Equal(t, QuantizeUsageBillingAmount(rawBase*.7), cmd.AccountQuotaCost)
				require.True(t, cmd.AccountQuotaHasDailyLimit)
				if subscription {
					require.Equal(t, row.ActualCost, cmd.SubscriptionCost)
					require.Equal(t, int64(29), *cmd.SubscriptionID)
					require.Zero(t, cmd.BalanceCost)
					require.Zero(t, cmd.PlatformQuotaCost)
				} else {
					require.Equal(t, row.ActualCost, cmd.BalanceCost)
					require.Equal(t, row.ActualCost, cmd.PlatformQuotaCost)
					require.Equal(t, PlatformOpenAI, cmd.PlatformQuotaPlatform)
					require.Zero(t, cmd.SubscriptionCost)
				}
				event := UsageBillingEvent{Version: UsageBillingEventCache, Command: *cmd, Usage: *row}
				require.NoError(t, event.ValidateVersion())
				event.Usage.AccountStatsCost = nil
				require.ErrorIs(t, event.ValidateVersion(), ErrUsageBillingRequestConflict)
			})
		}
	}
}

func TestCacheBillingPricingRejectsUncertified(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*cachePricingFixture)
	}{
		{"missing-catalog", func(f *cachePricingFixture) { f.bind.APIKey.Group.ModelPricing = nil }},
		{"group-pricer-unavailable", func(f *cachePricingFixture) { f.svc.resolver = nil }},
		{"blank-card", func(f *cachePricingFixture) {
			f.bind.APIKey.Group.ModelPricing[0] = ChannelModelPricing{Models: []string{"key-price"}}
		}},
		{"missing-read", func(f *cachePricingFixture) { f.bind.APIKey.Group.ModelPricing[0].CacheReadPrice = nil }},
		{"increased-read", func(f *cachePricingFixture) {
			f.bind.APIKey.Group.ModelPricing[0].CacheReadPrice = cachePricingFloat(.2)
		}},
		{"increased-read-with-free-customer", func(f *cachePricingFixture) {
			f.in.Account.GroupRateMultiplier = cachePricingFloat(0)
			f.bind.APIKey.Group.ModelPricing[0].CacheReadPrice = cachePricingFloat(.2)
		}},
		{"non-finite", func(f *cachePricingFixture) {
			f.bind.APIKey.Group.ModelPricing[0].InputPrice = cachePricingFloat(math.Inf(1))
		}},
		{"per-request", func(f *cachePricingFixture) {
			p := &f.bind.APIKey.Group.ModelPricing[0]
			p.BillingMode, p.PerRequestPrice = BillingModePerRequest, cachePricingFloat(2)
		}},
		{"bps-result", func(f *cachePricingFixture) { f.in.Result.UpstreamEndpoint = "/basispoints/api/responses" }},
		{"image-usage", func(f *cachePricingFixture) { f.in.Result.Usage.ImageInputTokens = 1 }},
		{"tool", func(f *cachePricingFixture) { f.in.Result.Usage.NativeToolUsage = &VolcengineToolUsage{} }},
		{"search", func(f *cachePricingFixture) { f.in.Result.WebSearchCalls = 1 }},
		{"disconnected", func(f *cachePricingFixture) { f.in.Result.ClientDisconnect = true }},
		{"response-conflict", func(f *cachePricingFixture) { f.in.Result.UpstreamResponseModelConflict = true }},
		{"unknown-zero", func(f *cachePricingFixture) { f.d.Upstream.CacheReadKnown = false }},
		{"changed-output", func(f *cachePricingFixture) { f.d.Effective.OutputTokens++ }},
		{"changed-writes", func(f *cachePricingFixture) { f.d.Effective.CacheCreation12hInputTokens-- }},
		{"raw-mismatch", func(f *cachePricingFixture) { f.in.Result.Usage.InputTokens++ }},
		{"missing-time", func(f *cachePricingFixture) { f.bind.PricingAt = time.Time{} }},
		{"missing-model", func(f *cachePricingFixture) { f.bind.OriginalModel = "" }},
		{"stale-group", func(f *cachePricingFixture) { f.bind.APIKey.GroupID = i64p(999) }},
		{"wrong-account", func(f *cachePricingFixture) { f.d.AccountID++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCachePricingFixture(t)
			tc.change(f)
			require.NotEmpty(t, f.freeze())
			require.Nil(t, f.d.quote)
			require.Nil(t, f.d.UpstreamBaseCost)
		})
	}
	f := newCachePricingFixture(t)
	require.NotEmpty(t, f.svc.freezeCacheBillingQuote(context.Background(), nil, f.in.Account, f.in.Result, f.d))
	c := &gin.Context{}
	SetActualOpenAIUpstreamEndpoint(c, "/basispoints/api/responses")
	require.Equal(t, "bps_billing", f.svc.freezeCacheBillingQuote(WithCacheBillingPricing(context.Background(), f.bind), c, f.in.Account, f.in.Result, f.d))
	forced := WithForceCacheBilling(WithCacheBillingPricing(context.Background(), f.bind))
	require.NotEmpty(t, f.svc.freezeCacheBillingQuote(forced, nil, f.in.Account, f.in.Result, f.d))
}

func TestCacheBillingPricingLongContext(t *testing.T) {
	for _, tc := range []struct {
		name, accountType    string
		group, account, want bool
	}{
		{"group", AccountTypeAPIKey, true, false, true},
		{"account", AccountTypeAPIKey, false, true, true},
		{"off", AccountTypeAPIKey, false, false, false},
		{"credential exemption", AccountTypeOAuth, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCachePricingFixture(t)
			f.in.Account.Type = tc.accountType
			f.in.Account.Extra[openAILongContextBillingEnabledKey] = tc.account
			f.in.APIKey.Group.LongContextPricingEnabled = tc.group
			f.bind.OriginalModel, f.bind.APIKeyMappedModel, f.bind.ChannelMappedModel = "gpt-6.1-sol", "", ""
			f.bind.HeaderTimeoutRetries = 0
			f.in.Result.Model, f.in.Result.UpstreamModel, f.in.Result.ServiceTier = f.bind.OriginalModel, "", nil
			raw := OpenAIUsage{InputTokens: 300000, CacheReadKnown: true, OutputTokens: 2000, CacheCreationInputTokens: 20000}
			f.in.Result.Usage, f.d = raw, cachePricingDecision(raw, 250000)
			require.Empty(t, f.freeze())
			inFactor, outFactor := 1.0, 1.0
			if tc.want {
				inFactor, outFactor = 2, 1.5
			}
			require.Equal(t, tc.want, f.d.quote.upstream.cost.LongContextBillingApplied)
			require.Equal(t, tc.want, f.d.quote.effective.cost.LongContextBillingApplied)
			require.InDelta(t, (280000*2e-6+20000*2.5e-6)*inFactor+2000*10e-6*outFactor, *f.d.UpstreamBaseCost, 1e-12)
			require.InDelta(t, (30000*2e-6+250000*.1e-6+20000*2.5e-6)*inFactor+2000*10e-6*outFactor, f.d.quote.effective.cost.TotalCost, 1e-12)
		})
	}
	t.Run("channel interval uses total input", func(t *testing.T) {
		f := newCachePricingFixture(t)
		card := f.in.APIKey.Group.ModelPricing[0]
		f.in.APIKey.Group.ModelPricing = nil
		f.in.APIKey.Group.LongContextPricingEnabled = true
		f.bind.HeaderTimeoutRetries, f.in.Result.ServiceTier = 0, nil
		card.Intervals = []PricingInterval{{MinTokens: 800, InputPrice: cachePricingFloat(.005), CacheReadPrice: cachePricingFloat(.0002)}}
		c := newTestChannelServiceForStats(t, &Channel{ID: 18, Status: StatusActive}, 23, PlatformOpenAI)
		c.cache.Load().(*channelCache).pricingByGroupModel[channelModelKey{groupID: 23, platform: PlatformOpenAI, model: "key-price"}] = &card
		f.svc.resolver = NewModelPricingResolver(c, f.svc.billingService)
		require.Empty(t, f.freeze())
		require.InDelta(t, 900*.005, f.d.quote.upstream.cost.InputCost, 1e-15)
		require.InDelta(t, 200*.005, f.d.quote.effective.cost.InputCost, 1e-15)
		require.InDelta(t, 700*.0002, f.d.quote.effective.cost.CacheReadCost, 1e-15)
	})
}

func TestCacheBillingPricingRawStatsAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name     string
		channel  *Channel
		wantBase bool
		want     *float64
	}{
		{name: "unknown vendor", channel: &Channel{}},
		{name: "raw customer tariff", channel: &Channel{ApplyPricingToAccountStats: true}, wantBase: true},
		{name: "incomplete vendor rule", channel: &Channel{ApplyPricingToAccountStats: true, AccountStatsPricingRules: []AccountStatsPricingRule{
			{GroupIDs: []int64{23}, Pricing: []ChannelModelPricing{{Models: []string{"vendor-routed"}, Platform: PlatformOpenAI, OutputPrice: cachePricingFloat(2)}}},
		}}},
		{name: "explicitly free vendor", want: cachePricingFloat(0), channel: &Channel{AccountStatsPricingRules: []AccountStatsPricingRule{
			{GroupIDs: []int64{23}, Pricing: []ChannelModelPricing{{Models: []string{"vendor-routed"}, Platform: PlatformOpenAI, InputPrice: cachePricingFloat(0), OutputPrice: cachePricingFloat(0), CacheWritePrice: cachePricingFloat(0)}}},
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCachePricingFixture(t)
			tc.channel.Status = StatusActive
			f.svc.channelService = newTestChannelServiceForStats(t, tc.channel, 23, PlatformOpenAI)
			f.svc.usageBillingRepo = &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{}}
			require.Empty(t, f.freeze())
			f.in.Result.CacheBilling = f.d
			require.NoError(t, f.svc.RecordUsage(context.Background(), f.in))
			row := f.logs.lastLog
			want := tc.want
			if tc.wantBase {
				want = f.d.UpstreamBaseCost
				require.NotEqual(t, row.TotalCost, *want)
			}
			require.Equal(t, want, row.AccountStatsCost)
		})
	}
	t.Run("missing rate on fallback never becomes a zero or partial upstream quote", func(t *testing.T) {
		f := newCachePricingFixture(t)
		f.bind.APIKey.Group.ModelPricing[0].InputPrice = nil // Output and writes still have a charge.
		f.svc.channelService = newTestChannelServiceForStats(t, &Channel{Status: StatusActive, ApplyPricingToAccountStats: true}, 23, PlatformOpenAI)
		cmds := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{}}
		f.svc.usageBillingRepo = cmds
		require.NotEmpty(t, f.freeze())
		f.d.Applied, f.d.Effective, f.d.FallbackReason = false, f.d.Upstream, "pricing_unavailable"
		f.in.Result.CacheBilling = f.d
		require.NoError(t, f.svc.RecordUsage(context.Background(), f.in))
		row := f.logs.lastLog
		require.Positive(t, row.TotalCost) // the legacy partial-price charge is preserved
		require.Equal(t, 900, row.InputTokens)
		require.Zero(t, row.CacheReadTokens)
		require.Nil(t, row.CacheBilling.UpstreamBaseCost)
		require.Nil(t, row.AccountStatsCost)
		require.Equal(t, QuantizeUsageBillingAmount(row.TotalCost*.7), cmds.lastCmd.AccountQuotaCost)
		f.in.Result.CacheBilling = nil // historical, no evidence envelope
		require.NoError(t, f.svc.RecordUsage(context.Background(), f.in))
		require.Equal(t, f.logs.lastLog.TotalCost, *f.logs.lastLog.AccountStatsCost)
		require.Positive(t, cmds.lastCmd.AccountQuotaCost)
	})
	t.Run("BPS keeps legacy write-as-input and the original receipt", func(t *testing.T) {
		f := newCachePricingFixture(t)
		f.in.Account.Type = AccountTypeOAuth
		f.in.Account.Extra["openai_excel_bps"], f.in.Account.Extra["openai_excel_bps_cache_creation_as_input"] = true, true
		f.in.Result.UpstreamEndpoint = "/basispoints/api/responses"
		f.svc.usageBillingRepo = &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{}}
		require.Equal(t, "bps_billing", f.freeze())
		f.d.Applied, f.d.Effective, f.d.FallbackReason = false, f.d.Upstream, "bps_billing"
		f.in.Result.CacheBilling = f.d
		require.NoError(t, f.svc.RecordUsage(context.Background(), f.in))
		row := f.logs.lastLog
		require.Equal(t, 1000, row.InputTokens)
		require.Zero(t, row.CacheCreationTokens)
		require.Equal(t, 100, row.CacheBilling.Upstream.CacheCreationInputTokens)
		require.Equal(t, row.TotalCost, *row.CacheBilling.UpstreamBaseCost)
	})
	for _, tc := range []struct {
		name, reason string
		raw          func(*OpenAIUsage)
	}{
		{"unknown read", "upstream_cache_unknown", func(u *OpenAIUsage) { u.CacheReadKnown = false }},
		{"writes exceed total", "unsupported_body", func(u *OpenAIUsage) { u.CacheCreationInputTokens = u.InputTokens + 1 }},
		{"conflicting wire fields, plausible aggregate", "invalid_upstream_usage", func(*OpenAIUsage) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCachePricingFixture(t)
			f.svc.channelService = newTestChannelServiceForStats(t, &Channel{Status: StatusActive, ApplyPricingToAccountStats: true}, 23, PlatformOpenAI)
			cmds := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{}}
			f.svc.usageBillingRepo = cmds
			raw := f.in.Result.Usage
			tc.raw(&raw)
			f.in.Result.Usage = raw
			f.d.Applied, f.d.Upstream, f.d.Effective, f.d.FallbackReason = false, raw, raw, tc.reason
			f.in.Result.CacheBilling = f.d
			require.NoError(t, f.svc.RecordUsage(context.Background(), f.in))
			row := f.logs.lastLog
			require.Positive(t, row.TotalCost)
			require.Nil(t, row.AccountStatsCost)
			require.Nil(t, row.CacheBilling.UpstreamBaseCost)
			require.Equal(t, QuantizeUsageBillingAmount(row.TotalCost*.7), cmds.lastCmd.AccountQuotaCost)
		})
	}
}

func TestCacheBillingPricingFreeAndMissingRead(t *testing.T) {
	for _, tc := range []struct {
		name, readField string
		groupFree       bool
		ok              bool
	}{
		{"missing catalog read", "", false, false}, {"explicit zero catalog read", `,"cache_read_input_token_cost":0`, false, true}, {"operator explicit zero", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCachePricingFixture(t)
			f.svc.billingService = NewBillingService(f.svc.cfg, newStubPricingServiceFromJSON(t, `{"key-price":{"litellm_provider":"openai","mode":"chat","input_cost_per_token":0.001,"output_cost_per_token":0.002`+tc.readField+`}}`))
			f.svc.resolver = NewModelPricingResolver(nil, f.svc.billingService)
			f.bind.APIKey.Group.ModelPricing = nil
			if tc.groupFree {
				f.bind.APIKey.Group.ModelPricing = []ChannelModelPricing{{Models: []string{"key-price"}, CacheReadPrice: cachePricingFloat(0)}}
			}
			f.bind.HeaderTimeoutRetries, f.in.Result.ServiceTier = 0, nil
			raw := OpenAIUsage{InputTokens: 1000, CacheReadKnown: true}
			f.in.Result.Usage, f.d = raw, cachePricingDecision(raw, 1000)
			reason := f.freeze()
			if !tc.ok {
				require.NotEmpty(t, reason)
				return
			}
			require.Empty(t, reason)
			f.in.Result.CacheBilling = f.d
			accounts := &accountQuotaIncrementRepoStub{}
			f.svc.accountRepo = accounts
			require.NoError(t, f.svc.RecordUsage(context.Background(), f.in))
			require.Zero(t, f.logs.lastLog.ActualCost)
			require.Equal(t, 1.0, *f.d.UpstreamBaseCost)
			require.Equal(t, []float64{.7}, accounts.calls) // legacy quota still increments for a free customer
		})
	}
}

func TestCacheBillingPricingCannotRepriceAnExposedDecision(t *testing.T) {
	for _, tc := range []struct {
		name    string
		corrupt func(*cachePricingFixture)
	}{
		{"lost quote", func(f *cachePricingFixture) { f.d.quote = nil }},
		{"lost upstream cost", func(f *cachePricingFixture) { f.d.UpstreamBaseCost = nil }},
		{"wrong key", func(f *cachePricingFixture) { f.in.APIKey.ID++ }},
		{"different raw tokens", func(f *cachePricingFixture) { f.in.Result.Usage.OutputTokens++ }},
		{"different billed tokens", func(f *cachePricingFixture) { f.d.Effective.CacheReadInputTokens-- }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCachePricingFixture(t)
			require.Empty(t, f.freeze())
			f.in.Result.CacheBilling = f.d
			cmds := &openAIRecordUsageBillingRepoStub{}
			f.svc.usageBillingRepo = cmds
			tc.corrupt(f)
			require.Error(t, f.svc.RecordUsage(context.Background(), f.in))
			require.Zero(t, cmds.calls)
			require.Zero(t, f.logs.calls)
		})
	}
}

func TestCacheBillingPricingRequestedEffort(t *testing.T) {
	for _, wireEffort := range []string{"", "high"} {
		t.Run("wire="+wireEffort, func(t *testing.T) {
			f := newCachePricingFixture(t)
			forwarded, requested := "low", "medium"
			f.in.Result.ReasoningEffort = &forwarded
			if wireEffort != "" {
				f.in.Result.RequestedReasoningEffort = &wireEffort
			}
			require.Empty(t, f.freeze())
			f.in.Result.CacheBilling = f.d
			f.in.Result.RequestedReasoningEffort = &requested
			f.svc.usageBillingRepo = &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{}}
			require.NoError(t, f.svc.RecordUsage(context.Background(), f.in))
			require.Equal(t, forwarded, *f.logs.lastLog.ReasoningEffort)
			want := requested
			if wireEffort != "" {
				want = wireEffort
			}
			require.Equal(t, want, *f.logs.lastLog.RequestedReasoningEffort)
		})
	}
}

func TestCacheBillingPricingFallbackKeepsCapturedRawQuote(t *testing.T) {
	f := newCachePricingFixture(t)
	require.Empty(t, f.freeze())
	rawCost := *f.d.quote.upstream.cost
	f.d.Applied, f.d.Effective, f.d.FallbackReason = false, f.d.Upstream, "billing_stage_failed"
	f.in.Result.CacheBilling = f.d
	f.svc.billingService, f.svc.resolver = nil, nil
	cmds := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{}}
	f.svc.usageBillingRepo = cmds
	require.NoError(t, f.svc.RecordUsage(context.Background(), f.in))
	row := f.logs.lastLog
	require.Equal(t, 900, row.InputTokens)
	require.Zero(t, row.CacheReadTokens)
	require.Equal(t, rawCost.TotalCost, row.TotalCost)
	require.Equal(t, rawCost.TotalCost, *row.CacheBilling.UpstreamBaseCost)
	require.Equal(t, QuantizeUsageBillingAmount(rawCost.ActualCost), cmds.lastCmd.BalanceCost)
	require.Nil(t, row.AccountStatsCost)
}

func TestCacheBillingPricingWithoutGroupUsesRequestInstant(t *testing.T) {
	cutoff := time.Date(2027, time.March, 1, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		at         time.Time
		tierFactor float64
	}{{cutoff.Add(-time.Nanosecond), 3}, {cutoff, 6}} {
		t.Run(tc.at.Format(time.RFC3339Nano), func(t *testing.T) {
			f := newCachePricingFixture(t)
			f.svc.resolver = nil
			f.in.APIKey.GroupID, f.in.APIKey.Group = nil, nil
			f.in.QuotaPlatform = PlatformOpenAI // handler can resolve a platform for an ungrouped key
			f.bind.ChannelUsageFields = ChannelUsageFields{OriginalModel: "gpt-6.2-sol", BillingModelSource: BillingModelSourceRequested}
			f.bind.PricingAt, f.bind.HeaderTimeoutRetries = tc.at, 0
			tier := "ultrafast"
			f.in.Result.Model, f.in.Result.UpstreamModel, f.in.Result.ServiceTier = f.bind.OriginalModel, "", &tier
			raw := OpenAIUsage{InputTokens: 1000, OutputTokens: 50, CacheReadKnown: true}
			f.in.Result.Usage, f.d = raw, cachePricingDecision(raw, 700)
			require.Empty(t, f.freeze())
			f.svc.billingService = nil
			f.in.Result.CacheBilling = f.d
			cmds := &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{}}
			f.svc.usageBillingRepo = cmds
			require.NoError(t, f.svc.RecordUsage(context.Background(), f.in))
			const rawBase = 1000*2e-6 + 50*10e-6
			const effectiveBase = 300*2e-6 + 700*.1e-6 + 50*10e-6
			require.InDelta(t, rawBase*tc.tierFactor, *f.d.UpstreamBaseCost, 1e-15)
			require.InDelta(t, effectiveBase*tc.tierFactor, f.logs.lastLog.TotalCost, 1e-15)
			require.Equal(t, QuantizeUsageBillingAmount(effectiveBase*tc.tierFactor*1.1*2), cmds.lastCmd.BalanceCost)
			require.Equal(t, f.in.QuotaPlatform, cmds.lastCmd.PlatformQuotaPlatform)
			require.Equal(t, cmds.lastCmd.BalanceCost, cmds.lastCmd.PlatformQuotaCost)
		})
	}
}

func TestCacheBillingPricingMappedModelAndServiceTier(t *testing.T) {
	t.Run("Free Fast model switch would raise the customer debit", func(t *testing.T) {
		f := newCachePricingFixture(t)
		f.in.APIKey.Group.ModelPricing = []ChannelModelPricing{
			{Models: []string{"base-card"}, InputPrice: cachePricingFloat(.01), CacheReadPrice: cachePricingFloat(.003), FastMultiplier: cachePricingFloat(1)},
			{Models: []string{"response-card"}, InputPrice: cachePricingFloat(.001), CacheReadPrice: cachePricingFloat(.0009), FastMultiplier: cachePricingFloat(5)},
		}
		f.bind.BillingModelSource, f.bind.HeaderTimeoutRetries = BillingModelSourceResponse, 0
		f.in.Result.UpstreamModel, f.in.Result.UpstreamResponseModel = "base-card", "response-card"
		raw := OpenAIUsage{InputTokens: 1000, CacheReadKnown: true}
		f.in.Result.Usage, f.d = raw, cachePricingDecision(raw, 1000)
		// The served quote goes from $5 to $3. At Standard, the selected
		// response card costs $1 raw and the selected baseline $3 effective.
		require.Equal(t, "cache_quote_increased", f.freeze())
		require.Nil(t, f.d.UpstreamBaseCost)
	})
	t.Run("response UltraFast, group model surcharge and legacy creation detail", func(t *testing.T) {
		f := newCachePricingFixture(t)
		key := f.in.APIKey
		key.Group.FreeOpenAIUltrafast = true
		key.Group.ModelPricing[0].UltrafastMultiplier = cachePricingFloat(4.5)
		f.svc.settingService = modelBillingSettings(t, ModelBillingConfig{Enabled: true, Rules: []ModelBillingRule{
			{Model: "key-price", Multiplier: 2.5, GroupIDs: []int64{key.Group.ID}},
		}})
		f.in.Account.Extra[OpenAIResponseTierBillingEnabledKey] = true
		tier := "default"
		f.in.Result.ServiceTier, f.in.Result.UpstreamResponseServiceTier = &tier, "ultrafast"
		raw := OpenAIUsage{InputTokens: 1000, OutputTokens: 50, CacheReadKnown: true, CacheCreation5mTokens: 40, CacheCreation1hTokens: 60}
		f.in.Result.Usage, f.d = raw, cachePricingDecision(raw, 700)
		f.in.Result.Usage.CacheReadKnown = false // the adapter observed the explicit native zero
		f.bind.HeaderTimeoutRetries = 0
		f.svc.usageBillingRepo = &openAIRecordUsageBillingRepoStub{result: &UsageBillingApplyResult{}}
		require.Empty(t, f.freeze())
		f.in.Result.CacheBilling = f.d
		require.NoError(t, f.svc.RecordUsage(context.Background(), f.in))
		row := f.logs.lastLog
		require.Equal(t, "ultrafast", *row.ServiceTier)
		require.Equal(t, [3]int{100, 40, 60}, [3]int{row.CacheCreationTokens, row.CacheCreation5mTokens, row.CacheCreation1hTokens})
		const rawStd = 900*.001000000003 + 50*.002 + 100*.0004
		const effStd = 200*.001000000003 + 700*.0001 + 50*.002 + 100*.0004
		require.InDelta(t, rawStd*4.5, *row.CacheBilling.UpstreamBaseCost, 1e-13)
		require.InDelta(t, effStd*4.5, row.TotalCost, 1e-13)
		require.Equal(t, QuantizeUsageBillingAmount(effStd*1.5*2.5), row.ActualCost)
		require.True(t, row.CustomerCostDetails.FreeUltrafast)
		require.False(t, openAIGroupAntiDistillationUsageEligible(f.in.Result))
	})
}
