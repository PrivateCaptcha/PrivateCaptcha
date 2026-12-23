package api

import (
	"log/slog"
	"math/rand"
	"sync"
	"testing"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/difficulty"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/leakybucket"
)

const (
	testBucketSize = 5 * time.Minute
)

// this test is in api package due to the need to connect to clickhouse
func TestBackfillLevels(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}

	// minutes per bucket
	levels := difficulty.NewLevels(timeSeries, 200, testBucketSize)
	levels.Init(500*time.Millisecond /*access log*/, 700*time.Millisecond /*backfill*/, 100*time.Millisecond, &sync.WaitGroup{})
	defer levels.Stop()
	tnow := time.Now()
	userID := int32(123)

	fingerprints := []common.TFingerprint{common.RandomFingerprint(), common.RandomFingerprint(), common.RandomFingerprint()}
	prop := difficulty.NewDBProperty(&dbgen.Property{
		ID:         123,
		ExternalID: *randomUUID(),
		OrgOwnerID: db.Int(userID),
		OrgID:      db.Int(678),
		Level:      db.Int2(int16(common.DifficultyLevelSmall)),
		Growth:     dbgen.DifficultyGrowthFast,
		CreatedAt:  db.Timestampz(tnow),
		UpdatedAt:  db.Timestampz(tnow),
	})

	ctx := t.Context()
	recordAccess := func(fingerprint common.TFingerprint, timestamp time.Time) {
		_ = levels.RecordAccess(ctx, &common.AccessRecord{
			Fingerprint: fingerprint,
			UserID:      prop.OwnerID(),
			OrgID:       prop.OrgID(),
			PropertyID:  prop.ID(),
			Timestamp:   timestamp,
		})
	}

	var diff common.DifficultyBreakdown
	var level leakybucket.TLevel
	// NOTE: for the buckets that are "the same", we will not update {leakRate} on the 2+ go as
	// from the bucket's perspective following events will be "in the past" (time will be advanced on the 1st go)
	// and for the past events we only increment the level, as the leak "has been accounted for"
	buckets := []int{5, 4, 3, 2, 2, 1, 1, 1, 1}
	nanoseconds := testBucketSize.Nanoseconds()
	const iterations = 1000
	neutral := leakybucket.PropertyTraffic{VerificationRate: 1}
	diffInterval := time.Duration(nanoseconds / iterations)

	for _, bucket := range buckets {
		btime := tnow.Add(-time.Duration(bucket) * testBucketSize)

		for i := 0; i < iterations; i++ {
			fingerprint := fingerprints[rand.Intn(len(fingerprints))]
			t := btime.Add(time.Duration(i) * diffInterval)
			recordAccess(fingerprint, t)
			diff, level, _ = levels.DifficultyEx(ctx, fingerprint, fingerprint, prop, t, neutral)
			if (i+1)%250 == 0 {
				slog.Debug("Simulating requests", "difficulty", diff, "level", level, "eventTime", t, "i", i, "bucket", bucket)
			}
		}
	}

	fingerprint := common.RandomFingerprint()
	// reinit diff to neglect effect of other properties
	recordAccess(fingerprint, tnow)
	diff, level, _ = levels.DifficultyEx(ctx, fingerprint, fingerprint, prop, tnow, neutral)

	if diff.Total() == uint8(common.DifficultyLevelSmall) {
		t.Errorf("Difficulty did not grow: %v", diff)
	}

	// we need to wait for the timeout in the ProcessAccessLog() to make sure we have accurate counts
	// and also for cache to expire in BackfillDifficulty()
	time.Sleep(1 * time.Second)

	levels.Reset()

	// now this should cause the backfill request to be fired
	recordAccess(fingerprint, tnow)
	resetDifficulty, resetLevel, _ := levels.DifficultyEx(ctx, fingerprint, fingerprint, prop, tnow, neutral)
	if resetLevel != 1 {
		t.Errorf("Unexpected level after stats reset: %v", resetLevel)
	}
	if resetDifficulty.Total() >= diff.Total() {
		t.Errorf("Difficulty did not drop after stats reset: reset=%v before=%v", resetDifficulty, diff)
	}

	backfilled := false
	var actualDifficulty common.DifficultyBreakdown
	var actualLevel leakybucket.TLevel
	// The retry loop can add only a few live requests, so this proves historical stats were loaded.
	minBackfilledLevel := leakybucket.TLevel(iterations)

	for attempt := 0; attempt < 5; attempt++ {
		// give time to backfill difficulty
		time.Sleep(1 * time.Second)
		recordAccess(fingerprint, tnow)
		actualDifficulty, actualLevel, _ = levels.DifficultyEx(ctx, fingerprint, fingerprint, prop, tnow, neutral)
		if actualLevel > minBackfilledLevel {
			backfilled = true
			break
		}

		slog.Debug("Waiting for backfill...", "difficulty", actualDifficulty, "level", actualLevel, "minLevel", minBackfilledLevel)
	}

	slog.Debug("Backfill waiting finished", "difficulty", actualDifficulty, "level", actualLevel)

	if !backfilled {
		t.Errorf(
			"Property level was not backfilled. actualDifficulty=%v actualLevel=%v minLevel=%v preResetDifficulty=%v preResetLevel=%v",
			actualDifficulty,
			actualLevel,
			minBackfilledLevel,
			diff,
			level,
		)
	}
}
