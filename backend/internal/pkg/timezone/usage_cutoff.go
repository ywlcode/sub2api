package timezone

import (
	"errors"
	"strings"
	"time"
)

// UsageCutoff clips an exclusive upper bound to one client snapshot. A zero
// end means the list had no date filter. Historical ranges keep their own end.
func UsageCutoff(end time.Time, asOf string) (time.Time, error) {
	if strings.TrimSpace(asOf) == "" {
		return end, nil
	}
	at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(asOf))
	if err != nil {
		return time.Time{}, errors.New("invalid as_of, use RFC3339 with timezone")
	}
	if end.IsZero() || at.Before(end) {
		return at.In(end.Location()), nil
	}
	return end, nil
}

// UsageListCutoff also preserves an unbounded list when neither argument was supplied.
func UsageListCutoff(end *time.Time, asOf string) (*time.Time, error) {
	if strings.TrimSpace(asOf) == "" {
		return end, nil
	}
	var bound time.Time
	if end != nil {
		bound = *end
	}
	at, err := UsageCutoff(bound, asOf)
	if err != nil {
		return nil, err
	}
	return &at, nil
}
