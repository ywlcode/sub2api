package repository

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestSchedulingPauseAuthorityDoesNotReadRetiredMonitors(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectQuery(`SELECT account_id FROM ai_ops_controls WHERE ai_paused`).
		WillReturnRows(sqlmock.NewRows([]string{"account_id"}).AddRow(2))
	repo := newAccountRepositoryWithSQL(nil, db, nil)
	paused, err := repo.PerformancePaused(context.Background(), []int64{1, 2})
	require.NoError(t, err)
	require.False(t, paused[1])
	require.True(t, paused[2], "independent AI Ops pauses still apply")
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestPrioritySignalsReadFinancialsWithoutPerformanceScans(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	// Any old settings, timing or monitor query before this financial query fails.
	mock.ExpectQuery(`WITH scoped AS`).WillReturnRows(sqlmock.NewRows(
		[]string{"account_id", "count", "revenue", "cost"}).AddRow(1, 5, 2.0, 1.0))
	repo := &usageLogRepository{sql: db}
	signals, err := repo.ReadPrioritySchedulingSignals(context.Background(), service.PrioritySchedulingQuery{
		AccountIDs: []int64{1, 2}, Model: "fixture-model", UsageUntil: time.Now(),
	})
	require.NoError(t, err)
	require.Nil(t, signals[1].Performance)
	require.Nil(t, signals[2].Performance)
	require.Equal(t, 5, signals[1].ProfitSamples)
	require.Equal(t, 2.0, signals[1].Revenue)
	require.Equal(t, 1.0, signals[1].BaseCost)
	require.NoError(t, mock.ExpectationsWereMet())
}
