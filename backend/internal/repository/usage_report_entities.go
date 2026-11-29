package repository

import (
	"sort"
	"strings"
	"time"
)

const (
	entityReportPast   = "'-infinity'::timestamptz"
	entityReportFuture = "'infinity'::timestamptz"
)

type entityReportBoundary struct {
	arg string
	at  time.Time
}

// The source's upper bound is exclusive. PostgreSQL also allows the value
// +infinity in usage_logs itself, which qualifies for a raw lower-bound-only
// query. Its equality probe uses the same entity/time index as a raw edge.
func entityReportOpenSource(startArg string) string {
	return `(SELECT * FROM ` + usageReportSource(startArg, entityReportFuture, true) + ` AS bounded
		WHERE bounded.created_at < ` + entityReportFuture + `
		UNION ALL
		SELECT u.created_at, ` + usageReportRawProjection() + `
		FROM usage_logs u WHERE u.created_at = ` + entityReportFuture + `)`
}

// An interior FILTER on created_at can use an hour's timestamp only when the
// entire hour is on one side of the cutoff. Give the source each partial-hour
// cutoff as a range boundary so it reads the two pieces from the original logs.
func entityReportSourceSince(start entityReportBoundary, cutoffs ...entityReportBoundary) string {
	sort.Slice(cutoffs, func(i, j int) bool { return cutoffs[i].at.Before(cutoffs[j].at) })
	var parts []string
	for _, cut := range cutoffs {
		if !cut.at.After(start.at) || cut.at.Equal(cut.at.UTC().Truncate(time.Hour)) {
			continue
		}
		parts = append(parts, "SELECT * FROM "+usageReportSource(start.arg, cut.arg, true)+" AS part")
		start = cut
	}
	last := entityReportOpenSource(start.arg)
	if len(parts) == 0 {
		return last
	}
	return "(" + strings.Join(append(parts, "SELECT * FROM "+last+" AS part"), " UNION ALL ") + ")"
}

// Today and rolling account windows have an inclusive lower bound and no upper
// bound. Tokens are the sum of each request's upstream input plus output. A
// snapshot missing either counter contributes no tokens to this statistic.
func accountWindowUsageSQL(facts, batch bool) string {
	from, requests := "usage_logs", "COUNT(*)"
	var tokens, cost string
	if facts {
		from = entityReportOpenSource("$2") + " AS u"
		requests, tokens, cost = "COALESCE(SUM(requests), 0)", "up_total_tokens", "account_cost"
	} else {
		tokens = usageLogUpstreamInputTokensSQL("usage_logs") + " + " + usageLogUpstreamOutputTokensSQL("usage_logs")
		cost = usageLogAccountCostSQL("usage_logs")
	}
	idColumn, idPredicate, groupBy := "", "account_id = $1", ""
	if batch {
		idColumn, idPredicate, groupBy = "account_id, ", "account_id = ANY($1)", " GROUP BY account_id"
	}
	return `SELECT ` + idColumn + requests + ` AS requests,
			COALESCE(SUM(` + tokens + `), 0) AS tokens,
			COALESCE(SUM(` + cost + `), 0) AS cost,
			COALESCE(SUM(total_cost), 0) AS standard_cost,
			COALESCE(SUM(actual_cost), 0) AS user_cost
		FROM ` + from + `
		WHERE ` + idPredicate + ` AND created_at >= $2` + groupBy
}

func batchKeyUsageCostSQL(rangeFacts, todayFacts bool) string {
	rangeSource, todaySource := "usage_logs", "usage_logs"
	if rangeFacts {
		rangeSource = usageReportSource("$2", "$3", true)
	}
	if todayFacts {
		todaySource = entityReportOpenSource("$4")
	}
	// The requested window can be years before today. Each branch has its
	// own indexable range. Overlapping rows contribute once to each measure.
	return `SELECT api_key_id, SUM(range_cost), SUM(today_cost)
		FROM (
			SELECT api_key_id, SUM(actual_cost) AS range_cost, 0::numeric AS today_cost
			FROM ` + rangeSource + ` AS u
			WHERE api_key_id = ANY($1) AND created_at >= $2 AND created_at < $3
			GROUP BY api_key_id
			UNION ALL
			SELECT api_key_id, 0::numeric, SUM(actual_cost)
			FROM ` + todaySource + ` AS u
			WHERE api_key_id = ANY($1) AND created_at >= $4
			GROUP BY api_key_id
		) AS costs
		GROUP BY api_key_id`
}

// Aggregate each entity/date pair once. The ranking uses the entire requested
// range, and only the selected IDs need their current display names resolved.
func entityUsageTrendSQL(format string, byUser bool, metric string) string {
	id, names := "api_key_id", "COALESCE(k.name, '')"
	join := "LEFT JOIN api_keys k ON k.id = b.api_key_id"
	costs, displayCosts := "", ""
	order := "SUM(tokens) DESC"
	if byUser {
		id, names = "user_id", "COALESCE(us.email, ''), COALESCE(us.username, '')"
		join = "LEFT JOIN users us ON us.id = b.user_id"
		costs = ", SUM(total_cost) AS cost, SUM(actual_cost) AS actual_cost"
		displayCosts = ", b.cost, b.actual_cost"
		order = "SUM(tokens) DESC, user_id ASC"
		if metric == "actual_cost" {
			order = "SUM(actual_cost) DESC, user_id ASC"
		}
	}
	return `WITH by_date AS (
			SELECT TO_CHAR(created_at, '` + format + `') AS date, ` + id + `, SUM(requests) AS requests,
				SUM(input_tokens + output_tokens + cache_creation_tokens + cache_read_tokens) AS tokens` + costs + `
			FROM ` + usageReportCalendarSource("$1", "$2", true, format) + ` AS u
			GROUP BY date, ` + id + `
		), top_ids AS (
			SELECT ` + id + ` FROM by_date GROUP BY ` + id + `
			ORDER BY ` + order + ` LIMIT $3
		)
		SELECT b.date, b.` + id + `, ` + names + `, b.requests, b.tokens` + displayCosts + `
		FROM by_date b JOIN top_ids USING (` + id + `)
		` + join + `
		ORDER BY b.date ASC, b.tokens DESC`
}
