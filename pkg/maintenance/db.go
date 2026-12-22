package maintenance

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
)

type BackfillPropertyDomainsJob struct {
	Store db.Implementor
}

var _ common.OnDemandJob = (*BackfillPropertyDomainsJob)(nil)

func (j *BackfillPropertyDomainsJob) Name() string {
	return "backfill_property_domains_job"
}

type BackfillPropertyDomainsParams struct {
	BatchSize int32 `json:"batch_size"`
	Limit     int32 `json:"limit"`
}

func (j *BackfillPropertyDomainsJob) NewParams() any {
	return &BackfillPropertyDomainsParams{BatchSize: 1000}
}

func (j *BackfillPropertyDomainsJob) RunOnce(ctx context.Context, params any) error {
	p, ok := params.(*BackfillPropertyDomainsParams)
	if !ok || p == nil {
		return db.ErrInvalidInput
	}
	return j.Store.Impl().BackfillPropertyDomains(ctx, p.BatchSize, p.Limit)
}

type CleanupDBCacheJob struct {
	Store db.Implementor
}

var _ common.PeriodicJob = (*CleanupDBCacheJob)(nil)

func (j *CleanupDBCacheJob) Timeout() time.Duration {
	return 1 * time.Minute
}

func (j *CleanupDBCacheJob) Interval() time.Duration {
	return 5 * time.Minute
}

func (j *CleanupDBCacheJob) Jitter() time.Duration {
	return 1
}

func (j *CleanupDBCacheJob) Trigger() <-chan struct{} {
	return nil
}

func (j *CleanupDBCacheJob) Name() string {
	return "cleanup_db_cache_job"
}

type CleanupDBCacheParams struct {
	BatchSize int `json:"batch_size"`
}

func (j *CleanupDBCacheJob) NewParams() any {
	return &CleanupDBCacheParams{BatchSize: 100}
}

func (j *CleanupDBCacheJob) RunOnce(ctx context.Context, params any) error {
	p, ok := params.(*CleanupDBCacheParams)
	if !ok || (p == nil) {
		slog.ErrorContext(ctx, "Job parameter has incorrect type", "params", params, "job", j.Name())
		p = j.NewParams().(*CleanupDBCacheParams)
	}

	const defaultCleanupBatchSize = 100
	batchSize := p.BatchSize
	if batchSize <= 0 || batchSize > math.MaxInt32 {
		slog.WarnContext(ctx, "Invalid session cleanup batch size", "batch_size", p.BatchSize, "job", j.Name())
		batchSize = defaultCleanupBatchSize
	}

	impl := j.Store.Impl()
	cacheErr := impl.DeleteExpiredCache(ctx)
	sessionErr := impl.DeleteExpiredSessions(ctx, int32(batchSize))

	return errors.Join(cacheErr, sessionErr)
}

type CleanupDeletedRecordsJob struct {
	Store db.Implementor
	Age   time.Duration
}

var _ common.PeriodicJob = (*CleanupDeletedRecordsJob)(nil)

func (j *CleanupDeletedRecordsJob) Timeout() time.Duration {
	return 1 * time.Minute
}

func (j *CleanupDeletedRecordsJob) Interval() time.Duration {
	return 24 * time.Hour
}

func (j *CleanupDeletedRecordsJob) Jitter() time.Duration {
	return 1
}

func (j *CleanupDeletedRecordsJob) Trigger() <-chan struct{} {
	return nil
}

func (j *CleanupDeletedRecordsJob) Name() string {
	return "cleanup_deleted_records_job"
}

type CleanupDeletedRecordsParams struct {
	Age time.Duration `json:"age"`
}

func (j *CleanupDeletedRecordsJob) NewParams() any {
	return &CleanupDeletedRecordsParams{
		Age: j.Age,
	}
}

func (j *CleanupDeletedRecordsJob) RunOnce(ctx context.Context, params any) error {
	p, ok := params.(*CleanupDeletedRecordsParams)
	if !ok || (p == nil) {
		slog.ErrorContext(ctx, "Job parameter has incorrect type", "params", params, "job", j.Name())
		p = j.NewParams().(*CleanupDeletedRecordsParams)
	}

	before := time.Now().UTC().Add(-p.Age)
	return j.Store.Impl().DeleteDeletedRecords(ctx, before)
}
