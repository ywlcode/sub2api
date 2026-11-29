package repository

// The compact facts retain group and business dimensions, but omit these IDs.
func usageReportNeedsIDs(userID, apiKeyID, accountID int64) bool {
	return userID > 0 || apiKeyID > 0 || accountID > 0
}

type usageReportReadTable struct {
	from, requests, accountCost string
}

func usageReportReadTableSQL(useFacts bool, startArg, endArg string, detailed bool, alias string) usageReportReadTable {
	from, prefix := "usage_logs", ""
	if alias == "" {
		alias = from
	} else {
		from += " " + alias
		prefix = alias + "."
	}
	if useFacts {
		return usageReportReadTable{
			from:        usageReportSource(startArg, endArg, detailed) + " " + alias,
			requests:    "COALESCE(SUM(" + prefix + "requests), 0)",
			accountCost: alias + ".account_cost",
		}
	}
	return usageReportReadTable{from: from, requests: "COUNT(*)", accountCost: usageLogAccountCostSQL(alias)}
}

type usageReportReadTokens struct {
	input, output, creation, read, total string
}

// Account-scoped stats display each known upstream counter. The standalone
// endpoint and model totals count only requests with both upstream input and output.
func usageReportReadTokenSQL(accountID int64, useFacts bool) usageReportReadTokens {
	if accountID <= 0 {
		return usageReportReadTokens{
			input:    "input_tokens",
			output:   "output_tokens",
			creation: "cache_creation_tokens",
			read:     "cache_read_tokens",
			total:    "input_tokens + output_tokens + cache_creation_tokens + cache_read_tokens",
		}
	}
	if useFacts {
		return usageReportReadTokens{
			input:    "up_ordinary_tokens",
			output:   "up_output_tokens",
			creation: "up_creation_tokens",
			read:     "up_read_tokens",
			total:    "up_total_tokens",
		}
	}
	output := usageLogUpstreamOutputTokensSQL("usage_logs")
	return usageReportReadTokens{
		input:    usageLogUpstreamOrdinaryInputTokensSQL("usage_logs"),
		output:   output,
		creation: usageLogUpstreamCacheCreationTokensSQL("usage_logs"),
		read:     `CASE WHEN ` + usageLogUpstreamCacheReadKnownSQL("usage_logs") + ` THEN ` + usageLogUpstreamCacheReadTokensSQL("usage_logs") + ` END`,
		total:    usageLogUpstreamInputTokensSQL("usage_logs") + ` + ` + output,
	}
}
