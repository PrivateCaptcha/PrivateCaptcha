package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/config"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	db_test "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/tests"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/difficulty"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/leakybucket"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/maintenance"
)

func insertVerifyMonthlyGCRecord(t *testing.T, ctx context.Context, userID, orgID int32) {
	t.Helper()
	ts, ok := timeSeries.(*db.TimeSeriesDB)
	if !ok {
		t.Skip("skipping ClickHouse integration test")
	}
	if _, err := ts.Clickhouse.ExecContext(ctx, `
INSERT INTO privatecaptcha.verify_logs_1mo
    (user_id, org_id, timestamp, success_count, failure_count)
VALUES ({user_id:UInt32}, {org_id:UInt32}, {timestamp:DateTime}, 1, 1)`,
		clickhouse.Named("user_id", uint32(userID)),
		clickhouse.Named("org_id", uint32(orgID)),
		clickhouse.DateNamed("timestamp", time.Now().UTC(), clickhouse.Seconds)); err != nil {
		t.Fatal(err)
	}
}

func assertVerifyMonthlyGCRows(t *testing.T, ctx context.Context, column string, id int32, want uint64) {
	t.Helper()
	ts, ok := timeSeries.(*db.TimeSeriesDB)
	if !ok {
		t.Skip("skipping ClickHouse integration test")
	}
	if column != "user_id" && column != "org_id" {
		t.Fatalf("unsupported verify monthly column %q", column)
	}
	var count uint64
	if err := ts.Clickhouse.QueryRowContext(ctx, `
SELECT count()
FROM privatecaptcha.verify_logs_1mo
WHERE `+column+` = {id:UInt32}`, clickhouse.Named("id", uint32(id))).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != want {
		t.Fatalf("verify monthly rows for %s %d = %d, want %d", column, id, count, want)
	}
}

func gcPropertyDataTestSuite(ctx context.Context, property *dbgen.Property, deleter func(p *dbgen.Property) error, expectDeleted bool, t *testing.T) {
	t.Helper()

	const requests = 1000
	tnow := time.Now().In(time.FixedZone("UTC+3", 3*60*60))
	dp := difficulty.NewDBProperty(property)

	for i := 0; i < requests; i++ {
		fingerprint := common.RandomFingerprint()
		timestamp := tnow.Add(time.Duration(i) * 10 * time.Second)
		_ = server.Levels.RecordAccess(ctx, &common.AccessRecord{
			Fingerprint: fingerprint,
			UserID:      dp.OwnerID(),
			OrgID:       dp.OrgID(),
			PropertyID:  dp.ID(),
			Timestamp:   timestamp,
		})
		server.Levels.Difficulty(ctx, fingerprint, dp, timestamp, leakybucket.PropertyTraffic{VerificationRate: 1})
	}

	// we need to wait for the timeout in the ProcessAccessLog()
	time.Sleep(1 * time.Second)

	request := &common.BackfillRequest{
		OrgID:      property.OrgID.Int32,
		UserID:     property.OrgOwnerID.Int32,
		PropertyID: property.ID,
	}
	from := tnow

	stats, err := timeSeries.RetrievePropertyStatsSince(ctx, request, from)
	if err != nil {
		t.Fatal(err)
	}

	if len(stats) == 0 {
		t.Error("There are no stats found")
	}

	err = deleter(property)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)

	job := &maintenance.GarbageCollectDataJob{
		Age:        -time.Minute, // Keep immediate cleanup independent of application/Postgres clock skew.
		BusinessDB: store,
		TimeSeries: timeSeries,
	}

	err = job.RunOnce(ctx, job.NewParams())
	if err != nil {
		t.Fatal(err)
	}

	stats, err = timeSeries.RetrievePropertyStatsSince(ctx, request, from)
	if err != nil {
		t.Fatal(err)
	}

	nonZeroStatsCount := 0
	for _, s := range stats {
		if s.Count > 0 {
			nonZeroStatsCount++
		}
	}

	if expectDeleted && nonZeroStatsCount > 0 {
		t.Errorf("There are %v stats found", nonZeroStatsCount)
	}
	if !expectDeleted && nonZeroStatsCount == 0 {
		t.Error("There are no stats found")
	}
	if !expectDeleted {
		job.GradualDataCleanup = config.NewStaticValue(common.GradualDataCleanupKey, "true")
		if err := job.RunOnce(ctx, job.NewParams()); err != nil {
			t.Fatal(err)
		}

		stats, err = timeSeries.RetrievePropertyStatsSince(ctx, request, from)
		if err != nil {
			t.Fatal(err)
		}

		for _, s := range stats {
			if s.Count > 0 {
				t.Error("Stats remain after gradual data cleanup")
				break
			}
		}
	}
}

