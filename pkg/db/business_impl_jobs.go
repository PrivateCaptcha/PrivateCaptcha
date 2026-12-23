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

const asyncTaskTTL = 1 * time.Minute

func (impl *BusinessStoreImpl) RetrieveLock(ctx context.Context, name string) (*dbgen.Lock, error) {
	if len(name) == 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	result, err := impl.querier.GetLock(ctx, name)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// slog.WarnContext(ctx, "Lock is still taken", "name", name)
			return nil, ErrRecordNotFound
		}
		slog.ErrorContext(ctx, "Failed to get lock", "name", name, common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Retrieved a lock", "name", name)

	return result, nil
}

func (impl *BusinessStoreImpl) AcquireLock(ctx context.Context, name string, data []byte, expiration time.Time) (*dbgen.Lock, error) {
	if (len(name) == 0) || expiration.IsZero() {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	lock, err := impl.querier.InsertLock(ctx, &dbgen.InsertLockParams{
		Name:      name,
		Data:      data,
		ExpiresAt: Timestampz(expiration),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// slog.WarnContext(ctx, "Lock is still taken", "name", name)
			return nil, ErrLocked
		}
		slog.ErrorContext(ctx, "Failed to acquire a lock", "name", name, common.ErrAttr(err))
		return nil, err
	}

	slog.DebugContext(ctx, "Acquired a lock", "name", name, "expires_at", lock.ExpiresAt.Time)

	return lock, nil
}

func (impl *BusinessStoreImpl) ReleaseLock(ctx context.Context, name string) error {
	if impl.querier == nil {
		return ErrMaintenance
	}
	affected, err := impl.querier.DeleteLock(ctx, name)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to release a lock", "name", name, common.ErrAttr(err))
	}

	slog.DebugContext(ctx, "Released a lock", "name", name, "affected", affected)

	return err
}

func (impl *BusinessStoreImpl) CreateNewAsyncTask(ctx context.Context, data interface{}, handler string, user *dbgen.User, scheduledAt time.Time, referenceID string) (*dbgen.AsyncTask, error) {
	if (data == nil) && (user == nil) {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	payload, err := json.Marshal(data)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to serialize payload for async request", common.ErrAttr(err))
		return nil, err
	}

	if scheduledAt.IsZero() {
		scheduledAt = time.Now().UTC()
	}

	params := &dbgen.CreateAsyncTaskParams{
		Input:       payload,
		Handler:     handler,
		ReferenceID: referenceID,
		ScheduledAt: Timestampz(scheduledAt),
	}
	if user != nil {
		params.UserID = Int(user.ID)
	}

	tnow := time.Now().UTC()
	uuid, err := impl.querier.CreateAsyncTask(ctx, params)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to create async request", common.ErrAttr(err))
		return nil, err
	}

	taskIDStr := UUIDToString(uuid)

	slog.DebugContext(ctx, "Created async task", "taskID", taskIDStr)

	// yes, we "fake" the response in order not to make Postgres to send (potentially large) inputs copy back
	task := &dbgen.AsyncTask{
		ID:                 uuid,
		Handler:            handler,
		Input:              payload,
		Output:             nil,
		UserID:             params.UserID,
		ReferenceID:        referenceID,
		ProcessingAttempts: 0,
		CreatedAt:          Timestampz(tnow),
		ScheduledAt:        params.ScheduledAt,
		ProcessedAt:        pgtype.Timestamptz{},
	}

	cacheKey := asyncTaskCacheKey(taskIDStr)
	_ = impl.cache.SetEx(ctx, cacheKey, task, asyncTaskTTL, defaultCacheRefresh)

	return task, nil
}

func (impl *BusinessStoreImpl) RetrieveAsyncTask(ctx context.Context, uuid pgtype.UUID, user *dbgen.User) (*dbgen.AsyncTask, error) {
	reader := &StoreOneReader[pgtype.UUID, dbgen.AsyncTask]{
		CacheKey:    asyncTaskCacheKey(UUIDToString(uuid)),
		Cache:       impl.cache,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryFunc = impl.querier.GetAsyncTask
		reader.QueryKeyFunc = queryKeyStringUUID
	}

	task, err := reader.Read(ctx)
	if err != nil {
		return nil, err
	}

	if task.UserID.Valid && (user != nil) && (task.UserID.Int32 != user.ID) {
		return nil, ErrPermissions
	}

	return task, nil
}

