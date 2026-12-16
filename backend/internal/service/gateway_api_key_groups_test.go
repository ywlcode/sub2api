//go:build unit

package service

import (
	"context"
	"errors"
	"testing"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/stretchr/testify/require"
)

func TestAPIKeyMultiGroupFailurePriority(t *testing.T) {
	const oldFlash = "deepseek-v4-1-flash-261017"
	const newFlash = "deepseek-v4-1-flash-261214"
	now := time.Now()
	reset := now.Add(time.Hour)
	limit := 10.0
	groups := map[int64]*Group{
		1: {ID: 1, Status: StatusActive, Hydrated: true, Platform: PlatformComposite, SubscriptionType: SubscriptionTypeSubscription, DailyLimitUSD: &limit},
		2: {ID: 2, Status: StatusActive, Hydrated: true, Platform: PlatformComposite},
		3: {ID: 3, Status: StatusActive, Hydrated: true, Platform: PlatformComposite},
	}
	subs := &SubscriptionService{now: func() time.Time { return now }, userSubRepo: multiGroupSubscriptionStub{subscriptions: map[int64]*UserSubscription{
		1: {UserID: 7, GroupID: 1, Status: SubscriptionStatusActive, ExpiresAt: reset, DailyUsageUSD: limit,
			DailyWindowStart: &now, WeeklyWindowStart: &now, MonthlyWindowStart: &now},
	}}}
	account := func(id int64, model string, blockedUntil *time.Time) Account {
		return Account{ID: id, Platform: PlatformDeepseek, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true,
			RateLimitResetAt: blockedUntil, AccountGroups: []AccountGroup{{GroupID: id}},
			Credentials: map[string]any{"model_mapping": map[string]any{model: model, "deepseek-flash": model}}}
	}
	updated := account(2, newFlash, nil)
	cooling := account(3, oldFlash, &reset)
	for _, tc := range []struct {
		name     string
		ids      []int64
		accounts []Account
		model    string
		status   int
		reason   string
	}{
		{"removed model after quota", []int64{1, 2}, []Account{updated}, oldFlash, 404, "model_not_found"},
		{"quota last", []int64{2, 1}, []Account{updated}, oldFlash, 404, "model_not_found"},
		{"all funded groups unsupported", []int64{2, 3}, []Account{updated, account(3, newFlash, nil)}, oldFlash, 404, "model_not_found"},
		{"supporting account cooling", []int64{1, 2, 3}, []Account{updated, cooling}, oldFlash, 503, "NO_AVAILABLE_API_KEY_GROUP"},
		{"temporary before quota", []int64{3, 2, 1}, []Account{updated, cooling}, oldFlash, 503, "NO_AVAILABLE_API_KEY_GROUP"},
		{"empty pool", []int64{1, 2}, nil, oldFlash, 503, "NO_AVAILABLE_API_KEY_GROUP"},
		{"unresolved platform", []int64{1, 2}, []Account{updated}, "unknown-alias", 503, "NO_AVAILABLE_API_KEY_GROUP"},
		{"only exhausted subscription", []int64{1, 4}, nil, oldFlash, 429, "DAILY_LIMIT_EXCEEDED"},
		{"working alias", []int64{1, 2}, []Account{updated}, "deepseek-flash", 200, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newGroupAwareMockRepo(tc.accounts)
			gateway := &GatewayService{accountRepo: repo, cfg: testConfig(), compositeResolver: NewCompositeRouteResolver(nil)}
			gateway.compositeResolver.SetModelOwnershipResolver(gateway.resolveCompositeModelOwnership)
			keys := &APIKeyService{groupRepo: multiGroupRepoStub{groups: groups}, groupRouter: gateway}
			key := &APIKey{UserID: 7, User: &User{ID: 7, Balance: 10}, GroupIDs: tc.ids, GroupID: &tc.ids[0], Group: groups[tc.ids[0]]}
			got, err := keys.SelectRequestGroup(context.Background(), key, []string{tc.model}, "token", subs, nil, true)
			require.Equal(t, tc.status, infraerrors.Code(err), "%v", err)
			require.Equal(t, tc.reason, infraerrors.Reason(err))
			if tc.status == 200 {
				require.NotNil(t, got)
				require.EqualValues(t, 2, *got.GroupID)
			} else {
				require.Nil(t, got)
			}
		})
	}
}

func TestAPIKeyMultiGroupDiagnosisOnlyAfterAllFallbacksFail(t *testing.T) {
	groups := map[int64]*Group{
		1: {ID: 1, Status: StatusActive, Hydrated: true, Platform: PlatformOpenAI},
		2: {ID: 2, Status: StatusActive, Hydrated: true, Platform: PlatformOpenAI},
	}
	repo := newGroupAwareMockRepo([]Account{{
		ID: 2, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true,
		AccountGroups: []AccountGroup{{GroupID: 2}},
	}})
	reads := 0
	repo.listPlatformFunc = func(context.Context, string) ([]Account, error) {
		reads++
		return nil, errors.New("catalog unavailable")
	}
	keys := &APIKeyService{groupRepo: multiGroupRepoStub{groups: groups}, groupRouter: &GatewayService{accountRepo: repo, cfg: testConfig()}}
	key := &APIKey{UserID: 7, User: &User{ID: 7, Balance: 10}, GroupIDs: []int64{1, 2}}
	got, err := keys.SelectRequestGroup(context.Background(), key, []string{"gpt-example"}, "token", nil, nil, true)
	require.NoError(t, err)
	require.EqualValues(t, 2, *got.GroupID)
	require.Zero(t, reads)
	repo.allAccounts = nil
	_, err = keys.SelectRequestGroup(context.Background(), key, []string{"gpt-example"}, "token", nil, nil, true)
	require.Equal(t, 503, infraerrors.Code(err))
	require.Equal(t, 1, reads, "incomplete diagnosis must rule out a model-not-found verdict")
}

