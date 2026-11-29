package service

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type shadowChannelPolicyTestRepository struct {
	ChannelRepository
	mu       sync.Mutex
	accounts []UpstreamChannelPromptCacheShadowAccount
	err      error
	calls    int
	gate     <-chan struct{}
	load     func(context.Context, int) ([]UpstreamChannelPromptCacheShadowAccount, error)
}

func (r *shadowChannelPolicyTestRepository) ListPromptCacheShadowAccounts(ctx context.Context) ([]UpstreamChannelPromptCacheShadowAccount, error) {
	r.mu.Lock()
	r.calls++
	calls, load := r.calls, r.load
	accounts := append([]UpstreamChannelPromptCacheShadowAccount(nil), r.accounts...)
	err, gate := r.err, r.gate
	r.mu.Unlock()
	// Return the rows seen at query start, even if the driver unwinds late.
	if gate != nil {
		<-gate
	}
	if load != nil {
		return load(ctx, calls)
	}
	return accounts, err
}

func (r *shadowChannelPolicyTestRepository) set(accounts []UpstreamChannelPromptCacheShadowAccount, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.accounts, r.err = accounts, err
}

func (r *shadowChannelPolicyTestRepository) holdQueries(t *testing.T) func() {
	t.Helper()
	gate := make(chan struct{})
	r.mu.Lock()
	r.gate = gate
	r.mu.Unlock()
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	return release
}

func (r *shadowChannelPolicyTestRepository) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func TestPromptCacheShadowChannelSwitchAndFailover(t *testing.T) {
	svc, account, c, events := shadowTestService(t)
	repo, ok := svc.channelService.repo.(*shadowChannelPolicyTestRepository)
	require.True(t, ok)
	ctx, first := svc.beginPromptCacheShadow(context.Background(), c, account)
	require.NotNil(t, first)
	capturePromptCacheShadow(ctx, shadowTestBody(), "http")
	first.finishForTest(t, shadowTestResult(), nil)
	require.Len(t, *events, 1)
	require.Equal(t, int64(11), (*events)[0]["upstream_channel_id"])

	// Moving the retry account into a disabled channel (or removing its
	// binding) must not inherit the previous account's observer context.
	repo.set([]UpstreamChannelPromptCacheShadowAccount{{AccountID: 4, ChannelID: 11}}, nil)
	release := repo.holdQueries(t)
	svc.channelService.InvalidatePromptCacheShadowPolicy()
	var masked context.Context
	var disabled *promptCacheShadowAttempt
	returned := make(chan struct{})
	go func() {
		masked, disabled = svc.beginPromptCacheShadow(ctx, c, account)
		close(returned)
	}()
	awaitShadowSignal(t, returned)
	require.Nil(t, disabled)
	require.Nil(t, masked.Value(promptCacheShadowContextKey{}))
	release()
	svc.channelService.refreshPromptCacheShadowChannels(t.Context())
	require.Equal(t, int64(11), svc.channelService.PromptCacheShadowChannelForAccount(ctx, 4))
	capturePromptCacheShadow(masked, shadowTestBody(), "http")
	require.Len(t, *events, 1)

	// Enabling a new channel applies to new attempts without restarting.
	repo.set([]UpstreamChannelPromptCacheShadowAccount{{AccountID: account.ID, ChannelID: 22}}, nil)
	svc.channelService.InvalidatePromptCacheShadowPolicy()
	svc.channelService.refreshPromptCacheShadowChannels(t.Context())
	ctx, enabled := svc.beginPromptCacheShadow(masked, c, account)
	require.NotNil(t, enabled)
	capturePromptCacheShadow(ctx, shadowTestBody(), "http")
	r := shadowTestResult()
	before := *r
	enabled.finishForTest(t, r, nil)
	require.Equal(t, before, *r, "channel observation never changes usage or billing")
	require.Len(t, *events, 2)
	require.Equal(t, int64(22), (*events)[1]["upstream_channel_id"])
	require.Equal(t, "hit", (*events)[1]["decision"], "disabling does not erase still-valid history")

	svc.channelService = nil
	_, disabled = svc.beginPromptCacheShadow(context.Background(), c, account)
	require.Nil(t, disabled, "no ownership information must disable diagnostics only")
}

