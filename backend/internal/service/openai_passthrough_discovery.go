package service

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// Only live OpenAI listings use remote discovery. It is never a source of
// routing claims, nor should a replica sync worker contact account upstreams.
func passthroughCatalogCandidate(a *Account) bool {
	if a == nil || !a.IsOpenAI() || !a.IsOpenAIPassthroughEnabled() || a.IsExcelBPSEnabled() ||
		a.IsCopilotSDKEnabled() || a.IsOpenAIAgentIdentity() || a.IsShadow() || a.PrimarySchedulingDisabled() {
		return false
	}
	// A raw Chat-only endpoint with an explicit filter has a local catalog.
	return !a.IsOpenAIPassthroughModelFilterEnabled() || !shouldForwardOpenAIResponsesViaRawChatCompletions(a) || len(a.GetModelMapping()) == 0
}

// Dynamic listings must be served by the primary instead of publishing a
// different local catalogue or blocking lease renewal on an external fetch.
func (s *OpenAIGatewayService) RequiresLiveOpenAICatalog(ctx context.Context, group *Group) (bool, error) {
	if s == nil || s.accountRepo == nil || group == nil || group.Platform != PlatformOpenAI {
		return false, nil
	}
	accounts, err := s.accountRepo.ListSchedulableByGroupID(ctx, group.ID)
	if err != nil {
		return false, err
	}
	for i := range accounts {
		if passthroughCatalogCandidate(&accounts[i]) {
			return true, nil
		}
	}
	return false, nil
}

const passthroughDiscoveryBudget = 3 * time.Second

// Shared across groups and requests, including cache revalidation after a
// stale hit. A large group must not fan out unbounded catalog requests.
var passthroughCatalogSlots = make(chan struct{}, 8)

func (s *OpenAIGatewayService) DiscoverOpenAIModels(ctx context.Context, group *Group) ([]string, bool, error) {
	if s == nil || s.accountRepo == nil || s.billingService == nil || group == nil || group.Platform != PlatformOpenAI || group.CodexModelsManifestConfig.Enabled || IsSiteCatalogExport(ctx) || s.cfg.IsSecondary() {
		return nil, false, nil
	}
	accounts, err := s.accountRepo.ListSchedulableByGroupID(ctx, group.ID)
	if err != nil {
		return nil, false, err
	}
	models, ok := s.discoverOpenAIModels(ctx, group, accounts, false)
	return models, ok, ctx.Err()
}

// A confirmed empty catalog stays empty. On failure only that account falls
// back to its existing local listing. Apply group policy after the shared raw
// account cache, and user restrictions in the handler after group selection.
func (s *OpenAIGatewayService) discoverOpenAIModels(ctx context.Context, group *Group, accounts []Account, codex bool) ([]string, bool) {
	if s == nil || s.billingService == nil || s.cfg.IsSecondary() || IsSiteCatalogExport(ctx) || group == nil || group.Platform != PlatformOpenAI || group.CodexModelsManifestConfig.Enabled {
		return nil, false
	}
	var candidates []int
	for i := range accounts {
		if passthroughCatalogCandidate(&accounts[i]) && accounts[i].IsSchedulable() {
			candidates = append(candidates, i)
		}
	}
	if len(candidates) == 0 {
		return nil, false
	}
	readCtx, cancel := context.WithTimeout(ctx, passthroughDiscoveryBudget)
	defer cancel()
	// Avoid sharing a mutable model-mapping cache between workers and the
	// repository snapshot. Readers own one result slot each, joined below.
	catalogs := make([][]string, len(accounts))
	var wg sync.WaitGroup
	queue := make(chan int, len(candidates))
	for _, idx := range candidates {
		queue <- idx
	}
	close(queue)
	for range min(cap(passthroughCatalogSlots), len(candidates)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range queue {
				if readCtx.Err() != nil {
					return
				}
				account := accounts[idx]
				resp, err := s.fetchNativeOpenAIModelsListWithPolicy(readCtx, &account, openAIModelsReadDiscovery)
				if err != nil || resp == nil || resp.NotModified {
					continue
				}
				ids := make([]string, 0)
				gjson.GetBytes(resp.Body, "data").ForEach(func(_, entry gjson.Result) bool {
					if id := strings.TrimSpace(entry.Get("id").Str); id != "" && !strings.Contains(id, "*") {
						ids = append(ids, id)
					}
					return true
				})
				catalogs[idx] = ids
			}
		}()
	}
	wg.Wait()
	var local []Account
	remote := make([]string, 0)
	var lookup *channelLookup
	if s.channelService != nil {
		var err error
		lookup, err = s.channelService.lookupGroupChannel(ctx, group.ID)
		if err != nil {
			return []string{}, true
		}
	}
	for i, ids := range catalogs {
		account := &accounts[i]
		if account.Platform != PlatformOpenAI {
			continue
		}
		if ids == nil {
			if account.PrimarySchedulingDisabled() {
				continue
			}
			if passthroughCatalogCandidate(account) && !account.IsSchedulable() {
				continue
			}
			local = append(local, *account)
			continue
		}
		for _, id := range ids {
			if !s.allowDiscoveredModel(group, account, lookup, id) {
				continue
			}
			remote = append(remote, id)
		}
	}
	if len(local) > 0 {
		var configured []string
		if codex {
			configured = openAIConfiguredCodexModelIDsForGroup(local, group)
		} else {
			configured = availableModelsFromAccounts(local, &group.ID, PlatformOpenAI)
		}
		if len(configured) == 0 && (codex || configured == nil) {
			for _, id := range DefaultModelIDsForPlatform(PlatformOpenAI) {
				for i := range local {
					if local[i].IsModelSupportedInGroup(&group.ID, id) && !isHiddenOpenAISubscriptionModel(&local[i], id) {
						configured = append(configured, id)
						break
					}
				}
			}
		}
		for _, id := range configured {
			for i := range local {
				account := &local[i]
				if !account.IsModelSupportedInGroup(&group.ID, id) || isHiddenOpenAISubscriptionModel(account, resolveOpenAIAccountUpstreamModelForRequest(account, id, false)) {
					continue
				}
				if passthroughCatalogCandidate(account) && !s.discoveredModelPriced(group, account, lookup, id) {
					continue
				}
				remote = append(remote, id)
				break
			}
		}
	}
	models := dedupeAndSortModelIDs(remote)
	if codex {
		models = FilterCodexModelIDsForGroup(models, group)
	} else {
		models = group.ModelAllowlist.FilterForListing(models)
	}
	if models == nil {
		models = []string{}
	}
	return models, true
}

