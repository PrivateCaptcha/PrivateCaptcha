package db

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	formTTL                = 1 * time.Hour
	orgFormsCacheKeyStr    = "0"
	formPropertyNameSuffix = " (form)"
	MaxFormURLLength       = 1024
)

var invalidFormID int32 = -1

// NOTE: we must pass formID pointer non-nil ONLY in "public" APIs
func (impl *BusinessStoreImpl) invalidateOrgFormsCache(ctx context.Context, orgID int32, formID *int32) {
	cacheKey := OrgFormsCacheKey(orgID, orgFormsCacheKeyStr)

	if formID == nil {
		if forms, err := FetchCachedArray[dbgen.Form](ctx, impl.cache, cacheKey); err == nil {
			for _, form := range forms {
				impl.invalidateFormCache(ctx, form)
			}
		}
	} else if *formID > 0 {
		if form, err := FetchCachedOne[dbgen.Form](ctx, impl.cache, formByIDCacheKey(*formID)); err == nil {
			impl.invalidateFormCache(ctx, form)
		}
	}

	_ = impl.cache.Delete(ctx, cacheKey)
}

func (impl *BusinessStoreImpl) retrieveOrgForm(ctx context.Context, orgID, formID int32) (*dbgen.Form, error) {
	cacheKey := formByIDCacheKey(formID)

	if form, err := FetchCachedOne[dbgen.Form](ctx, impl.cache, cacheKey); err == nil {
		return form, nil
	} else if err == ErrNegativeCacheHit {
		return nil, ErrNegativeCacheHit
	}

	if forms, err := FetchCachedArray[dbgen.Form](ctx, impl.cache, OrgFormsCacheKey(orgID, orgFormsCacheKeyStr)); err == nil {
		if index := slices.IndexFunc(forms, func(f *dbgen.Form) bool { return f.ID == formID }); index != -1 {
			form := forms[index]
			impl.cacheForm(ctx, form)
			return form, nil
		}
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	form, err := impl.querier.GetFormByID(ctx, formID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			_ = impl.cache.SetMissing(ctx, cacheKey)
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve form by ID", "formID", formID, common.ErrAttr(err))

		return nil, err
	}

	impl.cacheForm(ctx, form)

	return form, nil
}

func (impl *BusinessStoreImpl) RetrieveOrgForm(ctx context.Context, org *dbgen.Organization, formID int32) (*dbgen.Form, error) {
	form, err := impl.retrieveOrgForm(ctx, org.ID, formID)
	if err != nil {
		return nil, err
	}

	if !form.OrgID.Valid || (form.OrgID.Int32 != org.ID) {
		slog.ErrorContext(ctx, "Form org does not match", "formOrgID", form.OrgID.Int32, "orgID", org.ID)
		return nil, ErrPermissions
	}

	if form.DeletedAt.Valid {
		slog.WarnContext(ctx, "Form is soft-deleted", "formID", formID, "deletedAt", form.DeletedAt.Time)
		return form, ErrSoftDeleted
	}

	return form, nil
}

// this is pretty much a copy paste of RetrievePropertiesByID
func (impl *BusinessStoreImpl) RetrieveFormsByID(ctx context.Context, batch map[int32]uint) ([]*dbgen.Form, error) {
	reader := &StoreBulkReader[int32, int32, dbgen.Form]{
		ArgFunc:      formIDFunc,
		Cache:        impl.cache,
		CacheKeyFunc: formByIDCacheKey,
		QueryKeyFunc: IdentityKeyFunc[int32],
		DropInvalid:  true,
	}

	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetFormsByID
	}

	cached, items, err := reader.Read(ctx, batch)
	if err != nil {
		return nil, err
	}

	for _, item := range items {
		impl.cacheForm(ctx, item)
	}

	result := cached
	result = append(result, items...)
	return result, nil
}

