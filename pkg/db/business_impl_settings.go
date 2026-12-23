package db

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const apiKeyTTL = 12 * time.Hour

func (impl *BusinessStoreImpl) RetrieveUserSettings(ctx context.Context, userID int32) (*dbgen.UserSettings, error) {
	reader := &StoreOneReader[int32, dbgen.UserSettings]{
		CacheKey:    UserSettingsCacheKey(userID),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyInt
		reader.QueryFunc = impl.querier.GetUserSettings
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) UpsertUserSettings(ctx context.Context, params *dbgen.UpsertUserSettingsParams) (*dbgen.UserSettings, *common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	settings, err := impl.querier.UpsertUserSettings(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to upsert user settings", "userID", params.UserID, common.ErrAttr(err))
		return nil, nil, err
	}

	_ = impl.cache.Set(ctx, UserSettingsCacheKey(params.UserID), settings)

	slog.DebugContext(ctx, "Upserted user settings", "userID", params.UserID)

	auditEvent := &common.AuditLogEvent{
		UserID:    params.UserID,
		Action:    common.AuditLogActionUpdate,
		EntityID:  int64(settings.ID),
		TableName: TableNameUserSettings,
		NewValue:  settings,
		Timestamp: time.Now().UTC(),
	}

	return settings, auditEvent, nil
}

func (impl *BusinessStoreImpl) GetCachedAPIKey(ctx context.Context, secret string) (*dbgen.APIKey, error) {
	cacheKey := APIKeyCacheKey(secret)

	if apiKey, err := FetchCachedOne[dbgen.APIKey](ctx, impl.cache, cacheKey); err == nil {
		return apiKey, nil
	} else if err == ErrNegativeCacheHit {
		return nil, ErrNegativeCacheHit
	} else {
		return nil, err
	}
}

func (impl *BusinessStoreImpl) FindUserAPIKeyByName(ctx context.Context, user *dbgen.User, name string) (*dbgen.APIKey, error) {
	if len(name) == 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	key, err := impl.querier.GetUserAPIKeyByName(ctx, &dbgen.GetUserAPIKeyByNameParams{
		UserID: Int(user.ID),
		Name:   name,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve API key by name", "userID", user.ID, "name", name, common.ErrAttr(err))

		return nil, err
	}

	if key != nil {
		secret := UUIDToSecret(key.ExternalID)
		cacheKey := APIKeyCacheKey(secret)
		_ = impl.cache.SetEx(ctx, cacheKey, key, apiKeyTTL, defaultCacheRefresh)
	}

	return key, nil
}

// Fetches API key from DB, backed by cache
func (impl *BusinessStoreImpl) RetrieveAPIKey(ctx context.Context, secret string) (*dbgen.APIKey, error) {
	reader := &StoreOneReader[pgtype.UUID, dbgen.APIKey]{
		CacheKey:    APIKeyCacheKey(secret),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetAPIKeyByExternalID
		reader.QueryKeyFunc = queryKeySecretUUID
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) RetrieveUserAPIKeys(ctx context.Context, userID int32) ([]*dbgen.APIKey, error) {
	reader := &StoreArrayReader[*dbgen.GetUserAPIKeysParams, dbgen.APIKey]{
		CacheKey:    UserAPIKeysCacheKey(userID),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = func(CacheKey) (*dbgen.GetUserAPIKeysParams, error) {
			return &dbgen.GetUserAPIKeysParams{
				UserID: userID,
				AsOf:   Timestampz(time.Now().UTC()),
			}, nil
		}
		reader.QueryFunc = impl.querier.GetUserAPIKeys
	}

	keys, err := reader.Read(ctx)
	if err == nil {
		impl.cacheActiveAPIKeys(ctx, keys)
	}

	return keys, err
}

func (impl *BusinessStoreImpl) RetrieveUserAPIKeysWithExpired(ctx context.Context, userID, expiredLimit int32) (active, expired []*dbgen.APIKey, err error) {
	if expiredLimit <= 0 {
		keys, err := impl.RetrieveUserAPIKeys(ctx, userID)
		return keys, nil, err
	}
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	asOf := time.Now().UTC()
	cacheKey := UserAPIKeysCacheKey(userID)
	keys, err := impl.querier.GetUserAPIKeys(ctx, &dbgen.GetUserAPIKeysParams{
		UserID:       userID,
		AsOf:         Timestampz(asOf),
		ExpiredLimit: expiredLimit,
	})
	if err != nil {
		cached, _ := FetchCachedArray[dbgen.APIKey](ctx, impl.cache, cacheKey)
		return cached, nil, err
	}

	for _, key := range keys {
		if key.ExpiresAt.InfinityModifier == pgtype.Infinity || key.ExpiresAt.Time.After(asOf) {
			active = append(active, key)
		} else {
			expired = append(expired, key)
		}
	}
	_ = impl.cache.Set(ctx, cacheKey, active)
	impl.cacheActiveAPIKeys(ctx, active)
	return active, expired, nil
}

func (impl *BusinessStoreImpl) cacheActiveAPIKeys(ctx context.Context, keys []*dbgen.APIKey) {
	for _, key := range keys {
		cacheKey := APIKeyCacheKey(UUIDToSecret(key.ExternalID))
		_ = impl.cache.SetEx(ctx, cacheKey, key, apiKeyTTL, defaultCacheRefresh)
	}
}

// GetCachedOnboardingAPIKeyEligibility checks for existing activity without loading cold caches.
// propertyID is zero before creation; afterward only the wizard's new property may be present.
func (impl *BusinessStoreImpl) GetCachedOnboardingAPIKeyEligibility(ctx context.Context, userID, orgID, propertyID int32) bool {
	orgs, err := FetchCachedArray[dbgen.GetUserOrganizationsRow](ctx, impl.cache, UserOrgsCacheKey(userID))
	if err != nil || len(orgs) != 1 || orgs[0] == nil || orgs[0].Organization.ID != orgID || orgs[0].Level != dbgen.AccessLevelOwner {
		return false
	}
	cacheReadOK := func(err error) bool {
		return err == nil || errors.Is(err, ErrCacheMiss) || errors.Is(err, ErrNegativeCacheHit)
	}
	for _, sort := range orgPropertiesSorts {
		properties, err := FetchCachedArray[dbgen.Property](ctx, impl.cache, orgPropertiesCacheKey(orgID, sort))
		if !cacheReadOK(err) || (len(properties) > 0 &&
			(propertyID == 0 || len(properties) != 1 || properties[0] == nil || properties[0].ID != propertyID)) {
			return false
		}
	}
	if forms, err := FetchCachedArray[dbgen.Form](ctx, impl.cache, OrgFormsCacheKey(orgID, orgFormsCacheKeyStr)); !cacheReadOK(err) || len(forms) > 0 {
		return false
	}
	if count, err := FetchCachedOne[int64](ctx, impl.cache, userPropertiesCountCacheKey(userID)); !cacheReadOK(err) ||
		(err == nil && (count == nil || (*count != 0 && (*count != 1 || propertyID == 0)))) {
		return false
	}
	if count, err := FetchCachedOne[int64](ctx, impl.cache, userFormsCountCacheKey(userID)); !cacheReadOK(err) ||
		(err == nil && (count == nil || *count != 0)) {
		return false
	}
	keys, err := FetchCachedArray[dbgen.APIKey](ctx, impl.cache, UserAPIKeysCacheKey(userID))
	return cacheReadOK(err) && len(keys) == 0
}

func (impl *BusinessStoreImpl) CreateAPIKey(ctx context.Context, user *dbgen.User, params *dbgen.CreateAPIKeyParams) (*dbgen.APIKey, *common.AuditLogEvent, error) {
	if len(params.Name) == 0 {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	params.UserID = Int(user.ID)

	key, err := impl.querier.CreateAPIKey(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create API key", "userID", user.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	var auditEvent *common.AuditLogEvent

	if key != nil {
		slog.InfoContext(ctx, "Created API key", "userID", user.ID, "keyID", key.ID)

		secret := UUIDToSecret(key.ExternalID)
		cacheKey := APIKeyCacheKey(secret)
		_ = impl.cache.SetEx(ctx, cacheKey, key, apiKeyTTL, defaultCacheRefresh)

		// invalidate keys cache
		_ = impl.cache.Delete(ctx, UserAPIKeysCacheKey(user.ID))

		var orgName string
		if params.OrgID.Valid {
			if org, err := FetchCachedOne[dbgen.Organization](ctx, impl.cache, OrgCacheKey(params.OrgID.Int32)); err == nil {
				orgName = org.Name
			}
		}

		auditEvent = newAPIKeyAuditLogEvent(user, key, common.AuditLogActionCreate, orgName)
	}

	return key, auditEvent, nil
}

func (impl *BusinessStoreImpl) RotateAPIKey(ctx context.Context, user *dbgen.User, keyID int32) (*dbgen.APIKey, *common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	var oldKey *dbgen.APIKey

	// to rotate we would want to drop old key from cache immediately (if we don't, not a big deal actually)
	// the reason we ONLY check in cache is because rotation is only available from when user opens settings
	// which means to show them the keys we should put them all in cache first when reading
	userKeysCacheKey := UserAPIKeysCacheKey(user.ID)
	if keys, err := FetchCachedArray[dbgen.APIKey](ctx, impl.cache, userKeysCacheKey); err == nil {
		if index := slices.IndexFunc(keys, func(key *dbgen.APIKey) bool { return key.ID == keyID }); index != -1 {
			oldKey = keys[index]
			secret := UUIDToSecret(oldKey.ExternalID)
			cacheKey := APIKeyCacheKey(secret)
			_ = impl.cache.Delete(ctx, cacheKey)
		} else {
			slog.WarnContext(ctx, "Old key not found in cached user keys", "userID", user.ID, "keyID", keyID)
		}
	}

	key, err := impl.querier.RotateAPIKey(ctx, &dbgen.RotateAPIKeyParams{
		ID:     keyID,
		UserID: Int(user.ID),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			slog.ErrorContext(ctx, "Failed to find API Key", "keyID", keyID, "userID", user.ID)
			return nil, nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to rotate API key", "keyID", keyID, "userID", user.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Rotated API Key", "keyID", keyID, "userID", user.ID)

	var auditEvent *common.AuditLogEvent

	if key != nil {
		secret := UUIDToSecret(key.ExternalID)
		cacheKey := APIKeyCacheKey(secret)
		_ = impl.cache.SetEx(ctx, cacheKey, key, apiKeyTTL, defaultCacheRefresh)

		auditEvent = newUpdateAPIKeyAuditLogEvent(user, oldKey, key)
	}

	_ = impl.cache.Delete(ctx, userKeysCacheKey)

	return key, auditEvent, nil
}

func (impl *BusinessStoreImpl) DeleteAPIKey(ctx context.Context, user *dbgen.User, keyID int32) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	key, err := impl.querier.DeleteAPIKey(ctx, &dbgen.DeleteAPIKeyParams{
		ID:     keyID,
		UserID: Int(user.ID),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			slog.ErrorContext(ctx, "Failed to find API Key", "keyID", keyID, "userID", user.ID)
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to delete API key", "keyID", keyID, "userID", user.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Deleted API Key", "keyID", keyID, "userID", user.ID)

	// invalidate keys cache
	if key != nil {
		secret := UUIDToSecret(key.ExternalID)
		cacheKey := APIKeyCacheKey(secret)
		_ = impl.cache.Delete(ctx, cacheKey)
	}

	_ = impl.cache.Delete(ctx, UserAPIKeysCacheKey(user.ID))

	auditEvent := newAPIKeyAuditLogEvent(user, key, common.AuditLogActionDelete, "")

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) DeleteExpiredAPIKeys(ctx context.Context, before time.Time) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	externalIDs, err := impl.querier.DeleteExpiredAPIKeys(ctx, Timestampz(before))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to delete expired API keys", common.ErrAttr(err))
		return err
	}

	for _, externalID := range externalIDs {
		_ = impl.cache.Delete(ctx, APIKeyCacheKey(UUIDToSecret(externalID)))
	}
	slog.Log(ctx, common.LevelTrace, "Deleted expired API keys", "affected", len(externalIDs))
	return nil
}

func (impl *BusinessStoreImpl) UpdateAPIKeysLastUsedAt(ctx context.Context, apiKeyIDs []int32) error {
	if len(apiKeyIDs) == 0 {
		return nil
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.UpdateAPIKeysLastUsedAt(ctx, apiKeyIDs)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to update API keys last used at", "count", len(apiKeyIDs), common.ErrAttr(err))
		return err
	}

	slog.DebugContext(ctx, "Updated API keys last used at", "count", len(apiKeyIDs), "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) GetCachedEdgeSettingsBySitekey(ctx context.Context, sitekey string) (*dbgen.GetEdgeSettingsBySitekeyRow, bool, error) {
	if sitekey == TestPropertySitekey {
		return nil, false, ErrTestProperty
	}

	if !CanBeValidSitekey(sitekey) {
		return nil, false, ErrInvalidInput
	}

	reader := &CachedRefreshReader[string, dbgen.GetEdgeSettingsBySitekeyRow]{
		Key:          sitekey,
		Cache:        impl.cache,
		CacheKeyFunc: EdgeSettingsBySitekeyCacheKey,
	}
	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) RetrieveEdgeSettingsBySitekey(ctx context.Context, sitekey string, skipCache bool) (*dbgen.GetEdgeSettingsBySitekeyRow, error) {
	if sitekey == TestPropertySitekey {
		return nil, ErrTestProperty
	}

	if !CanBeValidSitekey(sitekey) {
		return nil, ErrInvalidInput
	}

	reader := &StoreOneReader[pgtype.UUID, dbgen.GetEdgeSettingsBySitekeyRow]{
		CacheKey:    EdgeSettingsBySitekeyCacheKey(sitekey),
		Cache:       impl.cache,
		TTL:         propertyTTL,
		Refresh:     defaultCacheRefresh,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetEdgeSettingsBySitekey
		reader.QueryKeyFunc = queryKeySitekeyUUID
	}

	var settings *dbgen.GetEdgeSettingsBySitekeyRow
	var err error
	if skipCache {
		settings, err = reader.Query(ctx)
	} else {
		settings, err = reader.Read(ctx)
	}

	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, ErrNegativeCacheHit) {
		return nil, ErrRecordNotFound
	}

	return settings, err
}

func (impl *BusinessStoreImpl) UpdateEdgeSettings(
	ctx context.Context,
	org *dbgen.Organization,
	user *dbgen.User,
	property *dbgen.Property,
	mode dbgen.EdgeWidgetStartMode,
) (*dbgen.EdgePropertySettings, *common.AuditLogEvent, error) {
	if org == nil || user == nil || property == nil || (mode != "" && mode != dbgen.EdgeWidgetStartModeClick && mode != dbgen.EdgeWidgetStartModeLoad) {
		return nil, nil, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}
	row, err := impl.querier.UpsertEdgeSettings(ctx, &dbgen.UpsertEdgeSettingsParams{
		PropertyID: property.ID, OrgID: Int(org.ID), UserID: Int(user.ID),
		EdgeWidgetStartMode: dbgen.NullEdgeWidgetStartMode{EdgeWidgetStartMode: mode, Valid: mode != ""},
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, ErrPermissions
		}
		slog.ErrorContext(ctx, "Failed to update edge settings", "propID", property.ID, common.ErrAttr(err))
		return nil, nil, err
	}
	_ = impl.cache.Delete(ctx, propertyAuditLogsCacheKey(property.ID))
	settings := &dbgen.EdgePropertySettings{PropertyID: row.PropertyID, ExternalID: row.ExternalID, EdgeWidgetStartMode: row.EdgeWidgetStartMode, UpdatedAt: row.UpdatedAt}
	cacheKey := EdgeSettingsBySitekeyCacheKey(UUIDToSiteKey(settings.ExternalID))
	if property.EdgeTokenValidityInterval > 0 {
		cached := &dbgen.GetEdgeSettingsBySitekeyRow{
			PropertyID:          settings.PropertyID,
			ExternalID:          settings.ExternalID,
			EdgeWidgetStartMode: settings.EdgeWidgetStartMode,
			UpdatedAt:           settings.UpdatedAt,
			Domain:              property.Domain,
			Challenge:           property.Challenge,
		}
		_ = impl.cache.SetEx(ctx, cacheKey, cached, propertyTTL, defaultCacheRefresh)
	} else {
		_ = impl.cache.Delete(ctx, cacheKey)
	}
	var event *common.AuditLogEvent
	if row.OldEdgeWidgetStartMode != row.EdgeWidgetStartMode {
		event = newUpdateEdgeSettingsAuditLogEvent(property, row.OldEdgeWidgetStartMode, row.EdgeWidgetStartMode, user)
	}
	return settings, event, nil
}

func (impl *BusinessStoreImpl) RetrieveEdgeSettingsBySitekeys(ctx context.Context, sitekeys map[string]uint, minMissingCount uint) ([]*dbgen.GetEdgeSettingsBySitekeyRow, error) {
	reader := &StoreBulkReader[string, pgtype.UUID, dbgen.GetEdgeSettingsBySitekeyRow]{
		ArgFunc: func(settings *dbgen.GetEdgeSettingsBySitekeyRow) string { return UUIDToSiteKey(settings.ExternalID) },
		Cache:   impl.cache, CacheKeyFunc: EdgeSettingsBySitekeyCacheKey, QueryKeyFunc: stringKeySitekeyUUID,
		MinMissingCount: minMissingCount, DropInvalid: true,
	}
	if impl.querier != nil {
		reader.QueryFunc = func(ctx context.Context, keys []pgtype.UUID) ([]*dbgen.GetEdgeSettingsBySitekeyRow, error) {
			rows, err := impl.querier.GetEdgeSettingsBySitekeys(ctx, keys)
			if err != nil {
				return nil, err
			}
			settings := make([]*dbgen.GetEdgeSettingsBySitekeyRow, len(rows))
			for i, row := range rows {
				settings[i] = (*dbgen.GetEdgeSettingsBySitekeyRow)(row)
			}
			return settings, nil
		}
	}
	cached, items, err := reader.Read(ctx, sitekeys)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		_ = impl.cache.SetEx(ctx, EdgeSettingsBySitekeyCacheKey(UUIDToSiteKey(item.ExternalID)), item, propertyTTL, defaultCacheRefresh)
	}
	return append(cached, items...), nil
}
