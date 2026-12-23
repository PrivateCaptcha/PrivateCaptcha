package db

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/rules"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

var errRulesNeedRebalancing = errors.New("rules need rebalancing")

func compareDifficultyRules(a *dbgen.DifficultyRule, b *dbgen.DifficultyRule) int {
	switch {
	case a.Position < b.Position:
		return -1
	case a.Position > b.Position:
		return 1
	default:
		return 0
	}
}

// NOTE: we kind of repeat the job of StoreBulkReader but the reason it's not refactored instead to support arrays
// is that here we group results into a map and it's faster to do directly (StoreBulkReader just returns simple array)
func (impl *BusinessStoreImpl) RetrieveDifficultyRulesByPropertyIDs(ctx context.Context, batch map[int32]uint) (map[int32][]*dbgen.DifficultyRule, error) {
	if len(batch) == 0 {
		return map[int32][]*dbgen.DifficultyRule{}, nil
	}

	result := make(map[int32][]*dbgen.DifficultyRule, len(batch))
	uncachedIDs := make([]int32, 0, len(batch))

	// Check cache for each property ID
	for propertyID := range batch {
		cacheKey := RawPropertyRulesCacheKey(propertyID)
		if cachedRules, err := FetchCachedArray[dbgen.DifficultyRule](ctx, impl.cache, cacheKey); err == nil {
			result[propertyID] = cachedRules
		} else if err == ErrNegativeCacheHit {
			result[propertyID] = []*dbgen.DifficultyRule{}
		} else {
			uncachedIDs = append(uncachedIDs, propertyID)
		}
	}

	// Fetch uncached rules from database
	if len(uncachedIDs) > 0 {
		if impl.querier == nil {
			return result, ErrMaintenance
		}

		rules, err := impl.querier.GetDifficultyRulesByPropertyIDs(ctx, uncachedIDs)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				slog.ErrorContext(ctx, "Failed to query property rules", "propertyIDs", uncachedIDs, common.ErrAttr(err))
				return result, err
			}
		}

		// Group rules by property ID
		rulesByProperty := make(map[int32][]*dbgen.DifficultyRule)
		for _, rule := range rules {
			propertyID := rule.PropertyID.Int32
			rulesByProperty[propertyID] = append(rulesByProperty[propertyID], rule)
		}

		// Cache and add to result
		for propertyID, propertyRules := range rulesByProperty {
			// Sort by position
			slices.SortFunc(propertyRules, compareDifficultyRules)
			cacheKey := RawPropertyRulesCacheKey(propertyID)
			_ = impl.cache.SetEx(ctx, cacheKey, propertyRules, propertyTTL, defaultCacheRefresh)
			result[propertyID] = propertyRules
		}

		// Cache empty arrays for properties with no rules
		for _, propertyID := range uncachedIDs {
			if _, found := rulesByProperty[propertyID]; !found {
				cacheKey := RawPropertyRulesCacheKey(propertyID)
				_ = impl.cache.SetMissing(ctx, cacheKey)
				result[propertyID] = []*dbgen.DifficultyRule{}
			}
		}
	}

	return result, nil
}

// NOTE: see note for RetrieveDifficultyRulesByPropertyIDs
func (impl *BusinessStoreImpl) RetrieveDifficultyRulesByOrgIDs(ctx context.Context, batch map[int32]uint) (map[int32][]*dbgen.DifficultyRule, error) {
	if len(batch) == 0 {
		return map[int32][]*dbgen.DifficultyRule{}, nil
	}

	result := make(map[int32][]*dbgen.DifficultyRule, len(batch))
	uncachedIDs := make([]int32, 0, len(batch))

	// Check cache for each org ID
	for orgID := range batch {
		cacheKey := RawOrgRulesCacheKey(orgID)
		if cachedRules, err := FetchCachedArray[dbgen.DifficultyRule](ctx, impl.cache, cacheKey); err == nil {
			result[orgID] = cachedRules
		} else if err == ErrNegativeCacheHit {
			result[orgID] = []*dbgen.DifficultyRule{}
		} else {
			uncachedIDs = append(uncachedIDs, orgID)
		}
	}

	// Fetch uncached rules from database
	if len(uncachedIDs) > 0 {
		if impl.querier == nil {
			return result, ErrMaintenance
		}

		rules, err := impl.querier.GetDifficultyRulesByOrgIDs(ctx, uncachedIDs)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				slog.ErrorContext(ctx, "Failed to query org rules", "orgIDs", uncachedIDs, common.ErrAttr(err))
				return result, err
			}
		}

		// Group rules by org ID
		rulesByOrg := make(map[int32][]*dbgen.DifficultyRule)
		for _, rule := range rules {
			orgID := rule.OrgID.Int32
			rulesByOrg[orgID] = append(rulesByOrg[orgID], rule)
		}

		// Cache and add to result
		for orgID, orgRules := range rulesByOrg {
			// Sort by position
			slices.SortFunc(orgRules, compareDifficultyRules)
			cacheKey := RawOrgRulesCacheKey(orgID)
			_ = impl.cache.SetEx(ctx, cacheKey, orgRules, propertyTTL, defaultCacheRefresh)
			result[orgID] = orgRules
		}

		// Cache empty arrays for orgs with no rules
		for _, orgID := range uncachedIDs {
			if _, found := rulesByOrg[orgID]; !found {
				cacheKey := RawOrgRulesCacheKey(orgID)
				_ = impl.cache.SetMissing(ctx, cacheKey)
				result[orgID] = []*dbgen.DifficultyRule{}
			}
		}
	}

	return result, nil
}

