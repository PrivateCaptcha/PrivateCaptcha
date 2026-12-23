package db

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"slices"
	"sort"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	organizationStatsTTL     = 5 * time.Minute
	MaxOrgSearchPageSize     = 50
	organizationStatsCacheID = "settings"
)

var (
	// shortcuts for nullable access levels
	nullAccessLevelNull  = dbgen.NullAccessLevel{Valid: false}
	nullAccessLevelOwner = dbgen.NullAccessLevel{Valid: true, AccessLevel: dbgen.AccessLevelOwner}
)

func (impl *BusinessStoreImpl) invalidateOrganizationStatsCache(ctx context.Context, userID int32) {
	_ = impl.cache.Delete(ctx, organizationStatsCacheKey(userID))
}

func (impl *BusinessStoreImpl) CreateNewOrganization(ctx context.Context, name string, userID int32) (*dbgen.Organization, *common.AuditLogEvent, error) {
	if len(name) == 0 {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	org, err := impl.querier.CreateOrganization(ctx, &dbgen.CreateOrganizationParams{
		Name:   name,
		UserID: Int(userID),
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create organization in DB", "name", name, common.ErrAttr(err))
		return nil, nil, err
	}

	var auditEvent *common.AuditLogEvent

	if org != nil {
		slog.InfoContext(ctx, "Created organization in DB", "name", name, "id", org.ID)

		cacheKey := OrgCacheKey(org.ID)
		_ = impl.cache.Set(ctx, cacheKey, org)

		// invalidate user orgs in cache as we just created another one
		_ = impl.cache.Delete(ctx, UserOrgsCacheKey(org.UserID.Int32))
		impl.invalidateOrganizationStatsCache(ctx, org.UserID.Int32)

		auditEvent = newOrgAuditLogEvent(userID, org, common.AuditLogActionCreate)
	}

	return org, auditEvent, nil
}

func (impl *BusinessStoreImpl) RetrieveUserOrganizations(ctx context.Context, userID int32) ([]*dbgen.GetUserOrganizationsRow, error) {
	reader := &StoreArrayReader[pgtype.Int4, dbgen.GetUserOrganizationsRow]{
		CacheKey:    UserOrgsCacheKey(userID),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyPgInt
		reader.QueryFunc = impl.querier.GetUserOrganizations
	}

	orgs, err := reader.Read(ctx)
	if err != nil {
		return nil, err
	}

	// NOTE: We sort here instead in SQL to avoid confusing sqlc by ordering the UNION ALL result as a subquery
	sort.Slice(orgs, func(i, j int) bool {
		return orgs[i].Organization.CreatedAt.Time.Before(orgs[j].Organization.CreatedAt.Time)
	})

	slog.DebugContext(ctx, "Retrieved user organizations", "count", len(orgs))

	// TODO: Also sort by orgs that have any properties in them
	return orgs, nil
}

func (impl *BusinessStoreImpl) RetrieveOrganizationStats(ctx context.Context, userID int32, orgIDs []int32) ([]*dbgen.GetOrganizationStatsRow, error) {
	if userID <= 0 {
		return nil, ErrInvalidInput
	}
	seen := make(map[int32]struct{}, len(orgIDs))
	uniqueOrgIDs := make([]int32, 0, len(orgIDs))

	for _, orgID := range orgIDs {
		if orgID <= 0 {
			return nil, ErrInvalidInput
		}
		if _, ok := seen[orgID]; ok {
			continue
		}
		seen[orgID] = struct{}{}
		uniqueOrgIDs = append(uniqueOrgIDs, orgID)
	}
	if len(uniqueOrgIDs) == 0 {
		return []*dbgen.GetOrganizationStatsRow{}, nil
	}
	reader := &StoreArrayReader[[]int32, dbgen.GetOrganizationStatsRow]{
		CacheKey:    organizationStatsCacheKey(userID),
		Cache:       impl.cache,
		TTL:         organizationStatsTTL,
		DropInvalid: true,
	}
	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetOrganizationStats
		reader.QueryKeyFunc = func(CacheKey) ([]int32, error) {
			return uniqueOrgIDs, nil
		}
	}

	stats, err := reader.Read(ctx)
	if err != nil {
		return nil, err
	}

	return stats, nil
}

func (impl *BusinessStoreImpl) retrieveOrganizationWithAccess(ctx context.Context, userID, orgID int32) (*dbgen.Organization, dbgen.NullAccessLevel, error) {
	cacheKey := OrgCacheKey(orgID)

	if org, err := FetchCachedOne[dbgen.Organization](ctx, impl.cache, cacheKey); err == nil {
		if org.UserID.Int32 == userID {
			return org, nullAccessLevelOwner, nil
		}
		// NOTE: for security reasons, we want to verify that this user has rights to get this org

		// this value should be in cache if user opens "Members" tab in the org
		if users, err := FetchCachedArray[dbgen.GetOrganizationUsersRow](ctx, impl.cache, orgUsersCacheKey(orgID)); err == nil {
			for _, u := range users {
				if u.User.ID == userID {
					slog.Log(ctx, common.LevelTrace, "Found cached org from organization users", "orgID", orgID, "userID", userID, "level", u.Level)
					if u.Level == dbgen.AccessLevelMember || u.Level == dbgen.AccessLevelOwner {
						return org, dbgen.NullAccessLevel{Valid: true, AccessLevel: u.Level}, nil
					}
					break
				}
			}
		}
	} else if err == ErrNegativeCacheHit {
		return nil, nullAccessLevelNull, ErrNegativeCacheHit
	}

	// this value should be in cache for "normal" use-cases (e.g. user logs in to the portal)
	if orgs, err := FetchCachedArray[dbgen.GetUserOrganizationsRow](ctx, impl.cache, UserOrgsCacheKey(userID)); err == nil {
		if index := slices.IndexFunc(orgs, func(o *dbgen.GetUserOrganizationsRow) bool { return o.Organization.ID == orgID }); index != -1 {
			slog.Log(ctx, common.LevelTrace, "Found cached org from user organizations", "orgID", orgID, "userID", userID)
			org := &dbgen.Organization{}
			*org = orgs[index].Organization
			_ = impl.cache.Set(ctx, cacheKey, org)

			return org, dbgen.NullAccessLevel{Valid: true, AccessLevel: orgs[index].Level}, nil
		}
	}

	if impl.querier == nil {
		return nil, nullAccessLevelNull, ErrMaintenance
	}

	// NOTE: we don't return the whole row from org_users in query and instead we only get the level back
	// left join and embed() do not work together in sqlc (https://github.com/sqlc-dev/sqlc/issues/2348)
	orgAndAccess, err := impl.querier.GetOrganizationWithAccess(ctx, &dbgen.GetOrganizationWithAccessParams{
		ID:     orgID,
		UserID: Int(userID),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			_ = impl.cache.SetMissing(ctx, cacheKey)
			return nil, nullAccessLevelNull, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve organization by ID", "orgID", orgID, common.ErrAttr(err))

		return nil, nullAccessLevelNull, err
	}

	// when sqlc will be able to do embed() as a pointer, we can remove this copying
	org := &dbgen.Organization{}
	*org = orgAndAccess.Organization

	_ = impl.cache.Set(ctx, cacheKey, org)

	if org.UserID.Int32 == userID {
		return org, nullAccessLevelOwner, nil
	}

	return org, orgAndAccess.Level, nil
}

func (impl *BusinessStoreImpl) FindOrg(ctx context.Context, name string, user *dbgen.User) (*dbgen.Organization, error) {
	if len(name) == 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	org, err := impl.querier.FindUserOrgByName(ctx, &dbgen.FindUserOrgByNameParams{
		UserID: Int(user.ID),
		Name:   name,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve org by name", "name", name, common.ErrAttr(err))

		return nil, err
	}

	return org, nil
}

func (impl *BusinessStoreImpl) RetrieveOrgSearch(ctx context.Context, org *dbgen.Organization, searchTerm string, offset, limit int) ([]*dbgen.SearchOrgRow, bool, error) {
	if (org == nil) || (offset < 0) || (offset > math.MaxInt32) || (limit <= 0) {
		return nil, false, ErrInvalidInput
	}
	if impl.querier == nil {
		return nil, false, ErrMaintenance
	}

	actualLimit := min(MaxOrgSearchPageSize, limit)
	params := &dbgen.SearchOrgParams{
		SearchTerm:   searchTerm,
		ResultOffset: int32(offset),
		ResultLimit:  int32(actualLimit + 1),
		OrgID:        org.ID,
	}

	var results []*dbgen.SearchOrgRow
	var err error
	if offset == 0 {
		reader := &StoreArrayReader[*dbgen.SearchOrgParams, dbgen.SearchOrgRow]{
			CacheKey:     orgSearchCacheKey(org.ID, searchTerm, actualLimit),
			Cache:        impl.cache,
			TTL:          time.Minute,
			QueryKeyFunc: func(CacheKey) (*dbgen.SearchOrgParams, error) { return params, nil },
			QueryFunc:    impl.querier.SearchOrg,
			DropInvalid:  true,
		}
		results, err = reader.Read(ctx)
	} else {
		results, err = impl.querier.SearchOrg(ctx, params)
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []*dbgen.SearchOrgRow{}, false, nil
		}
		slog.ErrorContext(ctx, "Failed to search organization", "orgID", org.ID, "offset", offset, "limit", actualLimit, common.ErrAttr(err))
		return nil, false, err
	}
	slog.DebugContext(ctx, "Retrieved organization search results", "orgID", org.ID, "offset", offset, "limit", actualLimit, "count", len(results))

	return results[:min(len(results), actualLimit)], len(results) > actualLimit, nil
}

func (impl *BusinessStoreImpl) UpdateOrganization(ctx context.Context, user *dbgen.User, org *dbgen.Organization, name string) (*dbgen.Organization, *common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	oldName := org.Name

	updatedOrg, err := impl.querier.UpdateOrganization(ctx, &dbgen.UpdateOrganizationParams{
		Name: name,
		ID:   org.ID,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to update org in DB", "name", name, "orgID", org.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Updated organization", "name", name, "orgID", org.ID)

	cacheKey := OrgCacheKey(updatedOrg.ID)
	_ = impl.cache.Set(ctx, cacheKey, updatedOrg)
	// invalidate user org. in cache as we just updated name
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(updatedOrg.UserID.Int32))

	auditEvent := newUpdateOrgAuditLogEvent(user, updatedOrg, oldName)

	return updatedOrg, auditEvent, nil
}

func (impl *BusinessStoreImpl) SoftDeleteOrganization(ctx context.Context, org *dbgen.Organization, user *dbgen.User) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	if affected, err := impl.querier.SoftDeleteUserOrganization(ctx, &dbgen.SoftDeleteUserOrganizationParams{
		ID:     org.ID,
		UserID: Int(user.ID),
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to mark organization as deleted in DB", "orgID", org.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Soft-deleted organization", "orgID", org.ID, "affected", affected)
	}

	// update caches
	_ = impl.cache.SetMissing(ctx, OrgCacheKey(org.ID))
	_ = impl.cache.Delete(ctx, orgPropertiesCountCacheKey(org.ID))
	impl.invalidateOrganizationStatsCache(ctx, user.ID)
	// invalidate user orgs in cache as we just deleted one
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(user.ID))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(user.ID))

	auditEvent := newOrgAuditLogEvent(user.ID, org, common.AuditLogActionSoftDelete)

	return auditEvent, nil
}

