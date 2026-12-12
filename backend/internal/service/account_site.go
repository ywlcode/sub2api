package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const (
	AccountExtraSecondaryEnabled = "site_secondary_enabled"
	AccountExtraPrimaryDisabled  = "site_primary_disabled"
)

// PrimarySchedulingDisabled is local to the primary. The secondary receives
// an account with the existing grant and without this flag.
func (a *Account) PrimarySchedulingDisabled() bool {
	if a == nil {
		return false
	}
	disabled, _ := a.Extra[AccountExtraPrimaryDisabled].(bool)
	return disabled
}

func hasSiteAccountPlacement(extra map[string]any) bool {
	_, hasSecondary := extra[AccountExtraSecondaryEnabled]
	_, hasPrimary := extra[AccountExtraPrimaryDisabled]
	return hasSecondary || hasPrimary
}

// Partial edits are patches, so validate their effective placement rather than
// requiring a caller to repeat a grant that is already present.
func validateSiteAccountPlacementPatch(account *Account, patch map[string]any) error {
	extra := make(map[string]any, 2)
	for _, key := range []string{AccountExtraSecondaryEnabled, AccountExtraPrimaryDisabled} {
		if value, ok := patch[key]; ok {
			extra[key] = value
		} else if value, ok := account.Extra[key]; ok {
			extra[key] = value
		}
	}
	return ValidateSecondaryAccountExtra(account.Type, account.IsShadow(), extra)
}

// SecondaryEnabled grants the secondary access to the account and credentials.
func (a *Account) SecondaryEnabled() bool {
	if a == nil || a.Type != AccountTypeAPIKey || a.ParentAccountID != nil {
		return false
	}
	enabled, _ := a.Extra[AccountExtraSecondaryEnabled].(bool)
	return enabled
}

func ValidateSecondaryAccountExtra(accountType string, shadow bool, extra map[string]any) error {
	value, present := extra[AccountExtraSecondaryEnabled]
	enabled, ok := value.(bool)
	if present && !ok {
		return infraerrors.BadRequest("INVALID_SITE_SECONDARY_ENABLED", "site_secondary_enabled must be a boolean")
	}
	primaryValue, primaryPresent := extra[AccountExtraPrimaryDisabled]
	primaryDisabled, ok := primaryValue.(bool)
	if primaryPresent && !ok {
		return infraerrors.BadRequest("INVALID_SITE_PRIMARY_DISABLED", "site_primary_disabled must be a boolean")
	}
	if enabled && (accountType != AccountTypeAPIKey || shadow) {
		return infraerrors.BadRequest("INVALID_SITE_SECONDARY_ACCOUNT", "secondary processing requires an account with its own API key")
	}
	if primaryDisabled && !enabled {
		return infraerrors.BadRequest("INVALID_SITE_ACCOUNT_PLACEMENT", "secondary-only processing requires secondary authorization")
	}
	return nil
}

// Site catalog publication advertises both locally executable models and
// models reachable by forwarding. This scope is never set by an inbound header.
type siteCatalogExportKey struct{}

func WithSiteCatalogExport(ctx context.Context) context.Context {
	return context.WithValue(ctx, siteCatalogExportKey{}, true)
}

func IsSiteCatalogExport(ctx context.Context) bool {
	return ctx.Value(siteCatalogExportKey{}) == true
}

// SiteModelRouter reuses account model matching, including default models,
// aliases and wildcards. It is only a location hint: the normal gateway still
// applies authentication, group permissions, billing and account scheduling.
// Published instances are immutable; no primary request or RPC is needed.
type SiteModelRouter struct {
	accounts   map[int64][]Account
	routes     map[int64]*compositeRouteTable
	groups     map[int64]Group
	keys       map[string]APIKey
	mapChannel func(int64, string) string
}

