//go:build integration

package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// EXPLAIN lists unused scans too. Count execution, including physical reads on
// a bitmap heap scan, rather than requiring a particular PostgreSQL plan shape.
type usageReportPlanNode struct {
	Relation string                `json:"Relation Name"`
	Loops    int64                 `json:"Actual Loops"`
	Hits     int64                 `json:"Shared Hit Blocks"`
	Reads    int64                 `json:"Shared Read Blocks"`
	Children []usageReportPlanNode `json:"Plans"`
}

func (n usageReportPlanNode) scans(table string) (loops, blocks int64) {
	if n.Relation == table || strings.HasPrefix(n.Relation, table+"_20") { // monthly usage_logs partition
		loops, blocks = n.Loops, n.Hits+n.Reads
	}
	for _, child := range n.Children {
		l, b := child.scans(table)
		loops += l
		blocks += b
	}
	return
}

func usageReportExecutedPlan(t *testing.T, tx *sql.Tx, stmt string, args ...any) usageReportPlanNode {
	t.Helper()
	var data []byte
	require.NoError(t, tx.QueryRow("EXPLAIN (ANALYZE, BUFFERS, TIMING OFF, FORMAT JSON) "+stmt, args...).Scan(&data))
	var plan []struct{ Plan usageReportPlanNode }
	require.NoError(t, json.Unmarshal(data, &plan))
	require.Len(t, plan, 1)
	return plan[0].Plan
}