func TestPromptCacheShadowChannelSwitchDuringWebSocket(t *testing.T) {
	svc, account, c, events := shadowTestService(t)
	repo, ok := svc.channelService.repo.(*shadowChannelPolicyTestRepository)
	require.True(t, ok)
	requests, completed := 0, 0
	hooks, cleanup := svc.wrapPromptCacheShadowHooks(c, account, &OpenAIWSIngressHooks{
		ObserveUpstreamRequest: func(int, []byte, ...http.Header) { requests++ },
		AfterTurn:              func(int, *OpenAIForwardResult, error) { completed++ },
	})
	defer cleanup()
	hooks.ObserveUpstreamRequest(1, shadowTestBody())
	hooks.AfterTurn(1, shadowTestResult(), nil)
	svc.promptCacheShadow.jobs.Wait()
	require.Len(t, *events, 1)
	repo.set(nil, nil)
	svc.channelService.InvalidatePromptCacheShadowPolicy()
	hooks.ObserveUpstreamRequest(2, shadowTestBody())
	hooks.AfterTurn(2, shadowTestResult(), nil)
	svc.promptCacheShadow.jobs.Wait()
	require.Len(t, *events, 1, "existing socket must obey a newly disabled channel")
	repo.set([]UpstreamChannelPromptCacheShadowAccount{{AccountID: account.ID, ChannelID: 22}}, nil)
	svc.channelService.InvalidatePromptCacheShadowPolicy()
	svc.channelService.refreshPromptCacheShadowChannels(t.Context())
	hooks.ObserveUpstreamRequest(3, shadowTestBody())
	hooks.AfterTurn(3, shadowTestResult(), nil)
	svc.promptCacheShadow.jobs.Wait()
	require.Len(t, *events, 2)
	require.Equal(t, int64(22), (*events)[1]["upstream_channel_id"])
	require.Equal(t, 3, requests)
	require.Equal(t, 3, completed, "business callbacks must not depend on observation")
}

// Called inside a synctest bubble with the repository gate still closed.
func requireShadowPolicySkipsBeforeRelease(t *testing.T, svc *ChannelService, requests int, accountIDs ...int64) {
	t.Helper()
	ctx := t.Context()
	results := make(chan int64, requests)
	for i := range requests {
		id := accountIDs[i%len(accountIDs)]
		go func() { results <- svc.PromptCacheShadowChannelForAccount(ctx, id) }()
	}
	synctest.Wait()
	require.Len(t, results, requests, "every gateway lookup must return before the query is released")
	for range requests {
		require.Zero(t, <-results)
	}
}

func TestPromptCacheShadowChannelSnapshotSingleflightAndExpiry(t *testing.T) {
	for _, state := range []string{"cold", "expired", "invalidated"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				repo := &shadowChannelPolicyTestRepository{accounts: []UpstreamChannelPromptCacheShadowAccount{{AccountID: 3, ChannelID: 11}}}
				svc := NewChannelService(repo, nil, nil, nil, nil)
				ctx := t.Context()
				if state != "cold" {
					svc.refreshPromptCacheShadowChannels(ctx)
					require.Equal(t, int64(11), svc.PromptCacheShadowChannelForAccount(ctx, 3))
				}
				repo.set([]UpstreamChannelPromptCacheShadowAccount{{AccountID: 4, ChannelID: 22}}, nil)
				switch state {
				case "expired":
					time.Sleep(upstreamPromptCacheShadowPolicyTTL)
				case "invalidated":
					svc.InvalidatePromptCacheShadowPolicy()
				}
				before := repo.callCount()
				release := repo.holdQueries(t)
				requireShadowPolicySkipsBeforeRelease(t, svc, 200, 3, 4)
				require.Equal(t, before+1, repo.callCount())
				release()
				synctest.Wait()

				require.Zero(t, svc.PromptCacheShadowChannelForAccount(ctx, 3), "the removed account stays disabled")
				require.Equal(t, int64(22), svc.PromptCacheShadowChannelForAccount(ctx, 4))
				require.Equal(t, before+1, repo.callCount(), "fresh reads share the published snapshot")
			})
		})
	}
}

func TestPromptCacheShadowChannelCanceledLeaderDoesNotPoisonSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type policyContextKey struct{}
		var queryCtx context.Context
		repo := &shadowChannelPolicyTestRepository{load: func(ctx context.Context, _ int) ([]UpstreamChannelPromptCacheShadowAccount, error) {
			queryCtx = ctx
			return []UpstreamChannelPromptCacheShadowAccount{{AccountID: 3, ChannelID: 11}}, ctx.Err()
		}}
		svc := NewChannelService(repo, nil, nil, nil, nil)
		ctx, cancel := context.WithCancel(context.WithValue(t.Context(), policyContextKey{}, "preserved"))
		cancel()
		require.Zero(t, svc.PromptCacheShadowChannelForAccount(ctx, 3))
		synctest.Wait()
		require.NotNil(t, queryCtx)
		require.Equal(t, "preserved", queryCtx.Value(policyContextKey{}))
		deadline, ok := queryCtx.Deadline()
		require.True(t, ok)
		require.Equal(t, 250*time.Millisecond, time.Until(deadline))
		require.Equal(t, int64(11), svc.PromptCacheShadowChannelForAccount(t.Context(), 3))
		require.Equal(t, 1, repo.callCount())
	})
}

func TestPromptCacheShadowChannelPolicyFailureDoesNotObserveOrFlood(t *testing.T) {
	svc, account, c, events := shadowTestService(t)
	repo, ok := svc.channelService.repo.(*shadowChannelPolicyTestRepository)
	require.True(t, ok)
	accounts := []UpstreamChannelPromptCacheShadowAccount{{AccountID: account.ID, ChannelID: 11}}
	repo.set(accounts, errors.New("test database offline"))
	svc.channelService.InvalidatePromptCacheShadowPolicy()
	before := repo.callCount()
	svc.channelService.refreshPromptCacheShadowChannels(t.Context())
	for i := 0; i < 10; i++ {
		ctx, a := svc.beginPromptCacheShadow(context.Background(), c, account)
		require.Nil(t, a)
		capturePromptCacheShadow(ctx, shadowTestBody(), "http")
	}
	require.Equal(t, before+1, repo.callCount(), "failed queries discard partial rows and are negatively cached")
	require.Empty(t, *events)
	repo.set(accounts, nil)
	svc.channelService.InvalidatePromptCacheShadowPolicy()
	svc.channelService.refreshPromptCacheShadowChannels(t.Context())
	_, a := svc.beginPromptCacheShadow(context.Background(), c, account)
	require.NotNil(t, a)
	a.finishForTest(t, nil, context.Canceled)
}

