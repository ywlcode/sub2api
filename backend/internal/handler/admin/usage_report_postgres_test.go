//go:build integration

package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler/admin/usagereport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/migrations"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// Use the integration runner's PostgreSQL, with a private schema for every
// connection including the worker. No application credentials or DB settings.
func adminReportFixture(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("SUB2API_TEST_POSTGRES_DSN")
	if dsn == "" {
		dsn = os.Getenv("PROMPT_AUDIT_TEST_POSTGRES_DSN")
	}
	if dsn == "" {
		t.Skip("requires SUB2API_TEST_POSTGRES_DSN or PROMPT_AUDIT_TEST_POSTGRES_DSN")
	}
	root, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = root.Close() })
	schema := "admin_report_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = root.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = root.Exec("DROP SCHEMA " + schema + " CASCADE") })
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		require.NoError(t, err)
		q := u.Query()
		q.Set("search_path", schema)
		q.Set("TimeZone", "UTC")
		u.RawQuery = q.Encode()
		dsn = u.String()
	} else {
		dsn += " search_path=" + schema + " TimeZone=UTC"
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`
CREATE TABLE groups(id bigint primary key,name text);
CREATE TABLE users(id bigint primary key,email text);
CREATE TABLE usage_group_rollup_state(id int primary key,expired_before timestamptz);
INSERT INTO usage_group_rollup_state VALUES (1,'-infinity');
CREATE TABLE usage_logs (
	id bigserial,created_at timestamptz NOT NULL,user_id bigint,api_key_id bigint,account_id bigint,group_id bigint,
	request_id text,platform text,model text, requested_model text,upstream_model text,
	inbound_endpoint text,upstream_endpoint text,request_type smallint DEFAULT 0,stream boolean DEFAULT true,
	openai_ws_mode boolean DEFAULT false,billing_type smallint DEFAULT 0,billing_mode text,image_count int,
	upstream_model_mismatch boolean,native_compaction_v2 boolean,input_tokens int DEFAULT 0,output_tokens int DEFAULT 0,
	cache_creation_tokens int DEFAULT 0,cache_read_tokens int DEFAULT 0,total_cost numeric DEFAULT 0,actual_cost numeric DEFAULT 0,
	account_stats_cost numeric,account_rate_multiplier numeric,cache_billing jsonb,duration_ms int
) PARTITION BY RANGE(created_at);
CREATE TABLE report_log_history PARTITION OF usage_logs FOR VALUES FROM (MINVALUE) TO ('2026-11-01 00:00Z');
CREATE TABLE report_log_current PARTITION OF usage_logs DEFAULT;
CREATE INDEX ON usage_logs(created_at);
INSERT INTO users VALUES(19,'admin@example.test'),(8,'selected@example.test');
INSERT INTO groups VALUES(2,'selected');
`)
	require.NoError(t, err)
	for _, file := range []string{"399_usage_report_hour_facts.sql", "400_admin_usage_reports.sql"} {
		sqlText, err := migrations.FS.ReadFile(file)
		require.NoError(t, err)
		_, err = db.Exec(string(sqlText))
		require.NoError(t, err, file)
	}
	return db
}

type countedReportQueries struct {
	service.AdminUsageReportReader
	count int // only the synchronous test reader below uses this wrapper
}

// Diagnostics use a fresh time budget even when the HTTP request deadline
// expired. A shared test database can have workers in several private schemas.
func reportProgress(t *testing.T, db *sql.DB, id string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var detail string
	err := db.QueryRowContext(ctx, `SELECT jsonb_build_object(
		'job',j.status,'completed',j.completed,'total',j.total,'registered',j.next_shard_index,
		'merge_attempts',j.aggregate_attempts,'merge_lease',j.aggregate_lease_until,'expires',j.expires_at,
		'shard_states',(SELECT jsonb_object_agg(status,n) FROM (SELECT status,count(*) n
			FROM admin_usage_report_job_shards WHERE job_id=j.id GROUP BY status) q),
		'work_remaining',(SELECT jsonb_agg(to_jsonb(q)) FROM (SELECT shard_index,status,attempts,
			lease_until,next_attempt_at,error_message FROM admin_usage_report_job_shards WHERE job_id=j.id
			AND status<>'ready' ORDER BY shard_index LIMIT 5) q),
		'slot_pids',(SELECT jsonb_agg(pid) FROM pg_locks WHERE locktype='advisory' AND granted
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database()) AND classid=19077014 AND objid=1)
	)::text FROM admin_usage_report_jobs j WHERE j.id=$1`, id).Scan(&detail)
	if err != nil {
		return err.Error()
	}
	return detail
}

