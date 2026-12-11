package site

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestForwardBodyThrottleLogUsesBeijingDailyJSONL(t *testing.T) {
	dir := t.TempDir()
	logger, err := newForwardBodyThrottleLog(dir)
	require.NoError(t, err)
	require.NotNil(t, logger)
	logger.report(forwardBodyThrottleRecord{
		Time:                 time.Date(2026, 12, 11, 16, 30, 0, 0, time.UTC),
		RequestID:            "request-1",
		WireBytes:            12 << 20,
		UnthrottledBytes:     4 << 20,
		ThrottledBytes:       8 << 20,
		RateBitsPerSecond:    8_000_000,
		ThrottleWaitMillis:   8_000,
		Outcome:              "uploaded",
		ProxyPriority:        10,
		ForwardRouteSequence: 3,
	})
	logger.close()

	path := filepath.Join(dir, "2026-12-12.jsonl")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(strings.TrimSpace(string(data)), "\n")+1)
	var got forwardBodyThrottleRecord
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, "request-1", got.RequestID)
	require.EqualValues(t, 8<<20, got.ThrottledBytes)
	require.EqualValues(t, 8_000, got.ThrottleWaitMillis)
	require.Equal(t, "+08:00", got.Time.Format("-07:00"))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
}
