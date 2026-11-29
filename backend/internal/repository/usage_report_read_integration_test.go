//go:build integration

package repository

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// Execute both SQL statements on PostgreSQL. Catch a test comparing raw SQL to
// itself even if the data, including the published facts, happen to agree.
type usageReportReadTestExecutor struct {
	*sql.Tx
	wantFacts bool
}

func (q usageReportReadTestExecutor) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "usage_report_facts") != q.wantFacts {
		return nil, fmt.Errorf("unexpected report source (want facts=%t)", q.wantFacts)
	}
	return q.Tx.QueryContext(ctx, query, args...)
}

func compareUsageReportRead[T any](t *testing.T, raw, facts *usageLogRepository, read func(*usageLogRepository) (T, error)) T {
	t.Helper()
	want, err := read(raw)
	require.NoError(t, err)
	got, err := read(facts)
	require.NoError(t, err)
	require.Equal(t, want, got)
	return got
}

func TestUsageReportReadPostgresParity(t *testing.T) {
	ctx := context.Background()
	// The hourly builder commits its own transactions. Give it fully migrated
	// tables in a private database, including the normal write-side triggers.
	db, _ := newImageUpgradeDatabase(t, ctx)
	base := time.Date(2020, 9, 30, 18, 0, 0, 0, time.UTC)
	start, end := base.Add(-45*time.Minute), base.Add(97*time.Hour+25*time.Minute)
	seedUsageReportReadHours(t, db, base)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	raw := &usageLogRepository{sql: usageReportReadTestExecutor{Tx: tx}}
	facts := &usageLogRepository{sql: usageReportReadTestExecutor{Tx: tx, wantFacts: true}, reportFacts: true}
	no, yes := false, true
	streamType, wsType := int16(service.RequestTypeStream), int16(service.RequestTypeWSV2)
	billingType := int8(1)
	accountFilter := UsageLogFilters{
		UserID: 101, APIKeyID: 201, AccountID: 301, GroupID: 401, Platform: "openai",
		Model: "req", ModelFilterSource: usagestats.ModelSourceRequested, RequestType: &streamType, Stream: &no,
		BillingType: &billingType, BillingMode: "image", UpstreamModelMismatch: &yes, NativeCompactionV2: &yes,
	}
	legacyFilter := UsageLogFilters{
		Platform: "unknown", Model: "legacy", BillingMode: "token", RequestType: &wsType, NativeCompactionV2: &no,
	}

	for _, tc := range []struct {
		name     string
		filters  UsageLogFilters
		requests int64
	}{
		{"site", UsageLogFilters{}, 12},
		{"owner", UsageLogFilters{UserID: 101}, 11},
		{"key", UsageLogFilters{APIKeyID: 201}, 3},
		{"account", UsageLogFilters{AccountID: 301}, 4},
		{"group", UsageLogFilters{GroupID: 401}, 4},
		{"stored-model", UsageLogFilters{Model: "stored"}, 4},
		{"requested-alias-is-not-stored-model", UsageLogFilters{Model: "req"}, 0},
		{"filtered-account", accountFilter, 3},
		{"legacy-token", legacyFilter, 8},
		{"other-users-key", UsageLogFilters{UserID: 101, APIKeyID: 202}, 0},
		{"mismatch-false-excludes-null", UsageLogFilters{UpstreamModelMismatch: &no}, 0},
	} {
		t.Run("stats/"+tc.name, func(t *testing.T) {
			f := tc.filters
			f.StartTime, f.EndTime = &start, &end
			stats := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) (*UsageStats, error) {
				return r.GetStatsWithFilters(ctx, f)
			})
			require.Equal(t, tc.requests, stats.TotalRequests)
			require.NotNil(t, stats.TotalAccountCost)
			if tc.name == "filtered-account" {
				require.Equal(t, 201.5, stats.AverageDurationMs) // durations NULL, 0, 403
				require.EqualValues(t, 14, *stats.TotalAccountCost)
				require.EqualValues(t, 140, stats.TotalTokens) // displayed split: 80 + 20 + 10 + 30
				require.Equal(t, "/in -> /up", stats.EndpointPaths[0].Endpoint)
				require.Equal(t, stats.TotalTokens, stats.EndpointPaths[0].TotalTokens)
			}
			if tc.requests == 0 {
				require.Nil(t, stats.Endpoints)
				require.Zero(t, stats.AverageDurationMs)
			}
		})
	}

	t.Run("short-window", func(t *testing.T) {
		shortEnd := base.Add(time.Hour)
		f := accountFilter
		f.StartTime, f.EndTime = &base, &shortEnd
		// A production-enabled repository must still issue raw SQL here.
		short := &usageLogRepository{sql: usageReportReadTestExecutor{Tx: tx}, reportFacts: true}
		stats := compareUsageReportRead(t, raw, short, func(r *usageLogRepository) (*UsageStats, error) {
			return r.GetStatsWithFilters(ctx, f)
		})
		require.EqualValues(t, 3, stats.TotalRequests)
	})

	t.Run("aligned-site-trend", func(t *testing.T) {
		first := base.UTC().Truncate(24 * time.Hour)
		last := first.AddDate(0, 0, 5)
		reader := &usageLogRepository{sql: tx, configuredTimezone: configuredTimezone{location: time.UTC}}
		want, err := reader.GetUsageTrendWithUsageFilters(ctx, first, last, "day", UsageLogFilters{})
		require.NoError(t, err)
		require.Greater(t, len(want), 1)
		// One legacy dashboard bucket exists while other dates are missing.
		// The long-range trend must still read every date from the mixed source.
		_, err = tx.ExecContext(ctx, "INSERT INTO usage_dashboard_daily(bucket_date,total_requests) VALUES ($1,999)", first)
		require.NoError(t, err)
		reader.reportFacts = true
		got, err := reader.GetUsageTrendWithUsageFilters(ctx, first, last, "day", UsageLogFilters{})
		require.NoError(t, err)
		require.Equal(t, want, got)
	})

	for _, f := range []UsageLogFilters{{}, accountFilter} {
		t.Run(fmt.Sprintf("dimensions/account-%d", f.AccountID), func(t *testing.T) {
			for _, source := range []string{usagestats.ModelSourceRequested, usagestats.ModelSourceUpstream, usagestats.ModelSourceMapping} {
				models := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) ([]ModelStat, error) {
					return r.GetModelStatsWithUsageFiltersBySource(ctx, start, end, f, source)
				})
				if f.AccountID > 0 {
					require.Len(t, models, 1)
					require.EqualValues(t, 107, models[0].TotalTokens) // only one request has both upstream counters
				}
			}
			for _, col := range []string{"inbound_endpoint", "upstream_endpoint"} {
				points := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) ([]EndpointStat, error) {
					return r.getEndpointStatsByColumnWithFilters(ctx, col, start, end, f.UserID, f.APIKeyID, f.AccountID, f.GroupID,
						f.Model, f.ModelFilterSource, f.RequestType, f.Stream, f.BillingType, f.BillingMode)
				})
				if f.AccountID > 0 {
					require.Len(t, points, 1)
					require.EqualValues(t, 107, points[0].TotalTokens)
				}
			}
			groups := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) ([]usagestats.GroupStat, error) {
				return r.GetGroupStatsWithUsageFilters(ctx, start, end, f)
			})
			if f.AccountID > 0 {
				require.Len(t, groups, 1)
				require.EqualValues(t, 60, groups[0].TotalTokens) // group reports retain billed tokens
			}
		})
	}

	t.Run("tied-dimensions", func(t *testing.T) {
		// Four requests and 100 billed tokens in each model, group and endpoint.
		lo, hi := base.Add(-5*time.Minute), base.Add(96*time.Hour+6*time.Minute)
		models := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) ([]ModelStat, error) {
			return r.GetModelStatsWithUsageFiltersBySource(ctx, lo, hi, UsageLogFilters{}, usagestats.ModelSourceRequested)
		})
		require.Len(t, models, 2)
		require.Equal(t, "legacy", models[0].Model)
		groups := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) ([]usagestats.GroupStat, error) {
			return r.GetGroupStatsWithUsageFilters(ctx, lo, hi, UsageLogFilters{})
		})
		require.Len(t, groups, 2)
		require.Zero(t, groups[0].GroupID)
		points := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) ([]EndpointStat, error) {
			return r.GetEndpointStatsWithFilters(ctx, lo, hi, 0, 0, 0, 0, "", nil, nil, nil)
		})
		require.Len(t, points, 2)
		require.Equal(t, "/in", points[0].Endpoint)
	})

	t.Run("user-breakdown", func(t *testing.T) {
		for _, dim := range []usagestats.UserBreakdownDimension{
			{SortBy: "requests"},
			{GroupID: 401, Model: "req -> up", ModelType: "mapping", Endpoint: "/in -> /up", EndpointType: "path",
				UserID: 101, APIKeyID: 201, AccountID: 301, RequestType: &streamType, Stream: &yes,
				NativeCompactionV2: &yes, BillingType: &billingType, BillingMode: "image", UpstreamModelMismatch: &yes},
			{GroupID: 401, SortBy: "input_tokens"}, // both users have 30, limit 1 must select the same user
		} {
			users := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) ([]usagestats.UserBreakdownItem, error) {
				return r.GetUserBreakdownStats(ctx, start, end, dim, 1)
			})
			require.Len(t, users, 1)
			require.EqualValues(t, 101, users[0].UserID)
			require.Equal(t, "owner@report.test", users[0].Email)
			if dim.GroupID == 0 {
				require.EqualValues(t, 11, users[0].Requests)
			} else {
				require.EqualValues(t, 3, users[0].Requests)
			}
		}
	})

	for _, zone := range []string{"UTC", "Asia/Kolkata", "Asia/Kathmandu", "Australia/Lord_Howe"} {
		t.Run("trend/"+zone, func(t *testing.T) {
			_, err := tx.ExecContext(ctx, "SELECT set_config('TimeZone', $1, true)", zone)
			require.NoError(t, err)
			for _, f := range []UsageLogFilters{{}, accountFilter} {
				for _, granularity := range []string{"hour", "day", "week", "month"} {
					trend := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) ([]TrendDataPoint, error) {
						return r.GetUsageTrendWithUsageFilters(ctx, start, end, granularity, f)
					})
					var requests int64
					for _, point := range trend {
						requests += point.Requests
					}
					if f.UserID > 0 {
						require.EqualValues(t, 3, requests)
					} else {
						require.EqualValues(t, 12, requests)
					}
				}
			}
		})
	}
}