func (impl *BusinessStoreImpl) RetrieveFormsByExternalID(ctx context.Context, externalIDs map[string]uint, minMissingCount uint) ([]*dbgen.Form, error) {
	reader := &StoreBulkReader[string, pgtype.UUID, dbgen.Form]{
		ArgFunc:         formExternalIDFunc,
		Cache:           impl.cache,
		CacheKeyFunc:    FormByExternalIDCacheKey,
		QueryKeyFunc:    stringKeyUUID,
		MinMissingCount: minMissingCount,
		DropInvalid:     true,
	}

	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetFormsByExternalID
	}

	cached, items, err := reader.Read(ctx, externalIDs)
	if err != nil {
		return nil, err
	}

	for _, item := range items {
		impl.cacheForm(ctx, item)
	}

	result := cached
	result = append(result, items...)
	return result, nil
}

func (impl *BusinessStoreImpl) GetCachedFormByExternalID(ctx context.Context, externalID string) (*dbgen.Form, bool, error) {
	reader := &CachedRefreshReader[string, dbgen.Form]{
		Key:          externalID,
		Cache:        impl.cache,
		CacheKeyFunc: FormByExternalIDCacheKey,
		DropInvalid:  true,
	}

	// we should NOT check for soft-deleted state because soft-deleted forms are deleted from cache in the first place
	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) cacheForm(ctx context.Context, form *dbgen.Form) {
	if form == nil {
		return
	}

	_ = impl.cache.Set(ctx, formByIDCacheKey(form.ID), form)
	if externalID := UUIDToString(form.ExternalID); len(externalID) > 0 {
		_ = impl.cache.SetEx(ctx, FormByExternalIDCacheKey(externalID), form, formTTL, defaultCacheRefresh)
	}
}

func (impl *BusinessStoreImpl) invalidateFormCache(ctx context.Context, form *dbgen.Form) {
	if form == nil {
		return
	}

	if externalID := UUIDToString(form.ExternalID); len(externalID) > 0 {
		_ = impl.cache.Delete(ctx, FormByExternalIDCacheKey(externalID))
	}
	_ = impl.cache.Delete(ctx, formByIDCacheKey(form.ID))
}

func (impl *BusinessStoreImpl) deleteCachedForm(ctx context.Context, form *dbgen.Form) {
	if form == nil {
		return
	}

	// we pass invalid ID because we set missing below rather than just delete
	impl.invalidateOrgFormsCache(ctx, form.OrgID.Int32, &invalidFormID)

	if externalID := UUIDToString(form.ExternalID); len(externalID) > 0 {
		_ = impl.cache.SetMissing(ctx, FormByExternalIDCacheKey(externalID))
	}
	_ = impl.cache.SetMissing(ctx, formByIDCacheKey(form.ID))
	_ = impl.cache.Delete(ctx, orgFormsCountCacheKey(form.OrgID.Int32))
}

