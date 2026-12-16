package maintenance

import (
	"context"
	"log/slog"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/billing"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/config"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
)

const (
	maxSoftDeletedForms         = 30
	maxSoftDeletedProperties    = 30
	maxSoftDeletedOrganizations = 30
	maxSoftDeletedUsers         = 30
	defaultExpiredAPIKeyAge     = 90 * 24 * time.Hour
)

type GarbageCollectDataJob struct {
	Age                time.Duration
	BusinessDB         db.Implementor
	TimeSeries         common.TimeSeriesStore
	GradualDataCleanup common.ConfigItem
}

var _ common.PeriodicJob = (*GarbageCollectDataJob)(nil)

func (j *GarbageCollectDataJob) Timeout() time.Duration {
	return 5 * time.Minute
}

func (j *GarbageCollectDataJob) Interval() time.Duration {
	return 1 * time.Hour
}

func (j *GarbageCollectDataJob) Jitter() time.Duration {
	return 1 * time.Hour
}

func (j *GarbageCollectDataJob) Name() string {
	return "garbage_collect_data_job"
}

func (j *GarbageCollectDataJob) Trigger() <-chan struct{} {
	return nil
}

type GarbageCollectDataParams struct {
	Age              time.Duration `json:"age"`
	ExpiredAPIKeyAge time.Duration `json:"expired_api_key_age"`
}

func (j *GarbageCollectDataJob) NewParams() any {
	return &GarbageCollectDataParams{
		Age:              j.Age,
		ExpiredAPIKeyAge: defaultExpiredAPIKeyAge,
	}
}

func (j *GarbageCollectDataJob) purgeProperties(ctx context.Context, before time.Time) error {
	// NOTE: we're processing properties that are soft-deleted, but org is not
	if properties, err := j.BusinessDB.Impl().RetrieveSoftDeletedProperties(ctx, before, maxSoftDeletedProperties); (err == nil) && (len(properties) > 0) {
		ids := make([]int32, 0, len(properties))
		for _, p := range properties {
			ids = append(ids, p.Property.ID)
		}

		if err := j.TimeSeries.DeletePropertiesData(ctx, ids); err == nil {
			_ = j.BusinessDB.Impl().DeleteProperties(ctx, ids)
		}
	}

	return nil
}

func (j *GarbageCollectDataJob) purgeForms(ctx context.Context, before time.Time) error {
	// NOTE: we're processing forms that are soft-deleted, but org and user are not.
	if forms, err := j.BusinessDB.Impl().RetrieveSoftDeletedForms(ctx, before, maxSoftDeletedForms); (err == nil) && (len(forms) > 0) {
		ids := make([]int32, 0, len(forms))
		for _, f := range forms {
			ids = append(ids, f.Form.ID)
		}

		if err := j.TimeSeries.DeleteFormsData(ctx, ids); err == nil {
			_ = j.BusinessDB.Impl().DeleteForms(ctx, ids)
		}
	}

	return nil
}

func (j *GarbageCollectDataJob) purgeOrganizations(ctx context.Context, before time.Time) error {
	// NOTE: we're processing organizations that are soft-deleted, but user is not
	if organizations, err := j.BusinessDB.Impl().RetrieveSoftDeletedOrganizations(ctx, before, maxSoftDeletedOrganizations); (err == nil) && (len(organizations) > 0) {
		ids := make([]int32, 0, len(organizations))
		for _, p := range organizations {
			ids = append(ids, p.Organization.ID)
		}

		if err := j.TimeSeries.DeleteOrganizationsData(ctx, ids); err == nil {
			_ = j.BusinessDB.Impl().DeleteOrganizations(ctx, ids)
		}
	}

	return nil

}

func (j *GarbageCollectDataJob) purgeUsers(ctx context.Context, before time.Time) error {
	if users, err := j.BusinessDB.Impl().RetrieveSoftDeletedUsers(ctx, before, maxSoftDeletedUsers); (err == nil) && (len(users) > 0) {
		ids := make([]int32, 0, len(users))
		for _, p := range users {
			ids = append(ids, p.User.ID)
		}

		if err := j.TimeSeries.DeleteUsersData(ctx, ids); err == nil {
			_ = j.BusinessDB.Impl().DeleteUsers(ctx, ids)
		}
	}

	return nil

}

func (j *GarbageCollectDataJob) RunOnce(ctx context.Context, params any) error {
	p, ok := params.(*GarbageCollectDataParams)
	if !ok || (p == nil) {
		slog.ErrorContext(ctx, "Job parameter has incorrect type", "params", params, "job", j.Name())
		p = j.NewParams().(*GarbageCollectDataParams)
	}

	now := time.Now().UTC()
	before := now.Add(-p.Age)
	if j.GradualDataCleanup != nil && config.AsBool(j.GradualDataCleanup) {
		if err := j.purgeForms(ctx, before); err != nil {
			return err
		}

		if err := j.purgeProperties(ctx, before); err != nil {
			return err
		}

		if err := j.purgeOrganizations(ctx, before); err != nil {
			return err
		}
	}

	if err := j.purgeUsers(ctx, before); err != nil {
		return err
	}

	apiKeyAge := p.ExpiredAPIKeyAge
	if apiKeyAge <= 0 {
		apiKeyAge = defaultExpiredAPIKeyAge
	}
	return j.BusinessDB.Impl().DeleteExpiredAPIKeys(ctx, now.Add(-apiKeyAge))
}

