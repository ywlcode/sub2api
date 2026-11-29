package dto

import "github.com/Wei-Shaw/sub2api/internal/service"

// FullAdminUsageLog extends the projection also used for observers with the
// fields reserved for the unrestricted administrator endpoint.
type FullAdminUsageLog struct {
	*AdminUsageLog
	CacheBilling *AdminCacheBillingDecision `json:"cache_billing,omitempty"`
}

// Keep the HTTP allowlist independent of the persisted decision and its private quote.
type AdminCacheBillingDecision struct {
	Version                  int                    `json:"version"`
	Policy                   string                 `json:"policy"`
	ChannelID                int64                  `json:"channel_id"`
	ChannelRevision          int64                  `json:"channel_revision"`
	Algorithm                string                 `json:"algorithm"`
	Upstream                 AdminCacheBillingUsage `json:"upstream"`
	Effective                AdminCacheBillingUsage `json:"effective"`
	SimulatedCacheReadTokens *int                   `json:"simulated_cache_read_tokens"`
	Applied                  bool                   `json:"applied"`
	FallbackReason           string                 `json:"fallback_reason,omitempty"`
	UpstreamBaseCost         *float64               `json:"upstream_base_cost"`
}

type AdminCacheBillingUsage struct {
	TotalInputTokens    int  `json:"total_input_tokens"`
	CacheReadTokens     *int `json:"cache_read_tokens"`
	CacheCreationTokens int  `json:"cache_creation_tokens"`
	OutputTokens        int  `json:"output_tokens"`
}

func UsageLogFromServiceFullAdmin(l *service.UsageLog) *FullAdminUsageLog {
	if l == nil {
		return nil
	}
	row := &FullAdminUsageLog{AdminUsageLog: UsageLogFromServiceAdmin(l)}
	if d := l.CacheBilling; d != nil {
		row.CacheBilling = &AdminCacheBillingDecision{
			Version: d.Version, Policy: d.Policy, ChannelID: d.ChannelID, ChannelRevision: d.ChannelRevision,
			Algorithm: d.Algorithm, Applied: d.Applied, FallbackReason: d.FallbackReason,
			Upstream:                 adminCacheBillingUsage(d.Upstream, d.Upstream.CacheReadKnown),
			Effective:                adminCacheBillingUsage(d.Effective, d.Effective.CacheReadKnown),
			SimulatedCacheReadTokens: d.SimulatedCacheReadTokens,
			UpstreamBaseCost:         d.UpstreamBaseCost,
		}
	}
	return row
}

func adminCacheBillingUsage(u service.OpenAIUsage, readKnown bool) AdminCacheBillingUsage {
	usage := AdminCacheBillingUsage{
		TotalInputTokens:    u.InputTokens,
		CacheCreationTokens: u.CacheCreationInputTokens,
		OutputTokens:        u.OutputTokens,
	}
	if readKnown {
		read := u.CacheReadInputTokens
		usage.CacheReadTokens = &read
	}
	return usage
}
