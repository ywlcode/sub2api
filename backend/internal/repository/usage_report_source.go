package repository

import (
	"fmt"
	"strings"
	"time"
)

// Only the production repository (after DB migrations) and explicit parity
// fixtures opt in. Direct lookups and ordinary short windows keep their indexes.
func (r *usageLogRepository) useUsageReportFacts(start, end time.Time) bool {
	return r != nil && r.reportFacts && (start.IsZero() || end.IsZero() || end.Sub(start) >= 24*time.Hour)
}

var usageReportIdentities = []string{"user_id", "api_key_id", "account_id"}
var usageReportDimensions = []string{
	"group_id", "platform", "model", "requested_model", "upstream_model", "inbound_endpoint", "upstream_endpoint", "request_type", "stream", "openai_ws_mode", "billing_type", "billing_mode", "image_count", "upstream_model_mismatch", "native_compaction_v2", "paid",
}

// These measures are the same for live edges and the offline builder. In
// particular, do not derive supplier costs from the price charged to the user.
var usageReportMeasures = []struct{ name, raw string }{
	{"requests", "1::bigint"}, {"input_tokens", "u.input_tokens::bigint"}, {"output_tokens", "u.output_tokens::bigint"},
	{"cache_creation_tokens", "u.cache_creation_tokens::bigint"}, {"cache_read_tokens", "u.cache_read_tokens::bigint"},
	{"total_cost", "u.total_cost"}, {"actual_cost", "u.actual_cost"}, {"account_cost", usageLogAccountCostSQL("u")},
	{"duration_sum", "u.duration_ms::bigint"}, {"duration_count", "(u.duration_ms IS NOT NULL)::integer::bigint"},
	{"up_input_tokens", usageLogUpstreamInputTokensSQL("u")}, {"up_ordinary_tokens", usageLogUpstreamOrdinaryInputTokensSQL("u")},
	{"up_output_tokens", usageLogUpstreamOutputTokensSQL("u")}, {"up_creation_tokens", usageLogUpstreamCacheCreationTokensSQL("u")},
	{"up_read_tokens", usageLogUpstreamCacheReadTokensSQL("u")},
	{"up_total_tokens", "(" + usageLogUpstreamInputTokensSQL("u") + ") + (" + usageLogUpstreamOutputTokensSQL("u") + ")"},
}

func usageReportRawProjection() string {
	// The builder needs real identities for its detailed GROUPING SET.
	return usageReportRawColumns(true, false)
}

func usageReportRawColumns(detailed, matchFactTypes bool) string {
	var cols []string
	for _, col := range usageReportIdentities {
		if detailed {
			cols = append(cols, "u."+col)
		} else {
			cols = append(cols, "NULL::bigint AS "+col)
		}
	}
	for _, col := range usageReportDimensions {
		switch col {
		case "paid":
			cols = append(cols, "(u.actual_cost > 0) AS paid")
		case "image_count":
			// Only the legacy billing-mode predicate uses this column: presence,
			// not the actual number of images. Keep cardinality bounded.
			cols = append(cols, "(COALESCE(u.image_count,0)>0)::integer AS image_count")
		case "platform", "model", "requested_model", "upstream_model", "inbound_endpoint", "upstream_endpoint", "billing_mode":
			// Align varchar raw columns with the text fact columns so UNION ALL
			// can discard unused projections (including billing JSON expressions).
			if matchFactTypes {
				cols = append(cols, "u."+col+"::text AS "+col)
			} else {
				cols = append(cols, "u."+col)
			}
		default:
			cols = append(cols, "u."+col)
		}
	}
	for _, m := range usageReportMeasures {
		cols = append(cols, m.raw+" AS "+m.name)
	}
	return strings.Join(cols, ", ")
}

// Arguments are SQL bind placeholders or application-owned expressions, never
// external text. Both branches use one statement/MVCC snapshot; absence of a
// published marker (even inside an otherwise published range) reads real rows.
func usageReportSource(startArg, endArg string, detailed bool) string {
	return usageReportCalendarSource(startArg, endArg, detailed, "")
}