func (r *countedReportQueries) AdminReportRows(ctx context.Context, tx *sql.Tx, filters usagestats.UsageLogFilters, start, end time.Time, granularity string) ([]usagestats.AdminReportRow, error) {
	r.count++
	return r.AdminUsageReportReader.AdminReportRows(ctx, tx, filters, start, end, granularity)
}

type reportJITProbe struct {
	service.AdminUsageReportReader
	settings []string
}

func (p *reportJITProbe) AdminReportRows(ctx context.Context, tx *sql.Tx, f usagestats.UsageLogFilters, a, b time.Time, gran string) ([]usagestats.AdminReportRow, error) {
	var jit string
	if err := tx.QueryRowContext(ctx, "SHOW jit").Scan(&jit); err != nil {
		return nil, err
	}
	p.settings = append(p.settings, jit)
	return p.AdminUsageReportReader.AdminReportRows(ctx, tx, f, a, b, gran)
}

func TestAdminReportPostgresJITIsLocalToInlineAndWorker(t *testing.T) {
	db := adminReportFixture(t)
	db.SetMaxOpenConns(1) // The next query borrows the same physical session.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := db.ExecContext(ctx, "SET jit = on")
	require.NoError(t, err)
	s := service.NewUsageService(repository.NewUsageLogRepository(nil, db), nil, nil, nil)
	probe := &reportJITProbe{AdminUsageReportReader: s.AdminUsageReportReader()}
	r := adminUsageReports{db: db, reader: probe, phases: func(context.Context, usagestats.UsageLogFilters) usagestats.RequestPhaseAverages {
		return usagestats.RequestPhaseAverages{}
	}}
	a := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	spec := usageReportSpec{Version: adminReportVersion, Start: a, End: a.Add(time.Hour), Timezone: "Asia/Shanghai", Granularity: "day"}
	sessionRestored := func() {
		t.Helper()
		var jit string
		require.NoError(t, db.QueryRowContext(ctx, "SHOW jit").Scan(&jit))
		require.Equal(t, "on", jit)
	}
	job, err := r.inline(ctx, spec)
	require.NoError(t, err)
	require.NotNil(t, job)
	sessionRestored()
	blob, err := json.Marshal(spec)
	require.NoError(t, err)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	_, err = r.readPart(ctx, tx, blob, spec.Start, spec.End)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	sessionRestored()
	require.Equal(t, []string{"off", "off"}, probe.settings)
}

