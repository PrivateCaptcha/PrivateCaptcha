package db

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func (impl *BusinessStoreImpl) RetrieveSystemNotification(ctx context.Context, id int32) (*dbgen.SystemNotification, error) {
	reader := &StoreOneReader[int32, dbgen.SystemNotification]{
		CacheKey:    notificationCacheKey(id),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyInt
		reader.QueryFunc = impl.querier.GetSystemNotificationById
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) RetrieveSystemUserNotification(ctx context.Context, tnow time.Time, userID int32) (*dbgen.SystemNotification, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	n, err := impl.querier.GetLastActiveSystemNotification(ctx, &dbgen.GetLastActiveSystemNotificationParams{
		Column1: Timestampz(tnow),
		UserID:  Int(userID),
	})

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrRecordNotFound
		}
		slog.ErrorContext(ctx, "Failed to retrieve system notification", "userID", userID, common.ErrAttr(err))
		return nil, err
	}

	cacheKey := notificationCacheKey(n.ID)
	_ = impl.cache.Set(ctx, cacheKey, n)

	slog.DebugContext(ctx, "Retrieved system notification", "userID", userID, "notifID", n.ID)

	return n, err
}

func (impl *BusinessStoreImpl) CreateSystemNotification(ctx context.Context, message string, tnow time.Time, duration *time.Duration, userID *int32) (*dbgen.SystemNotification, error) {
	if (len(message) == 0) || tnow.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	arg := &dbgen.CreateSystemNotificationParams{
		Message:   message,
		StartDate: Timestampz(tnow),
		EndDate:   pgtype.Timestamptz{Valid: false},
		UserID:    pgtype.Int4{Valid: false},
	}

	if duration != nil {
		arg.EndDate = Timestampz(tnow.Add(*duration))
	}

	if userID != nil {
		arg.UserID = Int(*userID)
	}

	n, err := impl.querier.CreateSystemNotification(ctx, arg)

	if err != nil {
		slog.ErrorContext(ctx, "Failed to create a system notification", common.ErrAttr(err))
		return nil, err
	}

	if n != nil {
		cacheKey := notificationCacheKey(n.ID)
		_ = impl.cache.Set(ctx, cacheKey, n)
	}

	slog.InfoContext(ctx, "Created system notification", "notifID", n.ID)

	return n, err
}

func (impl *BusinessStoreImpl) CreateNotificationTemplate(ctx context.Context, name, tplHTML, tplText, hash string) (*dbgen.NotificationTemplate, error) {
	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	t, err := impl.querier.CreateNotificationTemplate(ctx, &dbgen.CreateNotificationTemplateParams{
		Name:        name,
		ContentHtml: tplHTML,
		ContentText: tplText,
		ExternalID:  hash,
	})

	if err != nil {
		slog.ErrorContext(ctx, "Failed to create notification template", "name", name, "hash", hash, common.ErrAttr(err))
		return nil, err
	}

	slog.InfoContext(ctx, "Upserted notification template", "name", name, "hash", hash)

	return t, nil
}

func (impl *BusinessStoreImpl) RetrieveNotificationTemplate(ctx context.Context, templateHash string) (*dbgen.NotificationTemplate, error) {
	reader := &StoreOneReader[string, dbgen.NotificationTemplate]{
		CacheKey:    templateCacheKey(templateHash),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = QueryKeyString
		reader.QueryFunc = impl.querier.GetNotificationTemplateByHash
	}

	return reader.Read(ctx)
}

