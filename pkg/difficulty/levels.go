package difficulty

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/leakybucket"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/puzzle"
	"github.com/maypok86/otter/v2"
)

var (
	errBackfillPanic = errors.New("panic during backfill")
)

const (
	// DefaultUserLeakPerMinute is the sustained allowance per fingerprint.
	DefaultUserLeakPerMinute = 4
	// Serialized buckets carry their original leak interval. Start fresh on upgrade.
	userBucketsCacheFilename      = "user_buckets_v2.gob"
	defaultBackpressureTimeout    = 10 * time.Millisecond
	propertyBackfillIntervalCount = 12

	// Only fingerprints with network tracking enabled need a live bitmap (so we exepect [maxFingerprintNetworks / hour])
	maxFingerprintNetworks = 100_000
	// MaxFingerprintSnapshotSize bounds the profiles returned by a single warmup query.
	MaxFingerprintSnapshotSize = 100_000

	// Allow several missed updates without charging a shared profile indefinitely for an old attack
	// (meaning, our updater maintenance job runs every 30min + jitter so 3h of "missed updates")
	fingerprintTTL = 6 * time.Hour
	// Eight networks double the work, well above the allowance for ordinary movement
	suspiciousPrefixes = 8
)

type fingerprintSnapshot struct {
	asOf  time.Time
	stats map[common.TFingerprint]common.FingerprintStats
}

// Live network bitmaps and the ClickHouse snapshot are separate. A warmup replaces only the snapshot.
type fingerprintCache struct {
	networks *otter.Cache[common.TFingerprint, networkBitmap]
	snapshot atomic.Pointer[fingerprintSnapshot]
}

func newFingerprintCache(networkLimit int) *fingerprintCache {
	return &fingerprintCache{
		// Expire each bitmap one hour after creation, even when requests keep coming in
		networks: otter.Must(&otter.Options[common.TFingerprint, networkBitmap]{
			MaximumSize:      networkLimit,
			ExpiryCalculator: otter.ExpiryCreating[common.TFingerprint, networkBitmap](time.Hour),
		}),
	}
}

type Levels struct {
	fingerprints        atomic.Pointer[fingerprintCache]
	fingerprintUpdate   sync.Mutex
	timeSeries          common.TimeSeriesStore
	algorithm           Algorithm
	propertyBuckets     *leakybucket.Manager[int32, leakybucket.VarLeakyBucket[int32], *leakybucket.VarLeakyBucket[int32]]
	userBuckets         *leakybucket.Manager[common.TFingerprint, leakybucket.ConstLeakyBucket[common.TFingerprint], *leakybucket.ConstLeakyBucket[common.TFingerprint]]
	accessChan          chan *common.AccessRecord
	backfillChan        chan *common.BackfillRequest
	batchSize           int
	accessLogCancel     context.CancelFunc
	backfillCancel      context.CancelFunc
	backpressureTimeout time.Duration
}

func NewLevels(timeSeries common.TimeSeriesStore, batchSize int, bucketSize time.Duration) *Levels {
	algorithm := NewDifficultyAlgorithm(bucketSize)
	return NewLevelsEx(timeSeries, algorithm, batchSize, bucketSize)
}

func NewLevelsEx(timeSeries common.TimeSeriesStore, algorithm Algorithm, batchSize int, bucketSize time.Duration) *Levels {
	const (
		propertyBucketCap  = math.MaxUint32
		maxPropertyBuckets = 100_000
		// Budget for 10,000 new single-request fingerprints/s per server. At 4 leaks/min each lives for 15s:
		// 10,000 * 15 = 150,000 active buckets, plus 100,000 for bursts and repeat requests that drain later.
		maxUserBuckets = 250_000
		userBucketCap  = math.MaxUint32
		userBucketSize = time.Minute / DefaultUserLeakPerMinute
	)

	levels := &Levels{
		timeSeries:          timeSeries,
		algorithm:           algorithm,
		propertyBuckets:     leakybucket.NewManager[int32, leakybucket.VarLeakyBucket[int32]](maxPropertyBuckets, propertyBucketCap, bucketSize),
		userBuckets:         leakybucket.NewDrainingManager[common.TFingerprint](maxUserBuckets, userBucketCap, userBucketSize),
		accessChan:          make(chan *common.AccessRecord, 10*batchSize),
		backfillChan:        make(chan *common.BackfillRequest, batchSize),
		batchSize:           batchSize,
		accessLogCancel:     func() {},
		backfillCancel:      func() {},
		backpressureTimeout: defaultBackpressureTimeout,
	}

	levels.fingerprints.Store(newFingerprintCache(maxFingerprintNetworks))
	return levels
}

func (levels *Levels) BackfillTimeout() time.Duration {
	return levels.backpressureTimeout
}