func TestAPIKeyMultiGroupSelectionUsesChannelMappedAccountModel(t *testing.T) {
	const requestedModel = "gpt-6-sol"

	tests := []struct {
		name               string
		billingModelSource string
		restrictModels     bool
		pricedModel        string
		mappedModel        string
	}{
		{
			name:               "channel mapped pricing",
			billingModelSource: BillingModelSourceChannelMapped,
			restrictModels:     true,
			pricedModel:        "gpt-6.1-sol",
			mappedModel:        "gpt-6.1-sol",
		},
		{
			name:               "requested model pricing",
			billingModelSource: BillingModelSourceRequested,
			restrictModels:     true,
			pricedModel:        requestedModel,
			mappedModel:        "gpt-6.1-sol",
		},
		{
			name:               "upstream model pricing",
			billingModelSource: BillingModelSourceUpstream,
			restrictModels:     true,
			pricedModel:        "gpt-6.1-sol",
			mappedModel:        "gpt-6.1-sol",
		},
		{
			name:               "response model precheck",
			billingModelSource: BillingModelSourceResponse,
			restrictModels:     true,
			pricedModel:        "gpt-6.1-sol",
			mappedModel:        "gpt-6.1-sol",
		},
		{
			name:           "mapping without model restriction",
			restrictModels: false,
			mappedModel:    "gpt-6.1-sol",
		},
		{
			name:           "identity mapping keeps existing behavior",
			restrictModels: false,
			mappedModel:    requestedModel,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			primaryGroupID := int64(10)
			primaryGroup := &Group{ID: primaryGroupID, Status: StatusActive, Platform: PlatformOpenAI}
			fallbackGroup := &Group{ID: 20, Status: StatusActive, Platform: PlatformOpenAI}
			groups := map[int64]*Group{primaryGroupID: primaryGroup, fallbackGroup.ID: fallbackGroup}

			account := Account{
				ID: 100, Platform: PlatformOpenAI, Type: AccountTypeAPIKey,
				Status: StatusActive, Schedulable: true, Concurrency: 1,
				AccountGroups: []AccountGroup{{GroupID: primaryGroupID}},
				Credentials: map[string]any{
					"model_mapping": map[string]any{tt.mappedModel: tt.mappedModel},
				},
			}
			channel := Channel{
				ID: 1, Status: StatusActive, GroupIDs: []int64{primaryGroupID},
				RestrictModels: tt.restrictModels, BillingModelSource: tt.billingModelSource,
				ModelMapping: map[string]map[string]string{
					PlatformOpenAI: {requestedModel: tt.mappedModel},
				},
			}
			if tt.pricedModel != "" {
				channel.ModelPricing = []ChannelModelPricing{{
					Platform: PlatformOpenAI,
					Models:   []string{tt.pricedModel},
				}}
			}
			channelRepo := &mockChannelRepository{
				listAllFn: func(context.Context) ([]Channel, error) {
					return []Channel{channel}, nil
				},
				getGroupPlatformsFn: func(context.Context, []int64) (map[int64]string, error) {
					return map[int64]string{
						primaryGroupID:   PlatformOpenAI,
						fallbackGroup.ID: PlatformOpenAI,
					}, nil
				},
			}
			gateway := &GatewayService{
				accountRepo:    newGroupAwareMockRepo([]Account{account}),
				groupRepo:      multiGroupRepoStub{groups: groups},
				channelService: newTestChannelService(channelRepo),
				cfg:            testConfig(),
			}
			key := &APIKey{
				ID: 1, UserID: 7, GroupID: &primaryGroupID,
				GroupIDs: []int64{primaryGroupID, fallbackGroup.ID},
				Group:    primaryGroup, User: &User{ID: 7, Balance: 10},
			}
			keys := &APIKeyService{
				groupRepo:   multiGroupRepoStub{groups: groups},
				groupRouter: gateway,
			}

			selected, err := keys.SelectRequestGroup(context.Background(), key, []string{requestedModel}, "token", nil, nil, false)
			require.NoError(t, err)
			require.NotNil(t, selected)
			require.Equal(t, primaryGroupID, *selected.GroupID)

			// A cooldown must be diagnosed using the mapped model. The public
			// alias alone is absent from this account's explicit model list.
			fallbackGroup.Status = "inactive"
			reset := time.Now().Add(time.Hour)
			account.RateLimitResetAt = &reset
			gateway.accountRepo = newGroupAwareMockRepo([]Account{account})
			_, err = keys.SelectRequestGroup(context.Background(), key, []string{requestedModel}, "token", nil, nil, false)
			require.Equal(t, "NO_AVAILABLE_API_KEY_GROUP", infraerrors.Reason(err))

			// An unpriced, removed model may fail the channel check before
			// the scheduler, but still has a definitive account diagnosis.
			_, err = keys.SelectRequestGroup(context.Background(), key, []string{"gpt-removed"}, "token", nil, nil, false)
			require.ErrorIs(t, err, ErrAPIKeyGroupModelNotFound)
		})
	}
}
