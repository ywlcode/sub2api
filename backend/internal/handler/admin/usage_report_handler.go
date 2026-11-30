package admin

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"iter"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/domain"
	"github.com/Wei-Shaw/sub2api/internal/handler/admin/usagereport"
	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type usageReportRequest struct {
	StartDate             string `json:"start_date"`
	EndDate               string `json:"end_date"`
	AsOf                  string `json:"as_of"`
	Timezone              string `json:"timezone"`
	Granularity           string `json:"granularity"`
	UserID                int64  `json:"user_id"`
	APIKeyID              int64  `json:"api_key_id"`
	AccountID             int64  `json:"account_id"`
	GroupID               int64  `json:"group_id"`
	RequestID             string `json:"request_id"`
	Platform              string `json:"platform"`
	Model                 string `json:"model"`
	RequestType           string `json:"request_type"`
	Stream                *bool  `json:"stream"`
	NativeCompactionV2    *bool  `json:"native_compaction_v2"`
	BillingType           *int8  `json:"billing_type"`
	BillingMode           string `json:"billing_mode"`
	UpstreamModelMismatch *bool  `json:"upstream_model_mismatch"`
	RefreshKey            string `json:"refresh_key"`
}

const adminReportVersion = 1

type usageReportSpec struct {
	Version     int
	Start, End  time.Time // fixed PostgreSQL instants, [Start, End)
	Timezone    string
	Granularity string
	Filters     usagestats.UsageLogFilters
}

func (q usageReportRequest) normalize(now time.Time) (usageReportSpec, string, error) {
	var spec usageReportSpec
	if q.UserID < 0 || q.APIKeyID < 0 || q.AccountID < 0 || q.GroupID < 0 {
		return spec, "", errors.New("invalid usage report ID filter")
	}
	if q.Granularity == "" {
		q.Granularity = "hour"
	}
	if q.Granularity != "hour" && q.Granularity != "day" {
		return spec, "", errors.New("granularity must be hour or day")
	}
	q.Platform = strings.TrimSpace(q.Platform)
	if q.Platform != "" && q.Platform != "unknown" && !domain.IsConcretePlatform(q.Platform) {
		return spec, "", errors.New("invalid usage platform")
	}
	q.Timezone = strings.TrimSpace(q.Timezone)
	if q.Timezone == "" {
		q.Timezone = timezone.Location().String()
		if q.Timezone == "Local" {
			// Before application timezone initialization Go has only a process
			// alias, which cannot identify one calendar across worker restarts.
			q.Timezone = "UTC"
		}
	}
	loc, err := time.LoadLocation(q.Timezone)
	if err != nil || q.Timezone == "Local" {
		return spec, "", errors.New("invalid report timezone")
	}
	start, err := parseUsageDateBoundary(strings.TrimSpace(q.StartDate), q.Timezone, false)
	if err != nil {
		return spec, "", errors.New("invalid report start_date")
	}
	end, err := parseUsageDateBoundary(strings.TrimSpace(q.EndDate), q.Timezone, true)
	if err != nil {
		return spec, "", errors.New("invalid report end_date")
	}
	end, err = timezone.UsageCutoff(end, q.AsOf)
	if err != nil {
		return spec, "", err
	}
	// An explicit as_of is also used by the detail list. Re-clipping it to
	// each server's local clock would give a replay a different key and range.
	if strings.TrimSpace(q.AsOf) == "" && end.After(now) {
		end = now
	}
	if !start.Before(end) {
		return spec, "", errors.New("start_date must precede the report cutoff")
	}
	if end.After(start.In(loc).AddDate(0, 0, 366)) {
		return spec, "", errors.New("a report can cover up to 366 calendar days")
	}
	var requestType *int16
	if strings.TrimSpace(q.RequestType) != "" {
		parsed, err := service.ParseUsageRequestType(q.RequestType)
		if err != nil {
			return spec, "", err
		}
		rt := int16(parsed)
		requestType, q.Stream = &rt, nil
	}
	if q.RefreshKey != "" {
		id, err := uuid.Parse(q.RefreshKey)
		if err != nil {
			return spec, "", errors.New("refresh_key must be a UUID")
		}
		q.RefreshKey = id.String()
	}
	spec = usageReportSpec{
		Version: adminReportVersion, Start: start.UTC().Truncate(time.Microsecond), End: end.UTC().Truncate(time.Microsecond),
		Timezone: loc.String(), Granularity: q.Granularity,
		Filters: usagestats.UsageLogFilters{
			UserID: q.UserID, APIKeyID: q.APIKeyID, AccountID: q.AccountID, GroupID: q.GroupID,
			RequestID: strings.TrimSpace(q.RequestID), Platform: q.Platform, Model: strings.TrimSpace(q.Model),
			ModelFilterSource: usagestats.ModelSourceRequested, RequestType: requestType, Stream: q.Stream,
			NativeCompactionV2: q.NativeCompactionV2, BillingType: q.BillingType, BillingMode: strings.TrimSpace(q.BillingMode),
			UpstreamModelMismatch: q.UpstreamModelMismatch,
		},
	}
	if !spec.Start.Before(spec.End) {
		return spec, "", errors.New("report range is shorter than database timestamp precision")
	}
	key, err := json.Marshal(struct {
		usageReportSpec
		Refresh string
	}{spec, q.RefreshKey})
	if err != nil {
		return spec, "", err
	}
	digest := sha256.Sum256(key)
	return spec, hex.EncodeToString(digest[:]), nil
}

