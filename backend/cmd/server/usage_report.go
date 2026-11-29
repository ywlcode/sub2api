package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
)

// This mode starts no HTTP server, schedulers, sync, billing or mail workers.
func initializeUsageReports(ctx context.Context, days int, pause time.Duration) error {
	if days < 1 || days > 366 || pause < 100*time.Millisecond || pause > time.Minute {
		return fmt.Errorf("usage report backfill requires 1–366 days and 100ms–1m pause")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if cfg.IsSecondary() {
		return fmt.Errorf("usage reports are available only on the primary and standalone sites")
	}
	db, err := sql.Open("postgres", cfg.Database.DSNWithTimezone(cfg.Timezone))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(1)
	if err = repository.ApplyMigrations(ctx, db); err != nil {
		return fmt.Errorf("prepare report schema: %w", err)
	}
	end := time.Now().UTC().Truncate(time.Hour)
	start := end.AddDate(0, 0, -days)
	log.Printf("Usage report initialization [%s, %s), one hour per transaction, pause %s", start.Format(time.RFC3339), end.Format(time.RFC3339), pause)
	return repository.BackfillUsageReportHours(ctx, db, start, end, pause, func(_ time.Time, built, missing int) {
		log.Printf("Usage report hours: rebuilt=%d still_missing=%d", built, missing)
	})
}