func TestAdminReportPostgresColdNinetyDaysAndCoveredRead(t *testing.T) {
	db := adminReportFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	repo := repository.NewUsageLogRepository(nil, db)
	usage := service.NewUsageService(repo, nil, nil, nil)
	h := &UsageHandler{usageService: usage}
	stop := h.ConfigureReports(db)
	defer func() { stop() }()
	no, yes := false, true
	balance := int8(0)
	req := usageReportRequest{StartDate: "2026-08-15", EndDate: "2026-11-12", Timezone: "America/New_York", Granularity: "day",
		UserID: 8, APIKeyID: 9, AccountID: 7, GroupID: 2, Platform: "openai", Model: "A", RequestType: "stream", Stream: &no,
		NativeCompactionV2: &yes, BillingType: &balance, BillingMode: "image", UpstreamModelMismatch: &yes, AsOf: "2026-11-12T23:27:00-05:00"}
	spec, _, err := req.normalize(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	// Includes the repeated fall-back hour and clips the unfinished last hour.
	require.Equal(t, 90*24*time.Hour+27*time.Minute, spec.End.Sub(spec.Start))
	_, err = db.ExecContext(ctx, `INSERT INTO usage_logs(created_at,user_id,api_key_id,account_id,group_id,request_id,platform,model,
		requested_model,upstream_model,inbound_endpoint,upstream_endpoint,billing_mode,image_count,upstream_model_mismatch,
		native_compaction_v2,input_tokens,output_tokens,cache_creation_tokens,cache_read_tokens,total_cost,actual_cost,
		account_rate_multiplier,cache_billing,duration_ms) SELECT at,8,9,7,2,id,'openai','routed',req,'U','/in','/up',
		NULL,1,true,true,2,3,0,0,2.50,1.25,2,snapshot::jsonb,d FROM (VALUES
		($1::timestamptz,'first',' A ','{"upstream":{"total_input_tokens":20,"output_tokens":5,"cache_read_known":true,"cache_read_tokens":7},"upstream_base_cost":3}',NULL::int),
		($2::timestamptz-interval '1 microsecond','tail','A',NULL,40),
		($2::timestamptz,'at cutoff','A',NULL,3000),
		($1::timestamptz,'other requested model','B',NULL,3000)) v(at,id,req,snapshot,d)`, spec.Start, spec.End)
	require.NoError(t, err)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{UserID: 19})
		c.Set(string(middleware.ContextKeyUserRole), service.RoleAdmin)
		c.Next()
	})
	router.POST("/reports", h.CreateReport)
	router.GET("/reports/:id", h.GetReport)
	fetch := func(method, path string, body []byte) usagereport.Job {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(string(body))).WithContext(ctx)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if id, ok := strings.CutPrefix(path, "/reports/"); ok && w.Code != 200 && w.Code != 202 {
			t.Fatalf("GET report %s: HTTP %d %s; progress: %s", id, w.Code, w.Body, reportProgress(t, db, id))
		}
		require.Contains(t, []int{200, 202}, w.Code, "%s", w.Body)
		var out struct {
			Data usagereport.Job `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out.Data
	}
	reqRaw, err := json.Marshal(req)
	require.NoError(t, err)
	began := time.Now()
	cold := fetch("POST", "/reports", reqRaw)
	t.Logf("cold 90-day POST: %s", time.Since(began))
	require.NotEmpty(t, cold.ID)
	require.NotEqual(t, "ready", cold.Status)
	require.Equal(t, spec.End, cold.End.UTC())
	require.Equal(t, cold.ID, fetch("POST", "/reports", reqRaw).ID)
	// The ranking tab makes a separate user-breakdown query if it has been
	// mounted. Exercise the real query while the only cold-report slot is busy.
	rank := func() {
		t.Helper()
		started := time.Now()
		f := spec.Filters
		rows, err := repo.GetUserBreakdownStats(ctx, spec.Start, spec.End, usagestats.UserBreakdownDimension{
			UserID: f.UserID, APIKeyID: f.APIKeyID, AccountID: f.AccountID, GroupID: f.GroupID,
			Model: f.Model, ModelType: f.ModelFilterSource, RequestType: f.RequestType, NativeCompactionV2: f.NativeCompactionV2,
			BillingMode: f.BillingMode, BillingType: f.BillingType, UpstreamModelMismatch: f.UpstreamModelMismatch, SortBy: "total_tokens",
		}, 50)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.EqualValues(t, 2, rows[0].Requests)
		require.EqualValues(t, 10, rows[0].TotalTokens)
		t.Logf("90-day user ranking: %s", time.Since(started))
	}
	rank()
	get := func() usagereport.Job { return fetch("GET", "/reports/"+cold.ID, nil) }
	poll := func(deadline time.Time, done func(usagereport.Job) bool) usagereport.Job {
		t.Helper()
		for {
			j := get()
			if j.Status == "failed" {
				t.Fatalf("report %s failed: %s", cold.ID, reportProgress(t, db, cold.ID))
			}
			if done(j) {
				return j
			}
			if ctx.Err() != nil || time.Now().After(deadline) {
				t.Fatalf("report %s did not finish: %s", cold.ID, reportProgress(t, db, cold.ID))
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	// Initial slot contention and the restarted worker share the same 120s
	// budget. Keep assertions on the test goroutine and diagnose both phases.
	deadline := began.Add(2 * time.Minute)
	poll(deadline, func(j usagereport.Job) bool { return j.Completed > 0 })
	stop()
	stop = h.ConfigureReports(db)
	wait := func() usagestats.AdminReportResult {
		t.Helper()
		j := poll(deadline, func(j usagereport.Job) bool { return j.Status == "ready" })
		require.Equal(t, j.Total, j.Completed)
		var result usagestats.AdminReportResult
		require.NoError(t, json.Unmarshal(j.Result, &result))
		return result
	}
	before := wait()
	t.Logf("cold 90-day report ready after restart: %s (%d shards)", time.Since(began), cold.Total)
	require.EqualValues(t, 2, before.Stats.TotalRequests)
	require.EqualValues(t, 30, before.Stats.TotalTokens)
	require.EqualValues(t, 11, *before.Stats.TotalAccountCost)
	require.EqualValues(t, 40, before.Stats.AverageDurationMs)
	require.EqualValues(t, 2, before.Stats.EndpointPaths[0].Requests)
	require.EqualValues(t, 30, before.Models["upstream"][0].TotalTokens)
	require.Equal(t, "A -> U", before.Models["mapping"][0].Model)
	require.EqualValues(t, 10, before.Groups[0].TotalTokens)
	require.Len(t, before.Trend, 2)
	require.Equal(t, "2026-08-15", before.Trend[0].Date)
	require.Equal(t, "2026-11-12", before.Trend[1].Date, "the last event is already November 13 in the database timezone (UTC)")
	// Already covered full hours must run in a single aggregation, even for
	// 90 days. One full-hour fact covers the first included record, while the
	// exact tail still reads the raw row before the fixed cutoff.
	_, err = db.ExecContext(ctx, `INSERT INTO usage_report_facts(bucket_start,detailed,user_id,api_key_id,account_id,group_id,platform,model,requested_model,upstream_model,
		inbound_endpoint,upstream_endpoint,request_type,stream,openai_ws_mode,billing_type,billing_mode,image_count,upstream_model_mismatch,native_compaction_v2,
		paid,requests,input_tokens,output_tokens,cache_creation_tokens,cache_read_tokens,total_cost,actual_cost,account_cost,duration_count,
		up_ordinary_tokens,up_output_tokens,up_creation_tokens,up_read_tokens,up_total_tokens)
		VALUES ($1,true,8,9,7,2,'openai','routed',' A ','U','/in','/up',0,true,false,0,NULL,1,true,true,true,1,2,3,0,0,2.50,1.25,6,0,13,5,0,7,25)`, spec.Start)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO usage_report_hours(bucket_start,ready)
		SELECT at,true FROM generate_series($1::timestamptz,$2::timestamptz-interval '1 hour',interval '1 hour') at`, spec.Start, spec.End)
	require.NoError(t, err)
	inlineReader := &countedReportQueries{AdminUsageReportReader: h.reports.reader}
	inline := adminUsageReports{db: db, reader: inlineReader, phases: h.reports.phases}
	began = time.Now()
	warm, err := inline.inline(ctx, spec)
	require.NoError(t, err)
	require.NotNil(t, warm)
	var actual usagestats.AdminReportResult
	require.NoError(t, json.Unmarshal(warm.Result, &actual))
	require.Equal(t, before, actual)
	require.Equal(t, 1, inlineReader.count)
	t.Logf("covered 90-day report: %s, %d aggregation", time.Since(began), inlineReader.count)
	rank()
	// An old binary's writes still execute the database triggers. New traffic
	// in the same hour past the exclusive end leaves the ready job intact.
	_, err = db.ExecContext(ctx, `UPDATE usage_logs SET input_tokens=99 WHERE request_id='at cutoff'`)
	require.NoError(t, err)
	require.Equal(t, "ready", get().Status)
	// The remaining checks mutate or remove the source and await new results.
	// They share the enclosing test deadline, independently of the restart SLA.
	deadline, _ = ctx.Deadline()
	_, err = db.ExecContext(ctx, `DELETE FROM usage_logs WHERE request_id='tail'`)
	require.NoError(t, err)
	after := get()
	if after.Status == "ready" {
		var got usagestats.AdminReportResult
		require.NoError(t, json.Unmarshal(after.Result, &got))
		require.EqualValues(t, 1, got.Stats.TotalRequests)
	}
	require.EqualValues(t, 1, wait().Stats.TotalRequests)
	// Moving just the facts retention floor must not conceal surviving detail.
	_, err = db.ExecContext(ctx, `UPDATE usage_report_policy SET discard_before=$1`, spec.Start.Add(time.Hour))
	require.NoError(t, err)
	require.EqualValues(t, 1, wait().Stats.TotalRequests)
	require.Nil(t, get().RetainedFrom, "the facts-only watermark is not evidence of raw expiry")
	rawFloor := spec.Start.Add(time.Hour)
	_, err = db.ExecContext(ctx, `UPDATE usage_group_rollup_state SET expired_before=$1`, rawFloor)
	require.NoError(t, err)
	retained := get().RetainedFrom
	require.NotNil(t, retained)
	require.Equal(t, rawFloor, retained.UTC())
	require.EqualValues(t, 1, wait().Stats.TotalRequests, "the early floor must keep surviving raw rows")
	_, err = db.ExecContext(ctx, `DROP TABLE report_log_history`)
	require.NoError(t, err)
	// Catalog changes may retire the old ID. A new authorized request must
	// still run through to the surviving raw rows.
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/reports/"+cold.ID, nil))
	if w.Code == 404 {
		require.Contains(t, w.Body.String(), "USAGE_REPORT_NOT_FOUND")
		cold = fetch("POST", "/reports", reqRaw)
	} else {
		require.Contains(t, []int{200, 202}, w.Code, "%s", w.Body)
		var out struct{ Data usagereport.Job }
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		cold = out.Data
	}
	var afterDrop usagestats.AdminReportResult
	if cold.Status == "ready" {
		require.NoError(t, json.Unmarshal(cold.Result, &afterDrop))
	} else {
		afterDrop = wait()
	}
	require.Zero(t, afterDrop.Stats.TotalRequests)
	require.Equal(t, []usagestats.EndpointStat{}, afterDrop.Stats.Endpoints)
}