type ExpireInternalTrialsJob struct {
	PastInterval time.Duration
	Age          time.Duration
	BusinessDB   db.Implementor
	PlanService  billing.PlanService
}

var _ common.PeriodicJob = (*ExpireInternalTrialsJob)(nil)

func (j *ExpireInternalTrialsJob) Timeout() time.Duration {
	return 5 * time.Minute
}

func (ExpireInternalTrialsJob) Interval() time.Duration {
	return 1 * time.Hour
}

func (j *ExpireInternalTrialsJob) Jitter() time.Duration {
	return 30 * time.Minute
}

func (j *ExpireInternalTrialsJob) Trigger() <-chan struct{} {
	return nil
}

func (j *ExpireInternalTrialsJob) Name() string {
	return "expire_internal_trials_job"
}

type ExpireInternalTrialsParams struct {
	PastInterval time.Duration `json:"past_interval"`
	Age          time.Duration `json:"age"`
}

func (j *ExpireInternalTrialsJob) NewParams() any {
	return &ExpireInternalTrialsParams{
		PastInterval: j.PastInterval,
		Age:          j.Age,
	}
}

func (j *ExpireInternalTrialsJob) lookback(pastInterval time.Duration) time.Duration {
	return pastInterval + j.Interval() + 2*j.Jitter()
}

func (j *ExpireInternalTrialsJob) RunOnce(ctx context.Context, params any) error {
	p, ok := params.(*ExpireInternalTrialsParams)
	if !ok || (p == nil) {
		slog.ErrorContext(ctx, "Job parameter has incorrect type", "params", params, "job", j.Name())
		p = j.NewParams().(*ExpireInternalTrialsParams)
	}

	to := time.Now().Add(-p.Age)
	from := to.Add(-j.lookback(p.PastInterval))
	return j.BusinessDB.Impl().ExpireInternalTrials(ctx, from, to, j.PlanService.ActiveTrialStatus(), j.PlanService.ExpiredTrialStatus())
}

type CleanupAuditLogJob struct {
	BusinessDB   db.Implementor
	PastInterval time.Duration
}

var _ common.PeriodicJob = (*CleanupAuditLogJob)(nil)

type CleanupAuditLogParams struct {
	PastInterval time.Duration `json:"past_interval"`
}

func (j *CleanupAuditLogJob) NewParams() any {
	return &CleanupAuditLogParams{
		PastInterval: j.PastInterval,
	}
}
func (j *CleanupAuditLogJob) RunOnce(ctx context.Context, params any) error {
	p, ok := params.(*CleanupAuditLogParams)
	if !ok || (p == nil) {
		slog.ErrorContext(ctx, "Job parameter has incorrect type", "params", params, "job", j.Name())
		p = j.NewParams().(*CleanupAuditLogParams)
	}

	return j.BusinessDB.Impl().DeleteOldAuditLogs(ctx, time.Now().UTC().Add(-p.PastInterval))
}

func (j *CleanupAuditLogJob) Trigger() <-chan struct{} {
	return nil
}

func (j *CleanupAuditLogJob) Timeout() time.Duration {
	return 1 * time.Minute
}

func (j *CleanupAuditLogJob) Interval() time.Duration {
	return 1 * time.Hour
}

func (j *CleanupAuditLogJob) Jitter() time.Duration {
	return 30 * time.Minute
}

func (j *CleanupAuditLogJob) Name() string {
	return "cleanup_audit_log_job"
}

type CleanupAsyncTasksJob struct {
	BusinessDB   db.Implementor
	PastInterval time.Duration
}

var _ common.PeriodicJob = (*CleanupAsyncTasksJob)(nil)

type CleanupAsyncTasksParams struct {
	PastInterval time.Duration `json:"past_interval"`
}

func (j *CleanupAsyncTasksJob) NewParams() any {
	return &CleanupAsyncTasksParams{
		PastInterval: j.PastInterval,
	}
}
func (j *CleanupAsyncTasksJob) RunOnce(ctx context.Context, params any) error {
	p, ok := params.(*CleanupAsyncTasksParams)
	if !ok || (p == nil) {
		slog.ErrorContext(ctx, "Job parameter has incorrect type", "params", params, "job", j.Name())
		p = j.NewParams().(*CleanupAsyncTasksParams)
	}

	return j.BusinessDB.Impl().DeleteOldAsyncTasks(ctx, time.Now().UTC().Add(-p.PastInterval))
}

func (j *CleanupAsyncTasksJob) Trigger() <-chan struct{} {
	return nil
}

func (j *CleanupAsyncTasksJob) Timeout() time.Duration {
	return 1 * time.Minute
}

func (j *CleanupAsyncTasksJob) Interval() time.Duration {
	return 3 * time.Hour
}

func (j *CleanupAsyncTasksJob) Jitter() time.Duration {
	return 1 * time.Hour
}

func (j *CleanupAsyncTasksJob) Name() string {
	return "cleanup_async_tasks_job"
}
