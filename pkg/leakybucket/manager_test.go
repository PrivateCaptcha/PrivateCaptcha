package leakybucket

import (
	"bytes"
	"context"
	"math"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
)

func TestManagerAdd(t *testing.T) {
	const maxBuckets = 8
	const cap = 5
	const key = 123

	manager := NewManager[int32, ConstLeakyBucket[int32]](maxBuckets, cap, 1*time.Second)
	tnow := time.Now().Truncate(1 * time.Second)

	for i := 0; i < cap; i++ {
		result := manager.Add(key, 1, tnow)
		if result.CurrLevel != uint32(i+1) {
			t.Errorf("Unexpected level: %v", result.CurrLevel)
		}
		if result.Added != 1 {
			t.Errorf("Failed to add to bucket")
		}
	}
}

func TestManagerAddParallel(t *testing.T) {
	const maxBuckets = 8
	const count = 500_000
	const key = 123

	manager := NewManager[int32, ConstLeakyBucket[int32]](maxBuckets, count, 1*time.Second)
	tnow := time.Now().Truncate(1 * time.Second)

	var wg sync.WaitGroup

	for i := 0; i < count; i++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			result := manager.Add(key, 1, tnow)
			if result.Added != 1 {
				t.Errorf("Failed to add to bucket")
			}
		}()
	}

	wg.Wait()

	result := manager.Add(key, 1, tnow)
	if result.CurrLevel != count {
		t.Errorf("Unexpected level after full: %v", result.CurrLevel)
	}
	if result.Added != 0 {
		t.Errorf("Was able to add to the bucket after")
	}
}

func TestManagerAddDefault(t *testing.T) {
	const maxBuckets = 8
	const cap = 5
	const key = 123

	manager := NewManager[int32, ConstLeakyBucket[int32]](maxBuckets, cap, 1*time.Second)
	tnow := time.Now().Truncate(1 * time.Second)

	for i := 0; i < cap; i++ {
		result := manager.Add(key, 1, tnow)
		if result.CurrLevel != uint32(i+1) {
			t.Errorf("Unexpected level: %v", result.CurrLevel)
		}
		if result.Added != 1 {
			t.Errorf("Failed to add to bucket")
		}
	}

	result := manager.Add(key, 1, tnow)
	if result.CurrLevel != cap {
		t.Errorf("Unexpected level after full: %v", result.CurrLevel)
	}
	if result.Added != 0 {
		t.Errorf("Managed to add to full bucket")
	}
}

func TestDrainingManagerExpiresAtLeakBoundary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewDrainingManager[uint64](8, math.MaxUint32, 15*time.Second)
		defer m.buckets.StopAllGoroutines()
		m.Add(1, 1, time.Now())
		m.Add(2, 1, time.Now())
		time.Sleep(10 * time.Second)
		m.Add(2, 1, time.Now())

		time.Sleep(5 * time.Second)
		if _, found := m.Level(1, time.Now()); found {
			t.Error("single request still cached after one leak interval")
		}
		if level, found := m.Level(2, time.Now()); !found || level != 1 {
			t.Fatalf("second request lost at first leak: level=%d found=%t", level, found)
		}
		time.Sleep(15*time.Second - time.Nanosecond)
		if level, found := m.Level(2, time.Now()); !found || level != 1 {
			t.Fatalf("bucket expired early: level=%d found=%t", level, found)
		}
		time.Sleep(time.Nanosecond)
		if got := m.Add(2, 1, time.Now()); got.Found || got.CurrLevel != 1 {
			t.Fatalf("expected a fresh bucket after the second leak, got %+v", got)
		}
	})
}

func TestDrainingManagerRetainsLargeBurst(t *testing.T) {
	m := NewDrainingManager[uint64](8, math.MaxUint32, 15*time.Second)
	defer m.buckets.StopAllGoroutines()
	m.Add(1, math.MaxUint32, time.Now())
	if got := m.Add(1, 1, time.Now()); !got.Found || got.Added != 0 {
		t.Fatalf("overflowing drain duration lost a full bucket: %+v", got)
	}
}