func NewSiteModelRouter(accounts []Account, routes []CompositeModelRoute, groups []Group, keys []APIKey, channelMapping ...func(int64, string) string) *SiteModelRouter {
	r := &SiteModelRouter{accounts: make(map[int64][]Account), routes: make(map[int64]*compositeRouteTable), groups: make(map[int64]Group), keys: make(map[string]APIKey)}
	if len(channelMapping) > 0 {
		r.mapChannel = channelMapping[0]
	}
	for _, a := range accounts {
		if a.SecondaryEnabled() && a.Status == StatusActive && a.Schedulable {
			a.PrepareSharedSnapshot()
			for _, id := range a.GroupIDs {
				r.accounts[id] = append(r.accounts[id], a)
			}
		}
	}
	byGroup := make(map[int64][]CompositeModelRoute)
	for _, route := range routes {
		if route.Enabled {
			byGroup[route.GroupID] = append(byGroup[route.GroupID], route)
		}
	}
	for id, routes := range byGroup {
		r.routes[id] = compileCompositeRoutes(routes)
	}
	for _, group := range groups {
		r.groups[group.ID] = group
	}
	for _, key := range keys {
		r.keys[key.Key] = key
	}
	return r
}

// CanServeSiteDiscovery is only a routing hint. A key with a shared concurrency
// slot or an IP ACL must be checked where that slot/client IP was enforced.
func (k *APIKey) CanServeSiteDiscovery() bool {
	return k != nil && k.ConcurrencyLimit == 0 && len(k.IPWhitelist) == 0 && len(k.IPBlacklist) == 0
}

func (r *SiteModelRouter) HasDiscoveryKey(digest string) bool {
	if r == nil {
		return false
	}
	k, ok := r.keys[digest]
	if !ok || !k.CanServeSiteDiscovery() || k.GroupID == nil {
		return false
	}
	for _, id := range k.ConfiguredGroupIDs() {
		if _, present := r.groups[id]; !present {
			return false
		}
	}
	return true
}

// SiteCatalogGroupPolicy binds public catalog bytes to the group configuration
// that shaped them. An independently refreshed catalog is unusable after a
// whitelist/platform/pinned-source change until both snapshots agree.
func SiteCatalogGroupPolicy(g *Group) []byte {
	if g == nil {
		return nil
	}
	fields := struct {
		Platform  string
		Allowlist GroupModelAllowlist
		Manifest  GroupCodexModelsManifestConfig
	}{g.Platform, g.ModelAllowlist, g.CodexModelsManifestConfig}
	raw, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	sum := sha256.Sum256(raw)
	return sum[:]
}

func (r *SiteModelRouter) Match(keyDigest, model, endpoint string) bool {
	if r == nil || strings.TrimSpace(model) == "" {
		return false
	}
	key, ok := r.keys[keyDigest]
	if !ok {
		return false
	}
	switch endpoint {
	case CompositeRouteEndpointMessages, CompositeRouteEndpointCountTokens, CompositeRouteEndpointChatCompletions, CompositeRouteEndpointResponses:
		model = MapAPIKeyModel(&key, model)
	}
	for _, groupID := range key.ConfiguredGroupIDs() {
		group, ok := r.groups[groupID]
		if !ok || !group.IsActive() {
			continue
		}
		groupModel := model
		if r.mapChannel != nil {
			groupModel = r.mapChannel(groupID, model)
		}
		platform, mapped := group.Platform, groupModel
		accounts := r.accounts[groupID]
		if platform == PlatformComposite {
			platform, _ = DetectModelPlatform(groupModel)
			// Explicit account aliases take precedence over the model prefix,
			// exactly as in the existing composite resolver.
			owner := ""
			ambiguous := false
			for _, a := range accounts {
				if explicitModelMappingClaims(a, groupModel) {
					if owner != "" && owner != a.Platform {
						ambiguous = true
					}
					owner = a.Platform
				}
			}
			if owner != "" && !ambiguous {
				platform = owner
			}
			if table := r.routes[groupID]; table != nil {
				if route, ok := table.match(groupModel, endpoint); ok {
					platform = route.TargetPlatform
					if strings.TrimSpace(route.UpstreamModel) != "" {
						mapped = strings.TrimSpace(route.UpstreamModel)
					}
				}
			}
		}
		for i := range accounts {
			a := &accounts[i]
			if (a.Platform == platform || platform == "") && a.IsModelSupportedInGroup(&groupID, mapped) {
				return true
			}
		}
	}
	return false
}
