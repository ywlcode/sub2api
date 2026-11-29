package repository

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUsageLogAccountCostSQLPreservesSnapshotUnknownAndHistoricalFallback(t *testing.T) {
	baseCost := usageLogAccountBaseCostSQL("u")
	normalizedBaseCost := strings.Join(strings.Fields(baseCost), " ")
	require.Contains(t, baseCost, "COALESCE(u.account_stats_cost,")
	require.Contains(t, baseCost, "WHEN u.cache_billing IS NULL THEN u.total_cost")
	require.Contains(t, normalizedBaseCost, "ELSE CASE WHEN jsonb_typeof(u.cache_billing #> '{upstream_base_cost}') = 'number'")
	require.Contains(t, baseCost, "END END)")
	require.Contains(t, usageLogAccountCostSQL("u"), "COALESCE(u.account_rate_multiplier, 1)")
}

func TestUsageLogUpstreamCounterSQLUsesInclusiveInputAndRetainsKnownZero(t *testing.T) {
	input := usageLogUpstreamInputTokensSQL("u")
	require.Contains(t, input, "'{upstream,total_input_tokens}'")
	require.Contains(t, input, "u.input_tokens, 0) + COALESCE(u.cache_read_tokens, 0) + COALESCE(u.cache_creation_tokens, 0)")
	output := usageLogUpstreamOutputTokensSQL("u")
	require.Contains(t, output, "'{upstream,output_tokens}'")

	cacheRead := usageLogUpstreamCacheReadTokensSQL("u")
	normalizedCacheRead := strings.Join(strings.Fields(cacheRead), " ")
	knownReadBranch := strings.Join(strings.Fields(`WHEN u.cache_billing #>> '{upstream,cache_read_known}' = 'true'
		THEN CASE WHEN jsonb_typeof(u.cache_billing #> '{upstream,cache_read_tokens}') = 'number'
			THEN (u.cache_billing #>> '{upstream,cache_read_tokens}')::bigint ELSE 0 END END`), " ")
	require.Contains(t, normalizedCacheRead, knownReadBranch,
		"a known omitted counter is zero, while an unknown snapshot reaches the outer CASE without a value and remains NULL")
	cacheReadKnown := strings.Join(strings.Fields(usageLogUpstreamCacheReadKnownSQL("u")), " ")
	require.Contains(t, cacheReadKnown, "WHEN u.cache_billing IS NULL THEN u.cache_read_tokens IS NOT NULL")
	require.Contains(t, cacheReadKnown, "ELSE COALESCE(u.cache_billing #>> '{upstream,cache_read_known}' = 'true', false) END")
}

func TestUsageLogUpstreamOrdinaryInputSQLSeparatesKnownCacheBuckets(t *testing.T) {
	ordinary := strings.Join(strings.Fields(usageLogUpstreamOrdinaryInputTokensSQL("u")), " ")
	require.Contains(t, ordinary, "WHEN u.cache_billing IS NULL THEN COALESCE(u.input_tokens, 0)")
	require.Contains(t, ordinary, "u.cache_billing #>> '{upstream,cache_read_known}' = 'true'")
	require.Contains(t, ordinary, "jsonb_typeof(u.cache_billing #> '{upstream,total_input_tokens}') = 'number'")
	require.Contains(t, ordinary, "THEN GREATEST((u.cache_billing #>> '{upstream,total_input_tokens}')::bigint")
	require.Contains(t, ordinary, "ELSE COALESCE(u.input_tokens, 0) END",
		"unknown cache-read snapshots keep the stored ordinary-input count instead of deriving one from incomplete buckets")
}
