package service

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPromptCacheClientPolicyProducts(t *testing.T) {
	black := DefaultPromptCacheClientPolicy()
	white := DefaultPromptCacheClientPolicy()
	white.Mode = "whitelist"
	all := &PromptCacheClientPolicy{Mode: "all"}
	for _, tc := range []struct {
		ua, client string
		excluded   bool
	}{
		{"ZCode/4.0.0", "zcode", true},
		{"zCOde/5.1-beta (Windows NT 10.0)", "zcode", true},
		{"claude-cli/2.1.341 (external, cli)", "claude_code", true},
		{"Claude-Code/1", "claude_code", true},
		{"@anthropic-ai/claude-code/2", "claude_code", true},
		{"Go-http-client/2.0", "go_http_client", true},
		{"python-httpx/0.28", "python_httpx", true},
		{"python-httpx/0.28 HAPI/1", "hapi", true},
		{"ZCode/5 Go-http-client/2.0", "zcode", true},
		{"ZCode/5 (codex-tui; 0.163)", "zcode", true},
		{"HAPI/1 codex_vscode/0.163", "hapi", false},
		{"python-httpx/0.28 codex_vscode/0.163", "codex", true},
		{"codex_cli_rs/0.140.0", "codex", false},
		{"Codex Desktop/1.1", "codex", false},
		{"codex_chatgpt_desktop/1", "codex", false},
		{"codex_app/2", "codex", false},
		{"codex-tui/0.163.0", "codex", false},
		{"custom/0.163.0 (Linux; x86_64) xterm (codex-tui; 0.163.0)", "codex", false},
		{"Codex_VSCode/0.141", "codex", false},
		{"codex_vscode_copilot/0.141", "codex", false},
		{"codex_exec/0.141", "codex", false},
		{"@openai/codex/0.142", "codex", false},
		{"pi-coding-agent/0.57", "pi", false},
		{"orca_desktop/2", "orca", false},
		{"CLIProxyAPI/6", "cpa", false},
		{"cpa/1", "cpa", false},
		{"notcodex/1 xZCode/4 api/2", "", false},
		{"", "", false},
	} {
		t.Run(tc.ua, func(t *testing.T) {
			require.Equal(t, tc.client, UsageClientFromUserAgent(tc.ua))
			require.Equal(t, !tc.excluded, black.allowsMax(tc.ua))
			require.Equal(t, tc.client == "codex", white.allowsMax(tc.ua))
			require.True(t, all.allowsMax(tc.ua))
		})
	}
}

func TestPromptCacheClientPolicyNormalization(t *testing.T) {
	p := &PromptCacheClientPolicy{Mode: "whitelist"}
	require.NoError(t, p.Normalize())
	require.Equal(t, []string{"codex"}, p.Whitelist)
	require.Equal(t, DefaultPromptCacheClientPolicy().Blacklist, p.Blacklist)
	p.Whitelist = []string{" Pi ", "PI/", "codex_vscode", "@team/custom", "My-Tool/"}
	p.Blacklist = []string{}
	require.NoError(t, p.Normalize())
	require.Equal(t, []string{"Pi", "codex_vscode", "@team/custom", "My-Tool/"}, p.Whitelist)
	for _, ua := range []string{"pi/1", "codex_vscode/2", "@team/custom/3", "My-tool/4.2"} {
		require.True(t, p.allowsMax(ua), ua)
	}
	for _, ua := range []string{"HAPI/1", "codex-tui/2", "codex_vscode_copilot/2", "my-toolkit/1", ""} {
		require.False(t, p.allowsMax(ua), ua)
	}
	p.Whitelist = []string{}
	require.NoError(t, p.Normalize())
	require.False(t, p.allowsMax("codex/1"))
	p.Mode = "blacklist"
	require.True(t, p.allowsMax("ZCode/4"))
	for _, invalid := range [][]string{{""}, {"*"}, {"ZCode/4.0.0"}, {"two products"}, {strings.Repeat("a", 81)}, make([]string, 65)} {
		p.Blacklist = invalid
		require.ErrorIs(t, p.Normalize(), ErrUpstreamChannelValidation)
	}
}

func TestPromptCacheClientPolicyPerWebSocketTurn(t *testing.T) {
	svc, account, c, _ := shadowTestService(t)
	c.Set("api_key", &APIKey{ID: 7, UserID: 42})
	c.Request.Header.Set("User-Agent", "ZCode/5")
	repo, ok := svc.channelService.repo.(*shadowChannelPolicyTestRepository)
	require.True(t, ok)
	setMode := func(mode string, revision int64) {
		policy := DefaultPromptCacheClientPolicy()
		policy.Mode = mode
		repo.set([]UpstreamChannelPromptCacheShadowAccount{{
			AccountID: account.ID, ChannelID: 12, Mode: PromptCacheBillingModeMaxCache,
			Revision: revision, ClientPolicy: policy,
		}}, nil)
		svc.channelService.InvalidatePromptCacheShadowPolicy()
		svc.channelService.refreshPromptCacheShadowChannels(t.Context())
	}
	setMode("all", 1)
	hooks, cleanup := svc.wrapPromptCacheShadowHooks(c, account, nil)
	defer cleanup()
	first := cacheBillingAttemptFromContext(hooks.CacheBillingContext(t.Context(), 1))
	require.NotNil(t, first)
	setMode("blacklist", 2)
	require.Same(t, first, cacheBillingAttemptFromContext(hooks.CacheBillingContext(t.Context(), 1)))
	hooks.AfterTurn(1, shadowTestResult(), nil)
	require.Nil(t, cacheBillingAttemptFromContext(hooks.CacheBillingContext(t.Context(), 2)))
	setMode("all", 3)
	require.Nil(t, cacheBillingAttemptFromContext(hooks.CacheBillingContext(t.Context(), 2)))
	hooks.AfterTurn(2, shadowTestResult(), nil)
	third := cacheBillingAttemptFromContext(hooks.CacheBillingContext(t.Context(), 3))
	require.NotNil(t, third)
	require.EqualValues(t, 3, third.billing.revision)
	hooks.AfterTurn(3, shadowTestResult(), nil)
}

func TestPromptCacheExcludedClientStillObserves(t *testing.T) {
	svc, account, c, events := shadowTestService(t)
	c.Set("api_key", &APIKey{ID: 7, UserID: 42})
	c.Request.Header.Set("User-Agent", "ZCode/4.1")
	repo, ok := svc.channelService.repo.(*shadowChannelPolicyTestRepository)
	require.True(t, ok)
	repo.set([]UpstreamChannelPromptCacheShadowAccount{{
		AccountID: account.ID, ChannelID: 11, Mode: PromptCacheBillingModeMaxCache,
		Observe: true, Revision: 1, ClientPolicy: DefaultPromptCacheClientPolicy(),
	}}, nil)
	svc.channelService.InvalidatePromptCacheShadowPolicy()
	svc.channelService.refreshPromptCacheShadowChannels(t.Context())
	ctx, attempt := svc.beginPromptCacheShadow(t.Context(), c, account)
	require.NotNil(t, attempt)
	require.False(t, attempt.scope.BillingLookupEnabled)
	require.Nil(t, cacheBillingAttemptFromContext(ctx))
	capturePromptCacheShadow(ctx, shadowTestBody(), "http")
	result := shadowTestResult()
	attempt.finishForTest(t, result, nil)
	require.Nil(t, result.CacheBilling)
	require.Len(t, *events, 1)
}
