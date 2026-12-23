package db

import (
	"context"
	"log/slog"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
)

func (impl *BusinessStoreImpl) DeleteOldAuditLogs(ctx context.Context, before time.Time) error {
	if before.IsZero() {
		return ErrInvalidInput
	}

	if impl.querier == nil {
		return ErrMaintenance
	}

	if affected, err := impl.querier.DeleteOldAuditLogs(ctx, Timestampz(before)); err != nil {
		slog.ErrorContext(ctx, "Failed to deleted old audit logs", common.ErrAttr(err))
		return err
	} else {
		slog.InfoContext(ctx, "Deleted old audit logs", "before", before, "affected", affected)
	}

	return nil
}

func (impl *BusinessStoreImpl) GetCachedAuditLogs(ctx context.Context, user *dbgen.User, limit int, after time.Time, cachedAfter time.Time) ([]*dbgen.GetUserAuditLogsRow, error) {
	if (limit <= 0) || after.IsZero() || cachedAfter.IsZero() {
		return nil, ErrInvalidInput
	}

	if after.Before(cachedAfter) {
		slog.ErrorContext(ctx, "Audit logs cutoff date should be always after cache key", "after", after, "cachedAfter", cachedAfter)
		return nil, ErrInvalidInput
	}

	cacheKey := userAuditLogsCacheKey(user.ID, cachedAfter.Format(time.DateOnly))
	if logs, err := FetchCachedArray[dbgen.GetUserAuditLogsRow](ctx, impl.cache, cacheKey); err == nil {
		if after.Equal(cachedAfter) {
			if limit > 0 && len(logs) > limit {
				logs = logs[:limit]
			}
			return logs, nil
		}

		result := make([]*dbgen.GetUserAuditLogsRow, 0, len(logs))
		for _, log := range logs {
			if log.AuditLog.CreatedAt.Valid && !log.AuditLog.CreatedAt.Time.Before(after) {
				result = append(result, log)

				if len(result) >= limit {
					break
				}
			}
		}
		return result, nil
	} else {
		return nil, err
	}
}

func (impl *BusinessStoreImpl) RetrieveUserAuditLogs(ctx context.Context, user *dbgen.User, limit int, after time.Time, skipCache bool) ([]*dbgen.GetUserAuditLogsRow, error) {
	if (limit <= 0) || after.IsZero() {
		return nil, ErrInvalidInput
	}

	reader := &StoreArrayReader[*dbgen.GetUserAuditLogsParams, dbgen.GetUserAuditLogsRow]{
		CacheKey:    userAuditLogsCacheKey(user.ID, after.Format(time.DateOnly)),
		Cache:       impl.cache,
		TTL:         5 * time.Minute,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = func(ck CacheKey) (*dbgen.GetUserAuditLogsParams, error) {
			return &dbgen.GetUserAuditLogsParams{
				UserID:    Int(user.ID),
				Offset:    0,
				Limit:     int32(limit),
				CreatedAt: Timestampz(after),
			}, nil
		}
		reader.QueryFunc = impl.querier.GetUserAuditLogs
	}

	if skipCache {
		return reader.Query(ctx)
	} else {
		return reader.Read(ctx)
	}
}

func (impl *BusinessStoreImpl) RetrievePropertyAuditLogs(ctx context.Context, property *dbgen.Property, limit int) ([]*dbgen.GetPropertyAuditLogsRow, error) {
	if limit <= 0 {
		return nil, ErrInvalidInput
	}

	reader := &StoreArrayReader[*dbgen.GetPropertyAuditLogsParams, dbgen.GetPropertyAuditLogsRow]{
		CacheKey:    propertyAuditLogsCacheKey(property.ID),
		Cache:       impl.cache,
		TTL:         5 * time.Minute,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = func(ck CacheKey) (*dbgen.GetPropertyAuditLogsParams, error) {
			return &dbgen.GetPropertyAuditLogsParams{
				EntityID:  Int8(int64(property.ID)),
				CreatedAt: property.CreatedAt,
				Offset:    0,
				Limit:     int32(limit),
			}, nil
		}
		reader.QueryFunc = impl.querier.GetPropertyAuditLogs
	}

	logs, err := reader.Read(ctx)
	if err != nil {
		return nil, err
	}

	// extra slice is due to possible caching in portal where for /auditlogs we can fetch and cache multiple entries
	// but later for /property/auditlogs we will show only up to {limit}
	return logs[0:min(len(logs), limit)], nil
}

func (impl *BusinessStoreImpl) RetrieveFormAuditLogs(ctx context.Context, form *dbgen.Form, limit int) ([]*dbgen.GetFormAuditLogsRow, error) {
	if limit <= 0 {
		return nil, ErrInvalidInput
	}

	reader := &StoreArrayReader[*dbgen.GetFormAuditLogsParams, dbgen.GetFormAuditLogsRow]{
		CacheKey:    formAuditLogsCacheKey(form.ID),
		Cache:       impl.cache,
		TTL:         5 * time.Minute,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = func(ck CacheKey) (*dbgen.GetFormAuditLogsParams, error) {
			return &dbgen.GetFormAuditLogsParams{
				EntityID:  Int8(int64(form.ID)),
				CreatedAt: form.CreatedAt,
				Offset:    0,
				Limit:     int32(limit),
			}, nil
		}
		reader.QueryFunc = impl.querier.GetFormAuditLogs
	}

	logs, err := reader.Read(ctx)
	if err != nil {
		return nil, err
	}

	// extra slice is due to possible caching in portal where for /auditlogs we can fetch and cache multiple entries
	// but later for /property/auditlogs we will show only up to {limit}
	return logs[0:min(len(logs), limit)], nil
}

func (impl *BusinessStoreImpl) RetrieveOrganizationAuditLogs(ctx context.Context, org *dbgen.Organization, limit int) ([]*dbgen.GetOrgAuditLogsRow, error) {
	if limit <= 0 {
		return nil, ErrInvalidInput
	}

	reader := &StoreArrayReader[*dbgen.GetOrgAuditLogsParams, dbgen.GetOrgAuditLogsRow]{
		CacheKey:    orgAuditLogsCacheKey(org.ID),
		Cache:       impl.cache,
		TTL:         5 * time.Minute,
		DropInvalid: true,
	}

	if impl.querier != nil {
		reader.QueryKeyFunc = func(ck CacheKey) (*dbgen.GetOrgAuditLogsParams, error) {
			return &dbgen.GetOrgAuditLogsParams{
				EntityID:  Int8(int64(org.ID)),
				CreatedAt: org.CreatedAt,
				Offset:    0,
				Limit:     int32(limit),
			}, nil
		}
		reader.QueryFunc = impl.querier.GetOrgAuditLogs
	}

	logs, err := reader.Read(ctx)
	if err != nil {
		return nil, err
	}

	// extra slice is due to possible caching in portal where for /auditlogs we can fetch and cache multiple entries
	// but later for /org/auditlogs we will show only up to {limit}
	return logs[0:min(len(logs), limit)], nil
}