type reportJobs interface {
	Find(context.Context, int64, string) (*usagereport.Job, error)
	Start(context.Context, int64, string, json.RawMessage, time.Time, time.Time) (*usagereport.Job, error)
	Get(context.Context, int64, int64) (*usagereport.Job, error)
	Retry(context.Context, int64, int64) (*usagereport.Job, error)
}

type adminUsageReports struct {
	db     *sql.DB
	reader service.AdminUsageReportReader
	phases func(context.Context, usagestats.UsageLogFilters) usagestats.RequestPhaseAverages
	jobs   reportJobs
}

type usageReportPart struct {
	Version int                              `json:"version"`
	Rows    []usagestats.AdminReportRow      `json:"rows"`
	Phases  *usagestats.RequestPhaseAverages `json:"phases,omitempty"`
}

// Bucket labels and coverage use the report's calendar. Disable JIT here:
// PostgreSQL can spend seconds compiling the raw fallback even when a covered
// hour reads only a few fact rows. Both settings expire with this transaction.
func configureReportTx(ctx context.Context, tx *sql.Tx, zone string) error {
	_, err := tx.ExecContext(ctx, "SELECT set_config('TimeZone', $1, true), set_config('jit', 'off', true)", zone)
	return err
}

func (r *adminUsageReports) readPart(ctx context.Context, tx *sql.Tx, specRaw json.RawMessage, start, end time.Time) (json.RawMessage, error) {
	var spec usageReportSpec
	if err := json.Unmarshal(specRaw, &spec); err != nil {
		return nil, err
	}
	if spec.Version != adminReportVersion || start.Before(spec.Start) || end.After(spec.End) || !start.Before(end) {
		return nil, errors.New("invalid persisted usage report specification")
	}
	if err := configureReportTx(ctx, tx, spec.Timezone); err != nil {
		return nil, err
	}
	rows, err := r.reader.AdminReportRows(ctx, tx, spec.Filters, start, end, spec.Granularity)
	if err != nil {
		return nil, err
	}
	part := usageReportPart{Version: spec.Version, Rows: rows}
	if start.Equal(spec.Start) {
		phases := r.requestPhases(ctx, spec.Filters)
		part.Phases = &phases
	}
	return json.Marshal(part)
}