func TestManagerAddRetainsConstBucketWithOverflowingTTL(t *testing.T) {
	const key = int32(42)
	manager := NewManager[int32, ConstLeakyBucket[int32]](8, math.MaxUint32, 5*time.Second)
	tnow := time.Now()

	for i := 1; i <= 4; i++ {
		result := manager.Add(key, 1, tnow)
		wantFound := i > 1
		if result.Found != wantFound {
			t.Errorf("Add %d: Found = %v, want %v", i, result.Found, wantFound)
		}
		if result.CurrLevel != TLevel(i) {
			t.Errorf("Add %d: current level = %d, want %d", i, result.CurrLevel, i)
		}
		if result.Added != 1 {
			t.Errorf("Add %d: added = %d, want 1", i, result.Added)
		}
	}
}

func TestManagerAddRetainsVarBucketWithOverflowingTTL(t *testing.T) {
	const key = int32(42)
	manager := NewManager[int32, VarLeakyBucket[int32]](8, math.MaxUint32, 5*time.Minute)
	tnow := time.Now()

	for i := 1; i <= 4; i++ {
		result := manager.Add(key, 1, tnow)
		wantFound := i > 1
		if result.Found != wantFound {
			t.Errorf("Add %d: Found = %v, want %v", i, result.Found, wantFound)
		}
		if result.CurrLevel != TLevel(i) {
			t.Errorf("Add %d: current level = %d, want %d", i, result.CurrLevel, i)
		}
		if result.Added != 1 {
			t.Errorf("Add %d: added = %d, want 1", i, result.Added)
		}
	}
}

func TestSeedVarBucketPreservesLiveState(t *testing.T) {
	const (
		key           = int32(42)
		capacity      = 1_000
		historical    = 100
		leakRate      = 10.0
		sampleCount   = 4
		pendingAmount = 5
	)
	interval := time.Minute
	t0 := time.Now().Truncate(interval)
	seedTime := t0.Add(interval / 2)
	manager := NewManager[int32, VarLeakyBucket[int32]](8, capacity, interval)
	manager.Add(key, pendingAmount, t0)

	result := SeedVarBucket(manager, key, historical, leakRate, sampleCount, seedTime)
	if result.CurrLevel != historical+pendingAmount {
		t.Errorf("Seeded level = %v, want %v", result.CurrLevel, historical+pendingAmount)
	}

	bucket, found := manager.buckets.GetIfPresent(key)
	if !found {
		t.Fatal("Seeded bucket was not found")
	}
	if !bucket.lastAccessTime.Equal(seedTime) {
		t.Errorf("Last access time = %v, want %v", bucket.lastAccessTime, seedTime)
	}
	if bucket.pendingSum != pendingAmount {
		t.Errorf("Pending sum = %v, want %v", bucket.pendingSum, pendingAmount)
	}
	if bucket.count != sampleCount {
		t.Errorf("Sample count = %v, want %v", bucket.count, sampleCount)
	}

	manager.Add(key, 1, seedTime.Add(interval))
	result = manager.Add(key, 1, seedTime.Add(interval))
	wantLeakRate := (leakRate*sampleCount + pendingAmount) / (sampleCount + 1)
	if result.LeakRate != wantLeakRate {
		t.Errorf("Leak rate after pending interval = %v, want %v", result.LeakRate, wantLeakRate)
	}
}

func TestManagerConcurrentUpdate(t *testing.T) {
	const maxBuckets = 8
	const cap = 100
	const key = int32(42)

	manager := NewManager[int32, ConstLeakyBucket[int32]](maxBuckets, cap, 1*time.Second)
	tnow := time.Now().Truncate(1 * time.Second)

	// Fill the bucket to level 10
	for i := 0; i < 10; i++ {
		manager.Add(key, 1, tnow)
	}

	level, ok := manager.Level(key, tnow)
	if !ok || level != 10 {
		t.Fatalf("Expected level 10, got %v (ok=%v)", level, ok)
	}

	// Run Update and Add concurrently to verify no data race
	var wg sync.WaitGroup
	for i := 0; i < 1000; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			manager.Add(key, 1, tnow)
		}()
		go func() {
			defer wg.Done()
			manager.Update(key, cap, 1*time.Second, tnow)
		}()
	}
	wg.Wait()
}

