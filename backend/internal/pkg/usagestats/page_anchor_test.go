package usagestats

import (
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/stretchr/testify/require"
)

func TestParseUsagePageAnchorRejectsAmbiguousContinuations(t *testing.T) {
	const at = "2026-11-30T01:59:00.000001+08:00"
	cases := []struct {
		page         int
		sort, id, at string
		skip, exact  bool
	}{
		{1, "created_at", "1", at, true, false}, {2, "id", "1", "", false, false}, {2, "id", "1", "", true, true},
		{2, "id", "1", at, true, false}, {2, "model", "1", "", true, false}, {2, "created_at", "1", "", true, false},
		{2, "created_at", "1", "2026-11-30T00:00:00.0000001Z", true, false}, {2, "created_at", "-7", at, true, false},
		{2, "created_at", "", at, true, false},
	}
	for _, c := range cases {
		p := pagination.PaginationParams{Page: c.page, SortBy: c.sort}
		_, err := ParseUsagePageAnchor(p, c.skip, c.exact, c.id, c.at)
		require.Error(t, err, "%+v", c)
	}
	p := pagination.PaginationParams{Page: 4, SortBy: "created_at"}
	a, err := ParseUsagePageAnchor(p, true, false, "9223372036854775807", at)
	require.NoError(t, err)
	require.EqualValues(t, 1000, a.CreatedAt.Nanosecond())
	a, err = ParseUsagePageAnchor(p, false, true, "", "")
	require.NoError(t, err)
	require.Nil(t, a)
}
