package db

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/jackc/pgx/v5"
)

const SubscriptionRefresh = 10 * time.Minute

func (impl *BusinessStoreImpl) CreateNewSubscription(ctx context.Context, params *dbgen.CreateSubscriptionParams) (*dbgen.Subscription, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	subscription, err := impl.querier.CreateSubscription(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create a subscription in DB", common.ErrAttr(err))
		return nil, err
	}

	if subscription != nil {
		slog.InfoContext(ctx, "Created new subscription", "subscriptionID", subscription.ID,
			"externalSubscriptionID", subscription.ExternalSubscriptionID.String)

		cacheKey := SubscriptionCacheKey(subscription.ID)
		_ = impl.cache.SetEx(ctx, cacheKey, subscription, DefaultCacheTTL, SubscriptionRefresh)
	}

	return subscription, nil
}

func (impl *BusinessStoreImpl) createNewUser(ctx context.Context, email, name string, subscription *dbgen.Subscription) (*dbgen.User, *common.AuditLogEvent, error) {
	if len(email) == 0 {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	if len(name) == 0 {
		name = fmt.Sprintf("User_%v", time.Now().UTC().UnixMilli())
	}

	params := &dbgen.CreateUserParams{
		Name:  name,
		Email: email,
	}

	if subscription != nil {
		params.SubscriptionID = Int(subscription.ID)
	}

	user, err := impl.querier.CreateUser(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create user in DB", "email", email, common.ErrAttr(err))
		return nil, nil, err
	}

	var auditEvent *common.AuditLogEvent

	if user != nil {
		slog.InfoContext(ctx, "Created user in DB", "email", email, "id", user.ID)

		// we need to update cache as we just set user as missing when checking for it's existence
		cacheKey := UserCacheKey(user.ID)
		_ = impl.cache.Set(ctx, cacheKey, user)

		auditEvent = newUserAuditLogEvent(user, subscription, common.AuditLogActionCreate)
	}

	return user, auditEvent, nil
}

func (impl *BusinessStoreImpl) SoftDeleteUser(ctx context.Context, user *dbgen.User) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	_, err := impl.querier.SoftDeleteUser(ctx, user.ID)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to soft-delete user", "userID", user.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Soft-deleted user", "userID", user.ID)
	}

	// Fetch the user's orgs from the DB (not cache) BEFORE soft-deleting them, since
	// GetUserOrganizations filters deleted_at IS NULL and we need the pre-deletion set
	// to invalidate other members' caches regardless of cache warmth.
	userOrgs, orgsErr := impl.querier.GetUserOrganizations(ctx, Int(user.ID))

	if affected, err := impl.querier.SoftDeleteUserOrganizations(ctx, Int(user.ID)); err != nil {
		slog.ErrorContext(ctx, "Failed to soft-delete user organizations", "userID", user.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Soft-deleted user organizations", "userID", user.ID, "affected", affected)
	}

	if externalIDs, err := impl.querier.DeleteUserAPIKeys(ctx, Int(user.ID)); err != nil {
		slog.ErrorContext(ctx, "Failed to delete user API keys", "userID", user.ID, common.ErrAttr(err))
		return nil, err
	} else {
		slog.InfoContext(ctx, "Deleted user API keys", "userID", user.ID, "affected", len(externalIDs))
		for _, externalID := range externalIDs {
			secret := UUIDToSecret(externalID)
			cacheKey := APIKeyCacheKey(secret)
			_ = impl.cache.Delete(ctx, cacheKey)
		}
	}

	_ = impl.cache.Delete(ctx, UserAPIKeysCacheKey(user.ID))

	// invalidate user caches
	userOrgsCacheKey := UserOrgsCacheKey(user.ID)
	if orgsErr == nil {
		for _, org := range userOrgs {
			if org.Level != dbgen.AccessLevelOwner {
				// member-only org: the org itself is NOT being deleted. Only invalidate
				// membership-related caches so the departed user vanishes from members lists;
				// the org key stays positively cached (or cold) so others can still load it.
				if members, mErr := impl.querier.GetOrganizationUsers(ctx, org.Organization.ID); mErr == nil {
					for _, m := range members {
						if m.User.ID != user.ID {
							_ = impl.cache.Delete(ctx, UserOrgsCacheKey(m.User.ID))
						}
					}
				}
				_ = impl.cache.Delete(ctx, orgUsersCacheKey(org.Organization.ID))
				continue
			}
			// owned org: actually deleted at the DB level, so negative-cache the org key.
			_ = impl.cache.SetMissing(ctx, OrgCacheKey(org.Organization.ID))
			impl.invalidateOrgPropertiesCache(ctx, org.Organization.ID, nil)
			impl.invalidateOrgFormsCache(ctx, org.Organization.ID, nil)
			if members, mErr := impl.querier.GetOrganizationUsers(ctx, org.Organization.ID); mErr == nil {
				for _, m := range members {
					if m.User.ID != user.ID {
						_ = impl.cache.Delete(ctx, UserOrgsCacheKey(m.User.ID))
					}
				}
			}
			_ = impl.cache.Delete(ctx, orgUsersCacheKey(org.Organization.ID))
		}
	}
	_ = impl.cache.Delete(ctx, userOrgsCacheKey)
	_ = impl.cache.Delete(ctx, UserCacheKey(user.ID))

	auditEvent := newUserAuditLogEvent(user, nil, common.AuditLogActionSoftDelete)

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) retrieveUser(ctx context.Context, userID int32) (*dbgen.User, error) {
	reader := &StoreOneReader[int32, dbgen.User]{
		CacheKey:    UserCacheKey(userID),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyInt
		reader.QueryFunc = impl.querier.GetUserByID
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) FindUserByEmail(ctx context.Context, email string) (*dbgen.User, error) {
	if len(email) == 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	user, err := impl.querier.GetUserByEmail(ctx, email)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRecordNotFound
		}

		slog.ErrorContext(ctx, "Failed to retrieve user by email", "email", email, common.ErrAttr(err))

		return nil, err
	}

	if user != nil {
		cacheKey := UserCacheKey(user.ID)
		_ = impl.cache.Set(ctx, cacheKey, user)

		if !user.Enabled {
			slog.WarnContext(ctx, "User is disabled", "userID", user.ID, "email", email)
			return user, ErrDisabled
		}

		if user.DeletedAt.Valid {
			slog.WarnContext(ctx, "User is soft-deleted", "userID", user.ID, "deletedAt", user.DeletedAt.Time)
			return user, ErrSoftDeleted
		}
	}

	return user, nil
}