func TestManagerUpdateSettlesBucketBeforeRateChange(t *testing.T) {
	const maxBuckets = 8
	const cap = 1000
	const key = int32(1)

	leakInterval := 10 * time.Second
	manager := NewManager[int32, ConstLeakyBucket[int32]](maxBuckets, cap, leakInterval)

	t0 := time.Now().Truncate(leakInterval)

	// Fill to level 90
	for i := 0; i < 90; i++ {
		manager.Add(key, 1, t0)
	}

	level, _ := manager.Level(key, t0)
	if level != 90 {
		t.Fatalf("Expected level 90 at t0, got %v", level)
	}

	// Simulate 100 seconds passing, then change to a much faster leak rate (1 level/second)
	t1 := t0.Add(100 * time.Second)
	newLeakInterval := 1 * time.Second

	// Update must first settle the bucket (apply 10 leaked levels for 100s at old 10s rate),
	// then change the leak interval. So the level after settle should be 90 - 10 = 80.
	manager.Update(key, cap, newLeakInterval, t1)

	// At t1, after update, settled level should be max(0, 90-10) = 80
	level, _ = manager.Level(key, t1)
	if level != 80 {
		t.Errorf("Expected settled level 80 after Update at t1, got %v", level)
	}
}

func TestManagerUpdateRebasesTimestampOffBoundary(t *testing.T) {
	const maxBuckets = 8
	const cap = 1000
	const key = int32(2)

	oldInterval := 10 * time.Second
	manager := NewManager[int32, ConstLeakyBucket[int32]](maxBuckets, cap, oldInterval)

	// Start at a 10s boundary, fill to level 20
	t0 := time.Now().Truncate(oldInterval)
	for i := 0; i < 20; i++ {
		manager.Add(key, 1, t0)
	}

	// Simulate 5 seconds into the next interval (off-boundary for oldInterval=10s)
	tUpdate := t0.Add(5 * time.Second)
	newInterval := 1 * time.Second

	// At tUpdate: elapsed = 5s at old 10s/level => 0 levels leaked (not a full interval).
	// Switch to 1s/level. After update, level stays 20.
	manager.Update(key, cap, newInterval, tUpdate)

	level, _ := manager.Level(key, tUpdate)
	if level != 20 {
		t.Errorf("Expected level 20 right after Update at tUpdate, got %v", level)
	}

	// 1 second later: should leak exactly 1 level (not 6 = tUpdate - t0.Truncate(oldInterval))
	tNext := tUpdate.Add(1 * time.Second)
	level, _ = manager.Level(key, tNext)
	if level != 19 {
		t.Errorf("Expected level 19 one second after Update, got %v (timestamp not rebased)", level)
	}
}

func TestManagerConcurrentSetGlobalLimits(t *testing.T) {
	const maxBuckets = 8
	const key = int32(7)

	manager := NewManager[int32, ConstLeakyBucket[int32]](maxBuckets, 100, 1*time.Second)
	tnow := time.Now()

	var wg sync.WaitGroup
	for i := 0; i < 500; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			manager.Add(key, 1, tnow)
		}()
		go func() {
			defer wg.Done()
			manager.SetGlobalLimits(100, 1*time.Second)
		}()
	}
	wg.Wait()
}

func TestManagerIPAddrAddDefault(t *testing.T) {
	const maxBuckets = 8
	const cap = 5
	manager := NewManager[netip.Addr, ConstLeakyBucket[netip.Addr]](maxBuckets, cap, 1*time.Second)

	tnow := time.Now().Truncate(1 * time.Second)

	key := netip.Addr{}
	for i := 0; i < cap; i++ {
		result := manager.Add(key, 1, tnow)
		if result.CurrLevel != uint32(i+1) {
			t.Errorf("Unexpected level: %v", result.CurrLevel)
		}
		if result.Added != 1 {
			t.Errorf("Failed to add to bucket")
		}
	}

	result := manager.Add(key, 1, tnow)
	if result.CurrLevel != cap {
		t.Errorf("Unexpected level after full: %v", result.CurrLevel)
	}
	if result.Added != 0 {
		t.Errorf("Managed to add to full bucket")
	}
}

