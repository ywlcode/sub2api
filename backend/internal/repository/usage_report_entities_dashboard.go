package repository

import (
	"context"
	"database/sql"
	"time"
)

func (r *usageLogRepository) entityDashboardUsageFromFacts(ctx context.Context, id int64, idColumn string, today time.Time) (*UserDashboardStats, error) {
	source := entityReportSourceSince(entityReportBoundary{arg: entityReportPast}, entityReportBoundary{"$2", today})
	from := source + " AS ul WHERE ul." + idColumn + " = $1"
	platform, groupBy := "NULL::text", ""
	if idColumn == "user_id" {
		// The personal dashboard resolves groups/accounts as they exist now,
		// including soft-deleted records. Unpaid or unassigned requests still
		// count in the overall row, but have no visible platform row.
		from = `(SELECT ul.*, CASE WHEN ul.paid THEN ` + usageLogEffectivePlatformExpr + ` END AS dashboard_platform
			FROM ` + source + ` AS ul
			LEFT JOIN groups g ON g.id = ul.group_id
			LEFT JOIN accounts a ON a.id = ul.account_id
			WHERE ul.user_id = $1) AS scoped`
		platform = "dashboard_platform"
		groupBy = ` GROUP BY GROUPING SETS ((), (dashboard_platform))
			HAVING GROUPING(dashboard_platform) = 1 OR NULLIF(dashboard_platform, '') IS NOT NULL
			ORDER BY total_actual_cost DESC`
	}
	query := `SELECT ` + platform + `,
			COALESCE(SUM(requests), 0), COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(cache_creation_tokens), 0), COALESCE(SUM(cache_read_tokens), 0),
			COALESCE(SUM(total_cost), 0), COALESCE(SUM(actual_cost), 0) AS total_actual_cost,
			COALESCE(SUM(duration_sum)::numeric / NULLIF(SUM(duration_count), 0), 0),
			COALESCE(SUM(requests) FILTER (WHERE created_at >= $2), 0),
			COALESCE(SUM(input_tokens) FILTER (WHERE created_at >= $2), 0),
			COALESCE(SUM(output_tokens) FILTER (WHERE created_at >= $2), 0),
			COALESCE(SUM(cache_creation_tokens) FILTER (WHERE created_at >= $2), 0),
			COALESCE(SUM(cache_read_tokens) FILTER (WHERE created_at >= $2), 0),
			COALESCE(SUM(total_cost) FILTER (WHERE created_at >= $2), 0),
			COALESCE(SUM(actual_cost) FILTER (WHERE created_at >= $2), 0)
		FROM ` + from + groupBy
	rows, err := r.sql.QueryContext(ctx, query, id, today)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var total UserDashboardStats
	var platforms []PlatformDashboardStats
	for rows.Next() {
		var p sql.NullString
		var row UserDashboardStats
		if err := rows.Scan(&p, &row.TotalRequests, &row.TotalInputTokens, &row.TotalOutputTokens,
			&row.TotalCacheCreationTokens, &row.TotalCacheReadTokens, &row.TotalCost, &row.TotalActualCost, &row.AverageDurationMs,
			&row.TodayRequests, &row.TodayInputTokens, &row.TodayOutputTokens, &row.TodayCacheCreationTokens,
			&row.TodayCacheReadTokens, &row.TodayCost, &row.TodayActualCost); err != nil {
			return nil, err
		}
		row.TotalTokens = row.TotalInputTokens + row.TotalOutputTokens + row.TotalCacheCreationTokens + row.TotalCacheReadTokens
		row.TodayTokens = row.TodayInputTokens + row.TodayOutputTokens + row.TodayCacheCreationTokens + row.TodayCacheReadTokens
		if !p.Valid {
			total = row
			continue
		}
		platforms = append(platforms, PlatformDashboardStats{
			Platform: p.String, TotalRequests: row.TotalRequests, TotalTokens: row.TotalTokens, TotalActualCost: row.TotalActualCost,
			TodayRequests: row.TodayRequests, TodayTokens: row.TodayTokens, TodayActualCost: row.TodayActualCost,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	total.ByPlatform = platforms
	return &total, nil
}