func (impl *BusinessStoreImpl) FindOrgForm(ctx context.Context, name string, org *dbgen.Organization) (*dbgen.Form, error) {
	if (org == nil) || (len(name) == 0) {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	form, err := impl.querier.GetOrgFormByName(ctx, &dbgen.GetOrgFormByNameParams{
		OrgID: Int(org.ID),
		Name:  name,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve form by name", "name", name, common.ErrAttr(err))

		return nil, err
	}

	return form, nil
}

func (impl *BusinessStoreImpl) CreateNewForm(
	ctx context.Context,
	propertyParams *dbgen.CreatePropertyParams,
	formParams *dbgen.CreateFormParams,
	org *dbgen.Organization,
) (*dbgen.Form, *dbgen.Property, []*common.AuditLogEvent, error) {
	if (propertyParams == nil) || (formParams == nil) || (len(formParams.Name) == 0) || (len(formParams.URL) == 0) {
		return nil, nil, nil, ErrInvalidInput
	}

	if len(formParams.URL) > MaxFormURLLength {
		return nil, nil, nil, ErrInvalidInput
	}

	if len(propertyParams.Name) == 0 {
		propertyParams.Name = formParams.Name
		if len(propertyParams.Name)+len(formPropertyNameSuffix) <= maxPropertyNameLength {
			propertyParams.Name += formPropertyNameSuffix
		}
	}

	property, auditEvent, err := impl.CreateNewProperty(ctx, propertyParams, org)
	if err != nil {
		return nil, nil, nil, err
	}

	formParams.PropertyID = property.ID
	if formParams.Method == "" {
		formParams.Method = dbgen.FormMethodPost
	}
	formParams.RequestsPerMinute = max(10, min(60, formParams.RequestsPerMinute))

	formParams.CreatorID = property.CreatorID
	formParams.OrgID = property.OrgID
	formParams.OrgOwnerID = property.OrgOwnerID

	form, err := impl.querier.CreateForm(ctx, formParams)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create form in DB", "propertyID", property.ID, common.ErrAttr(err))
		return nil, nil, nil, err
	}

	slog.InfoContext(ctx, "Created new form", "formID", form.ID, "propertyID", form.PropertyID)
	impl.invalidateOrgFormsCache(ctx, org.ID, &invalidFormID)
	impl.cacheForm(ctx, form)
	_ = impl.cache.Delete(ctx, orgFormsCountCacheKey(property.OrgID.Int32))
	_ = impl.cache.Delete(ctx, userFormsCountCacheKey(form.OrgOwnerID.Int32))
	impl.invalidateOrganizationStatsCache(ctx, property.OrgOwnerID.Int32)

	auditEvents := []*common.AuditLogEvent{auditEvent, newCreateFormAuditLogEvent(form, org)}
	return form, property, auditEvents, nil
}

func createFormFromUpdate(row *dbgen.UpdateFormRow) *dbgen.Form {
	return &dbgen.Form{
		ID:                row.ID,
		Name:              row.Name,
		ExternalID:        row.ExternalID,
		OrgID:             row.OrgID,
		CreatorID:         row.CreatorID,
		OrgOwnerID:        row.OrgOwnerID,
		URL:               row.URL,
		CreatedAt:         row.CreatedAt,
		UpdatedAt:         row.UpdatedAt,
		DeletedAt:         row.DeletedAt,
		PropertyID:        row.PropertyID,
		Fields:            row.Fields,
		RequestsPerMinute: row.RequestsPerMinute,
		RetryRequestCount: row.RetryRequestCount,
		Method:            row.Method,
		RedirectCount:     row.RedirectCount,
		Enabled:           row.Enabled,
		Active:            row.Active,
	}
}

func (impl *BusinessStoreImpl) UpdateForm(ctx context.Context, org *dbgen.Organization, user *dbgen.User, params *dbgen.UpdateFormParams) (*dbgen.Form, *common.AuditLogEvent, error) {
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

	updatedForm, err := impl.querier.UpdateForm(ctx, params)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			flog := slog.With("formID", params.ID, "userID", user.ID)
			if form, err := FetchCachedOne[dbgen.Form](ctx, impl.cache, formByIDCacheKey(params.ID)); err == nil {
				flog = flog.With("orgOwnerID", form.OrgOwnerID.Int32, "creatorID", form.CreatorID.Int32)
			}
			flog.WarnContext(ctx, "Cannot update form in DB")

			return nil, nil, ErrPermissions
		}

		slog.ErrorContext(ctx, "Failed to update form in DB", "name", params.Name, "formID", params.ID, "userID", user.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Updated form", "name", updatedForm.Name, "formID", updatedForm.ID)

	cacheForm := createFormFromUpdate(updatedForm)
	impl.invalidateOrgFormsCache(ctx, updatedForm.OrgID.Int32, &updatedForm.ID)
	impl.cacheForm(ctx, cacheForm)
	_ = impl.cache.Delete(ctx, formAuditLogsCacheKey(updatedForm.ID))

	auditEvent := newUpdateFormAuditLogEvent(cacheForm, updatedForm, org, user)

	return cacheForm, auditEvent, nil
}

func (impl *BusinessStoreImpl) DeactivateForms(ctx context.Context, ids []int32) ([]*dbgen.Form, error) {
	if len(ids) == 0 {
		return []*dbgen.Form{}, nil
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	forms, err := impl.querier.DeactivateForms(ctx, ids)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to deactivate forms", "count", len(ids), common.ErrAttr(err))
		return nil, err
	}

	for _, form := range forms {
		impl.invalidateOrgFormsCache(ctx, form.OrgID.Int32, &form.ID)
		impl.cacheForm(ctx, form)
		_ = impl.cache.Delete(ctx, orgFormsCountCacheKey(form.OrgID.Int32))
	}

	slog.InfoContext(ctx, "Deactivated forms", "requested", len(ids), "affected", len(forms))

	return forms, nil
}

func (impl *BusinessStoreImpl) MoveForm(
	ctx context.Context,
	user *dbgen.User,
	form *dbgen.Form,
	property *dbgen.Property,
	org *dbgen.GetUserOrganizationsRow,
) (*dbgen.Form, *dbgen.Property, []*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, nil, nil, ErrMaintenance
	}

	if (user == nil) || (form == nil) || (property == nil) || (org == nil) {
		return nil, nil, nil, ErrInvalidInput
	}

	if form.OrgID.Int32 == org.Organization.ID {
		slog.WarnContext(ctx, "Form is already in the destination org", "formID", form.ID, "orgID", form.OrgID.Int32)
		return nil, nil, nil, ErrInvalidInput
	}

	oldOrgID := form.OrgID.Int32

	updatedForm, err := impl.querier.MoveForm(ctx, &dbgen.MoveFormParams{
		ID:         form.ID,
		OrgID:      Int(org.Organization.ID),
		OrgOwnerID: org.Organization.UserID,
		UserID:     Int(user.ID),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to move form to another org", "formID", form.ID, "oldOrgID", oldOrgID, "newOrgID", org.Organization.ID, common.ErrAttr(err))
		return nil, nil, nil, err
	}

	updatedProperty, err := impl.querier.MovePropertyWithForm(ctx, &dbgen.MovePropertyWithFormParams{
		ID:         property.ID,
		OrgID:      Int(org.Organization.ID),
		OrgOwnerID: org.Organization.UserID,
		UserID:     Int(user.ID),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to move form property to another org", "formID", form.ID, "propertyID", property.ID, "oldOrgID", oldOrgID, "newOrgID", org.Organization.ID, common.ErrAttr(err))
		return nil, nil, nil, err
	}

	slog.InfoContext(ctx, "Moved form to another org", "formID", form.ID, "propertyID", property.ID, "oldOrgID", oldOrgID, "newOrgID", org.Organization.ID)

	impl.invalidateOrgFormsCache(ctx, oldOrgID, &updatedForm.ID)
	impl.invalidateOrgFormsCache(ctx, updatedForm.OrgID.Int32, &updatedForm.ID)
	_ = impl.cache.Delete(ctx, orgFormsCountCacheKey(oldOrgID))
	_ = impl.cache.Delete(ctx, orgFormsCountCacheKey(updatedForm.OrgID.Int32))
	_ = impl.cache.Delete(ctx, userFormsCountCacheKey(form.OrgOwnerID.Int32))
	_ = impl.cache.Delete(ctx, userFormsCountCacheKey(updatedForm.OrgOwnerID.Int32))
	impl.invalidateOrgPropertiesCache(ctx, oldOrgID, &updatedProperty.ID)
	impl.invalidateOrgPropertiesCache(ctx, updatedProperty.OrgID.Int32, &updatedProperty.ID)
	_ = impl.cache.Delete(ctx, orgPropertiesCountCacheKey(oldOrgID))
	_ = impl.cache.Delete(ctx, orgPropertiesCountCacheKey(updatedProperty.OrgID.Int32))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(property.OrgOwnerID.Int32))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(updatedProperty.OrgOwnerID.Int32))

	impl.invalidateOrganizationStatsCache(ctx, form.OrgOwnerID.Int32)
	impl.invalidateOrganizationStatsCache(ctx, updatedForm.OrgOwnerID.Int32)

	impl.cacheForm(ctx, updatedForm)
	impl.cacheProperty(ctx, updatedProperty)
	_ = impl.cache.Delete(ctx, EdgeSettingsBySitekeyCacheKey(UUIDToSiteKey(updatedProperty.ExternalID)))

	auditEvents := []*common.AuditLogEvent{
		newMoveFormAuditLogEvent(user, updatedForm, oldOrgID, org.Organization.Name),
		newMovePropertyAuditLogEvent(user, updatedProperty, oldOrgID, updatedProperty.OrgID.Int32),
	}

	return updatedForm, updatedProperty, auditEvents, nil
}

