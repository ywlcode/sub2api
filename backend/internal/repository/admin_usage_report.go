package repository

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
)

// Check only the small publication ledger. Match the calendar and retention
// predicates of usageReportCalendarSource so a "hit" cannot turn into a large
// raw fallback. The caller uses the same repeatable-read transaction to read it.
func (*usageLogRepository) AdminReportCovered(ctx context.Context, tx *sql.Tx, start, end time.Time, granularity string) (bool, error) {
	first := start.UTC().Truncate(time.Hour)
	if first.Before(start) {
		first = first.Add(time.Hour)
	}
	last := end.UTC().Truncate(time.Hour)
	count := int64(last.Sub(first) / time.Hour)
	if count <= 0 {
		return false, nil
	}
	format := safeDateFormat(granularity)
	var covered bool
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) = $3 FROM usage_report_verified_hours h
		WHERE h.ready AND h.bucket_start >= $1 AND h.bucket_start < $2
		AND h.bucket_start >= (SELECT discard_before FROM usage_report_policy WHERE id)
		AND h.bucket_start >= (SELECT expired_before FROM usage_group_rollup_state WHERE id=1)
		AND to_char(h.bucket_start, $4) = to_char(h.bucket_start + interval '1 hour' - interval '1 microsecond', $4)
		AND extract(timezone FROM h.bucket_start) = extract(timezone FROM h.bucket_start + interval '1 hour' - interval '1 microsecond')`,
		first, last, count, format).Scan(&covered)
	return covered, err
}

// Four grouping sets read the filtered source once. The model and endpoint
// pairs suffice to reconstruct all six display dimensions without another scan.
// The account-scoped cards/endpoints and model chart use upstream counters.
// Trend and group charts keep the dashboard's billed-token definitions.
func (*usageLogRepository) AdminReportRows(ctx context.Context, tx *sql.Tx, filters UsageLogFilters, start, end time.Time, granularity string) ([]usagestats.AdminReportRow, error) {
	format := safeDateFormat(granularity)
	requestID := filters.RequestID
	filters.StartTime, filters.EndTime, filters.RequestID = nil, nil, ""
	filters.ModelFilterSource = usagestats.ModelSourceRequested
	conditions, args := usageStatsWhereConditions(filters)
	startArg, endArg := fmt.Sprintf("$%d", len(args)+1), fmt.Sprintf("$%d", len(args)+2)
	args = append(args, start, end)
	source := usageReportCalendarSource(startArg, endArg, usageReportNeedsIDs(filters.UserID, filters.APIKeyID, filters.AccountID), format)
	if requestID != "" {
		// Request IDs are intentionally absent from both hourly projections.
		source = fmt.Sprintf("(SELECT u.created_at, %s FROM usage_logs u WHERE u.created_at >= %s AND u.created_at < %s AND u.request_id = $%d)",
			usageReportRawProjection(), startArg, endArg, len(args)+1)
		args = append(args, requestID)
	}

	tokens := usageReportReadTokenSQL(filters.AccountID, true)
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
WITH scoped AS (
	SELECT to_char(created_at, '%s') AS bucket, COALESCE(group_id,0) AS gid,
		%s AS asked, %s AS sent,
		COALESCE(NULLIF(TRIM(inbound_endpoint),''),'unknown') AS inbound,
		COALESCE(NULLIF(TRIM(upstream_endpoint),''),'unknown') AS outbound,
		requests, input_tokens, output_tokens, cache_creation_tokens, cache_read_tokens,
		%s AS counted_input, %s AS counted_output, %s AS counted_creation, %s AS counted_read, %s AS model_total,
		total_cost, actual_cost, account_cost, duration_sum, duration_count
	FROM %s AS usage_logs %s
), measured AS (
	SELECT CASE WHEN GROUPING(bucket)=0 THEN 'trend' WHEN GROUPING(gid)=0 THEN 'group'
			WHEN GROUPING(asked)=0 THEN 'models' ELSE 'endpoints' END AS kind,
		bucket, gid, asked, sent, inbound, outbound, SUM(requests)::bigint AS n,
		COALESCE(CASE WHEN GROUPING(bucket,gid)=3 THEN SUM(counted_input) ELSE SUM(input_tokens) END,0)::bigint AS input,
		COALESCE(CASE WHEN GROUPING(bucket,gid)=3 THEN SUM(counted_output) ELSE SUM(output_tokens) END,0)::bigint AS output,
		COALESCE(CASE WHEN GROUPING(bucket,gid)=3 THEN SUM(counted_creation) ELSE SUM(cache_creation_tokens) END,0)::bigint AS creation,
		COALESCE(CASE WHEN GROUPING(bucket,gid)=3 THEN SUM(counted_read) ELSE SUM(cache_read_tokens) END,0)::bigint AS read,
		COALESCE(SUM(model_total),0)::bigint AS model_total,
		COALESCE(SUM(total_cost),0) AS cost, COALESCE(SUM(actual_cost),0) AS actual, COALESCE(SUM(account_cost),0) AS account,
		COALESCE(SUM(duration_sum),0)::bigint AS duration_sum, SUM(duration_count)::bigint AS duration_count
	FROM scoped GROUP BY GROUPING SETS ((bucket),(gid),(asked,sent),(inbound,outbound))
)
SELECT m.kind, COALESCE(m.bucket,m.asked,m.inbound,g.name,''), COALESCE(m.sent,m.outbound,''), COALESCE(m.gid,0),
	m.n,m.input,m.output,m.creation,m.read,m.model_total,m.cost,m.actual,m.account,m.duration_sum,m.duration_count
FROM measured m LEFT JOIN groups g ON m.gid = g.id`,
		format, resolveModelDimensionExpression(usagestats.ModelSourceRequested), resolveModelDimensionExpression(usagestats.ModelSourceUpstream),
		tokens.input, tokens.output, tokens.creation, tokens.read, tokens.total, source, buildWhere(conditions)), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := make([]usagestats.AdminReportRow, 0)
	for rows.Next() {
		var r usagestats.AdminReportRow
		if err := rows.Scan(&r.Kind, &r.Label, &r.Other, &r.GroupID, &r.Requests, &r.Input, &r.Output,
			&r.Creation, &r.Read, &r.ModelTotal, &r.Cost, &r.ActualCost, &r.AccountCost, &r.DurationSum, &r.DurationCount); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}