func TestManagerCacheConstLeakyBucket(t *testing.T) {
	ctx := context.TODO()

	manager := NewManager[string, ConstLeakyBucket[string], *ConstLeakyBucket[string]](100, 10, 10*time.Millisecond)

	tnow := time.Now()
	manager.Add("user1", 5, tnow)
	manager.Add("user3", 10, tnow)

	var buf bytes.Buffer

	filter := func(b *ConstLeakyBucket[string]) bool {
		return b.Level(tnow) > 0
	}

	_, err := common.SaveCacheToWriter(ctx, &buf, manager.buckets, 100, filter)
	if err != nil {
		t.Fatalf("SaveCacheToWriter failed: %v", err)
	}

	manager2 := NewManager[string, ConstLeakyBucket[string], *ConstLeakyBucket[string]](100, 10, 10*time.Millisecond)
	err = common.LoadCacheFromReader(ctx, &buf, manager2.buckets, 24*time.Hour)
	if err != nil {
		t.Fatalf("LoadCacheFromReader failed: %v", err)
	}

	lvl1, ok1 := manager2.Level("user1", tnow)
	if !ok1 || lvl1 != 5 {
		t.Errorf("user1 expected level 5, got %v (ok=%v)", lvl1, ok1)
	}

	lvl3, ok3 := manager2.Level("user3", tnow)
	if !ok3 || lvl3 != 10 {
		t.Errorf("user3 expected level 10, got %v (ok=%v)", lvl3, ok3)
	}

	lvl1b, _ := manager2.Level("user1", tnow.Add(100*time.Millisecond))
	if lvl1b != 0 {
		t.Errorf("expected user1 level to leak to 0, got %v", lvl1b)
	}
}

func TestManagerCacheVarLeakyBucket(t *testing.T) {
	ctx := context.TODO()

	manager := NewManager[int32, VarLeakyBucket[int32], *VarLeakyBucket[int32]](100, 10, 10*time.Millisecond)

	tnow := time.Now()
	manager.Add(1, 5, tnow)
	manager.Add(2, 10, tnow)

	var buf bytes.Buffer

	filter := func(b *VarLeakyBucket[int32]) bool {
		return b.Level(tnow) > 0
	}

	_, err := common.SaveCacheToWriter(ctx, &buf, manager.buckets, 100, filter)
	if err != nil {
		t.Fatalf("SaveCacheToWriter failed: %v", err)
	}

	manager2 := NewManager[int32, VarLeakyBucket[int32], *VarLeakyBucket[int32]](100, 10, 10*time.Millisecond)
	err = common.LoadCacheFromReader(ctx, &buf, manager2.buckets, 24*time.Hour)
	if err != nil {
		t.Fatalf("LoadCacheFromReader failed: %v", err)
	}

	lvl1, ok1 := manager2.Level(1, tnow)
	if !ok1 || lvl1 != 5 {
		t.Errorf("1 expected level 5, got %v (ok=%v)", lvl1, ok1)
	}

	lvl2, ok2 := manager2.Level(2, tnow)
	if !ok2 || lvl2 != 10 {
		t.Errorf("2 expected level 10, got %v (ok=%v)", lvl2, ok2)
	}

	// Verify the updated limits persisted
	// Waiting 100ms should leak levels (since it leaks based on running rate, approx 1 per 10ms initially)
	lvl2b, _ := manager2.Level(2, tnow.Add(200*time.Millisecond))
	if lvl2b != 0 {
		t.Errorf("expected 2 level to leak to 0, got %v", lvl2b)
	}
}

func TestManagerSaveCacheConcurrentMutations(t *testing.T) {
	t.Run("Const", func(t *testing.T) {
		manager := NewManager[int32, ConstLeakyBucket[int32]](8, 100, time.Hour)
		testManagerSaveCacheConcurrentMutations(t, manager, nil)
	})
	t.Run("Var", func(t *testing.T) {
		manager := NewManager[int32, VarLeakyBucket[int32]](8, 100, time.Hour)
		testManagerSaveCacheConcurrentMutations(t, manager, func(tnow time.Time) {
			SeedVarBucket(manager, 1, 5, 1.0, 8, tnow)
		})
	})
}