func (r *adminUsageReports) requestPhases(ctx context.Context, f usagestats.UsageLogFilters) usagestats.RequestPhaseAverages {
	// The separately labelled last-24h diagnostics use the same bounded cache
	// as the sync API. Do not let a Redis read consume the transport timeout.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return r.phases(ctx, f)
}

func mergeUsageReportParts(parts iter.Seq2[json.RawMessage, error]) (json.RawMessage, error) {
	acc := usagestats.NewAdminReportAccumulator()
	var phases *usagestats.RequestPhaseAverages
	for data, err := range parts {
		if err != nil {
			return nil, err
		}
		var part usageReportPart
		if err := json.Unmarshal(data, &part); err != nil {
			return nil, err
		}
		if part.Version != adminReportVersion || part.Rows == nil {
			return nil, errors.New("invalid usage report part")
		}
		if err := acc.Add(part.Rows); err != nil {
			return nil, err
		}
		if part.Phases != nil {
			if phases != nil {
				return nil, errors.New("duplicate first usage report part")
			}
			phases = part.Phases
		}
	}
	if phases == nil {
		return nil, errors.New("missing first usage report part")
	}
	return json.Marshal(acc.Result(*phases))
}

// Coverage and aggregation share a snapshot. In particular, invalidating an
// hour between these queries cannot make an inline report scan a cold range.
func (r *adminUsageReports) inline(ctx context.Context, spec usageReportSpec) (*usagereport.Job, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	tx, err := r.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := configureReportTx(ctx, tx, spec.Timezone); err != nil {
		return nil, err
	}
	if spec.Filters.RequestID == "" && spec.End.Sub(spec.Start) > time.Hour {
		covered, err := r.reader.AdminReportCovered(ctx, tx, spec.Start, spec.End, spec.Granularity)
		if err != nil || !covered {
			return nil, err
		}
	}
	// Exact request IDs have a leading-column index. A shortcut covering at
	// most one hour has bounded edges and shares the same 4s deadline. Longer
	// ranges reach this point only after every interior hour is confirmed.
	rows, err := r.reader.AdminReportRows(ctx, tx, spec.Filters, spec.Start, spec.End, spec.Granularity)
	if err != nil {
		return nil, err
	}
	retained, err := usagereport.RetainedFrom(ctx, tx, spec.Start)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	acc := usagestats.NewAdminReportAccumulator()
	if err := acc.Add(rows); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(acc.Result(r.requestPhases(ctx, spec.Filters)))
	if err != nil {
		return nil, err
	}
	return &usagereport.Job{Status: "ready", Start: spec.Start, End: spec.End, Completed: 1, Total: 1, Result: raw, RetainedFrom: retained}, nil
}

func (r *adminUsageReports) start(ctx context.Context, owner int64, key string, spec usageReportSpec) (*usagereport.Job, error) {
	// Includes pool acquisition, deduplication and enqueue, not just the
	// aggregation. Leave time for the client to receive and persist the handle.
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	job, err := r.jobs.Find(ctx, owner, key)
	if err == nil {
		return job, nil
	}
	if !errors.Is(err, usagereport.ErrNotFound) && !errors.Is(err, usagereport.ErrExpired) {
		return nil, err
	}
	job, err = r.inline(ctx, spec)
	if job != nil {
		return job, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// Release the inline transaction before submitting to the worker. A covered
	// but unusually dense range can still exceed the interactive time budget.
	if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
		// Driver cancellation need not wrap context.DeadlineExceeded; the durable
		// attempt also records a terminal, retryable failure for database errors.
		logUsageReportError("inline", err)
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	return r.jobs.Start(ctx, owner, key, data, spec.Start, spec.End)
}

func logUsageReportError(operation string, err error) {
	slog.Warn("admin usage report unavailable", "operation", operation, "error", err)
}

// ConfigureReports attaches to the application's existing PostgreSQL pool.
// Only full sites start workers. The router drains them before closing the DB.
func (h *UsageHandler) ConfigureReports(db *sql.DB) func() {
	if db == nil || h.usageService == nil {
		return func() {}
	}
	r := &adminUsageReports{db: db, reader: h.usageService.AdminUsageReportReader(), phases: h.usageService.AdminReportRequestPhases}
	if r.reader == nil {
		return func() {}
	}
	jobs := usagereport.NewEngine(db, r.readPart, mergeUsageReportParts)
	r.jobs = jobs
	h.reports = r
	jobs.StartWorkers(context.Background())
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := jobs.Shutdown(ctx); err != nil {
			logUsageReportError("shutdown", err)
		}
	}
}

