package repository

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/Wei-Shaw/sub2api/internal/site"
	"github.com/stretchr/testify/require"
)

func TestSiteAccountTransportCooldownPreserved(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, override := range []string{"", "https://domestic.example"} {
			raw, err := json.Marshal(map[string]any{
				"id": 42, "type": "apikey", "platform": "deepseek", "proxy_id": 7,
				"extra": map[string]any{service.AccountExtraSecondaryEnabled: true, service.AccountExtraRequestGzipEnabled: true, service.AccountExtraRequestGzipOnly: true},
				"credentials": map[string]any{
					"api_key": "test-key", "base_url": "https://primary-relay.example",
					service.UpstreamTransportCooldownCredentialKey: service.UpstreamTransportCooldownConfig{Enabled: enabled, DurationMinutes: 7},
				},
			})
			require.NoError(t, err)
			row, err := redactSiteRow("accounts", raw, site.Peer{BaseURLs: map[int64]string{42: override}})
			require.NoError(t, err)
			var account service.Account
			require.NoError(t, json.Unmarshal(row, &account))
			require.Nil(t, account.ProxyID)
			require.True(t, account.RequestGzipEnabled())
			require.Equal(t, true, account.Extra[service.AccountExtraRequestGzipOnly])
			require.Equal(t, "test-key", account.Credentials["api_key"])
			if override != "" {
				require.Equal(t, override, account.Credentials["base_url"])
			}
			want := time.Duration(0)
			if enabled {
				want = 7 * time.Minute
			}
			require.Equal(t, want, account.UpstreamTransportCooldown(), "secondary must apply the configured policy after the JSON round trip")
		}
	}
}

func TestSecondaryOnlyGrantPreservesReplicaPayloadAndBlocksCachedPrimary(t *testing.T) {
	for _, schema := range []string{siteConfigSchema, "542dbdcb821dfac5a0f906e5fd384c30038caf09c9011731b5461e1830e88ee8"} {
		for _, schedulable := range []bool{true, false} {
			account := service.Account{ID: 42, Type: service.AccountTypeAPIKey, Status: service.StatusActive, Schedulable: schedulable, Extra: map[string]any{
				service.AccountExtraSecondaryEnabled: true, service.AccountExtraPrimaryDisabled: true, service.AccountExtraRequestGzipEnabled: false,
			}}
			metadata := buildSchedulerMetadataAccount(account)
			require.True(t, metadata.PrimarySchedulingDisabled())
			require.False(t, metadata.IsSchedulable())
			input, err := json.Marshal(map[string]any{"id": 42, "type": "apikey", "platform": "deepseek", "status": "active", "schedulable": schedulable, "extra": account.Extra, "credentials": map[string]any{"base_url": "https://official.example"}})
			require.NoError(t, err)
			raw, err := redactSiteRow("accounts", input, site.Peer{ConfigSchema: schema})
			require.NoError(t, err)
			var replica service.Account
			require.NoError(t, json.Unmarshal(raw, &replica))
			require.NotContains(t, replica.Extra, service.AccountExtraPrimaryDisabled)
			require.True(t, replica.SecondaryEnabled())
			require.Equal(t, schedulable, replica.IsSchedulable())
			require.False(t, replica.RequestGzipEnabled())
			require.Equal(t, "https://official.example", replica.GetBaseURL())
		}
	}
}