func TestAdminReportPostgresOneHourShortcutUsesLiveEdges(t *testing.T) {
	db := adminReportFixture(t)
	s := service.NewUsageService(repository.NewUsageLogRepository(nil, db), nil, nil, nil)
	reader := &countedReportQueries{AdminUsageReportReader: s.AdminUsageReportReader()}
	r := adminUsageReports{db: db, reader: reader, phases: s.AdminReportRequestPhases}
	end := time.Date(2026, 11, 2, 12, 5, 0, 0, time.UTC)
	_, err := db.Exec(`INSERT INTO usage_logs(created_at,input_tokens) VALUES ($1::timestamptz-interval '1 microsecond',3),($1,1000)`, end)
	require.NoError(t, err)
	spec := usageReportSpec{Start: end.Add(-time.Hour), End: end, Granularity: "hour", Timezone: "America/New_York"}
	job, err := r.inline(context.Background(), spec)
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Empty(t, job.ID)
	require.Equal(t, 1, reader.count)
	var result usagestats.AdminReportResult
	require.NoError(t, json.Unmarshal(job.Result, &result))
	require.EqualValues(t, 1, result.Stats.TotalRequests)
	require.EqualValues(t, 3, result.Stats.TotalTokens)
	floor := end.Add(-time.Minute)
	_, err = db.Exec("UPDATE usage_group_rollup_state SET expired_before=$1", floor)
	require.NoError(t, err)
	job, err = r.inline(context.Background(), spec)
	require.NoError(t, err)
	require.NotNil(t, job.RetainedFrom)
	require.Equal(t, floor, job.RetainedFrom.UTC())
}

