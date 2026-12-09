//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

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
		})
	}
}