func seedUsageReportReadHours(t *testing.T, db *sql.DB, base time.Time) {
	t.Helper()
	ctx := context.Background()
	_, err := db.ExecContext(ctx, `
		INSERT INTO groups(id,name) VALUES (401,'report group');
		INSERT INTO users(id,email,password_hash) VALUES (101,'owner@report.test','fixture'),(102,'other@report.test','fixture');
		INSERT INTO api_keys(id,user_id,key,name) VALUES (201,101,'report-1','one'),(202,102,'report-2','two'),(203,101,'report-3','three');
		INSERT INTO accounts(id,name,platform,type) VALUES (301,'shared','openai','apikey'),(302,'legacy','anthropic','apikey')`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		INSERT INTO usage_logs(created_at,user_id,api_key_id,account_id,group_id,model,requested_model,upstream_model,
			platform,inbound_endpoint,upstream_endpoint,stream,billing_type,image_count,upstream_model_mismatch,native_compaction_v2,
			input_tokens,output_tokens,cache_creation_tokens,cache_read_tokens,total_cost,actual_cost,account_rate_multiplier,
			duration_ms,cache_billing,account_stats_cost)
		SELECT $1::timestamptz + mins * interval '1 minute', uid, kid, 301, 401, 'stored', ' req ', ' up ',
			'openai','/in','/up',true,1,2,true,true, CASE WHEN uid=102 THEN 30 ELSE 10 END,2,3,5,5,1.25,2,duration,snapshot::jsonb,override_cost
		FROM (VALUES
			(5, 101,201,NULL,'{"upstream":{"total_input_tokens":100,"output_tokens":7,"cache_read_known":true,"cache_read_tokens":30,"cache_creation_tokens":10},"upstream_base_cost":4}',NULL::numeric),
			(20,101,201,0,   '{"upstream":{"total_input_tokens":50}}',NULL),
			(45,101,201,403, '{"upstream":{"output_tokens":13},"upstream_base_cost":0}',3),
			(40,102,202,100, NULL,NULL)
		) AS v(mins,uid,kid,duration,snapshot,override_cost)`, base)
	require.NoError(t, err)

	// The query cuts both ready edge hours. The 2h row is in an unpublished
	// hole. Later pairs straddle a half-hour DST change and the ISO week boundary.
	_, err = db.ExecContext(ctx, `
		INSERT INTO usage_logs(created_at,user_id,api_key_id,account_id,model,requested_model,inbound_endpoint,
			stream,openai_ws_mode,billing_mode,input_tokens,output_tokens)
		SELECT $1::timestamptz + delta, 101,203,302,'legacy',' ','   ',true,true,'',20,5
		FROM unnest(ARRAY[
			'-45 minutes -1 microsecond','-45 minutes','-25 minutes','2 hours 15 minutes',
			'69 hours 10 minutes','69 hours 50 minutes','96 hours 5 minutes','96 hours 45 minutes',
			'97 hours 25 minutes -1 microsecond','97 hours 25 minutes']::interval[]) AS offsets(delta)`, base)
	require.NoError(t, err)
	for _, h := range []int{-1, 0, 69, 96, 97} {
		published, err := rebuildUsageReportHour(ctx, db, base.Add(time.Duration(h)*time.Hour))
		require.NoError(t, err)
		require.True(t, published)
	}
	var siteWeight, ownerWeight int64
	require.NoError(t, db.QueryRowContext(ctx, `SELECT max(requests) FILTER (WHERE NOT detailed),
		max(requests) FILTER (WHERE detailed AND user_id=101) FROM usage_report_facts WHERE bucket_start=$1`, base).
		Scan(&siteWeight, &ownerWeight))
	require.EqualValues(t, 4, siteWeight)
	require.EqualValues(t, 3, ownerWeight)
}
