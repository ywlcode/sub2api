//go:build integration

package repository

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestUsageReportEntitiesPostgresParity(t *testing.T) {
	ctx := context.Background()
	db, _ := newImageUpgradeDatabase(t, ctx)
	today := timezone.Today()
	// 18:15 UTC is midnight in Kathmandu. The first ready hour contains
	// requests on both sides of that midnight.
	base := today.UTC().Truncate(24 * time.Hour).Add(-9*24*time.Hour + 18*time.Hour)
	start, end := base.Add(-45*time.Minute), base.Add(97*time.Hour+25*time.Minute)
	seedUsageReportReadHours(t, db, base)

	_, err := db.ExecContext(ctx, `INSERT INTO groups(id,name,platform) VALUES (402,'only in the gap','gemini');
		INSERT INTO accounts(id,name,platform,type) VALUES (303,'no platform','','apikey')`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO usage_logs(created_at,user_id,api_key_id,account_id,group_id,
			model,requested_model,platform,input_tokens,output_tokens,total_cost,actual_cost,duration_ms,account_rate_multiplier)
		SELECT $1::timestamptz + delta, uid, kid, 301, 401, model, 'public-alias', 'anthropic', 2, 3, 6, cost, duration, 1.5
		FROM (VALUES
			(interval '24h 5m',101,201,'Gemini-FLASH',0,NULL::int),
			(interval '24h 6m',101,201,'Gemini-FLASH',-2,20),
			(interval '24h 8m',102,202,'Gemini-LITE',90,77)
		) AS v(delta,uid,kid,model,cost,duration)`, base)
	require.NoError(t, err)
	published, err := rebuildUsageReportHour(ctx, db, base.Add(24*time.Hour))
	require.NoError(t, err)
	require.True(t, published)
	// Metadata can change after publication. The legacy platform joins and
	// ranking labels include these soft-deleted rows. Totals also include
	// future-dated requests, as the original today predicate has no upper bound.
	_, err = db.ExecContext(ctx, `UPDATE groups SET platform='composite' WHERE id=401;
		UPDATE accounts SET deleted_at=now() WHERE id=301;
		UPDATE users SET username='retired',deleted_at=now() WHERE id=102;
		UPDATE api_keys SET deleted_at=now() WHERE id=203`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO usage_logs(created_at,user_id,api_key_id,account_id,group_id,model,input_tokens,actual_cost)
		VALUES ($1,101,201,302,402,'gap',8,7), ($2,101,201,303,NULL,'unassigned',9,6),
		       ($2,101,203,302,NULL,'sibling-key',10,3), ($2,102,202,301,401,'other-user',11,11)`,
		base.Add(6*24*time.Hour), today.Add(48*time.Hour))
	require.NoError(t, err)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	raw := &usageLogRepository{sql: usageReportReadTestExecutor{Tx: tx}}
	facts := &usageLogRepository{sql: usageReportReadTestExecutor{Tx: tx, wantFacts: true}, reportFacts: true}
	// Public dashboards additionally count keys and read a five-minute raw window.
	mixed := &usageLogRepository{sql: tx, reportFacts: true}

	t.Run("upstream-account", func(t *testing.T) {
		short := &usageLogRepository{sql: usageReportReadTestExecutor{Tx: tx}, reportFacts: true}
		accountToday := compareUsageReportRead(t, raw, short, func(r *usageLogRepository) (*usagestats.AccountStats, error) {
			return r.GetAccountTodayStats(ctx, 301)
		})
		require.EqualValues(t, 11, accountToday.UserCost)
		aggregate := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) (*UsageStats, error) {
			return r.GetAccountStatsAggregated(ctx, 301, start, end)
		})
		require.EqualValues(t, 7, aggregate.TotalRequests)
		require.InDelta(t, 600.0/7, aggregate.AverageDurationMs, 1e-12)
		window := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) (*usagestats.AccountStats, error) {
			return r.GetAccountWindowStats(ctx, 301, start)
		})
		batch := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) (map[int64]*usagestats.AccountStats, error) {
			return r.GetAccountWindowStatsBatch(ctx, []int64{301, 301, 999}, start)
		})
		require.Equal(t, window, batch[301])
		require.Equal(t, &usagestats.AccountStats{}, batch[999])
		gemini := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) (map[int64]service.GeminiUsageTotals, error) {
			return r.GetGeminiUsageTotalsBatch(ctx, []int64{301, 999}, start, end)
		})
		require.EqualValues(t, 3, gemini[301].FlashRequests)
		require.EqualValues(t, 147, gemini[301].ProTokens) // 107 from the complete snapshot, 40 from the legacy row
		for _, zone := range []string{"UTC", "Asia/Kathmandu"} {
			_, err := tx.ExecContext(ctx, "SELECT set_config('TimeZone', $1, true)", zone)
			require.NoError(t, err)
			detail := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) (*AccountUsageStatsResponse, error) {
				return r.GetAccountUsageStats(ctx, 301, start, end)
			})
			require.EqualValues(t, 162, detail.Summary.TotalTokens)
			require.EqualValues(t, 120, detail.Summary.AvgDurationMs)
		}
	})

	t.Run("ranking", func(t *testing.T) {
		_, err := tx.ExecContext(ctx, "SET LOCAL TIME ZONE 'Asia/Kathmandu'")
		require.NoError(t, err)
		for _, granularity := range []string{"hour", "day", "week", "month"} {
			keys := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) ([]APIKeyUsageTrendPoint, error) {
				return r.GetAPIKeyUsageTrend(ctx, start, end, granularity, 1)
			})
			require.EqualValues(t, 203, keys[0].APIKeyID)
			for metric, wantID := range map[string]int64{"tokens": 101, "actual_cost": 102} {
				users := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) ([]UserUsageTrendPoint, error) {
					return r.GetUserUsageTrend(ctx, start, end, granularity, 1, metric)
				})
				require.Equal(t, wantID, users[0].UserID)
			}
			compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) ([]TrendDataPoint, error) {
				return r.GetUserUsageTrendByUserID(ctx, 101, start, end, granularity)
			})
		}
		spend := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) (*UserSpendingRankingResponse, error) {
			return r.GetUserSpendingRanking(ctx, start, end, 1)
		})
		require.Len(t, spend.Ranking, 1)
		require.Equal(t, "retired", spend.Ranking[0].Username)
		require.EqualValues(t, 15, spend.TotalRequests)
		require.EqualValues(t, 93, spend.TotalActualCost)
	})

	t.Run("cost-windows", func(t *testing.T) {
		users := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) (map[int64]*BatchUserUsageStats, error) {
			rows, err := r.GetBatchUserUsageStats(ctx, []int64{101, 999, 0, 101}, start, end)
			for _, row := range rows {
				slices.SortFunc(row.ByPlatform, func(a, b PlatformUsage) int { return strings.Compare(a.Platform, b.Platform) })
			}
			return rows, err
		})
		require.Equal(t, 3.75, users[101].TotalActualCost)
		require.EqualValues(t, 9, users[101].TodayActualCost)
		require.Contains(t, users[101].ByPlatform, PlatformUsage{Platform: "gemini"}) // paid only in the gap
		require.Len(t, users, 2)
		partialCost := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) (float64, error) {
			rows, err := r.GetBatchUserUsageStats(ctx, []int64{101}, base.Add(-25*time.Hour), base.Add(45*time.Minute))
			if err != nil {
				return 0, err
			}
			return rows[101].TotalActualCost, nil
		})
		require.Equal(t, 2.5, partialCost) // two of three paid requests in a published hour
		for _, bounds := range [][2]time.Time{{start, end}, {base, base.Add(time.Hour)}, {start, today.Add(49 * time.Hour)}} {
			keys := compareUsageReportRead(t, raw, mixed, func(r *usageLogRepository) (map[int64]*BatchAPIKeyUsageStats, error) {
				return r.GetBatchAPIKeyUsageStats(ctx, []int64{201, 999, -1, 201}, bounds[0], bounds[1])
			})
			require.EqualValues(t, 6, keys[201].TodayActualCost)
			require.Len(t, keys, 2)
			if bounds[1].Equal(end) {
				require.Equal(t, 1.75, keys[201].TotalActualCost) // includes the negative request
			}
		}
	})

	t.Run("personal-and-public-key", func(t *testing.T) {
		user := compareUsageReportRead(t, raw, mixed, func(r *usageLogRepository) (*UserDashboardStats, error) {
			return r.GetUserDashboardStats(ctx, 101)
		})
		require.EqualValues(t, 1, user.TotalAPIKeys)
		require.EqualValues(t, 18, user.TotalRequests)
		require.Equal(t, 17.75, user.TotalActualCost)
		require.EqualValues(t, 9, user.TodayActualCost)
		require.Contains(t, user.ByPlatform, PlatformDashboardStats{Platform: "openai", TotalRequests: 3, TotalTokens: 60, TotalActualCost: 3.75})
		key := compareUsageReportRead(t, raw, mixed, func(r *usageLogRepository) (*UserDashboardStats, error) {
			return r.GetAPIKeyDashboardStats(ctx, 201)
		})
		require.EqualValues(t, 7, key.TotalRequests)
		require.EqualValues(t, 6, key.TodayActualCost)
		require.Empty(t, key.ByPlatform)
		for _, scope := range []struct {
			id     int64
			column string
		}{{101, "user_id"}, {201, "api_key_id"}, {999, "user_id"}} {
			partial := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) (*UserDashboardStats, error) {
				return r.entityDashboardUsage(ctx, scope.id, scope.column, base.Add(15*time.Minute))
			})
			if scope.id == 201 {
				require.EqualValues(t, 6, partial.TodayRequests)
			}
		}
	})

	t.Run("unbounded-timestamps", func(t *testing.T) {
		_, err := tx.ExecContext(ctx, `INSERT INTO usage_logs(created_at,user_id,api_key_id,account_id,model,actual_cost)
			VALUES ('-infinity',101,201,301,'legacy',17), ('infinity',101,201,301,'legacy',13)`)
		require.NoError(t, err)
		key := compareUsageReportRead(t, raw, mixed, func(r *usageLogRepository) (*UserDashboardStats, error) {
			return r.GetAPIKeyDashboardStats(ctx, 201)
		})
		require.EqualValues(t, 9, key.TotalRequests)
		require.EqualValues(t, 19, key.TodayActualCost)
		window := compareUsageReportRead(t, raw, facts, func(r *usageLogRepository) (*usagestats.AccountStats, error) {
			return r.GetAccountWindowStats(ctx, 301, start)
		})
		require.EqualValues(t, 9, window.Requests)
	})
}
