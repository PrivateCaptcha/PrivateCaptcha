package difficulty

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
)

type fingerprintStore struct {
	common.TimeSeriesStore
	lookup func(context.Context, time.Time) (map[uint64]common.FingerprintStats, error)
}

func (s *fingerprintStore) RetrieveFingerprintStats(ctx context.Context, at time.Time, _ common.FingerprintQueryParams) (map[uint64]common.FingerprintStats, error) {
	return s.lookup(ctx, at)
}

func TestFingerprintSnapshot(t *testing.T) {
	const id = 42
	now := time.Now()
	history := common.FingerprintStats{DailyPrefixes: 16}
	store := &fingerprintStore{
		lookup: func(_ context.Context, at time.Time) (map[uint64]common.FingerprintStats, error) {
			switch at {
			case now:
				return map[uint64]common.FingerprintStats{id: history}, nil
			case now.Add(time.Hour):
				return nil, context.DeadlineExceeded
			default:
				return nil, nil
			}
		},
	}
	levels := NewLevels(store, 1, time.Minute)
	if _, err := levels.UpdateFingerprints(t.Context(), now, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := levels.UpdateFingerprints(t.Context(), now.Add(time.Hour), 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("refresh error = %v", err)
	}
	if got := levels.fingerprintStats(id, now.Add(61*time.Minute)); got != history {
		t.Fatalf("failed refresh lost last snapshot: %+v", got)
	}
	if got := levels.fingerprintStats(id, now.Add(6*time.Hour)); got != (common.FingerprintStats{}) {
		t.Fatalf("stale snapshot still active: %+v", got)
	}
	if err := levels.RecordAccess(t.Context(), &common.AccessRecord{
		Fingerprint:  id,
		IPFamily:     4,
		TrackNetwork: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Explicit updates have no schedule of their own, even immediately after a failure
	if _, err := levels.UpdateFingerprints(t.Context(), now.Add(61*time.Minute), 1); err != nil {
		t.Fatal(err)
	}
	if got := levels.fingerprintStats(id, now.Add(2*time.Hour)); got.DailyPrefixes != 1 {
		t.Fatalf("empty snapshot should leave only local observations: %+v", got)
	}
}

func TestFingerprintSnapshotAvailability(t *testing.T) {
	const id = 42
	now := time.Now()
	levels := NewLevels(nil, 1, time.Minute)
	state := levels.fingerprints.Load()
	state.networks.Set(id, networkBitmap(0xff)) // Eight local networks in one half.
	if got := FingerprintDifficulty(levels.fingerprintStats(id, now)); got != 0 {
		t.Fatalf("unavailable snapshot added %v levels", got)
	}
	state.snapshot.Store(&fingerprintSnapshot{asOf: now})
	if got := FingerprintDifficulty(levels.fingerprintStats(id, now)); got != 8 {
		t.Fatalf("new profile added %v levels, want 8", got)
	}
	if got := FingerprintDifficulty(levels.fingerprintStats(id, now.Add(fingerprintTTL))); got != 0 {
		t.Fatalf("expired snapshot added %v levels", got)
	}
}

func TestFingerprintSnapshotInFlight(t *testing.T) {
	now := time.Now()
	started := make(chan struct{})
	release := make(chan struct{})
	store := &fingerprintStore{
		lookup: func(ctx context.Context, at time.Time) (map[uint64]common.FingerprintStats, error) {
			if at == now {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return map[uint64]common.FingerprintStats{42: {DailyPrefixes: 16}}, nil
			}
			return map[uint64]common.FingerprintStats{42: {DailyPrefixes: 32}}, nil
		},
	}
	levels := NewLevels(store, 1, time.Minute)
	done := make(chan error, 1)
	go func() {
		_, err := levels.UpdateFingerprints(t.Context(), now, 1)
		done <- err
	}()
	<-started
	// A slow update must not overlap another query
	later := now.Add(time.Hour)
	if _, err := levels.UpdateFingerprints(t.Context(), later, 1); err != nil {
		t.Fatal(err)
	}
	if got := levels.fingerprintStats(42, later); got.DailyPrefixes != 0 {
		t.Errorf("overlapping refresh published %+v", got)
	}
	levels.Reset()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := levels.fingerprintStats(42, later); got.DailyPrefixes != 0 {
		t.Fatalf("in-flight result survived reset: %+v", got)
	}
	if _, err := levels.UpdateFingerprints(t.Context(), later, 1); err != nil {
		t.Fatal(err)
	}
	if got := levels.fingerprintStats(42, later); got.DailyPrefixes != 32 {
		t.Fatalf("next refresh did not publish: %+v", got)
	}
}

func TestFingerprintLocalWindowAcrossMidnight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const id = 42
		midnight := time.Now().UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		time.Sleep(time.Until(midnight.Add(-10 * time.Minute)))
		store := &fingerprintStore{
			lookup: func(_ context.Context, now time.Time) (map[uint64]common.FingerprintStats, error) {
				if now.Before(midnight) {
					return map[uint64]common.FingerprintStats{id: {DailyPrefixes: 8}}, nil
				}
				return map[uint64]common.FingerprintStats{id: {
					HistoricalPrefixes:  8,
					MedianDailyPrefixes: 8,
					SuspiciousDays:      1,
				}}, nil
			},
		}
		levels := &Levels{timeSeries: store}
		state := newFingerprintCache(1)
		defer state.networks.StopAllGoroutines()
		levels.fingerprints.Store(state)
		// Choose a collision-free bitmap for the eight pre-midnight networks
		var local networkBitmap
		for i := range uint64(8) {
			local |= networkMask(i | (i << 5))
		}
		state.networks.Set(id, local)
		refresh := func() {
			t.Helper()
			if _, err := levels.UpdateFingerprints(t.Context(), time.Now(), 1); err != nil {
				t.Fatal(err)
			}
		}
		check := func(want float64, today, days uint32) {
			t.Helper()
			stats := levels.fingerprintStats(id, time.Now())
			if got := FingerprintDifficulty(stats); got != want || stats.DailyPrefixes != today || stats.SuspiciousDays != days {
				t.Errorf("at %v: got %v levels from %+v, want %v levels, %d networks today and %d suspicious days", time.Now(), got, stats, want, today, days)
			}
		}
		refresh()
		time.Sleep(35 * time.Minute)
		check(8, 8, 0) // Previous snapshot remains active across midnight
		refresh()
		check(0, 8, 1) // Yesterday's baseline covers the still-live bitmap.
		time.Sleep(25 * time.Minute)
		check(0, 0, 1)
	})
}
