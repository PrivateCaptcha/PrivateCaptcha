package db

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/net/publicsuffix"
)

const (
	// NOTE: this is the time during which changes to difficulty will propagate when we have multiple API nodes
	propertyTTL              = 1 * time.Hour
	MaxOrgPropertiesPageSize = 50
	maxPropertyNameLength    = 255
	maxPropertyDomainLength  = 255
)

var invalidPropertyID int32 = -1

type OrgPropertiesSort string

const (
	OrgPropertiesSortDateAscending  OrgPropertiesSort = "date_asc"
	OrgPropertiesSortDateDescending OrgPropertiesSort = "date_desc"
	OrgPropertiesSortNameAscending  OrgPropertiesSort = "name_asc"
	OrgPropertiesSortNameDescending OrgPropertiesSort = "name_desc"
)

var orgPropertiesSorts = [...]OrgPropertiesSort{
	OrgPropertiesSortDateAscending,
	OrgPropertiesSortDateDescending,
	OrgPropertiesSortNameAscending,
	OrgPropertiesSortNameDescending,
}

func ParseOrgPropertiesSort(value string) OrgPropertiesSort {
	sort := OrgPropertiesSort(value)
	switch sort {
	case OrgPropertiesSortDateAscending,
		OrgPropertiesSortDateDescending,
		OrgPropertiesSortNameAscending,
		OrgPropertiesSortNameDescending:
		return sort
	default:
		return OrgPropertiesSortDateAscending
	}
}

// NOTE: we must pass propertyID pointer non-nil ONLY in "public" APIs
func (impl *BusinessStoreImpl) invalidateOrgPropertiesCache(ctx context.Context, orgID int32, propertyID *int32) {
	for _, sort := range orgPropertiesSorts {
		cacheKey := orgPropertiesCacheKey(orgID, sort)

		if propertyID == nil {
			if properties, err := FetchCachedArray[dbgen.Property](ctx, impl.cache, cacheKey); err == nil {
				for _, property := range properties {
					impl.invalidatePropertyCache(ctx, property)
				}
			}
		} else if *propertyID > 0 {
			if property, err := FetchCachedOne[dbgen.Property](ctx, impl.cache, PropertyByIDCacheKey(*propertyID)); err == nil {
				impl.invalidatePropertyCache(ctx, property)
			}
		}

		_ = impl.cache.Delete(ctx, cacheKey)
	}
}

func (impl *BusinessStoreImpl) RetrievePropertyBySitekey(ctx context.Context, sitekey string) (*dbgen.Property, error) {
	reader := &StoreOneReader[pgtype.UUID, dbgen.Property]{
		CacheKey:    PropertyBySitekeyCacheKey(sitekey),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryFunc = func(ctx context.Context, externalID pgtype.UUID) (*dbgen.Property, error) {
			property, err := impl.querier.GetPropertyByExternalID(ctx, externalID)
			if err != nil {
				return nil, err
			}
			normalizePropertyDomain(ctx, property)
			return property, nil
		}
		reader.QueryKeyFunc = queryKeySitekeyUUID
	}

	property, err := reader.Read(ctx)
	if err != nil {
		return nil, err
	}

	if !property.Enabled {
		slog.WarnContext(ctx, "Property is disabled", "propID", property.ID)
		return property, ErrDisabled
	}

	if property.DeletedAt.Valid {
		slog.WarnContext(ctx, "Property is soft-deleted", "propID", property.ID, "deletedAt", property.DeletedAt.Time)
		return property, ErrSoftDeleted
	}

	// at least verification codepath depends on warm by-ID cache for property
	_ = impl.cache.Set(ctx, PropertyByIDCacheKey(property.ID), property)

	return property, nil
}

func (impl *BusinessStoreImpl) RetrievePropertiesBySitekey(ctx context.Context, sitekeys map[string]uint, minMissingCount uint) ([]*dbgen.Property, error) {
	reader := &StoreBulkReader[string, pgtype.UUID, dbgen.Property]{
		ArgFunc:         propertySitekeyFunc,
		Cache:           impl.cache,
		CacheKeyFunc:    PropertyBySitekeyCacheKey,
		QueryKeyFunc:    stringKeySitekeyUUID,
		MinMissingCount: minMissingCount,
		DropInvalid:     true,
	}

	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetPropertiesByExternalID
	}

	cached, items, err := reader.Read(ctx, sitekeys)
	if err != nil {
		return nil, err
	}

	for _, item := range items {
		normalizePropertyDomain(ctx, item)
		sitekey := UUIDToSiteKey(item.ExternalID)
		cacheKey := PropertyBySitekeyCacheKey(sitekey)
		_ = impl.cache.SetEx(ctx, cacheKey, item, propertyTTL, defaultCacheRefresh)
	}

	result := cached
	result = append(result, items...)
	return result, nil
}

