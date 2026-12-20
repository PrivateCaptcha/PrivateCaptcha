package leakybucket

import (
	"context"
	"math"
	"sync"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/maypok86/otter/v2"
)

type BucketConstraint[TKey comparable, T any] interface {
	LeakyBucket[TKey]
	*T
}

type BucketCallback[TKey comparable] func(context.Context, LeakyBucket[TKey])

type Manager[TKey comparable, T any, TBucket BucketConstraint[TKey, T]] struct {
	buckets      *otter.Cache[TKey, TBucket]
	mu           sync.RWMutex // Protects global limits and excludes bucket mutations during saves.
	capacity     TLevel
	leakInterval time.Duration
}

type AddResult struct {
	CurrLevel  TLevel
	Added      TLevel
	Capacity   TLevel
	ResetAfter time.Duration
	RetryAfter time.Duration
	LeakRate   float64
	Found      bool
}

func (r *AddResult) Remaining() TLevel {
	return r.Capacity - r.CurrLevel
}

func NewManager[TKey comparable, T any, TBucket BucketConstraint[TKey, T]](maxBuckets int, capacity TLevel, leakInterval time.Duration) *Manager[TKey, T, TBucket] {
	expiry := otter.ExpiryAccessingFunc(func(e otter.Entry[TKey, TBucket]) time.Duration {
		maxSafeTTL := time.Duration(math.MaxInt64 - e.SnapshotAtNano)
		cap64 := int64(e.Value.Capacity())
		intervalNs := int64(e.Value.LeakInterval())
		if cap64 <= 0 || intervalNs <= 0 || cap64 > int64(maxSafeTTL)/intervalNs {
			return maxSafeTTL
		}
		return time.Duration(cap64 * intervalNs)
	})
	return newManager[TKey, T](maxBuckets, capacity, leakInterval, expiry)
}

// NewDrainingManager forgets a constant-rate bucket once it drains. The next request starts a fresh leak interval.
// Fingerprint difficulty buckets have effectively unlimited capacity, so NewManager's capacity-based expiry
// would keep empty buckets in memory until eviction.
func NewDrainingManager[TKey comparable](maxBuckets int, capacity TLevel, leakInterval time.Duration) *Manager[TKey, ConstLeakyBucket[TKey], *ConstLeakyBucket[TKey]] {
	expiry := otter.ExpiryWritingFunc(func(e otter.Entry[TKey, *ConstLeakyBucket[TKey]]) time.Duration {
		b := e.Value
		if b.leakInterval <= 0 || int64(b.level) > math.MaxInt64/int64(b.leakInterval) {
			return math.MaxInt64
		}
		// lastAccessTime is the last leak boundary, not necessarily the time of this write.
		drainedAt := b.lastAccessTime.Add(time.Duration(b.level) * b.leakInterval)
		// Otter keeps the old deadline for non-positive durations, including on restore.
		return max(time.Nanosecond, drainedAt.Sub(e.SnapshotAt()))
	})
	return newManager[TKey, ConstLeakyBucket[TKey]](maxBuckets, capacity, leakInterval, expiry)
}

func newManager[TKey comparable, T any, TBucket BucketConstraint[TKey, T]](
	maxBuckets int, capacity TLevel, leakInterval time.Duration, expiry otter.ExpiryCalculator[TKey, TBucket],
) *Manager[TKey, T, TBucket] {
	return &Manager[TKey, T, TBucket]{
		buckets: otter.Must(&otter.Options[TKey, TBucket]{
			MaximumSize:      maxBuckets,
			InitialCapacity:  max(100, maxBuckets/1000),
			ExpiryCalculator: expiry,
		}),
		capacity:     capacity,
		leakInterval: leakInterval,
	}
}

func (m *Manager[TKey, T, TBucket]) SetGlobalLimits(capacity TLevel, leakInterval time.Duration) {
	m.mu.Lock()
	m.capacity = capacity
	m.leakInterval = leakInterval
	m.mu.Unlock()
}

func (m *Manager[TKey, T, TBucket]) LeakInterval() time.Duration {
	m.mu.RLock()
	v := m.leakInterval
	m.mu.RUnlock()
	return v
}

func (m *Manager[TKey, T, TBucket]) Level(key TKey, tnow time.Time) (TLevel, bool) {
	bucket, ok := m.buckets.GetIfPresent(key)
	if !ok {
		return 0, false
	}

	return bucket.Level(tnow), true
}

func (m *Manager[TKey, T, TBucket]) Update(key TKey, capacity TLevel, leakInterval time.Duration, tnow time.Time) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()

	found := false
	_, _ = m.buckets.Compute(key, func(existing TBucket, exists bool) (TBucket, otter.ComputeOp) {
		if !exists {
			return existing, otter.CancelOp
		}
		found = true
		// Settle the bucket to tnow using the old leak rate before changing the rate,
		// so the new rate is not applied retroactively to elapsed time.
		existing.Add(tnow, 0)
		existing.Update(capacity, leakInterval, tnow)
		return existing, otter.WriteOp
	})
	return found
}