func (impl *BusinessStoreImpl) RetrieveSubscription(ctx context.Context, sID int32, skipCache bool) (*dbgen.Subscription, error) {
	reader := &StoreOneReader[int32, dbgen.Subscription]{
		CacheKey:    SubscriptionCacheKey(sID),
		Cache:       impl.cache,
		TTL:         DefaultCacheTTL,
		Refresh:     SubscriptionRefresh,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyInt
		reader.QueryFunc = impl.querier.GetSubscriptionByID
	}

	if skipCache {
		return reader.Query(ctx)
	} else {
		return reader.Read(ctx)
	}
}

func (impl *BusinessStoreImpl) UpdateUserSubscription(ctx context.Context, user *dbgen.User, subscription *dbgen.Subscription) (*dbgen.User, *common.AuditLogEvent, error) {
	if subscription == nil {
		return nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, ErrMaintenance
	}

	var oldSubscription *dbgen.Subscription
	if user.SubscriptionID.Valid {
		oldSubscription, _ = FetchCachedOne[dbgen.Subscription](ctx, impl.cache, SubscriptionCacheKey(user.SubscriptionID.Int32))
	}

	updatedUser, err := impl.querier.UpdateUserSubscription(ctx, &dbgen.UpdateUserSubscriptionParams{
		ID:                     user.ID,
		SubscriptionID:         Int(subscription.ID),
		ExpectedSubscriptionID: user.SubscriptionID,
	})

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, ErrSubscriptionLinkChanged
		}

		slog.ErrorContext(ctx, "Failed to update user subscription", "userID", user.ID, "subscriptionID", subscription.ID, common.ErrAttr(err))
		return nil, nil, err
	}

	var auditEvent *common.AuditLogEvent

	if user != nil {
		slog.InfoContext(ctx, "Updated user subscription", "userID", updatedUser.ID, "subscriptionID", subscription.ID)
		_ = impl.cache.Set(ctx, UserCacheKey(updatedUser.ID), updatedUser)

		auditEvent = newUpdateUserSubscriptionEvent(user, oldSubscription, subscription)
	}

	return updatedUser, auditEvent, nil
}