func (levels *Levels) Init(accessLogInterval, backfillInterval, backpressureTimeout time.Duration, workers *sync.WaitGroup) {
	levels.backpressureTimeout = max(backpressureTimeout, defaultBackpressureTimeout)

	const (
		maxPendingBatchSize = 100_000
		levelsService       = "levels"
	)
	var accessCtx context.Context
	accessBaseCtx := context.WithValue(context.Background(), common.ServiceContextKey, levelsService)
	accessCtx, levels.accessLogCancel = context.WithCancel(
		context.WithValue(accessBaseCtx, common.TraceIDContextKey, "access_log"))
	workers.Go(func() {
		common.ProcessBatchArray(accessCtx, levels.accessChan, accessLogInterval, levels.batchSize, maxPendingBatchSize, levels.timeSeries.WriteAccessLogBatch)
	})

	difficultyBaseCtx := context.WithValue(context.Background(), common.ServiceContextKey, levelsService)
	backfillCtx, cancel := context.WithCancel(context.WithValue(difficultyBaseCtx, common.TraceIDContextKey, "backfill_difficulty"))
	levels.backfillCancel = cancel
	workers.Go(func() { levels.backfillDifficulty(backfillCtx, backfillInterval) })
}

func (l *Levels) Stop() {
	slog.Debug("Shutting down levels routines")
	l.StopAccessLog()
	l.StopBackfill()
}

func (l *Levels) StopAccessLog() {
	l.accessLogCancel()
}

func (l *Levels) StopBackfill() {
	l.backfillCancel()
}

func (l *Levels) DifficultyEx(ctx context.Context, fingerprint common.TFingerprint, p Property, tnow time.Time, traffic leakybucket.PropertyTraffic) (uint8, leakybucket.TLevel, error) {
	propertyAddResult := l.propertyBuckets.Add(p.ID(), 1, tnow)
	var backfillErr error
	if !propertyAddResult.Found {
		backfillErr = l.backfillProperty(ctx, p)
	}

	userAddResult := l.userBuckets.Add(fingerprint, 1, tnow)

	history := l.fingerprintStats(fingerprint, tnow)
	difficulty := l.algorithm.Difficulty(&propertyAddResult, &userAddResult, p, traffic, history)

	return difficulty, propertyAddResult.CurrLevel, backfillErr
}

func (l *Levels) Difficulty(ctx context.Context, fingerprint common.TFingerprint, p Property, tnow time.Time, traffic leakybucket.PropertyTraffic) uint8 {
	diff, _, _ := l.DifficultyEx(ctx, fingerprint, p, tnow, traffic)
	return diff
}

func (l *Levels) fingerprintStats(id common.TFingerprint, now time.Time) common.FingerprintStats {
	var stats common.FingerprintStats
	if id == 0 {
		return stats
	}
	state := l.fingerprints.Load()
	if snapshot := state.snapshot.Load(); snapshot != nil && now.Sub(snapshot.asOf) < fingerprintTTL {
		stats = snapshot.stats[id]
	}
	// ClickHouse may already include some or all local observations. Taking the maximum avoids double counting.
	// A bitmap can span UTC midnight, so yesterday's networks can briefly count toward both today and recurrence.
	if local, ok := state.networks.GetIfPresent(id); ok {
		stats.DailyPrefixes = max(stats.DailyPrefixes, local.count())
	}
	return stats
}

// UpdateFingerprints replaces the snapshot with up to count profiles and returns the number loaded.
func (l *Levels) UpdateFingerprints(ctx context.Context, now time.Time, count int) (int, error) {
	if err := ctx.Err(); err != nil {
		slog.ErrorContext(ctx, "Cannot start fingerprint snapshot update", common.ErrAttr(err))
		return 0, err
	}
	// Prevent a slow query from overwriting a newer snapshot
	if !l.fingerprintUpdate.TryLock() {
		return 0, nil
	}
	defer l.fingerprintUpdate.Unlock()

	state := l.fingerprints.Load()
	stats, err := l.timeSeries.RetrieveFingerprintStats(ctx, now, common.FingerprintQueryParams{
		Limit:              count,
		SuspiciousPrefixes: suspiciousPrefixes,
	})
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		slog.ErrorContext(ctx, "Cannot publish fingerprint snapshot", common.ErrAttr(err))
		return 0, err
	}
	state.snapshot.Store(&fingerprintSnapshot{
		asOf:  now,
		stats: stats,
	})
	return len(stats), nil
}

func (l *Levels) backfillProperty(ctx context.Context, p Property) error {
	br := &common.BackfillRequest{
		OrgID:      p.OrgID(),
		UserID:     p.OwnerID(),
		PropertyID: p.ID(),
	}

	select {
	case l.backfillChan <- br:
		return nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return ctx.Err()
		}
		return common.ErrBackpressure
	case <-time.After(l.backpressureTimeout):
		return common.ErrBackpressure
	}
}

func (l *Levels) BackfillAccess(ctx context.Context, result *puzzle.VerifyResult) error {
	ar := &common.AccessRecord{
		Fingerprint: 0, // we lose information about user but having totals still helps for difficulty calculation
		UserID:      result.UserID,
		OrgID:       result.OrgID,
		PropertyID:  result.PropertyID,
		RuleID:      0,
		Timestamp:   result.CreatedAt,
		ExpiresAt:   result.ExpiresAt,
	}

	return l.RecordAccess(ctx, ar)
}

