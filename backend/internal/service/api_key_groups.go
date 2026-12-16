package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const maxAPIKeyGroups = 5

// APIKeyGroupKindModelList selects an authorized group for model discovery
// without requiring a concrete model or a schedulable inference account.
const APIKeyGroupKindModelList = "model_list"

var ErrAPIKeyGroupModelNotFound = infraerrors.NotFound("model_not_found", "The requested model is not supported by any configured account in the eligible groups")

// APIKeyGroupAvailability describes a snapshot, not a reservation. The selected
// group's normal admission and account scheduler still own the final checks.
type APIKeyGroupAvailability struct {
	Available bool
	// Only consult persistent model configuration if every fallback failed.
	// A missing diagnosis is not evidence that the model is unsupported.
	DiagnoseModel func() ModelAvailabilityDiagnosis
}

type APIKeyGroupRouter interface {
	ProbeAPIKeyGroup(context.Context, *Group, string, string) (APIKeyGroupAvailability, error)
}

// SetGroupRouter is called once during gateway route registration.
func (s *APIKeyService) SetGroupRouter(router APIKeyGroupRouter) {
	s.groupRouter = router
	if gateway, ok := router.(*GatewayService); ok {
		gateway.configCacheReady = s.requestConfigCacheReady
		if gateway.schedulerSnapshot != nil {
			gateway.schedulerSnapshot.requestConfigKeys.Store(s)
		}
		if gateway.compositeResolver != nil {
			gateway.compositeResolver.configCacheReady = s.requestConfigCacheReady
		}
		s.requestConfigGateway.Store(gateway)
	}
}

func (k *APIKey) ConfiguredGroupIDs() []int64 {
	if k == nil {
		return nil
	}
	if len(k.GroupIDs) > 0 {
		return append([]int64(nil), k.GroupIDs...)
	}
	if k.GroupID != nil {
		return []int64{*k.GroupID}
	}
	return []int64{}
}

func normalizeAPIKeyGroupIDs(primary *int64, ids []int64) ([]int64, error) {
	if len(ids) > maxAPIKeyGroups {
		return nil, infraerrors.BadRequest("INVALID_API_KEY_GROUPS", "At most 5 groups may be selected")
	}
	if len(ids) == 0 && primary != nil {
		ids = []int64{*primary}
	}
	seen := make(map[int64]bool, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			return nil, infraerrors.BadRequest("INVALID_API_KEY_GROUPS", "Group IDs must be positive and unique")
		}
		seen[id] = true
	}
	if primary != nil && len(ids) > 0 && ids[0] != *primary {
		return nil, infraerrors.BadRequest("INVALID_API_KEY_GROUPS", "group_id must match the first group_ids entry")
	}
	return append([]int64(nil), ids...), nil
}

func (s *APIKeyService) validateAPIKeyGroups(ctx context.Context, user *User, ids []int64) error {
	for _, id := range ids {
		group, err := s.groupRepo.GetByID(ctx, id)
		if err != nil {
			return fmt.Errorf("get group: %w", err)
		}
		if (len(ids) > 1 && !group.IsActive()) || !s.canUserBindGroup(ctx, user, group) {
			return ErrGroupNotAllowed
		}
	}
	return nil
}

// PinAPIKeyGroup preserves a request's chosen billing identity across queue/WS
// revalidation. Never reselect underneath a request that already reserved funds.
func (s *APIKeyService) PinAPIKeyGroup(ctx context.Context, key *APIKey, id int64) (*APIKey, error) {
	bound := false
	for _, candidate := range key.ConfiguredGroupIDs() {
		if candidate == id {
			bound = true
			break
		}
	}
	if !bound {
		return nil, infraerrors.ServiceUnavailable("API_KEY_GROUP_CHANGED", "API key groups changed; please retry")
	}
	group, err := s.groupRepo.GetByIDLite(ctx, id)
	if err != nil {
		return nil, err
	}
	if key.User == nil || !group.IsActive() || !s.canUserBindGroup(ctx, key.User, group) {
		return nil, ErrGroupNotAllowed
	}
	return s.apiKeyWithGroup(ctx, key, group)
}