func gcFormDataTestSuite(ctx context.Context, form *dbgen.Form, deleter func(f *dbgen.Form) error, expectDeleted bool, t *testing.T) {
	t.Helper()

	const requests = 400

	for i := 0; i < requests; i++ {
		server.addFormSubmitRecord(ctx, form, int8(i%2))
	}

	// we need to wait for the timeout in the ProcessAccessLog()
	time.Sleep(1 * time.Second)

	stats, err := timeSeries.RetrieveFormStatsByPeriod(ctx, form.OrgID.Int32, form.ID, common.TimePeriodToday)
	if err != nil {
		t.Fatal(err)
	}

	if len(stats) == 0 {
		t.Error("There are no stats found")
	}

	err = deleter(form)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)

	job := &maintenance.GarbageCollectDataJob{
		Age:        -time.Minute, // Keep immediate cleanup independent of application/Postgres clock skew.
		BusinessDB: store,
		TimeSeries: timeSeries,
	}

	err = job.RunOnce(ctx, job.NewParams())
	if err != nil {
		t.Fatal(err)
	}

	if err := timeSeries.DropCache(ctx, "form_stats_period"); err != nil {
		t.Error(err)
	}

	stats, err = timeSeries.RetrieveFormStatsByPeriod(ctx, form.OrgID.Int32, form.ID, common.TimePeriodToday)
	if err != nil {
		t.Fatal(err)
	}

	nonZeroStatsCount := 0
	nonZeroStatsSum := 0
	for _, s := range stats {
		if (s.SuccessCount > 0) || (s.FailureCount > 0) {
			nonZeroStatsCount++
			nonZeroStatsSum += s.SuccessCount + s.FailureCount
		}
	}

	if expectDeleted && nonZeroStatsCount > 0 {
		t.Errorf("There are %v stats found (sum %v)", nonZeroStatsCount, nonZeroStatsSum)
	}
	if !expectDeleted && nonZeroStatsCount == 0 {
		t.Error("There are no stats found")
	}
	if !expectDeleted {
		job.GradualDataCleanup = config.NewStaticValue(common.GradualDataCleanupKey, "true")
		if err := job.RunOnce(ctx, job.NewParams()); err != nil {
			t.Fatal(err)
		}
		if err := timeSeries.DropCache(ctx, "form_stats_period"); err != nil {
			t.Error(err)
		}
		timeFrom := time.Now().UTC().AddDate(0, 0, -1).Truncate(1 * time.Hour)
		_ = cache.Delete(ctx, db.FormStatsCacheKey(form.ID, timeFrom.Format(time.DateTime)))

		stats, err = timeSeries.RetrieveFormStatsByPeriod(ctx, form.OrgID.Int32, form.ID, common.TimePeriodToday)
		if err != nil {
			t.Fatal(err)
		}

		for _, s := range stats {
			if s.SuccessCount > 0 || s.FailureCount > 0 {
				t.Error("Stats remain after gradual data cleanup")
				break
			}
		}
	}
}

func TestGCExpiredAPIKeys(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, _, err := db_test.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	createKey := func(name string, expiresAt time.Time) string {
		t.Helper()
		params := db_test.CreateNewPuzzleAPIKeyParams(name, now, 24*time.Hour, 10.0)
		params.ExpiresAt = db.Timestampz(expiresAt)
		key, _, err := store.Impl().CreateAPIKey(ctx, user, params)
		if err != nil {
			t.Fatal(err)
		}
		return db.UUIDToSecret(key.ExternalID)
	}
	old := createKey("Expired 91 days ago", now.Add(-91*24*time.Hour))
	recent := createKey("Expired 89 days ago", now.Add(-89*24*time.Hour))
	active := createKey("Active", now.Add(24*time.Hour))

	job := &maintenance.GarbageCollectDataJob{
		Age:        30 * 24 * time.Hour,
		BusinessDB: store,
		TimeSeries: timeSeries,
	}
	if err := job.RunOnce(ctx, job.NewParams()); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Impl().RetrieveAPIKey(ctx, old); !errors.Is(err, db.ErrNegativeCacheHit) {
		t.Errorf("Expected the old expired key to be removed, got %v", err)
	}
	if _, err := store.Impl().RetrieveAPIKey(ctx, recent); err != nil {
		t.Errorf("Expected the recently expired key to remain, got %v", err)
	}
	if _, err := store.Impl().RetrieveAPIKey(ctx, active); err != nil {
		t.Errorf("Expected the active key to remain, got %v", err)
	}

	if err := job.RunOnce(ctx, &maintenance.GarbageCollectDataParams{
		Age:              job.Age,
		ExpiredAPIKeyAge: 60 * 24 * time.Hour,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Impl().RetrieveAPIKey(ctx, recent); !errors.Is(err, db.ErrNegativeCacheHit) {
		t.Errorf("Expected the 60-day retention to remove the recently expired key, got %v", err)
	}
}

func TestGCPropertyData(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()

	user, org, err := db_test.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}

	property, err := db_test.CreatePropertyForOrg(ctx, store, org)
	if err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Fatal(err)
	}

	gcPropertyDataTestSuite(ctx, property, func(p *dbgen.Property) error {
		_, err := store.Impl().SoftDeleteProperty(ctx, p, org, user)
		return err
	}, false, t)
}

