//go:build integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/Wei-Shaw/sub2api/internal/pkg/usagestats"
	"github.com/stretchr/testify/require"
)

func TestUsagePageAnchorTiesDeletionAndOwnerScope(t *testing.T) {
	ctx := context.Background()
	db, client := newImageUpgradeDatabase(t, ctx)
	repo := newUsageLogRepositoryWithSQL(client, db)
	base := time.Date(2026, 1, 12, 14, 0, 0, 123456000, time.UTC)
	end := base.Add(time.Second)
	_, err := db.ExecContext(ctx, `INSERT INTO users(id,email,password_hash) VALUES (1,'one@cursor.test','x'),(2,'two@cursor.test','x');
		INSERT INTO api_keys(id,user_id,key,name) VALUES (1,1,'cursor-1','one'),(2,2,'cursor-2','two');
		INSERT INTO accounts(id,name,platform,type) VALUES (1,'fixture','openai','apikey')`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `INSERT INTO usage_logs(id,user_id,api_key_id,account_id,model,created_at)
		SELECT id,owner,owner,1,'fixture',$1::timestamptz + micros*interval '1 microsecond'
		FROM (VALUES (2,1,-1),(3,1,0),(4,1,0),(5,1,0),(6,1,1000000),(7,2,0),(8,1,-2)) v(id,owner,micros)`, base)
	require.NoError(t, err)
	q := UsageLogFilters{UserID: 1, EndTime: &end, SkipTotal: true}
	p := pagination.PaginationParams{Page: 1, PageSize: 2, SortBy: "created_at", SortOrder: "desc"}
	first, page, err := repo.ListWithFilters(ctx, p, q)
	require.NoError(t, err)
	require.Len(t, first, 2)
	require.EqualValues(t, 5, first[0].ID)
	require.EqualValues(t, 4, first[1].ID)
	require.EqualValues(t, 3, page.Total, "lower bound from the extra row")
	// Removing an earlier row or the anchor itself cannot skip the next row.
	_, err = db.ExecContext(ctx, "DELETE FROM usage_logs WHERE id IN (4,5)")
	require.NoError(t, err)
	p.Page = 2
	q.After, err = usagestats.ParseUsagePageAnchor(p, true, false, "4", first[1].CreatedAt.Format(time.RFC3339Nano))
	require.NoError(t, err)
	second, page, err := repo.ListWithFilters(ctx, p, q)
	require.NoError(t, err)
	require.Len(t, second, 2)
	require.EqualValues(t, 3, second[0].ID)
	require.EqualValues(t, 2, second[1].ID)
	require.EqualValues(t, 5, page.Total)
	p.Page = 3
	q.After = &usagestats.UsagePageAnchor{ID: second[1].ID, CreatedAt: second[1].CreatedAt}
	last, _, err := repo.ListWithFilters(ctx, p, q)
	require.NoError(t, err)
	require.Len(t, last, 1)
	require.EqualValues(t, 8, last[0].ID)

	// An arbitrary external cursor cannot widen the authenticated scope. ID
	// order is independent of time order and must keep its own seek predicate.
	p.Page, p.SortBy, p.SortOrder = 2, "id", "asc"
	q.After, err = usagestats.ParseUsagePageAnchor(p, true, false, "2", "")
	require.NoError(t, err)
	next, _, err := repo.ListWithFilters(ctx, p, q)
	require.NoError(t, err)
	require.Len(t, next, 2)
	require.EqualValues(t, 3, next[0].ID)
	require.EqualValues(t, 8, next[1].ID)
}
