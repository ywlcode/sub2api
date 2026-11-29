//go:build integration

package usagereport

import (
	"context"
	"database/sql"
	"encoding/json"
	"iter"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWorkerRotatesBetweenAnnualAndWeeklyReports(t *testing.T) {
	db := postgresJobsFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	engine := NewEngine(db, func(context.Context, *sql.Tx, json.RawMessage, time.Time, time.Time) (json.RawMessage, error) {
		return json.RawMessage(`1`), nil
	}, func(parts iter.Seq2[json.RawMessage, error]) (json.RawMessage, error) {
		n := 0
		for _, err := range parts {
			if err != nil {
				return nil, err
			}
			n++
		}
		return json.Marshal(n)
	})
	start := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	open := func(owner int64, name string, days int) (*Job, int64) {
		t.Helper()
		j, err := engine.Start(ctx, owner, name, json.RawMessage(`{}`), start, start.AddDate(0, 0, days))
		require.NoError(t, err)
		return j, mustParseJobID(t, j.ID)
	}
	step := func(n int) {
		t.Helper()
		for range n {
			require.NoError(t, runWorkerPostgresStep(ctx, engine))
		}
	}
	const annualOwner, weeklyOwner = 71, 72
	annual, annualID := open(annualOwner, "annual", 366)
	step(3)
	warmed, err := engine.Get(ctx, annualOwner, annualID)
	require.NoError(t, err)
	require.Equal(t, 3, warmed.Completed)
	week, weekID := open(weeklyOwner, "weekly", 7)
	step(4)
	serving, err := engine.Get(ctx, weeklyOwner, weekID)
	require.NoError(t, err)
	require.Positive(t, serving.Completed, "the older annual report monopolized the worker")
	// At most one annual slice between weekly slices, plus the weekly merge.
	step(2*(week.Total-serving.Completed) + 1)
	ready, err := engine.Get(ctx, weeklyOwner, weekID)
	require.NoError(t, err)
	require.Equal(t, "ready", ready.Status)
	require.Equal(t, "168", string(ready.Result))
	progress, err := engine.Get(ctx, annualOwner, annualID)
	require.NoError(t, err)
	require.Greater(t, progress.Completed, warmed.Completed)
	require.Less(t, progress.Completed, annual.Total)
	t.Logf("weekly ready at %d/%d; annual %d/%d", ready.Completed, ready.Total, progress.Completed, annual.Total)
}