func (impl *BusinessStoreImpl) GetCachedOrgRules(ctx context.Context, orgID int32) ([]*dbgen.DifficultyRule, error) {
	cacheKey := RawOrgRulesCacheKey(orgID)
	cachedRules, err := FetchCachedArray[dbgen.DifficultyRule](ctx, impl.cache, cacheKey)
	if err != nil {
		return nil, err
	}
	return cachedRules, nil
}

func (impl *BusinessStoreImpl) GetCachedPropertyRules(ctx context.Context, propertyID int32) ([]*dbgen.DifficultyRule, error) {
	cacheKey := RawPropertyRulesCacheKey(propertyID)
	cachedRules, err := FetchCachedArray[dbgen.DifficultyRule](ctx, impl.cache, cacheKey)
	if err != nil {
		return nil, err
	}
	return cachedRules, nil
}

func (impl *BusinessStoreImpl) CreateDifficultyRule(ctx context.Context, user *dbgen.User, params *dbgen.CreateDifficultyRuleParams) (*dbgen.DifficultyRule, *common.AuditLogEvent, error) {
	if (params == nil) || (user == nil) {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	params.Column15 = RulePositionStep
	rule, err := impl.querier.CreateDifficultyRule(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create difficulty rule", common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Created difficulty rule", "ruleID", rule.ID, "name", rule.Name)

	// Invalidate cache for the property or org
	if rule.PropertyID.Valid {
		propertyID := rule.PropertyID.Int32
		_ = impl.cache.Delete(ctx, RawPropertyRulesCacheKey(propertyID))
		_ = impl.cache.Delete(ctx, CompiledPropertyRulesCacheKey(propertyID))
	}
	if rule.OrgID.Valid {
		orgID := rule.OrgID.Int32
		_ = impl.cache.Delete(ctx, RawOrgRulesCacheKey(orgID))
		_ = impl.cache.Delete(ctx, CompiledOrgRulesCacheKey(orgID))
	}

	// for UI (portal) codepath org will always be cached because we opened it first and we care about cache cleanup
	// only for portal (even if we use this method from API and it's not cached - noone cares)
	if org, err := FetchCachedOne[dbgen.Organization](ctx, impl.cache, OrgCacheKey(rule.OrgID.Int32)); err == nil {
		impl.invalidateOrganizationStatsCache(ctx, org.UserID.Int32)
	}

	_ = impl.cache.Set(ctx, DifficultyRuleCacheKey(rule.ID), rule)

	auditEvent := &common.AuditLogEvent{
		UserID:    user.ID,
		Action:    common.AuditLogActionCreate,
		EntityID:  int64(rule.ID),
		TableName: TableNameDifficultyRules,
		NewValue:  NewAuditLogDifficultyRule(rule),
	}

	return rule, auditEvent, nil
}

func (impl *BusinessStoreImpl) GetCachedCompiledPropertyRules(ctx context.Context, propertyID int32) (*rules.CompiledRules, bool, error) {
	reader := &CachedRefreshReader[int32, rules.CompiledRules]{
		Key:          propertyID,
		Cache:        impl.cache,
		CacheKeyFunc: CompiledPropertyRulesCacheKey,
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) CacheCompiledPropertyRules(ctx context.Context, propertyID int32, compiled *rules.CompiledRules) {
	cacheKey := CompiledPropertyRulesCacheKey(propertyID)
	if compiled == nil {
		_ = impl.cache.SetMissing(ctx, cacheKey)
		return
	}
	_ = impl.cache.SetEx(ctx, cacheKey, compiled, propertyTTL, defaultCacheRefresh)
}

func (impl *BusinessStoreImpl) GetCachedCompiledOrgRules(ctx context.Context, orgID int32) (*rules.CompiledRules, bool, error) {
	reader := &CachedRefreshReader[int32, rules.CompiledRules]{
		Key:          orgID,
		Cache:        impl.cache,
		CacheKeyFunc: CompiledOrgRulesCacheKey,
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) CacheCompiledOrgRules(ctx context.Context, orgID int32, compiled *rules.CompiledRules) {
	cacheKey := CompiledOrgRulesCacheKey(orgID)
	if compiled == nil {
		_ = impl.cache.SetMissing(ctx, cacheKey)
		return
	}
	_ = impl.cache.SetEx(ctx, cacheKey, compiled, propertyTTL, defaultCacheRefresh)
}

func (impl *BusinessStoreImpl) GetCachedDifficultyRule(ctx context.Context, ruleID int32) (*dbgen.DifficultyRule, error) {
	return FetchCachedOne[dbgen.DifficultyRule](ctx, impl.cache, DifficultyRuleCacheKey(ruleID))
}

func (impl *BusinessStoreImpl) RetrieveDifficultyRule(ctx context.Context, ruleID int32) (*dbgen.DifficultyRule, error) {
	reader := &StoreOneReader[int32, dbgen.DifficultyRule]{
		CacheKey:    DifficultyRuleCacheKey(ruleID),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyInt
		reader.QueryFunc = impl.querier.GetDifficultyRuleByID
	}

	return reader.Read(ctx)
}

func newDifficultyRuleFromUpdate(result *dbgen.UpdateDifficultyRuleRow) *dbgen.DifficultyRule {
	return &dbgen.DifficultyRule{
		ID:                       result.ID,
		Name:                     result.Name,
		PropertyID:               result.PropertyID,
		OrgID:                    result.OrgID,
		CreatorID:                result.CreatorID,
		Enabled:                  result.Enabled,
		ConditionProperty:        result.ConditionProperty,
		ConditionOperator:        result.ConditionOperator,
		ConditionOperatorNegated: result.ConditionOperatorNegated,
		ConditionValueStr:        result.ConditionValueStr,
		ConditionValueInt:        result.ConditionValueInt,
		ConditionValueSeparator:  result.ConditionValueSeparator,
		Position:                 result.Position,
		ActionProperty:           result.ActionProperty,
		ActionValue:              result.ActionValue,
		CreatedAt:                result.CreatedAt,
		UpdatedAt:                result.UpdatedAt,
		Terminal:                 result.Terminal,
	}
}

func (impl *BusinessStoreImpl) UpdateDifficultyRule(
	ctx context.Context,
	org *dbgen.Organization,
	property *dbgen.Property,
	user *dbgen.User,
	params *dbgen.UpdateDifficultyRuleParams,
) (*dbgen.DifficultyRule, *common.AuditLogEvent, error) {
	if (params == nil) || (user == nil) || (org == nil) {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	// Set permission check parameters (used in SQL WHERE clause)
	// Note: Column14 is org owner ID - sqlc generates this name because the parameter
	// is used in a comparison ($13 = $14) rather than a column reference
	params.CreatorID = Int(user.ID)    // $13: user ID for permission check
	params.Column14 = org.UserID.Int32 // $14: org owner ID for permission check
	if property != nil {
		params.PropertyID = Int(property.ID) // $15: property ID for scope validation
	}
	params.OrgID = Int(org.ID) // $16: org ID for scope validation

	result, err := impl.querier.UpdateDifficultyRule(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			rlog := slog.With("ruleID", params.ID, "userID", user.ID, "orgOwnerID", org.UserID.Int32)
			if rule, err := FetchCachedOne[dbgen.DifficultyRule](ctx, impl.cache, DifficultyRuleCacheKey(params.ID)); err == nil {
				if rule.CreatorID.Valid {
					rlog = rlog.With("creatorID", rule.CreatorID.Int32)
				}
			}
			rlog.WarnContext(ctx, "Cannot update difficulty rule in DB")

			return nil, nil, ErrPermissions
		}

		slog.ErrorContext(ctx, "Failed to update difficulty rule in DB", "ruleID", params.ID, "userID", user.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Updated difficulty rule", "ruleID", result.ID, "name", result.Name)

	if result.PropertyID.Valid {
		propertyID := result.PropertyID.Int32
		_ = impl.cache.Delete(ctx, RawPropertyRulesCacheKey(propertyID))
		_ = impl.cache.Delete(ctx, CompiledPropertyRulesCacheKey(propertyID))
	}
	if result.OrgID.Valid {
		orgID := result.OrgID.Int32
		_ = impl.cache.Delete(ctx, RawOrgRulesCacheKey(orgID))
		_ = impl.cache.Delete(ctx, CompiledOrgRulesCacheKey(orgID))
	}

	updatedRule := newDifficultyRuleFromUpdate(result)
	_ = impl.cache.Set(ctx, DifficultyRuleCacheKey(updatedRule.ID), updatedRule)

	auditEvent := newUpdateRuleAuditLogEvent(updatedRule, result, user)

	return updatedRule, auditEvent, nil
}

func (impl *BusinessStoreImpl) DeleteDifficultyRule(ctx context.Context, org *dbgen.Organization, rule *dbgen.DifficultyRule, user *dbgen.User) (*common.AuditLogEvent, error) {
	if org == nil || rule == nil || user == nil {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	params := &dbgen.DeleteDifficultyRuleParams{
		ID:        rule.ID,
		CreatorID: Int(user.ID),
		Column3:   org.UserID.Int32,
		OrgID:     Int(org.ID),
	}

	if affected, err := impl.querier.DeleteDifficultyRule(ctx, params); err != nil {
		slog.ErrorContext(ctx, "Failed to delete difficulty rule in DB", "ruleID", rule.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Deleted difficulty rule", "ruleID", rule.ID, "affected", affected)
	}

	// Clear caches
	if rule.PropertyID.Valid {
		propertyID := rule.PropertyID.Int32
		_ = impl.cache.Delete(ctx, RawPropertyRulesCacheKey(propertyID))
		_ = impl.cache.Delete(ctx, CompiledPropertyRulesCacheKey(propertyID))
	}
	if rule.OrgID.Valid {
		orgID := rule.OrgID.Int32
		_ = impl.cache.Delete(ctx, RawOrgRulesCacheKey(orgID))
		_ = impl.cache.Delete(ctx, CompiledOrgRulesCacheKey(orgID))
	}
	_ = impl.cache.SetMissing(ctx, DifficultyRuleCacheKey(rule.ID))
	impl.invalidateOrganizationStatsCache(ctx, org.UserID.Int32)

	auditEvent := newDeleteRuleAuditLogEvent(rule, user)

	return auditEvent, nil
}

const (
	// minPositionDelta is the minimum distance between positions before we need rebalancing.
	// This value is set at 1e-6 to ensure that we can perform millions of fractional moves
	// before exhausting floating-point precision. With float64's ~15 decimal digits of precision,
	// this threshold allows for approximately 1 million sequential moves between two positions
	// before requiring rebalancing.
	minPositionDelta = 0.000001

	// RulePositionStep is the spacing between positions when rebalancing or creating new rules.
	// Using 100.0 provides ample room for fractional indexing between positions while
	// keeping position values human-readable in logs and debugging.
	RulePositionStep = 100.0
)

func (impl *BusinessStoreImpl) MoveDifficultyRule(
	ctx context.Context,
	org *dbgen.Organization,
	rule *dbgen.DifficultyRule,
	newIndex int,
	user *dbgen.User,
) (*dbgen.DifficultyRule, *common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	if (org == nil) || (rule == nil) || (user == nil) || (newIndex < 0) {
		return nil, nil, ErrInvalidInput
	}

	neighbors, err := impl.querier.GetDifficultyRulePositionNeighbors(ctx, &dbgen.GetDifficultyRulePositionNeighborsParams{
		ID:      rule.ID,
		Column2: int32(newIndex),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to get position neighbors", "ruleID", rule.ID, "newIndex", newIndex, common.ErrAttr(err))
		return nil, nil, err
	}

	// Extract position values from pgtype.Float8 (will be invalid/null if no neighbor exists)
	var prevPos, nextPos *float64
	if neighbors.PrevPosition.Valid {
		prevPos = &neighbors.PrevPosition.Float64
	}
	if neighbors.NextPosition.Valid {
		nextPos = &neighbors.NextPosition.Float64
	}

	// Check if position is already correctly ordered (no-op optimization)
	// The rule is correctly positioned if:
	// - For first position: rule.Position < nextPos (or no next)
	// - For last position: prevPos < rule.Position (or no prev)
	// - For middle position: prevPos < rule.Position < nextPos
	currentPos := rule.Position
	isCorrectlyOrdered := false

	if newIndex == 0 {
		if nextPos == nil {
			isCorrectlyOrdered = true
		} else {
			isCorrectlyOrdered = currentPos < *nextPos
		}
	} else if nextPos == nil {
		if prevPos == nil {
			isCorrectlyOrdered = false
		} else {
			isCorrectlyOrdered = *prevPos < currentPos
		}
	} else {
		isCorrectlyOrdered = *prevPos < currentPos && currentPos < *nextPos
	}

	if isCorrectlyOrdered {
		slog.InfoContext(ctx, "Rule already in correct position, skipping update", "ruleID", rule.ID, "position", currentPos, "newIndex", newIndex)
		return rule, nil, nil
	}

	// Calculate new position using fractional indexing
	var newPosition float64
	if newIndex == 0 {
		if nextPos == nil {
			newPosition = 0
		} else {
			newPosition = *nextPos - RulePositionStep
			// Trigger rebalancing if position would become too negative
			if newPosition < -10*RulePositionStep {
				slog.WarnContext(ctx, "Position would become too negative, need rebalancing",
					"ruleID", rule.ID, "nextPos", *nextPos, "newPosition", newPosition)
				return nil, nil, errRulesNeedRebalancing
			}
		}
	} else if nextPos == nil {
		if prevPos == nil {
			newPosition = 0
		} else {
			newPosition = *prevPos + RulePositionStep
		}
	} else {
		newPosition = (*prevPos + *nextPos) / 2.0

		// Check if we have enough precision
		if delta := *nextPos - *prevPos; delta < minPositionDelta {
			slog.WarnContext(ctx, "Insufficient position delta, need rebalancing", "ruleID", rule.ID,
				"prevPos", *prevPos, "nextPos", *nextPos, "delta", delta)
			return nil, nil, errRulesNeedRebalancing
		}
	}

	updatedRule, err := impl.querier.MoveDifficultyRule(ctx, &dbgen.MoveDifficultyRuleParams{
		ID:        rule.ID,
		Position:  newPosition,
		CreatorID: Int(user.ID),
		Column4:   org.UserID.Int32,
		OrgID:     Int(org.ID),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to move difficulty rule", "ruleID", rule.ID, "newPosition", newPosition, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Moved difficulty rule", "ruleID", rule.ID, "oldPosition", rule.Position, "newPosition", newPosition, "newIndex", newIndex)

	// Clear caches
	if updatedRule.PropertyID.Valid {
		propertyID := updatedRule.PropertyID.Int32
		_ = impl.cache.Delete(ctx, RawPropertyRulesCacheKey(propertyID))
		_ = impl.cache.Delete(ctx, CompiledPropertyRulesCacheKey(propertyID))
	}
	if updatedRule.OrgID.Valid {
		orgID := updatedRule.OrgID.Int32
		_ = impl.cache.Delete(ctx, RawOrgRulesCacheKey(orgID))
		_ = impl.cache.Delete(ctx, CompiledOrgRulesCacheKey(orgID))
	}
	_ = impl.cache.Set(ctx, DifficultyRuleCacheKey(updatedRule.ID), updatedRule)

	// Create audit event
	auditEvent := &common.AuditLogEvent{
		UserID:    user.ID,
		Action:    common.AuditLogActionUpdate,
		EntityID:  int64(updatedRule.ID),
		TableName: TableNameDifficultyRules,
		OldValue:  NewAuditLogDifficultyRule(rule),
		NewValue:  NewAuditLogDifficultyRule(updatedRule),
	}

	return updatedRule, auditEvent, nil
}

func (impl *BusinessStoreImpl) RebalanceDifficultyRulesForProperty(ctx context.Context, propertyID int32) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	ruleIDs, err := impl.querier.RebalanceDifficultyRules(ctx, &dbgen.RebalanceDifficultyRulesParams{
		PropertyID: Int(propertyID),
		OrgID:      pgtype.Int4{Valid: false},
		Column3:    RulePositionStep,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to rebalance difficulty rules for property", "propertyID", propertyID, common.ErrAttr(err))
		return err
	}

	slog.InfoContext(ctx, "Rebalanced difficulty rules for property", "propertyID", propertyID, "count", len(ruleIDs))

	// Evict per-rule cache entries using IDs returned by the rebalance query
	for _, ruleID := range ruleIDs {
		_ = impl.cache.Delete(ctx, DifficultyRuleCacheKey(ruleID))
	}

	// Clear list and compiled caches
	_ = impl.cache.Delete(ctx, RawPropertyRulesCacheKey(propertyID))
	_ = impl.cache.Delete(ctx, CompiledPropertyRulesCacheKey(propertyID))

	return nil
}

func (impl *BusinessStoreImpl) RebalanceDifficultyRulesForOrg(ctx context.Context, orgID int32) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	ruleIDs, err := impl.querier.RebalanceDifficultyRules(ctx, &dbgen.RebalanceDifficultyRulesParams{
		PropertyID: pgtype.Int4{Valid: false},
		OrgID:      Int(orgID),
		Column3:    RulePositionStep,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to rebalance difficulty rules for org", "orgID", orgID, common.ErrAttr(err))
		return err
	}

	slog.InfoContext(ctx, "Rebalanced difficulty rules for org", "orgID", orgID, "count", len(ruleIDs))

	// Evict per-rule cache entries using IDs returned by the rebalance query
	for _, ruleID := range ruleIDs {
		_ = impl.cache.Delete(ctx, DifficultyRuleCacheKey(ruleID))
	}

	// Clear list and compiled caches
	_ = impl.cache.Delete(ctx, RawOrgRulesCacheKey(orgID))
	_ = impl.cache.Delete(ctx, CompiledOrgRulesCacheKey(orgID))

	return nil
}

func (impl *BusinessStoreImpl) MoveDifficultyRuleWithRebalancing(
	ctx context.Context,
	org *dbgen.Organization,
	rule *dbgen.DifficultyRule,
	newIndex int,
	user *dbgen.User,
) (*dbgen.DifficultyRule, *common.AuditLogEvent, error) {
	// Move the rule
	updatedRule, auditEvent, err := impl.MoveDifficultyRule(ctx, org, rule, newIndex, user)
	if err != nil {
		// Check if we need rebalancing
		if errors.Is(err, errRulesNeedRebalancing) {
			var rebalanceErr error
			if rule.PropertyID.Valid {
				propertyID := rule.PropertyID.Int32
				slog.InfoContext(ctx, "Rules need rebalancing, performing rebalance", "propertyID", propertyID)
				rebalanceErr = impl.RebalanceDifficultyRulesForProperty(ctx, propertyID)
			} else if rule.OrgID.Valid {
				orgID := rule.OrgID.Int32
				slog.InfoContext(ctx, "Rules need rebalancing, performing rebalance", "orgID", orgID)
				rebalanceErr = impl.RebalanceDifficultyRulesForOrg(ctx, orgID)
			} else {
				return nil, nil, errors.New("rule has neither property_id nor org_id")
			}

			if rebalanceErr != nil {
				slog.ErrorContext(ctx, "Failed to rebalance rules", "ruleID", rule.ID, common.ErrAttr(rebalanceErr))
				return nil, nil, rebalanceErr
			}

			// Re-fetch to get the current position assigned by rebalancing
			ruleID := rule.ID
			_ = impl.cache.Delete(ctx, DifficultyRuleCacheKey(ruleID))
			refreshedRule, err := impl.RetrieveDifficultyRule(ctx, ruleID)
			if err != nil {
				slog.ErrorContext(ctx, "Failed to re-fetch rule after rebalancing", "ruleID", ruleID, common.ErrAttr(err))
				return nil, nil, err
			}
			rule = refreshedRule

			// Try moving again after rebalancing
			updatedRule, auditEvent, err = impl.MoveDifficultyRule(ctx, org, rule, newIndex, user)
			if err != nil {
				slog.ErrorContext(ctx, "Failed to move rule after rebalancing", "ruleID", rule.ID, common.ErrAttr(err))
				return nil, nil, err
			}
		} else {
			return nil, nil, err
		}
	}

	return updatedRule, auditEvent, nil
}