func TestAdminReportPostgresHalfHourTimezone(t *testing.T) {
	db := adminReportFixture(t)
	// Always reuse the same UTC session, including after commit and rollback.
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	checkUTC := func() {
		t.Helper()
		var zone string
		require.NoError(t, db.QueryRowContext(ctx, "SHOW TimeZone").Scan(&zone))
		require.Equal(t, "UTC", zone)
	}
	checkUTC()
	start := time.Date(2020, 11, 2, 18, 0, 0, 0, time.UTC)
	spec := usageReportSpec{Version: adminReportVersion, Start: start, End: start.Add(2 * time.Hour), Timezone: "Asia/Kolkata", Granularity: "hour"}
	_, err := db.ExecContext(ctx, `INSERT INTO usage_logs(created_at,input_tokens) VALUES
		($1::timestamptz + interval '10 minutes',2),($1::timestamptz + interval '50 minutes',3)`, start)
	require.NoError(t, err)
	require.NoError(t, repository.BackfillUsageReportHours(ctx, db, start, spec.End, 100*time.Millisecond, nil))
	s := service.NewUsageService(repository.NewUsageLogRepository(nil, db), nil, nil, nil)
	r := adminUsageReports{db: db, reader: s.AdminUsageReportReader(), phases: s.AdminReportRequestPhases}
	// Both UTC hours have facts, but each one crosses a requested hour boundary.
	// The preliminary coverage check must decline before reading the aggregation.
	long, err := r.inline(ctx, spec)
	require.NoError(t, err)
	require.Nil(t, long)
	checkUTC()

	checkBuckets := func(raw json.RawMessage) {
		t.Helper()
		var got usagestats.AdminReportResult
		require.NoError(t, json.Unmarshal(raw, &got))
		require.Len(t, got.Trend, 2)
		require.Equal(t, "2020-11-02 23:00", got.Trend[0].Date)
		require.EqualValues(t, 2, got.Trend[0].TotalTokens)
		require.Equal(t, "2020-11-03 00:00", got.Trend[1].Date)
		require.EqualValues(t, 3, got.Trend[1].TotalTokens)
	}
	short := spec
	short.End = start.Add(time.Hour)
	job, err := r.inline(ctx, short)
	require.NoError(t, err)
	require.NotNil(t, job)
	checkBuckets(job.Result)
	checkUTC()

	// The worker must make the same split if another process with a UTC pool
	// resumes this persisted specification.
	persisted, err := json.Marshal(spec)
	require.NoError(t, err)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	part, err := r.readPart(ctx, tx, persisted, start, short.End)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	merged, err := mergeUsageReportParts(func(yield func(json.RawMessage, error) bool) { yield(part, nil) })
	require.NoError(t, err)
	checkBuckets(merged)
	checkUTC()
}

