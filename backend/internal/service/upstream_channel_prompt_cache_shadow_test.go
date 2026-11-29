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

func readPromptCachePolicy(ctx context.Context, svc *ChannelService, accountID int64) UpstreamChannelPromptCacheShadowAccount {
	p := UpstreamChannelPromptCacheShadowAccount{AccountID: accountID}
	p.ChannelID, p.Observe, p.Mode, p.Revision = svc.PromptCachePolicyForAccount(ctx, accountID)
	return p
}

func TestPromptCachePolicyForAccount(t *testing.T) {
	repo := &shadowChannelPolicyTestRepository{accounts: []UpstreamChannelPromptCacheShadowAccount{
		{AccountID: 1, ChannelID: 11, Observe: true, Mode: "upstream", Revision: 7},
		{AccountID: 2, ChannelID: 12, Mode: "max_cache", Revision: 8},
		{AccountID: 3, ChannelID: 13, Observe: true, Mode: "max_cache", Revision: 9},
		{AccountID: 4, ChannelID: 14, Mode: "upstream", Revision: 10},
		{AccountID: 5, ChannelID: 15}, // observation-only loader before billing modes
		{AccountID: 6, ChannelID: 16, Mode: "max_cache"},
		{AccountID: 7, ChannelID: 17, Mode: "unknown", Revision: 11},
		{AccountID: 8, ChannelID: 0, Mode: "max_cache", Revision: 12},
	}}
	ctx := t.Context()
	svc := NewChannelService(repo, nil, nil, nil, nil)
	require.True(t, svc.PromptCacheBillingSupported())
	svc.refreshPromptCacheShadowChannels(ctx)
	for _, want := range repo.accounts[:4] {
		require.Equal(t, want, readPromptCachePolicy(ctx, svc, want.AccountID))
		if want.Observe {
			require.Equal(t, want.ChannelID, svc.PromptCacheShadowChannelForAccount(ctx, want.AccountID))
		} else {
			require.Zero(t, svc.PromptCacheShadowChannelForAccount(ctx, want.AccountID))
		}
	}
	require.Equal(t, UpstreamChannelPromptCacheShadowAccount{AccountID: 5, ChannelID: 15, Observe: true, Mode: "upstream"}, readPromptCachePolicy(ctx, svc, 5))
	for _, id := range []int64{-1, 0, 6, 7, 8, 999} {
		require.Equal(t, UpstreamChannelPromptCacheShadowAccount{AccountID: id, Mode: "upstream"}, readPromptCachePolicy(ctx, svc, id))
	}
	svc.UseSiteReplica()
	for _, incapable := range []*ChannelService{nil, {}, svc} {
		require.False(t, incapable.PromptCacheBillingSupported())
		for _, id := range []int64{1, 2, 3} {
			require.Equal(t, UpstreamChannelPromptCacheShadowAccount{AccountID: id, Mode: "upstream"}, readPromptCachePolicy(ctx, incapable, id))
			require.Zero(t, incapable.PromptCacheShadowChannelForAccount(ctx, id))
		}
	}
	svc.InvalidatePromptCacheShadowPolicy()
	svc.refreshPromptCacheShadowChannels(ctx)
	require.Equal(t, UpstreamChannelPromptCacheShadowAccount{AccountID: 2, Mode: "upstream"}, readPromptCachePolicy(ctx, svc, 2))
	require.Equal(t, 1, repo.callCount(), "fresh lookups and replicas never query the database")
}

func TestPromptCachePolicyFrozenAcrossHTTPFailover(t *testing.T) {
	svc, account, c, events := shadowTestService(t)
	c.Set("api_key", &APIKey{ID: 7, UserID: 42})
	repo, ok := svc.channelService.repo.(*shadowChannelPolicyTestRepository)
	if !ok {
		t.Fatal("channel repository has unexpected type")
	}
	setAccounts := func(rows ...UpstreamChannelPromptCacheShadowAccount) {
		repo.set(rows, nil)
		svc.channelService.InvalidatePromptCacheShadowPolicy()
		svc.channelService.refreshPromptCacheShadowChannels(t.Context())
	}
	setAccounts(UpstreamChannelPromptCacheShadowAccount{AccountID: account.ID, ChannelID: 11, Mode: "max_cache", Revision: 4})
	first, original := svc.beginPromptCacheShadow(t.Context(), c, account)
	require.NotNil(t, original)
	retryAccount := *account
	retryAccount.ID = 99
	setAccounts(UpstreamChannelPromptCacheShadowAccount{AccountID: retryAccount.ID, ChannelID: 22, Mode: "max_cache", Revision: 7})

	nested, owner := svc.beginPromptCacheShadow(first, c, account)
	require.Nil(t, owner, "the existing attempt owns completion in a nested converter")
	require.Same(t, original, cacheBillingAttemptFromContext(nested))
	_, fresh := svc.beginPromptCacheShadow(t.Context(), c, account)
	require.Nil(t, fresh, "a new attempt for the unbound account no longer gets max")
	_, retry := svc.beginPromptCacheShadow(first, c, &retryAccount)
	require.NotNil(t, retry)
	retryResult := shadowTestResult()
	retry.finishForTest(t, retryResult, nil)
	require.NotNil(t, retryResult.CacheBilling)
	require.EqualValues(t, 22, retryResult.CacheBilling.ChannelID)
	require.EqualValues(t, 7, retryResult.CacheBilling.ChannelRevision)
	firstResult := shadowTestResult()
	original.finishForTest(t, firstResult, nil)
	require.NotNil(t, firstResult.CacheBilling)
	require.EqualValues(t, 11, firstResult.CacheBilling.ChannelID)
	require.EqualValues(t, 4, firstResult.CacheBilling.ChannelRevision)
	require.Empty(t, *events, "max billing alone must not emit observations")
}