// NOTE: by definition this does not include the owner as this relationship is set directly in the 'organizations' table
func (impl *BusinessStoreImpl) RetrieveOrganizationUsers(ctx context.Context, orgID int32) ([]*dbgen.GetOrganizationUsersRow, error) {
	reader := &StoreArrayReader[int32, dbgen.GetOrganizationUsersRow]{
		CacheKey:    orgUsersCacheKey(orgID),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyInt
		reader.QueryFunc = impl.querier.GetOrganizationUsers
	}

	return reader.Read(ctx)
}

// RetrieveOrganizationUsersWithEmailInvites returns all org members including email-only invites (where user_id is NULL)
func (impl *BusinessStoreImpl) RetrieveOrganizationUsersWithEmailInvites(ctx context.Context, orgID int32) ([]*dbgen.GetOrganizationUsersWithEmailInvitesRow, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	return impl.querier.GetOrganizationUsersWithEmailInvites(ctx, orgID)
}

func (impl *BusinessStoreImpl) InviteUserToOrg(ctx context.Context, user *dbgen.User, org *dbgen.Organization, inviteUser *dbgen.User) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	_, err := impl.querier.InviteUserToOrg(ctx, &dbgen.InviteUserToOrgParams{
		OrgID:  org.ID,
		UserID: Int(inviteUser.ID),
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to invite user to org", "orgID", org.ID, "userID", inviteUser.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Added org membership invite", "orgID", org.ID, "userID", inviteUser.ID)

	// invalidate relevant caches
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(inviteUser.ID))
	_ = impl.cache.Delete(ctx, orgUsersCacheKey(org.ID))
	impl.invalidateOrganizationStatsCache(ctx, org.UserID.Int32)

	auditEvent := newOrgInviteAuditLogEvent(user, org, inviteUser)

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) InviteEmailToOrg(ctx context.Context, user *dbgen.User, org *dbgen.Organization, email string) (*dbgen.OrganizationUser, *common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	inviteRecord, err := impl.querier.InviteEmailToOrg(ctx, &dbgen.InviteEmailToOrgParams{
		OrgID: org.ID,
		Email: email,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to invite email to org", "orgID", org.ID, "email", email, common.ErrAttr(err))
		return nil, nil, err
	}

	slog.InfoContext(ctx, "Added org membership invite for email", "orgID", org.ID, "email", email, "inviteID", inviteRecord.ID)

	// invalidate org users cache
	_ = impl.cache.Delete(ctx, orgUsersCacheKey(org.ID))
	impl.invalidateOrganizationStatsCache(ctx, org.UserID.Int32)

	auditEvent := newOrgEmailInviteAuditLogEvent(user, org, email)

	// Set cache for the invite
	_ = impl.cache.Set(ctx, orgInviteCacheKey(inviteRecord.ID), inviteRecord)

	return inviteRecord, auditEvent, nil
}

func (impl *BusinessStoreImpl) GetCachedOrgInviteByID(ctx context.Context, inviteID int32) (*dbgen.OrganizationUser, error) {
	return FetchCachedOne[dbgen.OrganizationUser](ctx, impl.cache, orgInviteCacheKey(inviteID))
}

func (impl *BusinessStoreImpl) RetrieveOrgInviteByID(ctx context.Context, inviteID int32) (*dbgen.OrganizationUser, error) {
	reader := &StoreOneReader[int32, dbgen.OrganizationUser]{
		CacheKey:    orgInviteCacheKey(inviteID),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyInt
		reader.QueryFunc = impl.querier.GetOrgInviteByID
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) LinkOrgInviteToUser(ctx context.Context, inviteID int32, user *dbgen.User) (*dbgen.OrganizationUser, error) {
	if user == nil {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	orgUser, err := impl.querier.LinkOrgInviteToUser(ctx, &dbgen.LinkOrgInviteToUserParams{
		ID:     inviteID,
		UserID: Int(user.ID),
		Lower:  user.Email,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to link org invite to user", "inviteID", inviteID, "userID", user.ID, "email", user.Email, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Linked org invite to user", "inviteID", inviteID, "userID", user.ID, "email", user.Email)

	// update relevant caches
	_ = impl.cache.Set(ctx, orgInviteCacheKey(orgUser.ID), orgUser)
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(user.ID))

	return orgUser, nil
}

func (impl *BusinessStoreImpl) JoinOrg(ctx context.Context, orgID int32, user *dbgen.User) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	affected, err := impl.querier.UpdateOrgMembershipLevel(ctx, &dbgen.UpdateOrgMembershipLevelParams{
		OrgID:   orgID,
		UserID:  Int(user.ID),
		Level:   dbgen.AccessLevelMember,
		Level_2: dbgen.AccessLevelInvited,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to accept org invite", "orgID", orgID, "userID", user.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Accepted org invite", "orgID", orgID, "userID", user.ID, "affected", affected)

	// invalidate relevant caches
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(user.ID))
	_ = impl.cache.Delete(ctx, orgUsersCacheKey(orgID))

	var orgName string
	if org, err := FetchCachedOne[dbgen.Organization](ctx, impl.cache, OrgCacheKey(orgID)); err == nil {
		orgName = org.Name
	}

	auditEvent := newOrgMemberAuditLogEvent(orgID, orgName, user, common.AuditLogActionUpdate, string(dbgen.AccessLevelMember))

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) LeaveOrg(ctx context.Context, orgID int32, user *dbgen.User) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	affected, err := impl.querier.UpdateOrgMembershipLevel(ctx, &dbgen.UpdateOrgMembershipLevelParams{
		OrgID:   orgID,
		UserID:  Int(user.ID),
		Level:   dbgen.AccessLevelInvited,
		Level_2: dbgen.AccessLevelMember,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to leave org", "orgID", orgID, "userID", user.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Left organization", "orgID", orgID, "userID", user.ID, "affected", affected)

	// invalidate relevant caches
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(user.ID))
	_ = impl.cache.Delete(ctx, orgUsersCacheKey(orgID))

	var orgName string
	if org, err := FetchCachedOne[dbgen.Organization](ctx, impl.cache, OrgCacheKey(orgID)); err == nil {
		orgName = org.Name
	}

	auditEvent := newOrgMemberAuditLogEvent(orgID, orgName, user, common.AuditLogActionDelete, "")

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) RemoveUserFromOrg(ctx context.Context, user *dbgen.User, org *dbgen.Organization, userID int32) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	if _, level, err := impl.retrieveOrganizationWithAccess(ctx, userID, org.ID); err == nil {
		if !level.Valid || ((level.AccessLevel != dbgen.AccessLevelInvited) && (level.AccessLevel != dbgen.AccessLevelMember)) {
			slog.WarnContext(ctx, "User is not in the organization", "orgID", org.ID, "userID", userID)
			return nil, ErrPermissions
		}
	} else {
		return nil, err
	}

	affected, err := impl.querier.RemoveUserFromOrg(ctx, &dbgen.RemoveUserFromOrgParams{
		OrgID:  org.ID,
		UserID: Int(userID),
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to remove user from org", "orgID", org.ID, "userID", userID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Removed user from org", "orgID", org.ID, "userID", userID, "affected", affected)

	// invalidate relevant caches
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(userID))
	_ = impl.cache.Delete(ctx, orgUsersCacheKey(org.ID))
	impl.invalidateOrganizationStatsCache(ctx, org.UserID.Int32)

	userEmail := ""
	if cachedUser, err := FetchCachedOne[dbgen.User](ctx, impl.cache, UserCacheKey(userID)); err == nil {
		userEmail = cachedUser.Email
	}

	auditEvent := newOrgMemberDeleteAuditLogEvent(user, org, userID, userEmail)

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) RemoveEmailInviteFromOrg(ctx context.Context, user *dbgen.User, org *dbgen.Organization, inviteID int32) (*common.AuditLogEvent, error) {
	if (user == nil) || (org == nil) {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	email, err := impl.querier.RemoveUnlinkedOrgInviteByID(ctx, &dbgen.RemoveUnlinkedOrgInviteByIDParams{
		ID:    inviteID,
		OrgID: org.ID,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to remove org email invite", "inviteID", inviteID, "orgID", org.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Removed org email invite", "inviteID", inviteID, "orgID", org.ID)

	_ = impl.cache.Delete(ctx, orgInviteCacheKey(inviteID))
	_ = impl.cache.Delete(ctx, orgUsersCacheKey(org.ID))
	impl.invalidateOrganizationStatsCache(ctx, org.UserID.Int32)

	auditEvent := newOrgMemberDeleteAuditLogEvent(user, org, 0 /*no linked user ID for email-only invites*/, email.String)

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) RetrieveSoftDeletedOrganizations(ctx context.Context, before time.Time, limit int32) ([]*dbgen.GetSoftDeletedOrganizationsRow, error) {
	if before.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	organizations, err := impl.querier.GetSoftDeletedOrganizations(ctx, &dbgen.GetSoftDeletedOrganizationsParams{
		DeletedAt: Timestampz(before),
		Limit:     limit,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve soft deleted organizations", "before", before, common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Fetched soft-deleted organizations", "count", len(organizations), "before", before)

	return organizations, nil
}

func (impl *BusinessStoreImpl) DeleteOrganizations(ctx context.Context, ids []int32) error {
	if len(ids) == 0 {
		slog.WarnContext(ctx, "No organizations to delete")
		return nil
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.DeleteOrganizations(ctx, ids)

	if err != nil {
		slog.ErrorContext(ctx, "Failed to delete organizations", "count", len(ids), common.ErrAttr(err))
		return err
	}

	slog.InfoContext(ctx, "Deleted organizations", "count", len(ids), "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) RetrieveUserOrganization(ctx context.Context, user *dbgen.User, orgID int32) (*dbgen.Organization, dbgen.NullAccessLevel, error) {
	org, level, err := impl.retrieveOrganizationWithAccess(ctx, user.ID, orgID)
	if err != nil {
		return nil, dbgen.NullAccessLevel{}, err
	}

	if !level.Valid {
		slog.WarnContext(ctx, "User cannot access this org", "orgID", orgID, "userID", user.ID)
		return nil, dbgen.NullAccessLevel{}, ErrPermissions
	}

	if org.DeletedAt.Valid {
		slog.WarnContext(ctx, "Organization is soft-deleted", "orgID", orgID, "deletedAt", org.DeletedAt.Time)
		return org, level, ErrSoftDeleted
	}

	return org, level, nil
}

func (impl *BusinessStoreImpl) TransferOrganization(ctx context.Context, user *dbgen.User, org *dbgen.Organization, newOwner *dbgen.User) ([]*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	if org.UserID.Int32 != user.ID {
		slog.WarnContext(ctx, "Organization is not owned by user", "orgID", org.ID, "userID", user.ID)
		return nil, ErrInvalidInput
	}

	if org.UserID.Int32 == newOwner.ID {
		slog.WarnContext(ctx, "Organization is already owned by this user", "orgID", org.ID, "userID", newOwner.ID)
		return nil, ErrInvalidInput
	}

	members, err := FetchCachedArray[dbgen.GetOrganizationUsersRow](ctx, impl.cache, orgUsersCacheKey(org.ID))
	if err != nil {
		slog.WarnContext(ctx, "Failed to retrieve cached organization members before transfer", "orgID", org.ID, common.ErrAttr(err))
		members = []*dbgen.GetOrganizationUsersRow{}
	}

	// Transfer organization ownership
	if affected, err := impl.querier.TransferOrganization(ctx, &dbgen.TransferOrganizationParams{
		ID:       org.ID,
		UserID:   Int(newOwner.ID),
		UserID_2: Int(user.ID),
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to transfer organization ownership", "orgID", org.ID, "oldUserID", user.ID, "newUserID", newOwner.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Transferred organization ownership", "orgID", org.ID, "affected", affected)
	}

	// Transfer all property ownerships in this organization
	if affected, err := impl.querier.TransferOrgProperties(ctx, &dbgen.TransferOrgPropertiesParams{
		OrgID:        Int(org.ID),
		OrgOwnerID:   Int(newOwner.ID),
		OrgOwnerID_2: Int(user.ID),
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to transfer property ownerships", "orgID", org.ID, "newUserID", newOwner.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Transferred property ownerships", "orgID", org.ID, "affected", affected)
	}

	// Transfer all form ownerships in this organization
	if affected, err := impl.querier.TransferOrgForms(ctx, &dbgen.TransferOrgFormsParams{
		OrgID:        Int(org.ID),
		OrgOwnerID:   Int(newOwner.ID),
		OrgOwnerID_2: Int(user.ID),
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to transfer form ownerships", "orgID", org.ID, "newUserID", newOwner.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Transferred form ownerships", "orgID", org.ID, "affected", affected)
	}

	// Swap organization membership: remove new owner's membership (they are owner now),
	// add old owner as a confirmed member
	if affected, err := impl.querier.SwapOrgOwnership(ctx, &dbgen.SwapOrgOwnershipParams{
		OrgID:    org.ID,
		UserID:   Int(newOwner.ID),
		UserID_2: Int(user.ID),
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to swap organization membership", "orgID", org.ID, "oldUserID", user.ID, "newUserID", newOwner.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Swapped organization membership", "orgID", org.ID, "affected", affected)
	}

	// Invalidate caches for both old and new users
	for _, member := range members {
		_ = impl.cache.Delete(ctx, UserOrgsCacheKey(member.User.ID))
	}
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(user.ID))
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(newOwner.ID))
	_ = impl.cache.Delete(ctx, OrgCacheKey(org.ID))
	_ = impl.cache.Delete(ctx, orgUsersCacheKey(org.ID))
	impl.invalidateOrgPropertiesCache(ctx, org.ID, nil /*all properties*/)
	impl.invalidateOrgFormsCache(ctx, org.ID, nil /*all forms*/)
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(user.ID))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(newOwner.ID))
	_ = impl.cache.Delete(ctx, userFormsCountCacheKey(user.ID))
	_ = impl.cache.Delete(ctx, userFormsCountCacheKey(newOwner.ID))
	impl.invalidateOrganizationStatsCache(ctx, user.ID)
	impl.invalidateOrganizationStatsCache(ctx, newOwner.ID)

	auditEvents := []*common.AuditLogEvent{
		newTransferOrgAuditLogEvent(user, org, newOwner),
		newOrgOwnershipSwapAuditLogEvent(org.ID, org.Name, user, user, newOwner),
	}

	return auditEvents, nil
}

func (impl *BusinessStoreImpl) ValidateOrgName(ctx context.Context, name string, user *dbgen.User) common.StatusCode {
	const maxOrgNameLength = 255

	if (len(name) == 0) || (len(name) > maxOrgNameLength) {
		slog.WarnContext(ctx, "Name length is invalid", "length", len(name))

		if len(name) == 0 {
			return common.StatusOrgNameEmptyError
		} else {
			return common.StatusOrgNameTooLongError
		}
	}

	if pos, r := containsInvalidNameChars(name, "'-_&.:()[]"); pos >= 0 {
		slog.WarnContext(ctx, "Name contains invalid characters", "position", pos, "rune", r)
		return common.StatusOrgNameInvalidSymbolsError
	}

	if _, err := impl.FindOrg(ctx, name, user); err != ErrRecordNotFound {
		slog.WarnContext(ctx, "Org already exists", "name", name, common.ErrAttr(err))
		return common.StatusOrgNameDuplicateError
	}

	return common.StatusOK
}

func (impl *BusinessStoreImpl) RetrieveOrgOwnerWithSubscription(
	ctx context.Context,
	org *dbgen.Organization,
	activeUser *dbgen.User,
	skipCache bool,
) (owner *dbgen.User, subscr *dbgen.Subscription, err error) {
	isUserOrgOwner := org.UserID.Valid && (org.UserID.Int32 == activeUser.ID)

	if isUserOrgOwner {
		owner = activeUser
		if activeUser.SubscriptionID.Valid {
			subscr, err = impl.RetrieveSubscription(ctx, activeUser.SubscriptionID.Int32, skipCache)
			if err != nil {
				slog.ErrorContext(ctx, "Failed to retrieve active user subscription", "userID", activeUser.ID, common.ErrAttr(err))
				return nil, nil, err
			}
		}
	} else {
		slog.DebugContext(ctx, "Active user is not org owner", "userID", activeUser.ID, "orgUserID", org.UserID.Int32)

		orgUser, err := impl.RetrieveUser(ctx, org.UserID.Int32)
		if err != nil {
			slog.ErrorContext(ctx, "Failed to retrieve org's owner user by ID", "id", org.UserID.Int32, common.ErrAttr(err))
			return nil, nil, err
		}

		owner = orgUser
		subscr = nil

		if orgUser.SubscriptionID.Valid {
			subscr, err = impl.RetrieveSubscription(ctx, orgUser.SubscriptionID.Int32, skipCache)
			if err != nil {
				slog.ErrorContext(ctx, "Failed to retrieve org owner's subscription", "userID", org.UserID.Int32, common.ErrAttr(err))
				return nil, nil, err
			}
		}
	}

	return
}