func TestAdminReportPostgresCoverageAfterDirectPartitionDrop(t *testing.T) {
	db := adminReportFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	s := service.NewUsageService(repository.NewUsageLogRepository(nil, db), nil, nil, nil)
	r := adminUsageReports{db: db, reader: s.AdminUsageReportReader(), phases: s.AdminReportRequestPhases}
	start := time.Date(2020, 11, 2, 18, 0, 0, 0, time.UTC)
	spec := usageReportSpec{Version: adminReportVersion, Start: start, End: start.Add(2 * time.Hour), Timezone: "UTC", Granularity: "hour"}
	_, err := db.ExecContext(ctx, "INSERT INTO usage_logs(created_at,input_tokens) VALUES ($1,7)", start)
	require.NoError(t, err)
	require.NoError(t, repository.BackfillUsageReportHours(ctx, db, start, spec.End, 100*time.Millisecond, nil))
	assertRequests := func(spec usageReportSpec, n int64) {
		t.Helper()
		job, err := r.inline(ctx, spec)
		require.NoError(t, err)
		require.NotNil(t, job)
		var got usagestats.AdminReportResult
		require.NoError(t, json.Unmarshal(job.Result, &got))
		require.Equal(t, n, got.Stats.TotalRequests)
	}
	assertRequests(spec, 1)
	_, err = db.ExecContext(ctx, "DROP TABLE report_log_history")
	require.NoError(t, err)
	var stale int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM usage_report_hours WHERE ready").Scan(&stale))
	require.Equal(t, 2, stale, "direct DDL left the physical publication markers intact")
	job, err := r.inline(ctx, spec)
	require.NoError(t, err)
	require.Nil(t, job, "a new long request cannot use a prior partition tree's coverage")
	spec.End = start.Add(time.Hour)
	assertRequests(spec, 0) // The short inline path must also reject the orphaned fact.
}