func (s *OpenAIGatewayService) discoveredModelPriced(group *Group, account *Account, lookup *channelLookup, id string) bool {
	billingModel := id
	if lookup != nil {
		mapping := resolveMapping(lookup, group.ID, id)
		// A public name routed elsewhere is not a claim about the discovered endpoint.
		if mapping.Mapped && mapping.MappedModel != id {
			return false
		}
		billingModel = billingModelForRestriction(mapping.BillingModelSource, id, mapping.MappedModel)
		if billingModel == "" {
			billingModel = resolveOpenAIAccountUpstreamModelForRequest(account, mapping.MappedModel, false)
		}
		if checkRestricted(lookup, group.ID, billingModel) {
			return false
		}
		if lookupPricingAcrossPlatforms(lookup.cache, group.ID, lookup.platform, strings.ToLower(billingModel)) != nil {
			return true
		}
	}
	return matchGroupModelPricing(group, billingModel) != nil || s.billingService.HasIdentifiedTokenPricing(billingModel)
}

func (s *OpenAIGatewayService) allowDiscoveredModel(group *Group, account *Account, lookup *channelLookup, id string) bool {
	return id != "" && len(id) <= 100 && !strings.Contains(id, "*") && group.ModelAllowlist.Allows(id) &&
		account.IsModelSupportedInGroup(&group.ID, id) && !isHiddenOpenAISubscriptionModel(account, id) && s.discoveredModelPriced(group, account, lookup, id)
}

// A group without local aliases uses a native manifest. Apply the same
// eligibility checks to that reply without synthesizing new descriptors or
// discarding provider extensions. Pinned discovery has its own explicit policy.
func (s *OpenAIGatewayService) FilterLiveCodexManifest(ctx context.Context, group *Group, account *Account, manifest *OpenAIModelsResponse) error {
	if s == nil || s.billingService == nil || group == nil || group.Platform != PlatformOpenAI || group.CodexModelsManifestConfig.Enabled || !passthroughCatalogCandidate(account) || manifest == nil || manifest.NotModified {
		return nil
	}
	envelope, entries, err := modelCatalogEntries(manifest.Body, "models")
	if err != nil {
		return err
	}
	var lookup *channelLookup
	if s.channelService != nil {
		lookup, err = s.channelService.lookupGroupChannel(ctx, group.ID)
		if err != nil {
			return err
		}
	}
	kept := make([]json.RawMessage, 0, len(entries))
	for _, entry := range entries {
		id := strings.TrimSpace(gjson.GetBytes(entry, "slug").Str)
		if s.allowDiscoveredModel(group, account, lookup, id) && len(FilterCodexModelIDsForGroup([]string{id}, group)) != 0 {
			kept = append(kept, entry)
		}
	}
	if len(kept) == len(entries) {
		return nil
	}
	envelope["models"], err = json.Marshal(kept)
	if err != nil {
		return err
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		return err
	}
	manifest.Body = body
	manifest.ETag = codexModelsManifestBodyETag(body)
	return nil
}