type bucketUpdater[TKey comparable, T any, TBucket BucketConstraint[TKey, T]] struct {
	key          TKey
	capacity     TLevel
	leakInterval time.Duration
	tnow         time.Time
	n            TLevel
	result       AddResult
}

// NOTE: we use (abuse?) the fact that otter locks this cache bucket so we avoid having a mutex inside LeakyBucket(s) itself
func (bl *bucketUpdater[TKey, T, TBucket]) ComputeFunc(oldValue TBucket, found bool) (TBucket, otter.ComputeOp) {
	var bucket TBucket

	result := &bl.result

	result.Found = found

	if found {
		bucket = oldValue
	} else {
		bucket = new(T)
		bucket.Init(bl.key, bl.capacity, bl.leakInterval, bl.tnow)
	}

	result.LeakRate = bucket.LeakRate()
	result.CurrLevel, result.Added = bucket.Add(bl.tnow, bl.n)
	// 1 level each leakInterval
	leakInterval := bucket.LeakInterval()

	if result.Added > 0 {
		result.ResetAfter = time.Duration(result.CurrLevel) * leakInterval
	} else {
		result.RetryAfter = leakInterval
	}

	result.Capacity = bucket.Capacity()

	return bucket, otter.WriteOp
}

func (m *Manager[TKey, T, TBucket]) Add(key TKey, n TLevel, tnow time.Time) AddResult {
	if n == 0 {
		return AddResult{}
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	capacity := m.capacity
	leakInterval := m.leakInterval

	bu := &bucketUpdater[TKey, T, TBucket]{
		key:          key,
		capacity:     capacity,
		leakInterval: leakInterval,
		tnow:         tnow,
		n:            n,
	}

	_, _ = m.buckets.Compute(key, bu.ComputeFunc)

	return bu.result
}

func (m *Manager[TKey, T, TBucket]) AddEx(key TKey, n TLevel, tnow time.Time, initCapacity TLevel, initLeakInterval time.Duration) AddResult {
	if n == 0 {
		return AddResult{}
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	bu := &bucketUpdater[TKey, T, TBucket]{
		key:          key,
		capacity:     initCapacity,
		leakInterval: initLeakInterval,
		tnow:         tnow,
		n:            n,
	}

	_, _ = m.buckets.Compute(key, bu.ComputeFunc)

	return bu.result
}

// SeedVarBucket atomically adds historical level and initializes the learned rate while preserving pending live traffic.
func SeedVarBucket[TKey comparable](
	m *Manager[TKey, VarLeakyBucket[TKey], *VarLeakyBucket[TKey]],
	key TKey,
	historicalLevel TLevel,
	leakRate float64,
	sampleCount uint64,
	tnow time.Time,
) AddResult {
	m.mu.RLock()
	defer m.mu.RUnlock()

	capacity := m.capacity
	leakInterval := m.leakInterval

	var result AddResult
	_, _ = m.buckets.Compute(key, func(bucket *VarLeakyBucket[TKey], found bool) (*VarLeakyBucket[TKey], otter.ComputeOp) {
		result.Found = found
		if !found {
			bucket = NewVarBucket(key, capacity, leakInterval, tnow)
		}

		result.CurrLevel, result.Added = bucket.seed(tnow, historicalLevel, leakRate, sampleCount)
		result.Capacity = bucket.Capacity()
		result.LeakRate = bucket.LeakRate()
		if result.Added > 0 {
			result.ResetAfter = time.Duration(result.CurrLevel) * bucket.LeakInterval()
		}
		return bucket, otter.WriteOp
	})

	return result
}

func (m *Manager[TKey, T, TBucket]) Clear() {
	m.buckets.InvalidateAll()
}

func (m *Manager[TKey, T, TBucket]) SaveCache(ctx context.Context, dir, filename string, maxItems int, tnow time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	filter := func(b TBucket) bool {
		// we only save buckets that are not "full" (which means level > 0, so there is some usage)
		// NOTE: this is somewhat unfair for VarLeakyBucket beacause we discard learned leakRate/pendingSum/count combo
		return b.Level(tnow) > 0
	}
	return common.SaveCacheToFile(ctx, dir, filename, maxItems, m.buckets, filter)
}

func (m *Manager[TKey, T, TBucket]) LoadCache(ctx context.Context, dir, filename string, maxAge time.Duration) error {
	return common.LoadCacheFromFile(ctx, dir, filename, maxAge, m.buckets)
}