func testManagerSaveCacheConcurrentMutations[T any, TBucket BucketConstraint[int32, T]](
	t *testing.T,
	manager *Manager[int32, T, TBucket],
	seed func(time.Time),
) {
	t.Helper()
	tnow := time.Now()
	manager.Add(1, 1, tnow)
	// Register the initial entry in Otter's eviction policy before the mutation loop replaces it.
	manager.buckets.CleanUp()
	mutations := []struct {
		name string
		run  func()
	}{
		{
			name: "Add",
			run:  func() { manager.Add(1, 1, tnow) },
		},
		{
			name: "AddEx",
			run:  func() { manager.AddEx(1, 1, tnow, 100, time.Hour) },
		},
		{
			name: "Update",
			run:  func() { manager.Update(1, 100, time.Hour, tnow) },
		},
	}
	if seed != nil {
		mutations = append(mutations, struct {
			name string
			run  func()
		}{
			name: "SeedVarBucket",
			run:  func() { seed(tnow) },
		})
	}

	for _, mutation := range mutations {
		t.Run(mutation.name, func(t *testing.T) {
			dir := t.TempDir()
			started := make(chan struct{})
			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				mutation.run()
				close(started)
				for {
					select {
					case <-stop:
						return
					default:
						mutation.run()
					}
				}
			}()
			defer func() {
				close(stop)
				<-done
			}()
			<-started

			for i := 0; i < 20; i++ {
				if err := manager.SaveCache(t.Context(), dir, "buckets.gob", 8, tnow); err != nil {
					t.Fatalf("SaveCache failed: %v", err)
				}
			}

			loaded := NewManager[int32, T, TBucket](8, 100, time.Hour)
			if err := loaded.LoadCache(t.Context(), dir, "buckets.gob", time.Hour); err != nil {
				t.Fatalf("LoadCache failed: %v", err)
			}
			level, found := loaded.Level(1, tnow)
			if !found || level == 0 || level > 100 {
				t.Errorf("Loaded level = %v (found=%v), want a level in [1, 100]", level, found)
			}
		})
	}
}

func TestStaleCalculatorRepro(t *testing.T) {
	const initCap = 20
	const initInterval = 1 * time.Second
	manager := NewManager[int32, ConstLeakyBucket[int32]](8, initCap, initInterval)
	now := time.Now().UTC().Truncate(1 * time.Millisecond)

	// (A) New bucket: SetExpiresAfter applies the intended TTL
	manager.Add(999, 1, now)
	e, _ := manager.buckets.GetEntryQuietly(999)
	ttl1 := e.ExpiresAt().Sub(now) // ~20s — matches calculator (20*1s) and intended (20*1s)
	_ = ttl1

	// (B) Update sets per-bucket TTL to 5s via SetExpiresAfter
	manager.Update(999, 5, 1*time.Second, now.Add(1*time.Millisecond))
	e, _ = manager.buckets.GetEntryQuietly(999)
	ttl2 := e.ExpiresAt().Sub(now.Add(1 * time.Millisecond)) // ~5s — SetExpiresAfter took effect
	_ = ttl2

	// (C) Second Add on existing key: stale calculator re-stamps to 20s
	manager.Add(999, 1, now.Add(2*time.Millisecond))
	e, _ = manager.buckets.GetEntryQuietly(999)
	ttl3 := e.ExpiresAt().Sub(now.Add(2 * time.Millisecond)) // ~20s — BUG: snapped back from 5s to 20s
	_ = ttl3

	// (D) SetGlobalLimits(5, 1s) then new key: momentary 5s, then snapped back
	manager.SetGlobalLimits(5, 1*time.Second)
	manager.Add(888, 1, now.Add(3*time.Millisecond))
	e, _ = manager.buckets.GetEntryQuietly(888)
	ttl4 := e.ExpiresAt().Sub(now.Add(3 * time.Millisecond)) // ~5s — SetExpiresAfter on new bucket
	_ = ttl4

	manager.Add(888, 1, now.Add(4*time.Millisecond))
	e, _ = manager.buckets.GetEntryQuietly(888)
	ttl5 := e.ExpiresAt().Sub(now.Add(4 * time.Millisecond)) // ~20s — BUG: snapped back to stale calculator
	_ = ttl5
}

