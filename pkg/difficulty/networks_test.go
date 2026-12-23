package difficulty

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
)

func TestFingerprintNetworkBackpressure(t *testing.T) {
	// With no log consumer, the issued puzzle must still count toward the next request
	levels := NewLevels(nil, 0, time.Minute)
	levels.fingerprints.Load().snapshot.Store(&fingerprintSnapshot{asOf: time.Now()})
	record := &common.AccessRecord{
		Fingerprint:  42,
		IPFamily:     4,
		IPPrefix:     0xc00002,
		TrackNetwork: true,
	}
	if err := levels.RecordAccess(t.Context(), record); !errors.Is(err, common.ErrBackpressure) {
		t.Fatalf("expected log backpressure, got %v", err)
	}
	if got := levels.fingerprintStats(record.Fingerprint, time.Now()); got.DailyPrefixes != 1 {
		t.Fatalf("lost local observation: %+v", got)
	}
}

func TestFingerprintNetworks(t *testing.T) {
	const id = 42
	now := time.Now()
	levels := NewLevels(nil, 4, time.Minute)
	state := levels.fingerprints.Load()
	state.snapshot.Store(&fingerprintSnapshot{asOf: now})
	observe := func(record *common.AccessRecord) {
		t.Helper()
		if err := levels.RecordAccess(t.Context(), record); err != nil {
			t.Error(err)
		}
	}
	observe(&common.AccessRecord{
		Fingerprint:  id,
		TrackNetwork: true,
	})
	observe(&common.AccessRecord{
		IPFamily:     4,
		TrackNetwork: true,
	})
	if state.networks.EstimatedSize() != 0 {
		t.Fatal("missing fingerprints or IPs should not consume cache space")
	}

	record := common.AccessRecord{
		Fingerprint:  id,
		IPFamily:     6,
		IPPrefix:     0x20010db80000,
		TrackNetwork: true,
	}
	observe(&record)
	first, ok := state.networks.GetEntry(id)
	if !ok || first.ExpiresAfter() <= 59*time.Minute || first.ExpiresAfter() > time.Hour {
		t.Fatalf("unexpected local observation lifetime: %v", first.ExpiresAfter())
	}
	observe(&record)
	if got := levels.fingerprintStats(id, now).DailyPrefixes; got != 1 {
		t.Fatalf("repeated network counted %d times", got)
	}

	// Compare simultaneous observations with the same observations in order
	var wg sync.WaitGroup
	for i := range 12 {
		next := record
		next.IPPrefix += uint64(i)
		wg.Go(func() { observe(&next) })
	}
	wg.Wait()
	entry, _ := state.networks.GetEntry(id)
	if entry.ExpiresAtNano != first.ExpiresAtNano {
		t.Fatal("new observations extended the lifetime of the first observation")
	}
	for i := range 12 {
		next := record
		next.IPPrefix += uint64(i)
		observe(&next)
	}
	if got, _ := state.networks.GetIfPresent(id); got != entry.Value {
		t.Fatal("concurrent observations lost networks")
	}
	local := levels.fingerprintStats(id, now).DailyPrefixes
	if local < 3 || local > 12 {
		t.Fatalf("unexpected estimate for 12 prefixes: %d", local)
	}
	state.snapshot.Store(&fingerprintSnapshot{
		asOf:  now,
		stats: map[uint64]common.FingerprintStats{id: {DailyPrefixes: 3}},
	})
	if got := levels.fingerprintStats(id, now).DailyPrefixes; got != local {
		t.Fatalf("weaker snapshot changed %d local prefixes to %d", local, got)
	}
	state.snapshot.Store(&fingerprintSnapshot{
		asOf:  now,
		stats: map[uint64]common.FingerprintStats{id: {DailyPrefixes: 32}},
	})
	if got := levels.fingerprintStats(id, now).DailyPrefixes; got != 32 {
		t.Fatalf("stronger snapshot should replace local estimate, got %d", got)
	}
	levels.Reset()
	if got := levels.fingerprintStats(id, now).DailyPrefixes; got != 0 {
		t.Fatalf("reset kept %d networks", got)
	}
}

func TestFingerprintNetworkCollisions(t *testing.T) {
	// A collision in one half must not hide a third network. Collisions in both halves can only lower the count.
	first := networkMask(0) | networkMask(1) | networkMask(2)
	second := networkMask(0) | networkMask(1<<5) | networkMask(2<<5)
	for _, mask := range []networkBitmap{first, second, first | second | networkMask(1<<10)} {
		if got := mask.count(); got != 3 {
			t.Errorf("mask %064b: count = %d, want 3", mask, got)
		}
	}
}
