package service

import (
	"context"
	"database/sql"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
)

// AdminUsageReportReader runs against the caller's transaction so the
// publication marker, facts, live edges and persisted progress agree.
type AdminUsageReportReader interface {
	AdminReportCovered(context.Context, *sql.Tx, time.Time, time.Time, string) (bool, error)
	AdminReportRows(context.Context, *sql.Tx, usagestats.UsageLogFilters, time.Time, time.Time, string) ([]usagestats.AdminReportRow, error)
}

func (s *UsageService) AdminUsageReportReader() AdminUsageReportReader {
	r, _ := s.usageRepo.(AdminUsageReportReader)
	return r
}

// The timing card is explicitly labelled "last 24 hours" and has its own
// retained samples and user/key scope. Capture it once for a report.
func (s *UsageService) AdminReportRequestPhases(ctx context.Context, filters usagestats.UsageLogFilters) usagestats.RequestPhaseAverages {
	return s.requestPhaseAverages(ctx, filters)
}
