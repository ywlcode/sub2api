//go:build unit

package service

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestAstraPassthroughDiscoveryBoundaries(t *testing.T) {
	var calls atomic.Int32
	svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(req *http.Request, _ string, id int64, _ int) (*http.Response, error) {
		calls.Add(1)
		if req.URL.Path != "/v1/models" || id != 42 {
			return nil, fmt.Errorf("unexpected catalog lookup")
		}
		return ordinaryModelsUpstreamResponse(`{"data":[{"id":"gpt-6.3-astra"},{"id":"vendor/future"},{"id":"other"},{"id":"not-priced"},{"id":"gpt-6.2-sol"}]}`), nil
	}})
	svc.billingService = NewBillingService(&config.Config{}, nil)
	a := newCodexModelsAPIKeyTestAccount("https://provider.example/v1")
	a.ID = 42
	a.Status = StatusActive
	a.Schedulable = true
	a.Extra = map[string]any{"openai_passthrough": true}
	a.Credentials["model_mapping"] = map[string]any{"stale": "gpt-5.5"}
	fixed := *newCodexModelsAPIKeyTestAccount("https://fixed.example/v1")
	fixed.ID = 43
	fixed.Credentials["model_mapping"] = map[string]any{"alias": "gpt-6.3-astra"}
	fixed.Status = StatusActive
	fixed.Schedulable = true
	repo := codexModelsVisibilityAccountRepo{byGroup: map[int64][]Account{1: {*a, fixed}, 2: {*a}}}
	svc.accountRepo = repo
	v := 0.1
	g := &Group{ID: 1, Platform: PlatformOpenAI, ModelAllowlist: GroupModelAllowlist{Enabled: true, Models: []string{"alias", "gpt-6.3-astra", "vendor/*", "not-priced"}}, ModelPricing: []ChannelModelPricing{{Models: []string{"vendor/future", "other"}, InputPrice: &v, OutputPrice: &v}}}
	ids, live, err := svc.DiscoverOpenAIModels(t.Context(), g)
	require.NoError(t, err)
	require.True(t, live)
	require.ElementsMatch(t, []string{"alias", "gpt-6.3-astra", "vendor/future"}, ids)
	manifest, ok, err := svc.BuildGroupConfiguredCodexModelsManifest(t.Context(), g, "")
	require.NoError(t, err)
	require.True(t, ok)
	require.ElementsMatch(t, ids, codexManifestModelSlugs(t, manifest.Body))
	require.EqualValues(t, 1, calls.Load())
	channels := &ChannelService{}
	ch := Channel{ID: 45, RestrictModels: true, Status: StatusActive, GroupIDs: []int64{2}, ModelPricing: []ChannelModelPricing{{Platform: PlatformOpenAI, Models: []string{"gpt-6.2-sol"}, InputPrice: &v}}}
	channels.cache.Store(populateChannelCache([]Channel{ch}, map[int64]string{2: PlatformOpenAI}))
	svc.channelService = channels
	ids, live, err = svc.DiscoverOpenAIModels(t.Context(), &Group{ID: 2, Platform: PlatformOpenAI})
	require.NoError(t, err)
	require.True(t, live)
	require.Equal(t, []string{"gpt-6.2-sol"}, ids)
	require.EqualValues(t, 1, calls.Load())
	for _, group := range []*Group{{ID: 1, Platform: PlatformComposite}, {ID: 1, Platform: PlatformDeepseek}} {
		_, live, err = svc.DiscoverOpenAIModels(t.Context(), group)
		require.NoError(t, err)
		require.False(t, live)
	}
	_, live, err = svc.DiscoverOpenAIModels(WithSiteCatalogExport(t.Context()), g)
	require.NoError(t, err)
	require.False(t, live)
	require.EqualValues(t, 1, calls.Load())
}

func TestAstraDiscoveryEmptyAndAccountFilter(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       []string
	}{{"empty", `{"data":[]}`, []string{}}, {"filtered", `{"data":[{"id":"gpt-6.3-astra"},{"id":"gpt-6.2-sol"}]}`, []string{"gpt-6.3-astra"}}, {"broken", `{"data":null}`, []string{"gpt-6.3-astra"}}} {
		t.Run(tc.name, func(t *testing.T) {
			a := newCodexModelsAPIKeyTestAccount("https://example.invalid/v1")
			a.Schedulable = true
			a.Status = StatusActive
			a.Extra = map[string]any{"openai_passthrough": true, "openai_passthrough_model_filter": true}
			a.Credentials["model_mapping"] = map[string]any{"gpt-6.3-astra": "gpt-6.3-astra"}
			require.True(t, a.IsOpenAIPassthroughModelFilterEnabled())
			svc := newCodexModelsAPIKeyTestService(&codexModelsHTTPUpstreamStub{do: func(*http.Request, string, int64, int) (*http.Response, error) {
				return ordinaryModelsUpstreamResponse(tc.body), nil
			}})
			svc.billingService = NewBillingService(&config.Config{}, nil)
			svc.accountRepo = codexModelsVisibilityAccountRepo{byGroup: map[int64][]Account{4: {*a}}}
			ids, ok, err := svc.DiscoverOpenAIModels(t.Context(), &Group{ID: 4, Platform: PlatformOpenAI})
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, tc.want, ids)
		})
	}
}

func TestAstraDiscoveryNativeManifestPricingAndMetadata(t *testing.T) {
	svc := &OpenAIGatewayService{billingService: NewBillingService(&config.Config{}, nil)}
	account := newCodexModelsAPIKeyTestAccount("https://example.invalid/v1")
	account.Extra = map[string]any{"openai_passthrough": true}
	group := &Group{ID: 5, Platform: PlatformOpenAI}
	source := []byte(`{"provider_version":17,"models":[{"slug":"gpt-6.3-astra","provider_setting":true},{"slug":"not-priced"}]}`)
	manifest := &OpenAIModelsResponse{Body: source, ETag: "unfiltered"}
	require.NoError(t, svc.FilterLiveCodexManifest(t.Context(), group, account, manifest))
	require.JSONEq(t, `{"provider_version":17,"models":[{"slug":"gpt-6.3-astra","provider_setting":true}]}`, string(manifest.Body))
	require.Equal(t, CodexModelsManifestETag(manifest.Body), manifest.ETag)
	group.CodexModelsManifestConfig.Enabled = true
	pinned := &OpenAIModelsResponse{Body: source, ETag: "unfiltered"}
	require.NoError(t, svc.FilterLiveCodexManifest(t.Context(), group, account, pinned))
	require.Contains(t, string(pinned.Body), "not-priced")
	require.Equal(t, "unfiltered", pinned.ETag)
}
