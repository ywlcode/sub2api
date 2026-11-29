package usagestats

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
)

// UsagePageAnchor positions a chronological list; it never replaces a permission,
// date, or model predicate. Passing the database timestamp verbatim preserves ties.
type UsagePageAnchor struct {
	ID        int64
	CreatedAt time.Time
}

func ParseUsagePageAnchor(p pagination.PaginationParams, skip, exact bool, id, at string) (*UsagePageAnchor, error) {
	if id == "" && at == "" {
		return nil, nil
	}
	if !skip || exact || p.Page < 2 {
		return nil, errors.New("a usage cursor requires a subsequent page with skip_total=true and exact_total=false")
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return nil, errors.New("invalid after_id")
	}
	anchor := &UsagePageAnchor{ID: n}
	switch strings.ToLower(strings.TrimSpace(p.SortBy)) {
	case "id":
		if at != "" {
			return nil, errors.New("after_created_at requires created_at sorting")
		}
	case "created_at":
		anchor.CreatedAt, err = time.Parse(time.RFC3339Nano, at)
		if err != nil || anchor.CreatedAt.IsZero() || anchor.CreatedAt.Nanosecond()%1000 != 0 {
			return nil, errors.New("invalid after_created_at, use the timestamp of the last record")
		}
	default:
		return nil, errors.New("usage cursors support only created_at or id sorting")
	}
	return anchor, nil
}
