package repository

import "fmt"

func usageLogUpstreamInputTokensSQL(alias string) string {
	return fmt.Sprintf(`CASE
		WHEN %s.cache_billing IS NULL THEN COALESCE(%s.input_tokens, 0) + COALESCE(%s.cache_read_tokens, 0) + COALESCE(%s.cache_creation_tokens, 0)
		WHEN jsonb_typeof(%s.cache_billing #> '{upstream,total_input_tokens}') = 'number'
			THEN (%s.cache_billing #>> '{upstream,total_input_tokens}')::bigint
	END`, alias, alias, alias, alias, alias, alias)
}

func usageLogUpstreamOutputTokensSQL(alias string) string {
	return fmt.Sprintf(`CASE
		WHEN %s.cache_billing IS NULL THEN %s.output_tokens
		WHEN jsonb_typeof(%s.cache_billing #> '{upstream,output_tokens}') = 'number'
			THEN (%s.cache_billing #>> '{upstream,output_tokens}')::bigint
	END`, alias, alias, alias, alias)
}

func usageLogUpstreamCacheCreationTokensSQL(alias string) string {
	return fmt.Sprintf(`CASE
		WHEN %s.cache_billing IS NULL THEN %s.cache_creation_tokens
		WHEN jsonb_typeof(%s.cache_billing #> '{upstream,cache_creation_tokens}') = 'number'
			THEN (%s.cache_billing #>> '{upstream,cache_creation_tokens}')::bigint
		ELSE 0
	END`, alias, alias, alias, alias)
}

func usageLogUpstreamCacheReadTokensSQL(alias string) string {
	return fmt.Sprintf(`CASE
		WHEN %s.cache_billing IS NULL THEN %s.cache_read_tokens
		WHEN %s.cache_billing #>> '{upstream,cache_read_known}' = 'true'
			THEN CASE WHEN jsonb_typeof(%s.cache_billing #> '{upstream,cache_read_tokens}') = 'number'
				THEN (%s.cache_billing #>> '{upstream,cache_read_tokens}')::bigint ELSE 0 END
	END`, alias, alias, alias, alias, alias)
}

func usageLogUpstreamCacheReadKnownSQL(alias string) string {
	return fmt.Sprintf(`CASE
		WHEN %s.cache_billing IS NULL THEN %s.cache_read_tokens IS NOT NULL
		ELSE COALESCE(%s.cache_billing #>> '{upstream,cache_read_known}' = 'true', false)
	END`, alias, alias, alias)
}

func usageLogUpstreamBaseCostSQL(alias string) string {
	return fmt.Sprintf(`CASE
		WHEN jsonb_typeof(%s.cache_billing #> '{upstream_base_cost}') = 'number'
			AND (%s.cache_billing #>> '{upstream_base_cost}')::numeric >= 0
			THEN (%s.cache_billing #>> '{upstream_base_cost}')::numeric
	END`, alias, alias, alias)
}

func usageLogAccountBaseCostSQL(alias string) string {
	return fmt.Sprintf(`COALESCE(%[1]s.account_stats_cost,
		CASE WHEN %[1]s.cache_billing IS NULL THEN %[1]s.total_cost
			ELSE %[2]s END)`, alias, usageLogUpstreamBaseCostSQL(alias))
}

func usageLogAccountCostSQL(alias string) string {
	return fmt.Sprintf(`(%s) * COALESCE(%s.account_rate_multiplier, 1)`, usageLogAccountBaseCostSQL(alias), alias)
}