func (impl *BusinessStoreImpl) SoftDeleteForm(ctx context.Context, form *dbgen.Form, property *dbgen.Property, org *dbgen.Organization, user *dbgen.User) ([]*common.AuditLogEvent, error) {
	if (form == nil) || (property == nil) || (org == nil) || (user == nil) {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	deletedForm, err := impl.querier.SoftDeleteForm(ctx, form.ID)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to mark form as deleted in DB", "formID", form.ID, common.ErrAttr(err))
		return nil, err
	}

	deletedProperty, err := impl.querier.SoftDeletePropertyWithForm(ctx, property.ID)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to mark form property as deleted in DB", "formID", form.ID, "propertyID", property.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Soft-deleted form", "formID", form.ID, "propertyID", property.ID)

	impl.deleteCachedForm(ctx, deletedForm)
	impl.deleteCachedProperty(ctx, deletedProperty)
	_ = impl.cache.Delete(ctx, userFormsCountCacheKey(deletedForm.OrgOwnerID.Int32))

	auditEvents := []*common.AuditLogEvent{
		newDeleteFormAuditLogEvent(form, org, user),
		newDeletePropertyAuditLogEvent(property, org, user),
	}

	return auditEvents, nil
}

func (impl *BusinessStoreImpl) RetrieveOrgForms(ctx context.Context, org *dbgen.Organization, offset, limit int) ([]*dbgen.Form, bool, error) {
	if (offset < 0) || (offset > math.MaxInt32) || (limit <= 0) {
		return nil, false, ErrInvalidInput
	}

	params := &dbgen.GetOrgFormsParams{
		OrgID:  Int(org.ID),
		Offset: int32(offset),
		Limit:  MaxOrgPropertiesPageSize + 1,
	}

	if offset == 0 {
		reader := &StoreArrayReader[*dbgen.GetOrgFormsParams, dbgen.Form]{
			CacheKey:    OrgFormsCacheKey(org.ID, orgFormsCacheKeyStr),
			Cache:       impl.cache,
			DropInvalid: true,
		}

		if impl.querier != nil {
			reader.QueryKeyFunc = func(ck CacheKey) (*dbgen.GetOrgFormsParams, error) { return params, nil }
			reader.QueryFunc = impl.querier.GetOrgForms
		}

		forms, err := reader.Read(ctx)
		if err != nil {
			return nil, false, err
		}

		finalForms := forms[:min(len(forms), limit, MaxOrgPropertiesPageSize)]

		return finalForms, len(forms) > len(finalForms), nil
	}

	if impl.querier == nil {
		return nil, false, ErrMaintenance
	}

	actualLimit := min(MaxOrgPropertiesPageSize, limit)
	params.Limit = int32(actualLimit) + 1

	forms, err := impl.querier.GetOrgForms(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve org forms", "offset", offset, "limit", actualLimit, "orgID", org.ID, common.ErrAttr(err))
		return nil, false, err
	}

	slog.DebugContext(ctx, "Retrieved org forms", "offset", offset, "limit", actualLimit, "orgID", org.ID, "count", len(forms))

	return forms[:min(len(forms), actualLimit)], len(forms) == int(params.Limit), nil
}

