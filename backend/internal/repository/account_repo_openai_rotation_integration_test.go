//go:build integration

package repository

import (
	"context"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestOpenAIOAuthRotationConditionalPersistence(t *testing.T) {
	for _, scenario := range []string{"primary", "reauthorized", "proxy_changed", "shadow"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			tx := testEntTx(t)
			client := tx.Client()
			account := mustCreateAccount(t, client, &service.Account{
				Name: "openai-rotation-" + scenario, Platform: service.PlatformOpenAI,
				Type: service.AccountTypeOAuth, Status: service.StatusActive,
				Credentials: map[string]any{"refresh_token": "attempted", "_token_version": int64(1)},
			})
			if scenario == "shadow" {
				account = mustCreateAccount(t, client, &service.Account{
					Name: "openai-rotation-shadow-child", Platform: service.PlatformOpenAI,
					Type: service.AccountTypeOAuth, ParentAccountID: &account.ID, QuotaDimension: "spark",
					Credentials: account.Credentials,
				})
			}
			cache := &schedulerCacheRecorder{}
			repo := newAccountRepositoryWithSQL(client, tx, cache)
			observed, err := repo.GetByID(ctx, account.ID)
			require.NoError(t, err)
			wantToken := "attempted"
			switch scenario {
			case "primary":
				wantToken = "rotated"
			case "reauthorized":
				wantToken = "reauthorized"
				err = client.Account.UpdateOneID(account.ID).SetCredentials(map[string]any{"refresh_token": wantToken}).Exec(ctx)
				require.NoError(t, err)
			case "proxy_changed":
				proxy := mustCreateProxy(t, client, &service.Proxy{Name: "openai-rotation-new-proxy"})
				require.NoError(t, client.Account.UpdateOneID(account.ID).SetProxyID(proxy.ID).Exec(ctx))
			}
			_, err = tx.ExecContext(ctx, "TRUNCATE scheduler_outbox")
			require.NoError(t, err)

			applied, err := repo.UpdateOpenAIOAuthCredentialsIfUnchanged(ctx, account.ID,
				observed.Credentials, observed.ProxyID,
				map[string]any{"refresh_token": "rotated", "_token_version": int64(2)})

			require.NoError(t, err)
			require.Equal(t, scenario == "primary", applied)
			stored, err := client.Account.Get(ctx, account.ID)
			require.NoError(t, err)
			require.Equal(t, wantToken, stored.Credentials["refresh_token"])
			wantEvents := 0
			if applied {
				wantEvents = 1
				require.Len(t, cache.setAccounts, 1)
				require.Equal(t, "rotated", cache.setAccounts[0].GetCredential("refresh_token"))
			} else {
				require.Empty(t, cache.setAccounts)
			}
			var eventCount int
			require.NoError(t, scanSingleRow(ctx, tx,
				"SELECT COUNT(*) FROM scheduler_outbox WHERE event_type = $1 AND account_id = $2",
				[]any{service.SchedulerOutboxEventAccountChanged, account.ID}, &eventCount))
			require.Equal(t, wantEvents, eventCount)
		})
	}
}