func (l *Levels) recordFingerprintNetwork(ar *common.AccessRecord) {
	if !ar.TrackNetwork || ar.Fingerprint == 0 || (ar.IPFamily != 4 && ar.IPFamily != 6) {
		return
	}
	mask := prefixMask(ar.IPFamily, ar.IPPrefix)
	l.fingerprints.Load().networks.Compute(ar.Fingerprint, func(old networkBitmap, _ bool) (networkBitmap, otter.ComputeOp) {
		if old&mask == mask {
			return old, otter.CancelOp
		}
		return old | mask, otter.WriteOp
	})
}

func (l *Levels) RecordAccess(ctx context.Context, ar *common.AccessRecord) error {
	if ar == nil {
		return nil
	}

	// Count issued puzzles even when the log queue is full
	l.recordFingerprintNetwork(ar)

	timer := time.NewTimer(l.backpressureTimeout)
	defer timer.Stop()

	select {
	case l.accessChan <- ar:
		return nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			// genuine client disconnect
			return ctx.Err()
		}
		// DeadlineExceeded on puzzle/verify path degrades to drop-and-serve
		return common.ErrBackpressure
	case <-timer.C:
		return common.ErrBackpressure
	}
}

func (l *Levels) Reset() {
	// A lookup already in flight can only update the old cache
	l.fingerprints.Store(newFingerprintCache(maxFingerprintNetworks))
	l.propertyBuckets.Clear()
	l.userBuckets.Clear()
}

func (l *Levels) retrievePropertyStatsSafe(ctx context.Context, r *common.BackfillRequest) (data []*common.TimeCount, err error) {
	defer func() {
		if rvr := recover(); rvr != nil {
			slog.ErrorContext(ctx, "Recovered from ClickHouse query panic", "panic", rvr, "stack", string(debug.Stack()))
			data = []*common.TimeCount{}
			err = errBackfillPanic
		}
	}()

	// We keep the last hour of 5-minute intervals in ClickHouse.
	timeFrom := time.Now().UTC().Add(-time.Duration(propertyBackfillIntervalCount) * l.propertyBuckets.LeakInterval())
	return l.timeSeries.RetrievePropertyStatsSince(ctx, r, timeFrom)
}

func (l *Levels) backfillDifficulty(ctx context.Context, cacheDuration time.Duration) {
	slog.DebugContext(ctx, "Backfilling difficulty", "cacheDuration", cacheDuration)

	const maxCacheSize = 250
	cache := make(map[string]time.Time, maxCacheSize/3)
	lastCleanupTime := time.Now()

	defer slog.DebugContext(ctx, "Finished backfilling difficulty")
	for {
		var r *common.BackfillRequest
		var ok bool
		select {
		case <-ctx.Done():
			return
		case r, ok = <-l.backfillChan:
			if !ok {
				return
			}
		}
		blog := slog.With("pid", r.PropertyID)
		cacheKey := r.Key()
		tnow := time.Now()
		if t, ok := cache[cacheKey]; ok && tnow.Sub(t) <= cacheDuration {
			blog.WarnContext(ctx, "Skipping duplicate backfill request", "time", t)
			continue
		}

		counts, err := l.retrievePropertyStatsSafe(ctx, r)
		if err != nil {
			blog.ErrorContext(ctx, "Failed to backfill stats", common.ErrAttr(err))
			continue
		}

		cache[cacheKey] = tnow

		if len(counts) > 0 {
			if len(counts) > propertyBackfillIntervalCount {
				// Property stats are ordered oldest-first, so discard surplus oldest intervals.
				counts = counts[len(counts)-propertyBackfillIntervalCount:]
			}
			var total uint64
			for _, count := range counts {
				total += uint64(count.Count)
			}
			level := leakybucket.TLevel(min(total, uint64(math.MaxUint32)))
			leakRate := float64(total) / float64(propertyBackfillIntervalCount)
			addResult := leakybucket.SeedVarBucket(l.propertyBuckets, r.PropertyID, level, leakRate, propertyBackfillIntervalCount, time.Now())
			blog.InfoContext(ctx, "Backfilled requests counts", "counts", len(counts), "level", addResult.CurrLevel)
		}

		if (len(cache) > maxCacheSize) || (time.Since(lastCleanupTime) >= cacheDuration) {
			slog.DebugContext(ctx, "Cleaning up backfill cache", "size", len(cache))
			for key, value := range cache {
				if tnow.Sub(value) > cacheDuration {
					delete(cache, key)
				}
			}

			lastCleanupTime = time.Now()
		}
	}

}

func (l *Levels) SaveCache(ctx context.Context, dir string) error {
	const cachePersistSize = 1_000
	return l.userBuckets.SaveCache(ctx, dir, userBucketsCacheFilename, cachePersistSize, time.Now())
}

func (l *Levels) LoadCache(ctx context.Context, dir string) error {
	return l.userBuckets.LoadCache(ctx, dir, userBucketsCacheFilename, l.propertyBuckets.LeakInterval()*propertyBackfillIntervalCount)
}