func (impl *BusinessStoreImpl) RetrievePendingAsyncTasks(ctx context.Context, count int, before time.Time, maxAttemptsByHandler map[string]int32) ([]*dbgen.GetPendingAsyncTasksRow, error) {
	if count <= 0 {
		return nil, ErrInvalidInput
	}

	if impl.querier == nil {
		return nil, ErrMaintenance
	}

	handlers := make([]string, 0, len(maxAttemptsByHandler))
	maxAttempts := make([]int32, 0, len(maxAttemptsByHandler))
	for handler, limit := range maxAttemptsByHandler {
		handlers = append(handlers, handler)
		maxAttempts = append(maxAttempts, limit)
	}

	tasks, err := impl.querier.GetPendingAsyncTasks(ctx, &dbgen.GetPendingAsyncTasksParams{
		Handlers:    handlers,
		MaxAttempts: maxAttempts,
		ScheduledAt: Timestampz(before),
		BatchLimit:  int32(count),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return []*dbgen.GetPendingAsyncTasksRow{}, nil
		}

		slog.ErrorContext(ctx, "Failed to retrieve async tasks", "before", before, "count", count, common.ErrAttr(err))

		return nil, err
	}

	slog.DebugContext(ctx, "Fetched pending async tasks", "count", len(tasks))

	return tasks, nil
}

func (impl *BusinessStoreImpl) DeleteOldAsyncTasks(ctx context.Context, before time.Time) error {
	if before.IsZero() {
		return ErrInvalidInput
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.DeleteOldAsyncTasks(ctx, Timestampz(before)); err != nil {
		slog.ErrorContext(ctx, "Failed to delete old async request", common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Deleted old async tasks", "before", before, "affected", affected)
	}

	return nil
}

// ClaimAsyncTask atomically claims a pending async task for execution by
// incrementing processing_attempts, conditional on the task still being
// unprocessed and below maxProcessingAttempts. It returns true when this
// caller acquired the claim (rows affected > 0) and false when another
// runner already completed the task or it has exhausted its attempts.
func (impl *BusinessStoreImpl) ClaimAsyncTask(ctx context.Context, uuid pgtype.UUID, maxProcessingAttempts int32) (bool, error) {
	if !uuid.Valid {
		return false, ErrInvalidInput
	}

	if impl.querier == nil {
		return false, ErrMaintenance
	}

	affected, err := impl.querier.ClaimAsyncTask(ctx, &dbgen.ClaimAsyncTaskParams{
		ID:                 uuid,
		ProcessingAttempts: maxProcessingAttempts,
	})
	if err != nil {
		slog.ErrorContext(ctx, "Failed to claim async task", "id", UUIDToString(uuid), common.ErrAttr(err))
		return false, err
	}

	claimed := affected > 0

	// Invalidate the cache so subsequent RetrieveAsyncTask reads observe the
	// incremented processing_attempts / processed_at written by this claim.
	cacheKey := asyncTaskCacheKey(UUIDToString(uuid))
	impl.cache.Delete(ctx, cacheKey)

	return claimed, nil
}

func (impl *BusinessStoreImpl) UpdateAsyncTask(ctx context.Context, uuid pgtype.UUID, output []byte, processedAt time.Time) error {
	if !uuid.Valid {
		return ErrInvalidInput
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.UpdateAsyncTask(ctx, &dbgen.UpdateAsyncTaskParams{
		ID:          uuid,
		Output:      output,
		ProcessedAt: Timestampz(processedAt), // if processedAt.IsZero(), we set to NULL
	}); err != nil {
		slog.ErrorContext(ctx, "Failed to update async task", "id", UUIDToString(uuid), common.ErrAttr(err))
		return err
	} else {
		slog.DebugContext(ctx, "Updated async task", "id", UUIDToString(uuid), "affected", affected)
	}

	cacheKey := asyncTaskCacheKey(UUIDToString(uuid))
	impl.cache.Delete(ctx, cacheKey)

	return nil
}