func (impl *BusinessStoreImpl) RetrieveSoftDeletedForms(ctx context.Context, before time.Time, limit int32) ([]*dbgen.GetSoftDeletedFormsRow, error) {
	if before.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	forms, err := impl.querier.GetSoftDeletedForms(ctx, &dbgen.GetSoftDeletedFormsParams{
		DeletedAt: Timestampz(before),
		Limit:     limit,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve soft deleted forms", "before", before, common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Fetched soft-deleted forms", "count", len(forms), "before", before)

	return forms, nil
}

func (impl *BusinessStoreImpl) DeleteForms(ctx context.Context, ids []int32) error {
	if len(ids) == 0 {
		slog.WarnContext(ctx, "No forms to delete")
		return nil
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.DeleteForms(ctx, ids)

	if err != nil {
		slog.ErrorContext(ctx, "Failed to delete forms", "count", len(ids), common.ErrAttr(err))
		return err
	}

	slog.InfoContext(ctx, "Deleted forms", "count", len(ids), "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) RetrieveUserFormsCount(ctx context.Context, userID int32) (int64, error) {
	if impl.querier == nil {
		return 0, ErrMaintenance
	}

	cacheKey := userFormsCountCacheKey(userID)
	if count, err := FetchCachedOne[int64](ctx, impl.cache, cacheKey); err == nil {
		return *count, nil
	}

	count, err := impl.querier.GetUserFormsCount(ctx, Int(userID))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve user forms count", "userID", userID, common.ErrAttr(err))
		return 0, err
	}

	slog.DebugContext(ctx, "Fetched user forms count", "userID", userID, "count", count)

	const formsCountTTL = 5 * time.Minute
	c := new(int64)
	*c = count
	_ = impl.cache.SetEx(ctx, cacheKey, c, formsCountTTL, defaultCacheRefresh)

	return count, nil
}

func (impl *BusinessStoreImpl) ValidateFormName(ctx context.Context, name string, org *dbgen.Organization) common.StatusCode {
	const maxFormNameLength = 255
	if (len(name) == 0) || (len(name) > maxFormNameLength) {
		slog.WarnContext(ctx, "Name length is invalid", "length", len(name))

		if len(name) == 0 {
			return common.StatusFormNameEmptyError
		}

		return common.StatusFormNameTooLongError
	}

	if pos, r := containsInvalidNameChars(name, "'-_.:()[]"); pos >= 0 {
		slog.WarnContext(ctx, "Name contains invalid characters", "position", pos, "rune", r)
		return common.StatusFormNameInvalidSymbolsError
	}

	if org != nil {
		if _, err := impl.FindOrgForm(ctx, name, org); err != ErrRecordNotFound {
			slog.WarnContext(ctx, "Form already exists", "name", name, common.ErrAttr(err))
			return common.StatusFormNameDuplicateError
		}
	}

	return common.StatusOK
}

func (impl *BusinessStoreImpl) RetrieveOrgFormsCount(ctx context.Context, orgID int32) (int64, error) {
	if impl.querier == nil {
		return 0, ErrMaintenance
	}

	cacheKey := orgFormsCountCacheKey(orgID)
	if count, err := FetchCachedOne[int64](ctx, impl.cache, cacheKey); err == nil {
		return *count, nil
	}

	count, err := impl.querier.GetOrgFormsCount(ctx, Int(orgID))
	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve org forms count", "orgID", orgID, common.ErrAttr(err))
		return 0, err
	}

	slog.DebugContext(ctx, "Fetched org forms count", "orgID", orgID, "count", count)

	const formsCountTTL = 5 * time.Minute
	c := new(int64)
	*c = count
	_ = impl.cache.SetEx(ctx, cacheKey, c, formsCountTTL, defaultCacheRefresh)

	return count, nil
}