func TestManagerAddOverflowingExpiry(t *testing.T) {
	const key = int32(123)
	manager := NewManager[int32, ConstLeakyBucket[int32]](8, math.MaxUint32, 5*time.Minute)
	tnow := time.Now()

	manager.Add(key, 1, tnow)
	result := manager.Add(key, 1, tnow)
	if !result.Found {
		t.Fatal("Bucket with overflowing TTL was not retained")
	}
	if result.CurrLevel != 2 {
		t.Fatalf("Unexpected level: %v", result.CurrLevel)
	}

	entry, found := manager.buckets.GetEntryQuietly(key)
	if !found {
		t.Fatal("Bucket with overflowing TTL was not found")
	}
	if entry.ExpiresAtNano != math.MaxInt64 {
		t.Fatalf("Expiration = %v, want %v", entry.ExpiresAtNano, int64(math.MaxInt64))
	}
}

func TestManagerUpdateLowerCapacityRejectsNextAdd(t *testing.T) {
	const (
		cap    = 10
		newCap = 5
		key    = int32(42)
	)
	manager := NewManager[int32, ConstLeakyBucket[int32]](8, cap, 1*time.Second)
	tnow := time.Now().Truncate(1 * time.Second)

	for i := 0; i < cap; i++ {
		manager.Add(key, 1, tnow)
	}

	ok := manager.Update(key, newCap, 1*time.Second, tnow)
	if !ok {
		t.Fatal("Update reported key not found")
	}

	level, _ := manager.Level(key, tnow)
	if level > newCap {
		t.Fatalf("level %v exceeds new capacity %v after Update", level, newCap)
	}

	result := manager.Add(key, 1, tnow)
	if result.Added != 0 {
		t.Errorf("expected Added=0 after capacity lowered below level, got %v (uint32 underflow)", result.Added)
	}
	if result.CurrLevel != newCap {
		t.Errorf("expected CurrLevel=%d, got %v", newCap, result.CurrLevel)
	}
}

func TestManagerUpdateLowerCapacityAboveLevelDoesNotClamp(t *testing.T) {
	const (
		cap    = 10
		newCap = 7
		key    = int32(42)
	)
	manager := NewManager[int32, ConstLeakyBucket[int32]](8, cap, 1*time.Second)
	tnow := time.Now().Truncate(1 * time.Second)

	for i := 0; i < 5; i++ {
		manager.Add(key, 1, tnow)
	}

	manager.Update(key, newCap, 1*time.Second, tnow)

	level, _ := manager.Level(key, tnow)
	if level != 5 {
		t.Errorf("expected level unchanged at 5, got %v", level)
	}

	result := manager.Add(key, 1, tnow)
	if result.Added != 1 {
		t.Errorf("expected Added=1 (level below new capacity), got %v", result.Added)
	}
	if result.CurrLevel != 6 {
		t.Errorf("expected CurrLevel=6, got %v", result.CurrLevel)
	}
}

func TestManagerUpdateLowerCapacityAfterLeakClampsRemaining(t *testing.T) {
	const (
		cap    = 10
		newCap = 5
		key    = int32(42)
	)
	interval := 1 * time.Second
	manager := NewManager[int32, ConstLeakyBucket[int32]](8, cap, interval)
	t0 := time.Now().Truncate(interval)

	for i := 0; i < cap; i++ {
		manager.Add(key, 1, t0)
	}

	// Two leak intervals elapse: level settles 10 -> 8 before the downgrade.
	tUpdate := t0.Add(2 * interval)
	manager.Update(key, newCap, interval, tUpdate)

	// newCap (5) < settled level (8), so level must be clamped to newCap.
	level, _ := manager.Level(key, tUpdate)
	if level != newCap {
		t.Fatalf("expected settled+clamped level %d, got %v", newCap, level)
	}

	// Next Add must be rejected.
	result := manager.Add(key, 1, tUpdate)
	if result.Added != 0 {
		t.Errorf("expected Added=0 after clamp, got %v", result.Added)
	}
}