func (impl *BusinessStoreImpl) CreateUserNotification(ctx context.Context, n *common.ScheduledNotification) (*dbgen.UserNotification, error) {
	if (n == nil) || (len(n.TemplateHash) == 0) || (len(n.ReferenceID) == 0) {
		return nil, ErrInvalidInput
	}

	if (n.PersistUntil != nil) && n.PersistUntil.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	payload, err := json.Marshal(n.Data)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to serialize payload for notification", common.ErrAttr(err))
		return nil, err
	}

	// NOTE: we don't add template to DB (again) because it should have been done with RegisterEmailTemplatesJob on startup
	params := &dbgen.CreateUserNotificationParams{
		UserID:      Int(n.UserID),
		ReferenceID: n.ReferenceID,
		TemplateID:  Text(n.TemplateHash),
		Subject:     n.Subject,
		Payload:     payload,
		ScheduledAt: Timestampz(n.DateTime),
	}

	if n.PersistUntil != nil {
		params.PersistUntil = Timestampz(*n.PersistUntil)
	}

	if (n.EmailFrom != nil) && (len(*n.EmailFrom) > 0) {
		params.EmailFrom = Text(*n.EmailFrom)
	}
	if n.ReplyToEmail != nil {
		params.ReplyToEmail = Text(*n.ReplyToEmail)
	}
	if (n.EmailTo != nil) && (len(*n.EmailTo) > 0) {
		params.EmailTo = Text(*n.EmailTo)
	}

	switch n.Condition {
	case common.EmptyNotificationCondition:
		params.RequiresSubscription = pgtype.Bool{Valid: false}
	case common.NotificationWithSubscription:
		params.RequiresSubscription = Bool(true)
	case common.NotificationWithoutSubscription:
		params.RequiresSubscription = Bool(false)
	}

	rlog := slog.With("userID", params.UserID.Int32, "refID", params.ReferenceID)

	notif, err := impl.querier.CreateUserNotification(ctx, params)
	if err != nil {
		// ON CONFLICT DO NOTHING returns no rows when a duplicate exists
		if errors.Is(err, pgx.ErrNoRows) {
			rlog.WarnContext(ctx, "User notification already exists")
			return nil, ErrAlreadyExists
		}
		rlog.WarnContext(ctx, "Failed to create user notification", common.ErrAttr(err))
		return nil, err
	}

	rlog.InfoContext(ctx, "Created user notification", "notifID", notif.ID)

	return notif, nil
}

func (impl *BusinessStoreImpl) RetrievePendingUserNotifications(ctx context.Context, since time.Time, maxCount, maxAttempts int) ([]*dbgen.GetPendingUserNotificationsRow, error) {
	if (maxCount <= 0) || since.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	result, err := impl.querier.GetPendingUserNotifications(ctx, &dbgen.GetPendingUserNotificationsParams{
		ScheduledAt:        Timestampz(since),
		Limit:              int32(maxCount),
		ProcessingAttempts: int32(maxAttempts),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			slog.DebugContext(ctx, "No pending notifications found", "since", since)
			return []*dbgen.GetPendingUserNotificationsRow{}, nil
		}

		slog.ErrorContext(ctx, "Failed to retrieve pending user notifications", common.ErrAttr(err))

		return nil, err
	}

	slog.DebugContext(ctx, "Retrieved pending user notifications", "count", len(result), "since", since)

	return result, nil
}