func (impl *BusinessStoreImpl) UpdateUser(ctx context.Context, user *dbgen.User, name string, newEmail, oldEmail string) (*common.AuditLogEvent, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	params := &dbgen.UpdateUserDataParams{
		Name:  name,
		Email: newEmail,
		ID:    user.ID,
	}

	updatedUser, err := impl.querier.UpdateUserData(ctx, params)

	if err != nil {
		slog.ErrorContext(ctx, "Failed to update user", "userID", user.ID, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Updated user", "userID", updatedUser.ID)

	var auditEvent *common.AuditLogEvent

	if user != nil {
		_ = impl.cache.Set(ctx, UserCacheKey(updatedUser.ID), updatedUser)

		auditEvent = newUpdateUserAuditLogEvent(user, updatedUser)
	}

	return auditEvent, nil
}

func (impl *BusinessStoreImpl) RetrieveUsersWithoutSubscription(ctx context.Context, userIDs []int32, expiredTrialStatus string) ([]*dbgen.User, error) {
	if len(userIDs) == 0 {
		return []*dbgen.User{}, nil
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	users, err := impl.querier.GetUsersWithoutSubscription(ctx, &dbgen.GetUsersWithoutSubscriptionParams{
		UserIds:            userIDs,
		ExpiredTrialStatus: expiredTrialStatus,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []*dbgen.User{}, nil
		}

		slog.ErrorContext(ctx, "Failed to retrieve users without subscriptions", "userIDs", len(userIDs), common.ErrAttr(err))

		return nil, err
	}

	slog.DebugContext(ctx, "Fetched users without subscriptions", "count", len(users), "userIDs", len(userIDs))

	return users, err
}

func (impl *BusinessStoreImpl) RetrieveSoftDeletedUsers(ctx context.Context, before time.Time, limit int32) ([]*dbgen.GetSoftDeletedUsersRow, error) {
	if before.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	users, err := impl.querier.GetSoftDeletedUsers(ctx, &dbgen.GetSoftDeletedUsersParams{
		DeletedAt: Timestampz(before),
		Limit:     limit,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to retrieve soft deleted users", "before", before, common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Fetched soft-deleted users", "count", len(users), "before", before)

	return users, nil
}

func (impl *BusinessStoreImpl) DeleteUsers(ctx context.Context, ids []int32) error {
	if len(ids) == 0 {
		slog.WarnContext(ctx, "No users to delete")
		return nil
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	affected, err := impl.querier.DeleteUsers(ctx, ids)

	if err != nil {
		slog.ErrorContext(ctx, "Failed to delete users", "count", len(ids), common.ErrAttr(err))
		return err
	}

	slog.InfoContext(ctx, "Deleted users", "count", len(ids), "affected", affected)

	return nil
}

func (impl *BusinessStoreImpl) RetrieveUser(ctx context.Context, id int32) (*dbgen.User, error) {
	user, err := impl.retrieveUser(ctx, id)
	if err != nil {
		return nil, err
	}

	if user.DeletedAt.Valid {
		slog.WarnContext(ctx, "User is soft-deleted", "userID", id, "deletedAt", user.DeletedAt.Time)
		return user, ErrSoftDeleted
	}

	if !user.Enabled {
		slog.WarnContext(ctx, "User is disabled", "userID", id)
		return user, ErrDisabled
	}

	return user, nil
}

func (impl *BusinessStoreImpl) CreateNewAccount(
	ctx context.Context,
	params *dbgen.CreateSubscriptionParams,
	email, name, orgName string,
	expectedUserID int32,
) (*dbgen.User, *dbgen.Organization, []*common.AuditLogEvent, error) {
	if (len(email) == 0) || (len(orgName) == 0) {
		return nil, nil, nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, nil, nil, ErrMaintenance
	}

	var subscription *dbgen.Subscription
	var err error
	var auditEvents []*common.AuditLogEvent

	if params != nil {
		subscription, err = impl.CreateNewSubscription(ctx, params)
		if err != nil {
			return nil, nil, nil, err
		}

		if existingUser, err := impl.FindUserByEmail(ctx, email); err == nil {
			slog.InfoContext(ctx, "User with such email already exists", "userID", existingUser.ID, "subscriptionID", existingUser.SubscriptionID, "expectedUserID", expectedUserID)

			if (existingUser.ID == expectedUserID) || ((expectedUserID == -1) && !existingUser.SubscriptionID.Valid) {
				if existingUser.SubscriptionID.Valid {
					if existingSubscription, err := impl.RetrieveSubscription(
						ctx,
						existingUser.SubscriptionID.Int32,
						true, /*skip cache*/
					); (err == nil) &&
						!IsInternalSubscription(existingSubscription.Source) {
						slog.ErrorContext(ctx, "Existing user already has external subscription",
							"existingUserID", existingUser.ID, "subscriptionID", existingSubscription.ID)
						return nil, nil, nil, ErrDuplicateAccount
					} else if err != nil {
						return nil, nil, nil, err
					}
				}

				updatedUser, auditEvent, err := impl.UpdateUserSubscription(ctx, existingUser, subscription)
				if err != nil {
					return nil, nil, nil, err
				}

				if auditEvent != nil {
					auditEvents = append(auditEvents, auditEvent)
				}

				return updatedUser, nil, auditEvents, nil
			}

			slog.ErrorContext(ctx, "Cannot update existing user with same email", "existingUserID", existingUser.ID,
				"expectedUserID", expectedUserID, "subscribed", existingUser.SubscriptionID.Valid, "email", email)

			return nil, nil, nil, ErrDuplicateAccount
		} else if errors.Is(err, ErrDisabled) || errors.Is(err, ErrSoftDeleted) {
			slog.WarnContext(ctx, "Email belongs to an unavailable account", "email", email, common.ErrAttr(err))
			return nil, nil, nil, ErrDuplicateAccount
		}
	}

	user, userAuditEvent, err := impl.createNewUser(ctx, email, name, subscription)
	if err != nil {
		return nil, nil, nil, err
	}

	if userAuditEvent != nil {
		auditEvents = append(auditEvents, userAuditEvent)
	}

	org, orgAuditEvent, err := impl.CreateNewOrganization(ctx, orgName, user.ID)
	if err != nil {
		return nil, nil, nil, err
	}

	if orgAuditEvent != nil {
		auditEvents = append(auditEvents, orgAuditEvent)
	}

	return user, org, auditEvents, nil
}

func (impl *BusinessStoreImpl) ExpireInternalTrials(ctx context.Context, from, to time.Time, activeStatus, expiredStatus string) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.UpdateInternalSubscriptions(ctx, &dbgen.UpdateInternalSubscriptionsParams{
		TrialEndsAt:   Timestampz(from),
		TrialEndsAt_2: Timestampz(to),
		Status:        expiredStatus,
		Status_2:      activeStatus,
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to expire internal trials", "from", from, "to", to, common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Expired internal trials", "from", from, "to", to, "affected", affected)
	}

	return nil
}

func (impl *BusinessStoreImpl) CleanupUserCache(ctx context.Context, userID int32) {
	_ = impl.cache.Delete(ctx, UserOrgsCacheKey(userID))
	_ = impl.cache.Delete(ctx, UserAPIKeysCacheKey(userID))
	_ = impl.cache.Delete(ctx, userPropertiesCountCacheKey(userID))

	tnow := time.Now().UTC().Truncate(24 * time.Hour)
	for _, cacheDays := range []int{ /*14,*/ 30, 90, 180, 365} {
		cachedAfter := tnow.AddDate(0 /*years*/, 0 /*months*/, -cacheDays)
		key := cachedAfter.Format(time.DateOnly)
		_ = impl.cache.Delete(ctx, userAuditLogsCacheKey(userID, key))
	}
}

func (impl *BusinessStoreImpl) GetCachedUser(ctx context.Context, userID int32) (*dbgen.User, error) {
	cacheKey := UserCacheKey(userID)

	if user, err := FetchCachedOne[dbgen.User](ctx, impl.cache, cacheKey); err == nil {
		if user.DeletedAt.Valid {
			return user, ErrSoftDeleted
		}

		if !user.Enabled {
			return user, ErrDisabled
		}

		return user, nil
	} else if err == ErrNegativeCacheHit {
		return nil, ErrNegativeCacheHit
	} else {
		return nil, err
	}
}