func TestUsageReportSourcePostgresPlans(t *testing.T) {
	ctx := context.Background()
	db, _ := newImageUpgradeDatabase(t, ctx)
	base := time.Date(2024, 4, 6, 0, 0, 0, 0, time.UTC)
	end := base.Add(48 * time.Hour)
	_, err := db.Exec(`
		INSERT INTO users(id,email,password_hash) VALUES (101,'a@plan.test','fixture'),(102,'b@plan.test','fixture');
		INSERT INTO api_keys(id,user_id,key,name) VALUES (201,101,'plan-a','a'),(202,102,'plan-b','b');
		INSERT INTO accounts(id,name,type,platform) VALUES (301,'a','apikey','openai'),(302,'b','apikey','openai')`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO usage_logs(created_at,user_id,api_key_id,account_id,model,inbound_endpoint,upstream_endpoint,duration_ms)
		SELECT $1::timestamptz + h * interval '1 hour' + n * interval '28 seconds',
			101+k,201+k,301+k,'m',(ARRAY[NULL,' ','/in'])[1+n%3],(ARRAY[NULL,'/up'])[1+n%2],
			CASE WHEN n%5<>0 THEN n END
		FROM generate_series(0,47) h CROSS JOIN generate_series(0,127) n
		CROSS JOIN LATERAL (SELECT (n%16=0)::int AS k) ids`, base)
	require.NoError(t, err)
	for h := 0; h < 48; h++ {
		published, err := rebuildUsageReportHour(ctx, db, base.Add(time.Duration(h)*time.Hour))
		require.NoError(t, err)
		require.True(t, published)
	}
	_, err = db.Exec("ANALYZE usage_logs; ANALYZE usage_report_facts; ANALYZE usage_report_hours")
	require.NoError(t, err)

	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	compact := usageReportSource("$1", "$2", false)
	detailed := usageReportSource("$1", "$2", true)
	weighted := "SELECT SUM(requests) FROM " + detailed + " AS u WHERE user_id=$3"
	assertNoScan := func(t *testing.T, p usageReportPlanNode, table string) {
		t.Helper()
		loops, blocks := p.scans(table)
		require.Zero(t, loops, table+" executed")
		require.Zero(t, blocks, table+" read buffers")
	}
	t.Run("fully covered custom and generic plans never read raw", func(t *testing.T) {
		for _, q := range []string{
			"SELECT SUM(requests) FROM " + compact + " AS u",
			"SELECT SUM(requests) FROM " + detailed + " AS u WHERE account_id=302",
		} {
			p := usageReportExecutedPlan(t, tx, q, base, end)
			assertNoScan(t, p, "usage_logs")
			loops, _ := p.scans("usage_report_facts")
			require.Positive(t, loops)
		}
		_, err := tx.Exec("SET LOCAL plan_cache_mode=force_generic_plan; PREPARE usage_report_plan(timestamptz,timestamptz,bigint) AS " + weighted)
		require.NoError(t, err)
		defer func() { _, _ = tx.Exec("DEALLOCATE usage_report_plan; SET LOCAL plan_cache_mode=auto") }()
		p := usageReportExecutedPlan(t, tx, "EXECUTE usage_report_plan('2024-04-06 UTC','2024-04-08 UTC',102)")
		assertNoScan(t, p, "usage_logs")
	})

	differences := func(t *testing.T, reference, actual string, lo, hi time.Time) {
		t.Helper()
		var n int
		q := "WITH raw_groups AS (" + reference + "), fact_groups AS (" + actual + `) SELECT count(*) FROM (
			(SELECT * FROM raw_groups EXCEPT ALL SELECT * FROM fact_groups) UNION ALL
			(SELECT * FROM fact_groups EXCEPT ALL SELECT * FROM raw_groups)) delta`
		require.NoError(t, tx.QueryRow(q, lo, hi).Scan(&n))
		require.Zero(t, n)
	}
	t.Run("infinite timestamps preserve the exclusive upper bound", func(t *testing.T) {
		_, err := tx.Exec(`INSERT INTO usage_logs(created_at,user_id,api_key_id,account_id,model)
			VALUES ('-infinity',101,201,301,'m'),('infinity',101,201,301,'m')`)
		require.NoError(t, err)
		var requests, past, future int64
		q := `SELECT SUM(requests),coalesce(SUM(requests) FILTER(WHERE created_at='-infinity'),0),
			coalesce(SUM(requests) FILTER(WHERE created_at='infinity'),0) FROM ` + usageReportSource("'-infinity'", "'infinity'", true) + " AS r"
		require.NoError(t, tx.QueryRow(q).Scan(&requests, &past, &future))
		require.EqualValues(t, 48*128+1, requests)
		require.EqualValues(t, 1, past)
		require.Zero(t, future)
	})
	t.Run("retention floor cuts a ready hour", func(t *testing.T) {
		for _, update := range []string{"UPDATE usage_report_policy SET discard_before=$1 WHERE id", "UPDATE usage_group_rollup_state SET expired_before=$1 WHERE id=1"} {
			_, err := tx.Exec("SAVEPOINT report_floor")
			require.NoError(t, err)
			_, err = tx.Exec(update, base.Add(15*time.Minute))
			require.NoError(t, err)
			q := "SELECT sum(requests) FROM " + compact + " AS r"
			var requests int64
			require.NoError(t, tx.QueryRow(q, base, end).Scan(&requests))
			require.EqualValues(t, 48*128, requests, "surviving raw below the floor still counts")
			loops, _ := usageReportExecutedPlan(t, tx, q, base, end).scans("usage_logs")
			require.EqualValues(t, 1, loops)
			_, err = tx.Exec("ROLLBACK TO SAVEPOINT report_floor; RELEASE SAVEPOINT report_floor")
			require.NoError(t, err)
		}
	})
	t.Run("half hour DST transition mixes raw and facts", func(t *testing.T) {
		_, err := tx.Exec("SET LOCAL TIME ZONE 'Australia/Lord_Howe'")
		require.NoError(t, err)
		defer func() { _, _ = tx.Exec("SET LOCAL TIME ZONE 'UTC'") }()
		ref := `SELECT to_char(created_at,'YYYY-MM-DD HH24:00'),count(*) FROM usage_logs WHERE created_at >= $1 AND created_at < $2 GROUP BY 1`
		q := `SELECT to_char(created_at,'YYYY-MM-DD HH24:00'),sum(requests) FROM ` + usageReportCalendarSource("$1", "$2", false, safeDateFormat("hour")) + " AS r GROUP BY 1"
		differences(t, ref, q, base, end)
		p := usageReportExecutedPlan(t, tx, q, base, end)
		for _, table := range []string{"usage_logs", "usage_report_facts"} {
			loops, _ := p.scans(table)
			require.Positive(t, loops, table)
		}
	})
	t.Run("calendar midnight inside two UTC hours", func(t *testing.T) {
		_, err := tx.Exec("SET LOCAL TIME ZONE 'Asia/Kathmandu'")
		require.NoError(t, err)
		defer func() { _, _ = tx.Exec("SET LOCAL TIME ZONE 'UTC'") }()
		ref := `SELECT to_char(created_at,'YYYY-MM-DD'),count(*) FROM usage_logs WHERE created_at >= $1 AND created_at < $2 GROUP BY 1`
		q := `SELECT to_char(created_at,'YYYY-MM-DD'),sum(requests) FROM ` + usageReportCalendarSource("$1", "$2", false, safeDateFormat("day")) + " AS r GROUP BY 1"
		differences(t, ref, q, base, end)
		p := usageReportExecutedPlan(t, tx, q, base, end)
		loops, _ := p.scans("usage_logs")
		require.EqualValues(t, 2, loops)
	})

	for _, state := range []string{"gaps", "none"} {
		t.Run(state, func(t *testing.T) {
			// Keep the facts in place: publication markers alone must control visibility.
			dirty := "UPDATE usage_report_hours SET ready=false"
			if state == "gaps" {
				dirty += " WHERE bucket_start IN ('2024-04-06 20:00 UTC','2024-04-06 21:00 UTC','2024-04-07 13:00 UTC')"
			}
			_, err := tx.Exec(dirty)
			require.NoError(t, err)
			p := usageReportExecutedPlan(t, tx, weighted, base, end, 102)
			loops, _ := p.scans("usage_logs")
			if state == "none" {
				assertNoScan(t, p, "usage_report_facts")
				require.Positive(t, loops)
			} else {
				require.EqualValues(t, 2, loops, "adjacent gaps merge")
			}
			lo, hi := base.Add(15*time.Minute), end.Add(-15*time.Minute)
			const dims = `GROUPING(inbound_endpoint),GROUPING(upstream_endpoint),inbound_endpoint,upstream_endpoint,`
			const groups = ` GROUP BY GROUPING SETS ((),(inbound_endpoint),(upstream_endpoint),(inbound_endpoint,upstream_endpoint))`
			ref := "SELECT " + dims + "count(*),count(duration_ms),sum(duration_ms) FROM usage_logs WHERE created_at >= $1 AND created_at < $2" + groups
			for _, src := range []string{compact, detailed} {
				differences(t, ref, "SELECT "+dims+"sum(requests),sum(duration_count),sum(duration_sum) FROM "+src+" AS r"+groups, lo, hi)
			}
			var ids, rows, requests int64
			require.NoError(t, tx.QueryRow("SELECT count(user_id)+count(api_key_id)+count(account_id),count(*),sum(requests) FROM "+compact+" AS r", lo, hi).Scan(&ids, &rows, &requests))
			require.Zero(t, ids, "compact raw edges and missing hours must mask all three identities")
			if state == "gaps" {
				require.Less(t, rows, requests)
			}
			require.NoError(t, tx.QueryRow("SELECT count(*) FROM "+detailed+" AS r WHERE user_id IS NULL OR api_key_id IS NULL OR account_id IS NULL", lo, hi).Scan(&ids))
			require.Zero(t, ids)
		})
	}
	for _, bounds := range [][2]string{{"NULL", "'infinity'"}, {"'-infinity'", "NULL"}, {"'2024-01-02'", "'2024-01-01'"}, {"'2024-01-01'", "'2024-01-01'"}} {
		var n int
		require.NoError(t, tx.QueryRow("SELECT count(*) FROM "+usageReportSource(bounds[0], bounds[1], false)+" AS r").Scan(&n))
		require.Zero(t, n)
	}
}