func usageReportCalendarSource(startArg, endArg string, detailed bool, format string) string {
	calendar := ""
	if format != "" {
		ok := false
		for _, f := range dateFormatWhitelist {
			if format == f {
				ok = true
				break
			}
		}
		if !ok {
			panic("invalid internal usage report calendar format")
		}
		last := "(h.bucket_start + interval '1 hour' - interval '1 microsecond')"
		calendar = fmt.Sprintf(" AND to_char(h.bucket_start,'%s') = to_char(%s,'%s') AND extract(timezone FROM h.bucket_start) = extract(timezone FROM %s)", format, last, format, last)
	}
	var fcols []string
	for _, identity := range usageReportIdentities {
		fcols = append(fcols, "f."+identity)
	}
	for _, dim := range usageReportDimensions {
		fcols = append(fcols, "f."+dim)
	}
	for _, m := range usageReportMeasures {
		fcols = append(fcols, "f."+m.name)
	}
	start, end := "("+startArg+")::timestamptz", "("+endArg+")::timestamptz"
	// range_agg merges adjacent published hours. Its complement includes live
	// edges, unpublished hours and any calendar hour deliberately excluded above.
	// Explicit timestamp infinities remain real bounds; NULL/reversed ranges are empty.
	window := fmt.Sprintf("CASE WHEN %s < %s THEN tstzmultirange(tstzrange(%s, %s, '[)')) ELSE '{}'::tstzmultirange END", start, end, start, end)
	facts := fmt.Sprintf("SELECT f.bucket_start AS created_at, %s FROM usage_report_facts f WHERE f.detailed=%t AND f.bucket_start >= %s AND f.bucket_start < %s",
		strings.Join(fcols, ", "), detailed, start, end)
	raw := fmt.Sprintf("SELECT u.created_at, %s FROM usage_logs u WHERE u.created_at >= %s AND u.created_at < %s",
		usageReportRawColumns(detailed, true), start, end)
	const spans = "(SELECT spans FROM published)"
	// With no published hours, keep the ordinary bounded raw scan available.
	// Driving it from a single runtime span instead can force a serial time-index
	// scan of all history even for a hot account eligible for a parallel scan.
	gaps := "(SELECT " + window + " - spans FROM published WHERE NOT isempty(spans))"
	return fmt.Sprintf(`(WITH published AS MATERIALIZED (
		SELECT COALESCE(range_agg(tstzrange(h.bucket_start, h.bucket_start + interval '1 hour', '[)')), '{}'::tstzmultirange) AS spans
		FROM usage_report_verified_hours h
		WHERE h.ready AND h.bucket_start >= %s AND h.bucket_start <= %s - interval '1 hour'
		 AND h.bucket_start >= (SELECT discard_before FROM usage_report_policy WHERE id)
		 AND h.bucket_start >= (SELECT expired_before FROM usage_group_rollup_state WHERE id=1)%s
	), raw_events AS NOT MATERIALIZED (%s)
	 SELECT * FROM (
		%s
		UNION ALL SELECT * FROM raw_events WHERE isempty(%s)
		UNION ALL %s
	 ) AS report_rows)`, start, end, calendar, raw, usageReportScanSpans(spans, facts), spans,
		usageReportScanSpans(gaps, "SELECT * FROM raw_events"))
}

// Drive each index range scan from a nonempty span: when the range is fully
// covered the raw node never executes. The local WITH keeps the LATERAL scan
// parameterized while allowing outer user/key/account predicates to reach the
// indexes. OFFSET 0 here would block that predicate pushdown.
func usageReportScanSpans(spans, rows string) string {
	return `SELECT slice.* FROM unnest(` + spans + `) AS s(span)
		CROSS JOIN LATERAL (WITH candidates AS NOT MATERIALIZED (` + rows + `)
		 SELECT * FROM candidates WHERE created_at >= lower(s.span) AND created_at < upper(s.span)) AS slice`
}