// this is pretty much a copy paste of RetrievePropertiesBySitekey
func (impl *BusinessStoreImpl) RetrievePropertiesByID(ctx context.Context, batch map[int32]uint) ([]*dbgen.Property, error) {
	reader := &StoreBulkReader[int32, int32, dbgen.Property]{
		ArgFunc:      propertyIDFunc,
		Cache:        impl.cache,
		CacheKeyFunc: PropertyByIDCacheKey,
		QueryKeyFunc: IdentityKeyFunc[int32],
		DropInvalid:  true,
	}

	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetPropertiesByID
	}

	cached, items, err := reader.Read(ctx, batch)
	if err != nil {
		return nil, err
	}

	for _, item := range items {
		normalizePropertyDomain(ctx, item)
		sitekey := UUIDToSiteKey(item.ExternalID)
		cacheKey := PropertyBySitekeyCacheKey(sitekey)
		_ = impl.cache.SetEx(ctx, cacheKey, item, propertyTTL, defaultCacheRefresh)
	}

	result := cached
	result = append(result, items...)
	return result, nil
}

func (impl *BusinessStoreImpl) cacheProperty(ctx context.Context, property *dbgen.Property) {
	if property == nil {
		return
	}

	normalizePropertyDomain(ctx, property)
	key := PropertyByIDCacheKey(property.ID)
	_ = impl.cache.Set(ctx, key, property)
	sitekey := UUIDToSiteKey(property.ExternalID)
	_ = impl.cache.SetEx(ctx, PropertyBySitekeyCacheKey(sitekey), property, propertyTTL, defaultCacheRefresh)
}

func (impl *BusinessStoreImpl) deleteCachedProperty(ctx context.Context, property *dbgen.Property) {
	if property == nil {
		return
	}

	// invalidate org properties in cache as we just deleted a property
	impl.invalidateOrgPropertiesCache(ctx, property.OrgID.Int32, &property.ID)

	_ = impl.cache.Delete(ctx, orgPropertiesCountCacheKey(property.OrgID.Int32))
	impl.invalidateOrganizationStatsCache(ctx, property.OrgOwnerID.Int32)
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(property.CreatorID.Int32))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(property.OrgOwnerID.Int32))

	// cache mostly used in API server
	sitekey := UUIDToSiteKey(property.ExternalID)
	_ = impl.cache.SetMissing(ctx, PropertyBySitekeyCacheKey(sitekey))
	_ = impl.cache.SetMissing(ctx, EdgeSettingsBySitekeyCacheKey(sitekey))
	_ = impl.cache.SetMissing(ctx, PropertyByIDCacheKey(property.ID))
}

func (impl *BusinessStoreImpl) invalidatePropertyCache(ctx context.Context, property *dbgen.Property) {
	if property == nil {
		return
	}

	sitekey := UUIDToSiteKey(property.ExternalID)
	_ = impl.cache.Delete(ctx, PropertyBySitekeyCacheKey(sitekey))
	_ = impl.cache.Delete(ctx, EdgeSettingsBySitekeyCacheKey(sitekey))
	_ = impl.cache.Delete(ctx, PropertyByIDCacheKey(property.ID))
}

func (impl *BusinessStoreImpl) GetCachedOrgProperties(ctx context.Context, orgID int32) ([]*dbgen.Property, error) {
	return FetchCachedArray[dbgen.Property](ctx, impl.cache, orgPropertiesCacheKey(orgID, OrgPropertiesSortDateAscending))
}

