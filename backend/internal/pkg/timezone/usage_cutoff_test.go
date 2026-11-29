package timezone

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUsageListCutoff(t *testing.T) {
	const at = "2026-11-02T12:00:00.123456+08:00"
	instant, err := time.Parse(time.RFC3339Nano, at)
	require.NoError(t, err)
	unbounded, err := UsageListCutoff(nil, "")
	require.NoError(t, err)
	require.Nil(t, unbounded)
	fixed, err := UsageListCutoff(nil, at)
	require.NoError(t, err)
	require.True(t, fixed.Equal(instant))
	before, after := instant.Add(-time.Hour), instant.Add(time.Hour)
	for _, tc := range []struct{ end, want time.Time }{{before, before}, {after, instant}} {
		got, err := UsageListCutoff(&tc.end, at)
		require.NoError(t, err)
		require.True(t, got.Equal(tc.want))
	}
	_, err = UsageListCutoff(nil, "2026-11-02")
	require.Error(t, err)
}