func TestPromptCacheShadowChannelLateQueryIsNegativelyCachedUntilExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		repo := &shadowChannelPolicyTestRepository{accounts: []UpstreamChannelPromptCacheShadowAccount{{AccountID: 3, ChannelID: 11}}}
		svc := NewChannelService(repo, nil, nil, nil, nil)
		release := repo.holdQueries(t)
		requireShadowPolicySkipsBeforeRelease(t, svc, 1, 3)
		time.Sleep(250 * time.Millisecond)
		requireShadowPolicySkipsBeforeRelease(t, svc, 20, 3)
		require.Equal(t, 1, repo.callCount(), "the overdue query still owns the single refresh slot")
		release()
		synctest.Wait()

		ctx := t.Context()
		require.Zero(t, svc.PromptCacheShadowChannelForAccount(ctx, 3), "rows returned after the deadline must be discarded")
		synctest.Wait()
		require.Equal(t, 1, repo.callCount())
		time.Sleep(upstreamPromptCacheShadowPolicyTTL)
		require.Zero(t, svc.PromptCacheShadowChannelForAccount(ctx, 3))
		synctest.Wait()
		require.Equal(t, int64(11), svc.PromptCacheShadowChannelForAccount(ctx, 3))
		require.Equal(t, 2, repo.callCount())
	})
}

func TestPromptCacheShadowChannelInvalidationCannotPublishOldEnable(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{{"old enable", nil}, {"old error", errors.New("obsolete failure")}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				repo := &shadowChannelPolicyTestRepository{accounts: []UpstreamChannelPromptCacheShadowAccount{{AccountID: 3, ChannelID: 11}}, err: tc.err}
				svc := NewChannelService(repo, nil, nil, nil, nil)
				release := repo.holdQueries(t)
				requireShadowPolicySkipsBeforeRelease(t, svc, 1, 3)
				require.Equal(t, 1, repo.callCount())
				repo.set([]UpstreamChannelPromptCacheShadowAccount{{AccountID: 4, ChannelID: 22}}, nil)
				for range 4 {
					svc.InvalidatePromptCacheShadowPolicy()
					requireShadowPolicySkipsBeforeRelease(t, svc, 10, 3, 4)
				}
				require.Equal(t, 1, repo.callCount(), "invalidations must not fork a second refresh")
				release()
				synctest.Wait()

				ctx := t.Context()
				require.Zero(t, svc.PromptCacheShadowChannelForAccount(ctx, 3), "the pre-edit query must not re-enable the account")
				synctest.Wait()
				require.Zero(t, svc.PromptCacheShadowChannelForAccount(ctx, 3))
				require.Equal(t, int64(22), svc.PromptCacheShadowChannelForAccount(ctx, 4), "an obsolete failure must not suppress the new policy")
				require.Equal(t, 2, repo.callCount())
			})
		})
	}
}

type shadowPolicyTestPubSub struct{ callbacks []func() }

func (p *shadowPolicyTestPubSub) NotifyUpdate(context.Context) error {
	for _, f := range p.callbacks {
		f()
	}
	return nil
}

func (p *shadowPolicyTestPubSub) SubscribeUpdates(_ context.Context, f func()) {
	p.callbacks = append(p.callbacks, f)
}

func TestPromptCacheShadowChannelInvalidationAcrossInstances(t *testing.T) {
	repo := &shadowChannelPolicyTestRepository{accounts: []UpstreamChannelPromptCacheShadowAccount{{AccountID: 3, ChannelID: 11}}}
	pubsub := &shadowPolicyTestPubSub{}
	a := NewChannelService(repo, nil, nil, nil, pubsub)
	b := NewChannelService(repo, nil, nil, nil, pubsub)
	ctx := t.Context()
	for _, svc := range []*ChannelService{a, b} {
		svc.refreshPromptCacheShadowChannels(ctx)
		require.Equal(t, int64(11), svc.PromptCacheShadowChannelForAccount(ctx, 3))
	}
	repo.set([]UpstreamChannelPromptCacheShadowAccount{{AccountID: 4, ChannelID: 22}}, nil)
	a.InvalidatePromptCacheShadowPolicy()
	for _, svc := range []*ChannelService{a, b} {
		require.Zero(t, svc.PromptCacheShadowChannelForAccount(ctx, 3))
		svc.refreshPromptCacheShadowChannels(ctx)
		require.Equal(t, int64(22), svc.PromptCacheShadowChannelForAccount(ctx, 4))
	}
}