func (s *APIKeyService) apiKeyWithGroup(ctx context.Context, key *APIKey, group *Group) (*APIKey, error) {
	copyKey := *key
	copyKey.ModelMapping = maps.Clone(key.ModelMapping)
	copyUser := *key.User
	copyKey.User = &copyUser
	id := group.ID
	copyKey.GroupID, copyKey.Group = &id, group
	copyUser.UserGroupRPMOverride = nil
	copyUser.UserGroupDeniedModels = nil
	if s.userGroupRateRepo != nil {
		var err error
		copyUser.UserGroupRPMOverride, err = s.userGroupRateRepo.GetRPMOverrideByUserAndGroup(ctx, key.UserID, id)
		if err != nil {
			return nil, err
		}
		if err := s.loadUserGroupDeniedModels(ctx, &copyKey); err != nil {
			return nil, err
		}
	}
	return &copyKey, nil
}

// BillingGroups exposes only groups bound to this key and still permitted for
// its owner. Inactive groups remain visible with their status in the declaration.
func (s *APIKeyService) BillingGroups(ctx context.Context, key *APIKey) ([]*APIKey, error) {
	var out []*APIKey
	for _, id := range key.ConfiguredGroupIDs() {
		group, err := s.groupRepo.GetByIDLite(ctx, id)
		if errors.Is(err, ErrGroupNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !s.canUserBindGroup(ctx, key.User, group) {
			continue
		}
		copyKey := *key
		copyKey.ModelMapping = maps.Clone(key.ModelMapping)
		copyKey.GroupID, copyKey.Group = &group.ID, group
		out = append(out, &copyKey)
	}
	return out, nil
}

// ModelListingGroups checks only read entitlements. It never selects a billing
// group, probes capacity, loads prices, or recovers credit. Each candidate owns
// its User snapshot so per-group restrictions cannot contaminate auth caches.
func (s *APIKeyService) ModelListingGroups(ctx context.Context, key *APIKey, accepts func(*APIKey) bool) ([]*APIKey, error) {
	if key == nil || key.User == nil || s.groupRepo == nil || s.userGroupRateRepo == nil || s.localAuth != nil {
		return nil, infraerrors.ServiceUnavailable("MODEL_LISTING_UNAVAILABLE", "Model listing authorization is unavailable")
	}
	var out []*APIKey
	for _, id := range key.ConfiguredGroupIDs() {
		group, err := s.groupRepo.GetByIDLite(ctx, id)
		if errors.Is(err, ErrGroupNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if group == nil || !group.IsActive() {
			continue
		}
		if group.IsSubscriptionType() {
			if s.userSubRepo == nil {
				return nil, infraerrors.ServiceUnavailable("MODEL_LISTING_UNAVAILABLE", "Subscription authorization is unavailable")
			}
			sub, err := s.userSubRepo.GetActiveByUserIDAndGroupID(ctx, key.UserID, id)
			if errors.Is(err, ErrSubscriptionNotFound) || errors.Is(err, ErrSubscriptionExpired) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if sub == nil || !sub.IsActive() {
				continue
			}
		} else if !key.User.CanBindGroup(id, group.IsExclusive) {
			continue
		}
		candidate, err := s.apiKeyWithGroup(ctx, key, group)
		if err != nil {
			return nil, err
		}
		if accepts == nil || accepts(candidate) {
			out = append(out, candidate)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Group.ID < out[j].Group.ID })
	if len(out) == 0 {
		return nil, infraerrors.Forbidden("NO_ELIGIBLE_API_KEY_GROUP", "No selected group permits model listing")
	}
	return out, nil
}

// SelectRequestGroup uses the first permitted group with usable billing
// entitlement and accounts, in the key owner's order. Busy groups keep their
// normal queue behavior rather than falling through to another billing group.
func (s *APIKeyService) SelectRequestGroup(ctx context.Context, key *APIKey, models []string, kind string, subscriptions *SubscriptionService, accepts func(*APIKey) bool, checkBilling bool) (*APIKey, error) {
	if key == nil || len(key.ConfiguredGroupIDs()) < 2 {
		return key, nil
	}
	if s.groupRouter == nil || s.localAuth != nil {
		return nil, infraerrors.ServiceUnavailable("MULTI_GROUP_ROUTING_UNAVAILABLE", "Multi-group routing is unavailable on this gateway")
	}
	var billingErr, probeErr error
	var unavailable []APIKeyGroupAvailability
	model := ""
	if len(models) > 0 {
		model = models[0]
	}
	for _, id := range key.ConfiguredGroupIDs() {
		group, err := s.requestGroup(ctx, id)
		if err != nil {
			if !errors.Is(err, ErrGroupNotFound) {
				return nil, err
			}
			continue
		}
		if !group.IsActive() {
			continue
		}
		if group.IsSubscriptionType() {
			if subscriptions == nil && s.userSubRepo == nil {
				continue
			}
			var sub *UserSubscription
			var subErr error
			if subscriptions != nil {
				sub, subErr = subscriptions.GetActiveSubscription(ctx, key.UserID, id)
			} else {
				sub, subErr = s.userSubRepo.GetActiveByUserIDAndGroupID(ctx, key.UserID, id)
			}
			if subErr != nil {
				if !errors.Is(subErr, ErrSubscriptionNotFound) && !errors.Is(subErr, ErrSubscriptionExpired) {
					return nil, subErr
				}
				continue
			}
			if !sub.IsActive() {
				continue
			}
			if checkBilling && subscriptions != nil {
				if subErr := subscriptions.checkRequestGroupSubscription(ctx, sub, group); subErr != nil {
					if errors.Is(subErr, ErrBillingServiceUnavailable) {
						return nil, subErr
					}
					billingErr = subErr
					continue
				}
			}
		} else {
			if !key.User.CanBindGroup(id, group.IsExclusive) {
				continue
			}
		}
		candidate, err := s.apiKeyWithCachedGroup(ctx, key, group)
		if err != nil {
			return nil, err
		}
		permitted := true
		for _, model := range models {
			if group.ModelAllowlistEnabled() && !group.ModelAllowlist.Allows(model) {
				permitted = false
				break
			}
		}
		if !permitted || FirstUserGroupDeniedModel(candidate.DeniedModelsInGroup(), models) != "" || (accepts != nil && !accepts(candidate)) {
			continue
		}
		if kind == APIKeyGroupKindModelList {
			return candidate, nil
		}
		availability, err := s.groupRouter.ProbeAPIKeyGroup(ctx, group, model, kind)
		if err != nil {
			probeErr = err
			continue
		}
		if availability.Available {
			return candidate, nil
		}
		unavailable = append(unavailable, availability)
	}
	// Once any permitted group passed billing, another group's quota no
	// longer explains the failure, regardless of the configured order.
	if len(unavailable) == 0 && probeErr == nil {
		if billingErr != nil {
			return nil, billingErr
		}
		return nil, infraerrors.Forbidden("NO_ELIGIBLE_API_KEY_GROUP", "No selected group permits this request or has usable billing entitlement")
	}
	if probeErr == nil && model != "" && allGroupsLackModel(unavailable) {
		return nil, ErrAPIKeyGroupModelNotFound
	}
	err := infraerrors.ServiceUnavailable("NO_AVAILABLE_API_KEY_GROUP", "No selected group currently has accounts available for this model")
	if probeErr != nil {
		return nil, err.WithCause(probeErr)
	}
	return nil, err
}

func allGroupsLackModel(groups []APIKeyGroupAvailability) bool {
	for _, group := range groups {
		if group.DiagnoseModel == nil {
			return false
		}
		diag := group.DiagnoseModel()
		if !diag.Complete || !diag.HasAccountsInPool || diag.HasModelSupport {
			return false
		}
	}
	return len(groups) > 0
}

// checkRequestGroupSubscription reuses the normal auth metadata cache and live
// billing usage cache. L1 usage alone may lag behind completed requests.
func (s *SubscriptionService) checkRequestGroupSubscription(ctx context.Context, sub *UserSubscription, group *Group) error {
	copySub := *sub
	needsMaintenance, err := s.ValidateAndCheckLimits(&copySub, group)
	if errors.Is(err, ErrSubscriptionExpired) || errors.Is(err, ErrSubscriptionSuspended) {
		return err
	}
	if s.billingCacheService != nil {
		if needsMaintenance {
			// Redis usage has no window anchors. Advance expired windows before
			// consulting it so an exhausted old window cannot hide renewed quota.
			if _, err := s.EnsureWindowMaintenance(ctx, sub); err != nil {
				return ErrBillingServiceUnavailable.WithCause(err)
			}
		}
		return s.billingCacheService.checkSubscriptionEligibility(ctx, sub.UserID, group, sub)
	}
	if err != nil {
		return err
	}
	// Without a billing cache, retain the existing in-memory quota checks.
	switch {
	case group.HasDailyLimit() && copySub.DailyUsageUSD >= *group.DailyLimitUSD:
		return ErrDailyLimitExceeded
	case group.HasWeeklyLimit() && copySub.WeeklyUsageUSD >= *group.WeeklyLimitUSD:
		return ErrWeeklyLimitExceeded
	case group.HasMonthlyLimit() && copySub.MonthlyUsageUSD >= *group.MonthlyLimitUSD:
		return ErrMonthlyLimitExceeded
	}
	return nil
}