func TestGCPropertyOrgData(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()

	user, org, err := db_test.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}

	property, err := db_test.CreatePropertyForOrg(ctx, store, org)
	if err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Fatal(err)
	}

	insertVerifyMonthlyGCRecord(t, ctx, user.ID, org.ID)
	assertVerifyMonthlyGCRows(t, ctx, "org_id", org.ID, 1)
	gcPropertyDataTestSuite(ctx, property, func(p *dbgen.Property) error {
		_, err := store.Impl().SoftDeleteOrganization(ctx, org, user)
		return err
	}, false, t)
	assertVerifyMonthlyGCRows(t, ctx, "org_id", org.ID, 0)
}

func TestGCUserData(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()

	user, org, err := db_test.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}

	property, err := db_test.CreatePropertyForOrg(ctx, store, org)
	if err != nil {
		t.Fatal(err)
	}
	if err != nil {
		t.Fatal(err)
	}

	insertVerifyMonthlyGCRecord(t, ctx, user.ID, org.ID)
	assertVerifyMonthlyGCRows(t, ctx, "user_id", user.ID, 1)
	gcPropertyDataTestSuite(ctx, property, func(p *dbgen.Property) error {
		_, err := store.WithTx(ctx, func(impl *db.BusinessStoreImpl) ([]*common.AuditLogEvent, error) {
			event, err := impl.SoftDeleteUser(ctx, user)
			return []*common.AuditLogEvent{event}, err
		})
		return err
	}, true, t)
	assertVerifyMonthlyGCRows(t, ctx, "user_id", user.ID, 0)
}

func TestGCFormData(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()

	user, org, err := db_test.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}

	form, _, _, err := store.Impl().CreateNewForm(ctx,
		db_test.CreateNewPropertyParams(user.ID, "gc-form.example.com"),
		db_test.CreateNewFormParams(user.ID, "https://example.com/submit"),
		org)
	if err != nil {
		t.Fatal(err)
	}

	gcFormDataTestSuite(ctx, form, func(f *dbgen.Form) error {
		_, err := store.Pool.Exec(ctx, "UPDATE backend.forms SET deleted_at = NOW() - INTERVAL '1 hour' WHERE id = $1", form.ID)
		return err
	}, false, t)
}

func TestGCFormOrgData(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()

	user, org, err := db_test.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}

	form, _, _, err := store.Impl().CreateNewForm(ctx,
		db_test.CreateNewPropertyParams(user.ID, "gc-form.example.com"),
		db_test.CreateNewFormParams(user.ID, "https://example.com/submit"),
		org)
	if err != nil {
		t.Fatal(err)
	}

	gcFormDataTestSuite(ctx, form, func(f *dbgen.Form) error {
		tnow := time.Now().UTC()
		timeFrom := tnow.AddDate(0, 0, -1).Truncate(1 * time.Hour)
		strCacheKey := timeFrom.Format(time.DateTime)
		cacheKey := db.FormStatsCacheKey(f.ID, strCacheKey)
		_ = cache.Delete(ctx, cacheKey)

		_, err := store.Impl().SoftDeleteOrganization(ctx, org, user)
		return err
	}, false, t)
}

func TestGCFormUserData(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()

	user, org, err := db_test.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}

	form, _, _, err := store.Impl().CreateNewForm(ctx,
		db_test.CreateNewPropertyParams(user.ID, "gc-form.example.com"),
		db_test.CreateNewFormParams(user.ID, "https://example.com/submit"),
		org)
	if err != nil {
		t.Fatal(err)
	}

	gcFormDataTestSuite(ctx, form, func(f *dbgen.Form) error {
		tnow := time.Now().UTC()
		timeFrom := tnow.AddDate(0, 0, -1).Truncate(1 * time.Hour)
		strCacheKey := timeFrom.Format(time.DateTime)
		cacheKey := db.FormStatsCacheKey(f.ID, strCacheKey)
		_ = cache.Delete(ctx, cacheKey)

		_, err := store.Impl().SoftDeleteUser(ctx, user)
		return err
	}, true, t)
}