func (impl *BusinessStoreImpl) MarkUserNotificationsAttempted(ctx context.Context, ids []int32) error {
	if len(ids) == 0 {
		return nil
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.UpdateAttemptedUserNotifications(ctx, ids); err != nil {
		slog.ErrorContext(ctx, "Failed to update attempted user notifications", "count", len(ids), common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Updated attempted user notifications", "count", len(ids), "affected", affected)
	}

	return nil
}

func (impl *BusinessStoreImpl) MarkUserNotificationsProcessed(ctx context.Context, ids []int32, t time.Time) error {
	if (len(ids) == 0) || t.IsZero() {
		return nil
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.UpdateProcessedUserNotifications(ctx, &dbgen.UpdateProcessedUserNotificationsParams{
		ProcessedAt: Timestampz(t),
		Column2:     ids,
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to update processed user notifications", "count", len(ids), common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Updated processed user notifications", "count", len(ids), "affected", affected, "processed_at", t)
	}

	return nil
}

func (impl *BusinessStoreImpl) DeleteUnusedNotificationTemplates(ctx context.Context, processedBefore, updatedBefore time.Time) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.DeleteUnusedNotificationTemplates(ctx, &dbgen.DeleteUnusedNotificationTemplatesParams{
		ProcessedAt: Timestampz(processedBefore),
		UpdatedAt:   Timestampz(updatedBefore),
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to delete unused notification templates", common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Deleted unused notification templates", "delivered_before", processedBefore, "updated_before", updatedBefore, "affected", affected)
	}

	return nil
}

func (impl *BusinessStoreImpl) DeleteSentUserNotifications(ctx context.Context, before time.Time) error {
	if before.IsZero() {
		return ErrInvalidInput
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.DeleteProcessedUserNotifications(ctx, Timestampz(before)); err != nil {
		slog.ErrorContext(ctx, "Failed to delete sent user notifications", common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Deleted sent user notifications", "before", before, "affected", affected)
	}

	return nil
}

func (impl *BusinessStoreImpl) DeleteUnsentUserNotifications(ctx context.Context, before time.Time) error {
	if before.IsZero() {
		return ErrInvalidInput
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.DeleteUnprocessedUserNotifications(ctx, Timestampz(before)); err != nil {
		slog.ErrorContext(ctx, "Failed to delete UNsent user notifications", common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Deleted UNsent user notifications", "before", before, "affected", affected)
	}

	return nil
}

func (impl *BusinessStoreImpl) DeletePendingUserNotification(ctx context.Context, user *dbgen.User, referenceID string) error {
	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.DeletePendingUserNotification(ctx, &dbgen.DeletePendingUserNotificationParams{
		UserID:      Int(user.ID),
		ReferenceID: referenceID,
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to delete pending user notification", "userID", user.ID, "refID", referenceID, common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Deleted pending user notification", "userID", user.ID, "refID", referenceID, "affected", affected)
	}

	return nil
}

func (impl *BusinessStoreImpl) RetrieveUsersWithPendingWeeklyReport(
	ctx context.Context,
	limit, lastSeenUserID int32,
	referencePrefix, referenceSuffix string,
	expiredStatus string,
) ([]*dbgen.GetUsersWithPendingWeeklyReportRow, error) {
	if limit <= 0 || lastSeenUserID < 0 || len(referencePrefix) == 0 || len(referenceSuffix) == 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	users, err := impl.querier.GetUsersWithPendingWeeklyReport(ctx, &dbgen.GetUsersWithPendingWeeklyReportParams{
		Limit:           limit,
		UserID:          lastSeenUserID,
		ReferencePrefix: referencePrefix,
		ReferenceSuffix: referenceSuffix,
		ExpiredStatus:   expiredStatus,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []*dbgen.GetUsersWithPendingWeeklyReportRow{}, nil
		}
		slog.ErrorContext(
			ctx,
			"Failed to retrieve users with pending weekly report",
			"limit",
			limit,
			"lastSeenUserID",
			lastSeenUserID,
			"prefix",
			referencePrefix,
			"suffix",
			referenceSuffix,
			common.ErrAttr(err),
		)
		return nil, err
	}

	slog.DebugContext(ctx, "Fetched users with pending weekly report", "count", len(users), "limit", limit, "lastSeenUserID", lastSeenUserID, "prefix", referencePrefix, "suffix", referenceSuffix)

	return users, nil
}

func (impl *BusinessStoreImpl) RetrieveUsersWithPendingMonthlyReport(
	ctx context.Context,
	limit, lastSeenUserID int32,
	referencePrefix, referenceSuffix string,
	expiredStatus string,
) ([]*dbgen.GetUsersWithPendingMonthlyReportRow, error) {
	if limit <= 0 || lastSeenUserID < 0 || len(referencePrefix) == 0 || len(referenceSuffix) == 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	users, err := impl.querier.GetUsersWithPendingMonthlyReport(ctx, &dbgen.GetUsersWithPendingMonthlyReportParams{
		Limit:           limit,
		UserID:          lastSeenUserID,
		ReferencePrefix: referencePrefix,
		ReferenceSuffix: referenceSuffix,
		ExpiredStatus:   expiredStatus,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []*dbgen.GetUsersWithPendingMonthlyReportRow{}, nil
		}
		slog.ErrorContext(
			ctx,
			"Failed to retrieve users with pending monthly report",
			"limit",
			limit,
			"lastSeenUserID",
			lastSeenUserID,
			"prefix",
			referencePrefix,
			"suffix",
			referenceSuffix,
			common.ErrAttr(err),
		)
		return nil, err
	}

	slog.DebugContext(ctx, "Fetched users with pending monthly report", "count", len(users), "limit", limit, "lastSeenUserID", lastSeenUserID, "prefix", referencePrefix, "suffix", referenceSuffix)

	return users, nil
}