func TestPromptCachePolicyFrozenPerWebSocketTurn(t *testing.T) {
	svc, account, c, events := shadowTestService(t)
	c.Set("api_key", &APIKey{ID: 7, UserID: 42})
	svc.cfg.Gateway.PromptCacheShadow.Enabled = false
	repo, ok := svc.channelService.repo.(*shadowChannelPolicyTestRepository)
	if !ok {
		t.Fatal("channel repository has unexpected type")
	}
	setPolicy := func(channelID, revision int64, mode string) {
		t.Helper()
		repo.set([]UpstreamChannelPromptCacheShadowAccount{{AccountID: account.ID, ChannelID: channelID, Revision: revision, Mode: mode}}, nil)
		svc.channelService.InvalidatePromptCacheShadowPolicy()
		svc.channelService.refreshPromptCacheShadowChannels(t.Context())
	}
	setPolicy(11, 4, "max_cache")
	hooks, cleanup := svc.wrapPromptCacheShadowHooks(c, account, nil)
	defer cleanup()
	first := hooks.CacheBillingContext(t.Context(), 1)
	require.NotNil(t, cacheBillingAttemptFromContext(first), "max requires computation even with logging disabled")
	setPolicy(11, 5, "upstream")
	require.Same(t, cacheBillingAttemptFromContext(first), cacheBillingAttemptFromContext(hooks.CacheBillingContext(t.Context(), 1)))
	result := shadowTestResult()
	attachCacheBilling(first, result)
	require.NotNil(t, result.CacheBilling)
	require.Equal(t, "max_cache", result.CacheBilling.Policy)
	require.EqualValues(t, 11, result.CacheBilling.ChannelID)
	require.EqualValues(t, 4, result.CacheBilling.ChannelRevision)
	hooks.AfterTurn(1, result, nil)

	second := hooks.CacheBillingContext(t.Context(), 2)
	require.Nil(t, cacheBillingAttemptFromContext(second), "the next turn observes the opt-out")
	setPolicy(22, 2, "max_cache")
	require.Nil(t, cacheBillingAttemptFromContext(hooks.CacheBillingContext(t.Context(), 2)), "rebinding cannot change an admitted turn")
	hooks.AfterTurn(2, shadowTestResult(), nil)
	third := hooks.CacheBillingContext(t.Context(), 3)
	next := shadowTestResult()
	attachCacheBilling(third, next)
	require.NotNil(t, next.CacheBilling)
	require.EqualValues(t, 22, next.CacheBilling.ChannelID)
	require.EqualValues(t, 2, next.CacheBilling.ChannelRevision)
	hooks.AfterTurn(3, next, nil)
	svc.promptCacheShadow.jobs.Wait()
	require.Empty(t, *events)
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
	results := make(chan UpstreamChannelPromptCacheShadowAccount, requests)
	for i := range requests {
		id := accountIDs[i%len(accountIDs)]
		go func() { results <- readPromptCachePolicy(ctx, svc, id) }()
	}
	synctest.Wait()
	require.Len(t, results, requests, "every gateway lookup must return before the query is released")
	for range requests {
		got := <-results
		require.Equal(t, UpstreamChannelPromptCacheShadowAccount{AccountID: got.AccountID, Mode: "upstream"}, got)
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
				repo := &shadowChannelPolicyTestRepository{accounts: []UpstreamChannelPromptCacheShadowAccount{{AccountID: 3, ChannelID: 11, Mode: "max_cache", Revision: 1}}, err: tc.err}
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
				require.Equal(t, UpstreamChannelPromptCacheShadowAccount{AccountID: 3, Mode: "upstream"}, readPromptCachePolicy(ctx, svc, 3), "the pre-edit query must not re-enable max billing")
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
	first := UpstreamChannelPromptCacheShadowAccount{AccountID: 3, ChannelID: 11, Mode: "max_cache", Revision: 4}
	repo := &shadowChannelPolicyTestRepository{accounts: []UpstreamChannelPromptCacheShadowAccount{first}}
	pubsub := &shadowPolicyTestPubSub{}
	a := NewChannelService(repo, nil, nil, nil, pubsub)
	b := NewChannelService(repo, nil, nil, nil, pubsub)
	ctx := t.Context()
	for _, svc := range []*ChannelService{a, b} {
		svc.refreshPromptCacheShadowChannels(ctx)
		require.Equal(t, first, readPromptCachePolicy(ctx, svc, 3))
	}
	frozen := readPromptCachePolicy(ctx, b, 3)
	edited := first
	edited.Observe, edited.Mode, edited.Revision = true, "upstream", 5
	repo.set([]UpstreamChannelPromptCacheShadowAccount{edited}, nil)
	a.InvalidatePromptCacheShadowPolicy()
	for _, svc := range []*ChannelService{a, b} {
		svc.refreshPromptCacheShadowChannels(ctx)
		require.Equal(t, edited, readPromptCachePolicy(ctx, svc, 3))
	}
	rebound := UpstreamChannelPromptCacheShadowAccount{AccountID: 4, ChannelID: 22, Mode: "max_cache", Revision: 2}
	repo.set([]UpstreamChannelPromptCacheShadowAccount{rebound}, nil)
	a.InvalidatePromptCacheShadowPolicy()
	for _, svc := range []*ChannelService{a, b} {
		svc.refreshPromptCacheShadowChannels(ctx)
		require.Equal(t, UpstreamChannelPromptCacheShadowAccount{AccountID: 3, Mode: "upstream"}, readPromptCachePolicy(ctx, svc, 3))
		require.Equal(t, rebound, readPromptCachePolicy(ctx, svc, 4))
	}
	require.Equal(t, first, frozen, "an attempt keeps its original channel, revision, observation and billing mode")
}