func (h *UsageHandler) CreateReport(c *gin.Context) {
	owner, ok := h.fullReportOwner(c)
	if !ok {
		return
	}
	var q usageReportRequest
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&q); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		response.BadRequest(c, "invalid usage report request")
		return
	}
	spec, key, err := q.normalize(time.Now())
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	job, err := h.reports.start(c.Request.Context(), owner, key, spec)
	writeUsageReport(c, job, err)
}

func (h *UsageHandler) GetReport(c *gin.Context) {
	owner, ok := h.fullReportOwner(c)
	if !ok {
		return
	}
	id, ok := usageReportID(c)
	if !ok {
		return
	}
	job, err := h.reports.jobs.Get(c.Request.Context(), owner, id)
	writeUsageReport(c, job, err)
}

func (h *UsageHandler) RetryReport(c *gin.Context) {
	owner, ok := h.fullReportOwner(c)
	if !ok {
		return
	}
	id, ok := usageReportID(c)
	if !ok {
		return
	}
	job, err := h.reports.jobs.Retry(c.Request.Context(), owner, id)
	writeUsageReport(c, job, err)
}

func usageReportID(c *gin.Context) (int64, bool) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != c.Param("id") {
		writeUsageReport(c, nil, usagereport.ErrNotFound)
		return 0, false
	}
	return id, true
}

func (h *UsageHandler) fullReportOwner(c *gin.Context) (int64, bool) {
	c.Header("Cache-Control", "private, no-store")
	subject, ok := middleware.GetAuthSubjectFromContext(c)
	if !ok || subject.UserID <= 0 {
		response.Unauthorized(c, "Administrator authentication required")
		return 0, false
	}
	role, _ := middleware.GetUserRoleFromContext(c)
	_, observer := service.ObserverGroupIDs(c.Request.Context())
	if role != service.RoleAdmin || observer || adminaccess.FromContext(c.Request.Context()) != nil {
		response.Forbidden(c, "Full administrator access required")
		return 0, false
	}
	if h == nil || h.reports == nil {
		response.Error(c, http.StatusServiceUnavailable, "Usage reports are unavailable")
		return 0, false
	}
	return subject.UserID, true
}

func writeUsageReport(c *gin.Context, job *usagereport.Job, err error) {
	switch {
	case errors.Is(err, usagereport.ErrNotFound), errors.Is(err, usagereport.ErrExpired):
		response.ErrorWithDetails(c, http.StatusNotFound, "Usage report unavailable or expired", "USAGE_REPORT_NOT_FOUND", nil)
	case errors.Is(err, usagereport.ErrInvalid):
		response.BadRequest(c, "Invalid usage report")
	case errors.Is(err, usagereport.ErrBusy):
		c.Header("Retry-After", "5")
		response.Error(c, http.StatusTooManyRequests, "Usage report queue is full")
	case err != nil || job == nil:
		if err != nil {
			logUsageReportError("request", err)
		}
		response.Error(c, http.StatusServiceUnavailable, "Could not load the usage report")
	case job.Status == "pending" || job.Status == "running":
		c.Header("Retry-After", "1")
		response.Accepted(c, job)
	default:
		response.Success(c, job)
	}
}