func (impl *BusinessStoreImpl) retrieveOrgProperty(ctx context.Context, orgID, propID int32) (*dbgen.Property, error) {
	cacheKey := PropertyByIDCacheKey(propID)

	if prop, err := FetchCachedOne[dbgen.Property](ctx, impl.cache, cacheKey); err == nil {
		return prop, nil
	} else if err == ErrNegativeCacheHit {
		return nil, ErrNegativeCacheHit
	}

	if properties, err := FetchCachedArray[dbgen.Property](ctx, impl.cache, orgPropertiesCacheKey(orgID, OrgPropertiesSortDateAscending)); err == nil {
		if index := slices.IndexFunc(properties, func(p *dbgen.Property) bool { return p.ID == propID }); index != -1 {
			property := new(dbgen.Property)
			*property = *properties[index]
			impl.cacheProperty(ctx, property)
			return property, nil
		}
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	property, err := impl.querier.GetPropertyByID(ctx, propID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			_ = impl.cache.SetMissing(ctx, cacheKey)
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve property by ID", "propID", propID, common.ErrAttr(err))

		return nil, err
	}

	impl.cacheProperty(ctx, property)

	return property, nil
}

func (impl *BusinessStoreImpl) FindOrgProperty(ctx context.Context, name string, org *dbgen.Organization) (*dbgen.Property, error) {
	if (org == nil) || (len(name) == 0) {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	property, err := impl.querier.GetOrgPropertyByName(ctx, &dbgen.GetOrgPropertyByNameParams{
		OrgID: Int(org.ID),
		Name:  name,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve property by name", "name", name, common.ErrAttr(err))

		return nil, err
	}

	return property, nil
}

// BackfillPropertyDomains processes at most limit batches. A zero limit runs until no rows remain.
func (impl *BusinessStoreImpl) BackfillPropertyDomains(ctx context.Context, batchSize, limit int32) error {
	if batchSize <= 0 || limit < 0 {
		return ErrInvalidInput
	}
	if impl.querier == nil {
		return ErrMaintenance
	}

	query := &dbgen.GetPropertyDomainsToNormalizeParams{BatchSize: batchSize}
	var total, skipped int64
	for batches := int32(0); limit == 0 || batches < limit; batches++ {
		batch, err := impl.querier.GetPropertyDomainsToNormalize(ctx, query)
		if err != nil {
			return err
		}
		if batch.BatchCount == 0 {
			slog.InfoContext(ctx, "Property domain backfill complete", "processed", total, "skipped", skipped)
			return nil
		}
		for i, domain := range batch.Domains {
			ascii := propertyDomainOverride(ctx, domain)
			if !ascii.Valid {
				// Keep the original domain and mark it checked so limited runs can advance.
				ascii = Text("")
				skipped++
			}
			batch.Domains[i] = ascii.String
		}
		if len(batch.Ids) > 0 {
			if err := impl.querier.BackfillPropertyDomains(ctx, &dbgen.BackfillPropertyDomainsParams{
				Ids:     batch.Ids,
				Domains: batch.Domains,
			}); err != nil {
				return err
			}
		}
		query.AfterID = batch.LastID
		total += batch.BatchCount
		slog.DebugContext(ctx, "Backfilled property domains", "lastID", batch.LastID, "processed", total)
	}
	slog.InfoContext(ctx, "Property domain backfill reached batch limit", "limit", limit, "processed", total, "skipped", skipped)
	return nil
}

func (impl *BusinessStoreImpl) CreateNewProperty(ctx context.Context, params *dbgen.CreatePropertyParams, org *dbgen.Organization) (*dbgen.Property, *common.AuditLogEvent, error) {
	if params == nil || params.Name == "" {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	params.OrgID = Int(org.ID)
	params.OrgOwnerID = org.UserID
	params.Domain = PropertyDomainForStorage(params.Domain)
	params.DomainASCII = propertyDomainOverride(ctx, params.Domain)

	property, err := impl.querier.CreateProperty(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create property in DB", "name", params.Name, "org", params.OrgID, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Created new property", "id", property.ID, "name", params.Name, "org", params.OrgID)

	// invalidate org properties in cache as we just created a new property
	impl.invalidateOrgPropertiesCache(ctx, params.OrgID.Int32, &invalidPropertyID)
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(property.CreatorID.Int32))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(property.OrgOwnerID.Int32))
	_ = impl.cache.Delete(ctx, orgPropertiesCountCacheKey(property.OrgID.Int32))
	impl.invalidateOrganizationStatsCache(ctx, property.OrgOwnerID.Int32)

	impl.cacheProperty(ctx, property)

	auditEvent := newCreatePropertyAuditLogEvent(property, org)

	return property, auditEvent, nil
}

func (impl *BusinessStoreImpl) GetCachedPropertyByID(ctx context.Context, propertyID int32) (*dbgen.Property, error) {
	return FetchCachedOne[dbgen.Property](ctx, impl.cache, PropertyByIDCacheKey(propertyID))
}

func createPropertyFromUpdate(row *dbgen.UpdatePropertyRow) *dbgen.Property {
	return &dbgen.Property{
		ID:                        row.ID,
		Name:                      row.Name,
		ExternalID:                row.ExternalID,
		OrgID:                     row.OrgID,
		CreatorID:                 row.CreatorID,
		OrgOwnerID:                row.OrgOwnerID,
		Domain:                    row.Domain,
		DomainASCII:               row.DomainASCII,
		Level:                     row.Level,
		Salt:                      row.Salt,
		Growth:                    row.Growth,
		CreatedAt:                 row.CreatedAt,
		UpdatedAt:                 row.UpdatedAt,
		DeletedAt:                 row.DeletedAt,
		ValidityInterval:          row.ValidityInterval,
		EdgeTokenValidityInterval: row.EdgeTokenValidityInterval,
		AllowSubdomains:           row.AllowSubdomains,
		AllowLocalhost:            row.AllowLocalhost,
		MaxReplayCount:            row.MaxReplayCount,
		Enabled:                   row.Enabled,
		ShowNotice:                row.ShowNotice,
		Challenge:                 row.Challenge,
	}
}

func (impl *BusinessStoreImpl) UpdateProperty(ctx context.Context, org *dbgen.Organization, user *dbgen.User, params *dbgen.UpdatePropertyParams) (*dbgen.Property, *common.AuditLogEvent, error) {
	if (params == nil) || (user == nil) {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	params.CreatorID = Int(user.ID)
	if org != nil {
		params.OrgID = Int(org.ID)
	}

	updatedProperty, err := impl.querier.UpdateProperty(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			plog := slog.With("propID", params.ID, "userID", user.ID)
			if property, err := FetchCachedOne[dbgen.Property](ctx, impl.cache, PropertyByIDCacheKey(params.ID)); err == nil {
				plog = plog.With("orgOwnerID", property.OrgOwnerID.Int32, "creatorID", property.CreatorID.Int32)
			}
			plog.WarnContext(ctx, "Cannot update property in DB")

			return nil, nil, ErrPermissions
		}

		slog.ErrorContext(ctx, "Failed to update property in DB", "name", params.Name, "propID", params.ID, "userID", user.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Updated property", "name", updatedProperty.Name, "propID", updatedProperty.ID)

	cacheProperty := createPropertyFromUpdate(updatedProperty)
	// invalidate org properties in cache as we just created a new property
	impl.invalidateOrgPropertiesCache(ctx, updatedProperty.OrgID.Int32, &updatedProperty.ID)
	impl.cacheProperty(ctx, cacheProperty)
	_ = impl.cache.Delete(ctx, propertyAuditLogsCacheKey(updatedProperty.ID))
	if (updatedProperty.EdgeTokenValidityInterval != updatedProperty.OldEdgeTokenValidityInterval) ||
		(updatedProperty.Challenge != updatedProperty.OldChallenge) {
		_ = impl.cache.Delete(ctx, EdgeSettingsBySitekeyCacheKey(UUIDToSiteKey(cacheProperty.ExternalID)))
	}

	auditEvent := newUpdatePropertyAuditLogEvent(cacheProperty, updatedProperty, org, user)

	return cacheProperty, auditEvent, nil
}

func (impl *BusinessStoreImpl) checkAttachedFormLazy(ctx context.Context, orgID, propertyID int32, propertyName string) bool {
	if forms, err := FetchCachedArray[dbgen.Form](ctx, impl.cache, OrgFormsCacheKey(orgID, orgFormsCacheKeyStr)); err == nil {
		if index := slices.IndexFunc(forms, func(f *dbgen.Form) bool { return f.PropertyID == propertyID }); index != -1 {
			return true
		}
	}

	if strings.HasSuffix(propertyName, formPropertyNameSuffix) && (impl.querier != nil) {
		if _, err := impl.querier.GetFormByPropertyID(ctx, propertyID); err == nil {
			return true
		}
	}

	return false
}

func (impl *BusinessStoreImpl) SoftDeleteProperty(ctx context.Context, prop *dbgen.Property, org *dbgen.Organization, user *dbgen.User) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	if impl.checkAttachedFormLazy(ctx, prop.OrgID.Int32, prop.ID, prop.Name) {
		slog.WarnContext(ctx, "Cannot delete property attached to form", "propID", prop.ID)
		return nil, ErrPropertyAttachedToForm
	}

	property, err := impl.querier.SoftDeleteProperty(ctx, prop.ID)
	if err != nil {
		if _, formErr := impl.querier.GetFormByPropertyID(ctx, prop.ID); formErr == nil {
			slog.WarnContext(ctx, "Cannot delete property attached to form", "propID", prop.ID)
			return nil, ErrPropertyAttachedToForm
		}
		slog.ErrorContext(ctx, "Failed to mark property as deleted in DB", "propID", prop.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Soft-deleted property", "propID", prop.ID)

	impl.deleteCachedProperty(ctx, property)
	auditEvent := newDeletePropertyAuditLogEvent(prop, org, user)

	return auditEvent, nil
}

// NOTE: permissions check is bleeding into SQL query here as we're optimizing round trips to DB
func (impl *BusinessStoreImpl) SoftDeleteProperties(ctx context.Context, ids []int32, user *dbgen.User, org *dbgen.Organization) (map[int32]struct{}, []*common.AuditLogEvent, error) {
	if len(ids) == 0 {
		return map[int32]struct{}{}, []*common.AuditLogEvent{}, nil
	}

	if user == nil {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	params := &dbgen.SoftDeletePropertiesParams{
		Column1:   ids,
		CreatorID: Int(user.ID),
	}

	if org != nil {
		params.OrgID = Int(org.ID)
	}

	properties, err := impl.querier.SoftDeleteProperties(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			slog.WarnContext(ctx, "Failed to mark properties as deleted in DB", "count", len(ids), common.ErrAttr(err))
			return nil, nil, ErrPermissions
		}

		slog.ErrorContext(ctx, "Failed to mark properties as deleted in DB", "count", len(ids), common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Soft-deleted properties", "count", len(properties))

	auditEvents := make([]*common.AuditLogEvent, 0, len(properties))
	deletedIDs := make(map[int32]struct{}, len(properties))

	for _, property := range properties {
		impl.deleteCachedProperty(ctx, property)
		auditEvents = append(auditEvents, newDeletePropertyAuditLogEvent(property, nil /*org*/, user))
		deletedIDs[property.ID] = struct{}{}
	}

	return deletedIDs, auditEvents, nil
}

type orgPropertiesQueryParams struct {
	OrgID  int32
	Offset int32
	Limit  int32
	Sort   OrgPropertiesSort
}

func (impl *BusinessStoreImpl) queryOrgProperties(ctx context.Context, params *orgPropertiesQueryParams) ([]*dbgen.Property, error) {
	var properties []*dbgen.Property
	var err error
	switch params.Sort {
	case OrgPropertiesSortDateDescending:
		properties, err = impl.querier.GetOrgPropertiesByDateDescending(ctx, &dbgen.GetOrgPropertiesByDateDescendingParams{
			OrgID:  Int(params.OrgID),
			Offset: params.Offset,
			Limit:  params.Limit,
		})
	case OrgPropertiesSortNameAscending:
		properties, err = impl.querier.GetOrgPropertiesByNameAscending(ctx, &dbgen.GetOrgPropertiesByNameAscendingParams{
			OrgID:  Int(params.OrgID),
			Offset: params.Offset,
			Limit:  params.Limit,
		})
	case OrgPropertiesSortNameDescending:
		properties, err = impl.querier.GetOrgPropertiesByNameDescending(ctx, &dbgen.GetOrgPropertiesByNameDescendingParams{
			OrgID:  Int(params.OrgID),
			Offset: params.Offset,
			Limit:  params.Limit,
		})
	default:
		properties, err = impl.querier.GetOrgPropertiesByDateAscending(ctx, &dbgen.GetOrgPropertiesByDateAscendingParams{
			OrgID:  Int(params.OrgID),
			Offset: params.Offset,
			Limit:  params.Limit,
		})
	}
	if err != nil {
		return nil, err
	}
	return properties, nil
}

func (impl *BusinessStoreImpl) RetrieveOrgProperties(ctx context.Context, org *dbgen.Organization, sort OrgPropertiesSort, offset, limit int) ([]*dbgen.Property, bool, error) {
	if (offset < 0) || (offset > math.MaxInt32) || (limit <= 0) {
		return nil, false, ErrInvalidInput
	}

	sort = ParseOrgPropertiesSort(string(sort))
	params := &orgPropertiesQueryParams{
		OrgID:  org.ID,
		Offset: int32(offset),
		Limit:  MaxOrgPropertiesPageSize + 1,
		Sort:   sort,
	}

	if offset == 0 {
		reader := &StoreArrayReader[*orgPropertiesQueryParams, dbgen.Property]{
			CacheKey:    orgPropertiesCacheKey(org.ID, sort),
			Cache:       impl.cache,
			DropInvalid: true,
		}

		if impl.querier != nil {
			reader.QueryKeyFunc = func(CacheKey) (*orgPropertiesQueryParams, error) { return params, nil }
			reader.QueryFunc = impl.queryOrgProperties
		}

		properties, err := reader.Read(ctx)
		if err != nil {
			return nil, false, err
		}

		finalProperties := properties[:min(len(properties), limit, MaxOrgPropertiesPageSize)]

		return finalProperties, len(properties) > len(finalProperties), nil
	}

	if impl.querier == nil {
		return nil, false, ErrMaintenance
	}

	actualLimit := min(MaxOrgPropertiesPageSize, limit)
	params.Limit = int32(actualLimit) + 1

	properties, err := impl.queryOrgProperties(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve org properties", "sort", sort, "offset", offset, "limit", actualLimit, "orgID", org.ID, common.ErrAttr(err))
		return nil, false, err
	}

	slog.DebugContext(ctx, "Retrieved org properties", "sort", sort, "offset", offset, "limit", actualLimit, "orgID", org.ID, "count", len(properties))

	return properties[:min(len(properties), actualLimit)], len(properties) == int(params.Limit), nil
}

func (impl *BusinessStoreImpl) RetrieveOrgPropertiesByDateAscending(ctx context.Context, org *dbgen.Organization, offset, limit int) ([]*dbgen.Property, bool, error) {
	return impl.RetrieveOrgProperties(ctx, org, OrgPropertiesSortDateAscending, offset, limit)
}

func (impl *BusinessStoreImpl) RetrieveSoftDeletedProperties(ctx context.Context, before time.Time, limit int32) ([]*dbgen.GetSoftDeletedPropertiesRow, error) {
	if before.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	properties, err := impl.querier.GetSoftDeletedProperties(ctx, &dbgen.GetSoftDeletedPropertiesParams{
		DeletedAt: Timestampz(before),
		Limit:     limit,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve soft deleted properties", "before", before, common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Fetched soft-deleted properties", "count", len(properties), "before", before)

	return properties, nil
}

func (impl *BusinessStoreImpl) DeleteProperties(ctx context.Context, ids []int32) error {
	if len(ids) == 0 {
		slog.WarnContext(ctx, "No properties to delete")
		return nil
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.DeleteProperties(ctx, ids)

	if err != nil {
		slog.ErrorContext(ctx, "Failed to delete properties", "count", len(ids), common.ErrAttr(err))
		return err
	}

	slog.InfoContext(ctx, "Deleted properties", "count", len(ids), "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) RetrieveProperties(ctx context.Context, limit int) ([]*dbgen.Property, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	properties, err := impl.querier.GetProperties(ctx, int32(limit))

	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve properties", common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Fetched properties", "count", len(properties))

	return properties, nil
}

func (impl *BusinessStoreImpl) RetrieveUserPropertiesCount(ctx context.Context, userID int32) (int64, error) {
	if impl.querier == nil {
		return 0, ErrMaintenance
	}

	cacheKey := userPropertiesCountCacheKey(userID)
	if count, err := FetchCachedOne[int64](ctx, impl.cache, cacheKey); err == nil {
		return *count, nil
	}

	count, err := impl.querier.GetUserPropertiesCount(ctx, Int(userID))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve user properties count", "userID", userID, common.ErrAttr(err))
		return 0, err
	}

	slog.DebugContext(ctx, "Fetched user properties count", "userID", userID, "count", count)

	const propertiesCountTTL = 5 * time.Minute
	c := new(int64)
	*c = count
	_ = impl.cache.SetEx(ctx, cacheKey, c, propertiesCountTTL, defaultCacheRefresh)

	return count, nil
}

func (impl *BusinessStoreImpl) GetCachedPropertyBySitekey(ctx context.Context, sitekey string) (*dbgen.Property, bool, error) {
	if sitekey == TestPropertySitekey {
		return nil, false, ErrTestProperty
	}

	// this check is important to keep as we depend on it at least in Sitekey() middleware
	if !CanBeValidSitekey(sitekey) {
		return nil, false, ErrInvalidInput
	}

	reader := &CachedRefreshReader[string, dbgen.Property]{
		Key:          sitekey,
		Cache:        impl.cache,
		CacheKeyFunc: PropertyBySitekeyCacheKey,
	}

	// we should NOT check for soft-deleted state because soft-deleted properties are deleted from cache in the first place
	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) RetrieveOrgProperty(ctx context.Context, org *dbgen.Organization, propID int32) (*dbgen.Property, error) {
	property, err := impl.retrieveOrgProperty(ctx, org.ID, propID)
	if err != nil {
		return nil, err
	}

	if !property.OrgID.Valid || (property.OrgID.Int32 != org.ID) {
		slog.ErrorContext(ctx, "Property org does not match", "propertyOrgID", property.OrgID.Int32, "orgID", org.ID)
		return nil, ErrPermissions
	}

	if property.DeletedAt.Valid {
		slog.WarnContext(ctx, "Property is soft-deleted", "propID", propID, "deletedAt", property.DeletedAt.Time)
		return property, ErrSoftDeleted
	}

	return property, nil
}

func (impl *BusinessStoreImpl) MoveProperty(ctx context.Context, user *dbgen.User, property *dbgen.Property, org *dbgen.GetUserOrganizationsRow) (*dbgen.Property, *common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	if property.OrgID.Int32 == org.Organization.ID {
		slog.WarnContext(ctx, "Property is already in the destination org", "propID", property.ID, "orgID", property.OrgID.Int32)
		return nil, nil, ErrInvalidInput
	}

	if impl.checkAttachedFormLazy(ctx, property.OrgID.Int32, property.ID, property.Name) {
		slog.WarnContext(ctx, "Cannot move property attached to form", "propID", property.ID)
		return nil, nil, ErrPropertyAttachedToForm
	}

	oldOrgID := property.OrgID.Int32

	updatedProperty, err := impl.querier.MoveProperty(ctx, &dbgen.MovePropertyParams{
		ID:         property.ID,
		OrgID:      Int(org.Organization.ID),
		OrgOwnerID: org.Organization.UserID,
		UserID:     Int(user.ID),
	})
	if err != nil {
		if _, formErr := impl.querier.GetFormByPropertyID(ctx, property.ID); formErr == nil {
			slog.WarnContext(ctx, "Cannot move property attached to form", "propID", property.ID)
			return nil, nil, ErrPropertyAttachedToForm
		}
		slog.ErrorContext(ctx, "Failed to move property to another org", "propID", property.ID, "oldOrgID", property.OrgID.Int32, "newOrgID", org.Organization.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Moved property to another org", "propID", property.ID, "oldOrgID", property.OrgID.Int32, "newOrgID", org.Organization.ID)

	// Invalidate cache for both old and new organizations
	impl.invalidateOrgPropertiesCache(ctx, oldOrgID, &property.ID)
	impl.invalidateOrgPropertiesCache(ctx, updatedProperty.OrgID.Int32, &property.ID)
	_ = impl.cache.Delete(ctx, orgPropertiesCountCacheKey(oldOrgID))
	_ = impl.cache.Delete(ctx, orgPropertiesCountCacheKey(updatedProperty.OrgID.Int32))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(property.OrgOwnerID.Int32))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(updatedProperty.OrgOwnerID.Int32))

	impl.invalidateOrganizationStatsCache(ctx, property.OrgOwnerID.Int32)
	impl.invalidateOrganizationStatsCache(ctx, updatedProperty.OrgOwnerID.Int32)

	// and cache property
	impl.cacheProperty(ctx, updatedProperty)

	_ = impl.cache.Delete(ctx, EdgeSettingsBySitekeyCacheKey(UUIDToSiteKey(updatedProperty.ExternalID)))
	auditEvent := newMovePropertyAuditLogEvent(user, updatedProperty, oldOrgID, updatedProperty.OrgID.Int32)

	return updatedProperty, auditEvent, nil
}

func (impl *BusinessStoreImpl) ValidatePropertyName(ctx context.Context, name string, org *dbgen.Organization) common.StatusCode {
	if (len(name) == 0) || (len(name) > maxPropertyNameLength) {
		slog.WarnContext(ctx, "Name length is invalid", "length", len(name))

		if len(name) == 0 {
			return common.StatusPropertyNameEmptyError
		} else {
			return common.StatusPropertyNameTooLongError
		}
	}

	if pos, r := containsInvalidNameChars(name, "'-_.:()[]"); pos >= 0 {
		slog.WarnContext(ctx, "Name contains invalid characters", "position", pos, "rune", r)
		return common.StatusPropertyNameInvalidSymbolsError
	}

	if org != nil {
		if _, err := impl.FindOrgProperty(ctx, name, org); err != ErrRecordNotFound {
			slog.WarnContext(ctx, "Property already exists", "name", name, common.ErrAttr(err))
			return common.StatusPropertyNameDuplicateError
		}
	}

	return common.StatusOK
}

// ConfigureServiceDomains is called at startup with the hosts of the API, portal and CDN.
func (s *BusinessStore) ConfigureServiceDomains(ctx context.Context, hosts ...string) {
	var roots []string
	for _, host := range hosts {
		if host == "" || common.IsIPAddress(host) {
			continue
		}
		domain, _ := CanonicalPropertyDomain(ctx, host)
		if root, err := publicsuffix.EffectiveTLDPlusOne(domain); err == nil {
			domain = root
		}
		if domain != "" && !slices.Contains(roots, domain) {
			roots = append(roots, domain)
		}
	}
	s.defaultImpl.serviceDomains = roots
}

func (impl *BusinessStoreImpl) isServiceDomain(domain string) bool {
	for _, root := range impl.serviceDomains {
		if common.IsSubDomainOrDomain(domain, root) {
			return true
		}
	}
	return false
}

func (impl *BusinessStoreImpl) ValidatePropertyDomain(ctx context.Context, domain string, userID, orgID int32, isTrialing bool) common.StatusCode {
	if domain == "" {
		return common.StatusOK
	}
	if utf8.RuneCountInString(strings.TrimSuffix(domain, ".")) > maxPropertyDomainLength {
		return common.StatusPropertyDomainNameInvalidError
	}
	hostname, ok := CanonicalPropertyDomain(ctx, domain)
	if !ok {
		return common.StatusPropertyDomainNameInvalidError
	}
	reserved := impl.isServiceDomain(hostname)
	if !reserved && !isTrialing {
		return common.StatusOK
	}
	if impl.querier == nil {
		return common.StatusFailure
	}
	allowed, err := impl.querier.CheckPropertyDomainAllowed(ctx, &dbgen.CheckPropertyDomainAllowedParams{
		Hostname:       hostname,
		ParentDomains:  propertyParentDomains(hostname),
		CreatorID:      userID,
		OrgID:          orgID,
		ReservedDomain: reserved,
		PortalLoginID:  UUIDFromSiteKey(PortalLoginSitekey),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to check property domain", "orgID", orgID, common.ErrAttr(err))
		return common.StatusFailure
	}
	if !allowed {
		return common.StatusPropertyDomainTakenError
	}
	return common.StatusOK
}

func (impl *BusinessStoreImpl) RetrieveOrgPropertiesCount(ctx context.Context, orgID int32) (int64, error) {
	if impl.querier == nil {
		return 0, ErrMaintenance
	}

	cacheKey := orgPropertiesCountCacheKey(orgID)
	if count, err := FetchCachedOne[int64](ctx, impl.cache, cacheKey); err == nil {
		return *count, nil
	}

	count, err := impl.querier.GetOrgPropertiesCount(ctx, Int(orgID))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve org properties count", "orgID", orgID, common.ErrAttr(err))
		return 0, err
	}

	slog.DebugContext(ctx, "Fetched org properties count", "orgID", orgID, "count", count)

	const propertiesCountTTL = 5 * time.Minute
	c := new(int64)
	*c = count
	_ = impl.cache.SetEx(ctx, cacheKey, c, propertiesCountTTL, defaultCacheRefresh)

	return count, nil
}

func (impl *BusinessStoreImpl) RetrievePropertyAccessViolations(ctx context.Context, ids []int32, user *dbgen.User) (map[int32]struct{}, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	if user == nil {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	params := &dbgen.GetPropertyAccessViolationsParams{
		Column1: ids,
		UserID:  Int(user.ID),
	}

	violations, err := impl.querier.GetPropertyAccessViolations(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to get property access violations", "count", len(ids), "userID", user.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Retrieve property access violations", "count", len(violations))

	violationSet := make(map[int32]struct{}, len(violations))
	for _, v := range violations {
		violationSet[v] = struct{}{}
	}

	return violationSet, nil
}