func TestAdminReportPostgresColdSitewideWithRanking(t *testing.T) {
	db := adminReportFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	repo := repository.NewUsageLogRepository(nil, db)
	h := &UsageHandler{usageService: service.NewUsageService(repo, nil, nil, nil)}
	// Twenty requests per UTC hour, spread across users and models. No hourly
	// facts are populated. The off-by-one cutoff is tested separately above.
	q := usageReportRequest{StartDate: "2026-08-15", EndDate: "2026-11-12", Timezone: "America/New_York", Granularity: "day"}
	spec, key, err := q.normalize(time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	n := int(spec.End.Sub(spec.Start)/time.Hour) * 20
	_, err = db.ExecContext(ctx, `INSERT INTO usage_logs(created_at,user_id,model,group_id,input_tokens,output_tokens,total_cost,actual_cost)
		SELECT $1::timestamptz+i*interval '3 minutes', 1+i%20,'model-'||i%9,2,2,3,0.0025,0.00125
		FROM generate_series(0,$2::int-1) i`, spec.Start, n)
	require.NoError(t, err)
	stop := h.ConfigureReports(db)
	defer stop()
	started := time.Now()
	j, err := h.reports.start(ctx, 19, key, spec)
	require.NoError(t, err)
	require.Equal(t, "pending", j.Status)
	t.Logf("sitewide cold POST: %s, %d raw rows", time.Since(started), n)
	beganRanking := time.Now()
	breakdown, err := repo.GetUserBreakdownStats(ctx, spec.Start, spec.End, usagestats.UserBreakdownDimension{SortBy: "total_tokens"}, 50)
	require.NoError(t, err)
	require.Len(t, breakdown, 20)
	t.Logf("sitewide user ranking during cold job: %s", time.Since(beganRanking))
	id, err := strconv.ParseInt(j.ID, 10, 64)
	require.NoError(t, err)
	deadline := time.Now().Add(110 * time.Second)
	for {
		j, err = h.reports.jobs.Get(ctx, 19, id)
		if err != nil || j.Status == "ready" || j.Status == "failed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sitewide report %d did not finish: %s", id, reportProgress(t, db, j.ID))
		}
		time.Sleep(100 * time.Millisecond)
	}
	require.NoError(t, err)
	if j.Status != "ready" {
		t.Fatalf("sitewide report %d failed: %s", id, reportProgress(t, db, strconv.FormatInt(id, 10)))
	}
	t.Logf("sitewide cold report ready: %s, %d shards", time.Since(started), j.Completed)
	var result usagestats.AdminReportResult
	require.NoError(t, json.Unmarshal(j.Result, &result))
	require.EqualValues(t, n, result.Stats.TotalRequests)
	require.EqualValues(t, 5*n, result.Stats.TotalTokens)
	require.Len(t, result.Trend, 90)
	require.Len(t, result.Models["requested"], 9)
}
