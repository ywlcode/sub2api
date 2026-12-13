package repository

import (
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestRegularSlotsRenewOnlyExistingOwnership(t *testing.T) {
	c, server := platformTestCache(t)
	ctx := t.Context()
	now := time.Unix(1800000000, 0)
	server.SetTime(now)
	ok, err := c.AcquireUserPlatformSlot(ctx, 1, "openai", 1, 1, "owner")
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = c.AcquireAccountSlot(ctx, 2, 1, "account")
	require.NoError(t, err)
	require.True(t, ok)
	advance := func(d time.Duration) { server.FastForward(d); now = now.Add(d); server.SetTime(now) }
	advance(10 * time.Minute)
	for _, v := range []struct {
		account, user int64
		platform, id  string
	}{{0, 1, "openai", "owner"}, {2, 0, "", "account"}} {
		ok, err = c.RefreshRegularSlot(ctx, v.account, v.user, v.platform, v.id)
		require.NoError(t, err)
		require.True(t, ok)
	}
	advance(6 * time.Minute)
	ok, err = c.AcquireUserPlatformSlot(ctx, 1, "openai", 2, 1, "next")
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = c.AcquireUserPlatformSlot(ctx, 1, "deepseek", 1, 2, "other")
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = c.AcquireAccountSlot(ctx, 2, 1, "next")
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, c.ReleaseAccountSlot(ctx, 2, "account"))
	ok, err = c.RefreshRegularSlot(ctx, 2, 0, "", "account")
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, c.rdb.Del(ctx, userPlatformSlotKey(1, "openai")).Err())
	ok, err = c.RefreshRegularSlot(ctx, 0, 1, "openai", "owner")
	require.NoError(t, err)
	require.False(t, ok)
	advance(10 * time.Minute)
	n, err := c.GetUserConcurrency(ctx, 1)
	require.NoError(t, err)
	require.Zero(t, n)
	ok, err = c.AcquireUserPlatformSlot(ctx, 1, "openai", 1, 1, "new")
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = c.RefreshRegularSlot(ctx, 0, 1, "openai", "owner")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestRegularSlotsSurviveRunningRequest(t *testing.T) {
	c, server := platformTestCache(t)
	c.slotTTLSeconds = 3
	now := time.Unix(1800000000, 0)
	server.SetTime(now)
	svc := service.NewConcurrencyService(c)
	ctx := service.WithUserConcurrencyPolicy(t.Context(), &service.APIKey{Group: &service.Group{Platform: service.PlatformOpenAI}, User: &service.User{ID: 11, Concurrency: 2, PlatformConcurrencyLimits: map[string]int{service.PlatformOpenAI: 1}}}, nil)
	u, err := svc.AcquireUserSlot(ctx, 11, 2)
	require.NoError(t, err)
	require.True(t, u.Acquired)
	defer u.ReleaseFunc()
	a, err := svc.AcquireAccountSlot(ctx, 22, 1)
	require.NoError(t, err)
	require.True(t, a.Acquired)
	defer a.ReleaseFunc()
	server.FastForward(2 * time.Second)
	server.SetTime(now.Add(2 * time.Second))
	require.Eventually(t, func() bool {
		return c.rdb.ZScore(ctx, userPlatformSlotKey(11, "openai"), u.RequestID).Val() == float64(now.Unix()+2) && c.rdb.ZScore(ctx, accountSlotKey(22), a.RequestID).Val() == float64(now.Unix()+2)
	}, 2500*time.Millisecond, 20*time.Millisecond)
	server.FastForward(2 * time.Second)
	server.SetTime(now.Add(4 * time.Second))
	x, err := svc.AcquireUserSlot(ctx, 11, 2)
	require.NoError(t, err)
	require.False(t, x.Acquired)
	y, err := svc.AcquireAccountSlot(ctx, 22, 1)
	require.NoError(t, err)
	require.False(t, y.Acquired)
	u.ReleaseFunc()
	a.ReleaseFunc()
	require.Zero(t, c.rdb.ZCard(ctx, userSlotKey(11)).Val())
	require.Zero(t, c.rdb.ZCard(ctx, accountSlotKey(22)).Val())
}
