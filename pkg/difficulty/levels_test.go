package difficulty

import (
	"context"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/leakybucket"
)

func TestDifficultyFormula(t *testing.T) {
	testCases := []struct {
		// note that user level is kind of "direct" user level
		userLevel uint32
		// and property level is the "anomaly" level
		propertyLevel uint32
		minDifficulty float64
		growthLevel   dbgen.DifficultyGrowth
		expected      uint8
	}{
		{0, 0, 10, dbgen.DifficultyGrowthMedium, 10},
		{0, 0, 100, dbgen.DifficultyGrowthMedium, 100},
		{0, 1, 100, dbgen.DifficultyGrowthMedium, 100},
		{0, 10, 100, dbgen.DifficultyGrowthMedium, 101},
		{1, 0, 100, dbgen.DifficultyGrowthMedium, 101},
		{0, 100, 100, dbgen.DifficultyGrowthMedium, 105},
	}

	for i, tc := range testCases {
		t.Run(fmt.Sprintf("difficulty_%v", i), func(t *testing.T) {
			a := NewDifficultyAlgorithm(5 * time.Minute)
			growth := growthMultiplier(tc.growthLevel)
			actual := a.requestsToDifficulty(tc.userLevel, tc.propertyLevel, 1.0, 1.0, tc.minDifficulty, growth, 0).Total()
			if actual != tc.expected {
				t.Errorf("Actual difficulty (%v) is different from expected (%v)", actual, tc.expected)
			}
		})
	}
}

func TestDifficultyFormulaIncreasesForVerificationRateDeviation(t *testing.T) {
	a := NewDifficultyAlgorithm(5 * time.Minute)

	difficulty := func(rate float64) uint8 {
		return a.requestsToDifficulty(0, 0, 1.0, rate, 100, 1.0, 0).Total()
	}

	neutral := difficulty(1.0)
	if neutral != 100 {
		t.Fatalf("Neutral verification rate difficulty = %d, want 100", neutral)
	}

	if slight, large := difficulty(1.2), difficulty(3.0); slight <= neutral || large <= slight {
		t.Errorf("Increasing high-side deviation difficulties = %d, %d, %d; want strictly increasing", neutral, slight, large)
	}
	if slight, large := difficulty(0.8), difficulty(0.3); slight <= neutral || large <= slight {
		t.Errorf("Increasing low-side deviation difficulties = %d, %d, %d; want strictly increasing", neutral, slight, large)
	}
	if high, low := difficulty(3.0), difficulty(1.0/3.0); high != low {
		t.Errorf("Reciprocal verification rates produced difficulties %d and %d, want equal", high, low)
	}
}

func TestDifficultyFormulaBoundsOneSidedVerificationRates(t *testing.T) {
	a := NewDifficultyAlgorithm(5 * time.Minute)

	for _, rate := range []float64{0, math.Inf(1)} {
		actual := a.requestsToDifficulty(0, 0, 1.0, rate, 100, 1.0, 0).Total()
		if actual <= 100 || actual >= 255 {
			t.Errorf("Difficulty for verification rate %v = %d, want bounded increase", rate, actual)
		}
	}
}

func TestFingerprintDifficulty(t *testing.T) {
	algorithm := NewDifficultyAlgorithm(5 * time.Minute)
	traffic := leakybucket.PropertyTraffic{VerificationRate: 1}
	large := common.FingerprintStats{DailyPrefixes: 32}
	overlapping := common.FingerprintStats{
		DailyPrefixes:       8,
		HistoricalPrefixes:  24,
		MedianDailyPrefixes: 8,
	}
	spike := common.FingerprintStats{
		DailyPrefixes:       20,
		HistoricalPrefixes:  32,
		MedianDailyPrefixes: 5,
		SuspiciousDays:      1,
	}
	for _, tc := range []struct {
		name   string
		stats  common.FingerprintStats
		growth dbgen.DifficultyGrowth
		want   uint8
	}{
		{"missing history", common.FingerprintStats{}, dbgen.DifficultyGrowthMedium, 100},
		{"ordinary mobility", common.FingerprintStats{DailyPrefixes: 2}, dbgen.DifficultyGrowthMedium, 100},
		{"three networks", common.FingerprintStats{DailyPrefixes: 3}, dbgen.DifficultyGrowthMedium, 102},
		{"twice the work", common.FingerprintStats{DailyPrefixes: 8}, dbgen.DifficultyGrowthMedium, 108},
		{"one target attack", common.FingerprintStats{DailyPrefixes: 100}, dbgen.DifficultyGrowthMedium, 116},
		{"no network", common.FingerprintStats{DailyProperties: 16}, dbgen.DifficultyGrowthMedium, 100},
		{"historical properties", common.FingerprintStats{HistoricalProperties: 48}, dbgen.DifficultyGrowthMedium, 100},
		{"historical spread", common.FingerprintStats{HistoricalPrefixes: 24}, dbgen.DifficultyGrowthMedium, 100},
		{"overlap", overlapping, dbgen.DifficultyGrowthMedium, 100},
		{"one historical spike", spike, dbgen.DifficultyGrowthMedium, 108},
		{"slow capped", large, dbgen.DifficultyGrowthSlow, 116},
		{"fast capped", large, dbgen.DifficultyGrowthFast, 116},
		{"constant", large, dbgen.DifficultyGrowthConstant, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			property := NewStubProperty(1, true, 1, 1, 100, tc.growth)
			if got := algorithm.Difficulty(&leakybucket.AddResult{}, &leakybucket.AddResult{}, property, traffic, tc.stats).Total(); got != tc.want {
				t.Fatalf("difficulty = %d, want %d", got, tc.want)
			}
		})
	}
	// The separate contributions round to 1 and 2, but the sum rounds to 4
	property := NewStubProperty(1, true, 1, 1, 100, dbgen.DifficultyGrowthMedium)
	history := common.FingerprintStats{DailyPrefixes: 3}
	got := algorithm.Difficulty(&leakybucket.AddResult{}, &leakybucket.AddResult{CurrLevel: 2}, property, traffic, history)
	if got.Total() != 104 || got.User != 1 || got.Fingerprint != 3 {
		t.Errorf("combined live and fingerprint pressure = %+v, want 100 + 1 + 3", got)
	}
	user := &leakybucket.AddResult{CurrLevel: 8}
	for _, base := range []int16{100, 240, 248} {
		property := NewStubProperty(1, true, 1, 1, base, dbgen.DifficultyGrowthMedium)
		got := algorithm.Difficulty(&leakybucket.AddResult{}, user, property, traffic, large).Total()
		if want := uint8(min(255, base+4+16)); got != want {
			t.Errorf("live pressure + history at %d = %d, want %d", base, got, want)
		}
	}
}

func TestFingerprintDifficultyBaseline(t *testing.T) {
	for _, tc := range []struct {
		name                string
		today, median, days uint32
		want                float64
	}{
		{"ordinary mobility", 2, 1, 0, 0},
		{"no activity today", 0, 24, 3, 0},
		{"same eight networks again", 8, 8, 1, 0},
		{"popular shared profile", 32, 32, 3, 0},
		{"growth above the local bitmap limit", 96, 48, 3, 4},
		{"partial growth", 12, 8, 1, 4 * math.Log2(1.5)},
		{"twice the median", 8, 4, 0, 4},
		{"recurrence adds nothing", 16, 8, 3, 4},
		{"four times the baseline", 32, 8, 1, 8},
		{"eight times the baseline", 32, 4, 0, 12},
		{"new profile", 32, 0, 0, 16},
		{"above the cap", 64, 2, 0, 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := FingerprintDifficulty(common.FingerprintStats{
				DailyPrefixes:       tc.today,
				MedianDailyPrefixes: tc.median,
				SuspiciousDays:      tc.days,
			})
			if got != tc.want {
				t.Errorf("fingerprint levels = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDifficultyBreakdown(t *testing.T) {
	a := NewDifficultyAlgorithm(5 * time.Minute)
	traffic := leakybucket.PropertyTraffic{VerificationRate: 2}
	history := common.FingerprintStats{DailyPrefixes: 8}
	user := &leakybucket.AddResult{CurrLevel: 8}
	for _, tc := range []struct {
		base   int16
		growth dbgen.DifficultyGrowth
		want   common.DifficultyBreakdown
	}{
		{
			base:   152,
			growth: dbgen.DifficultyGrowthMedium,
			want: common.DifficultyBreakdown{
				Base:        152,
				Property:    4,
				User:        4,
				Fingerprint: 8,
			},
		},
		{
			base:   249,
			growth: dbgen.DifficultyGrowthMedium,
			want: common.DifficultyBreakdown{
				Base:     249,
				Property: 4,
				User:     2,
			},
		},
		{
			base:   152,
			growth: dbgen.DifficultyGrowthConstant,
			want:   common.DifficultyBreakdown{Base: 152},
		},
	} {
		p := NewStubProperty(1, true, 1, 1, tc.base, tc.growth)
		got := a.Difficulty(&leakybucket.AddResult{}, user, p, traffic, history)
		if got != tc.want {
			t.Errorf("base %d growth %s: got %+v, want %+v", tc.base, tc.growth, got, tc.want)
		}
	}
}

func TestDifficultyUsesVerificationRate(t *testing.T) {
	a := NewDifficultyAlgorithm(5 * time.Minute)
	property := NewStubProperty(1, true, 1, 1, 100, dbgen.DifficultyGrowthMedium)
	propertyData := &leakybucket.AddResult{LeakRate: 1.0}
	userData := &leakybucket.AddResult{}

	neutral := a.Difficulty(propertyData, userData, property, leakybucket.PropertyTraffic{VerificationRate: 1}, common.FingerprintStats{}).Total()
	imbalanced := a.Difficulty(propertyData, userData, property, leakybucket.PropertyTraffic{VerificationRate: 3}, common.FingerprintStats{}).Total()
	if imbalanced <= neutral {
		t.Errorf("Imbalanced verification difficulty = %d, want greater than neutral difficulty %d", imbalanced, neutral)
	}
}

type capturingAlgorithm struct {
	traffic leakybucket.PropertyTraffic
}

func (a *capturingAlgorithm) Difficulty(_ *leakybucket.AddResult, _ *leakybucket.AddResult, _ Property, traffic leakybucket.PropertyTraffic, _ common.FingerprintStats) common.DifficultyBreakdown {
	a.traffic = traffic
	return common.DifficultyBreakdown{Base: 100}
}

func TestLevelsForwardsVerificationRate(t *testing.T) {
	algorithm := &capturingAlgorithm{}
	levels := NewLevelsEx(nil, algorithm, 1, 5*time.Minute)
	property := NewStubProperty(1, true, 1, 1, 100, dbgen.DifficultyGrowthMedium)

	want := leakybucket.PropertyTraffic{
		VerificationRate: 3,
		RecentPuzzleRPS:  4,
	}
	levels.Difficulty(t.Context(), 1, property, time.Now(), want)

	if algorithm.traffic != want {
		t.Errorf("Algorithm traffic = %+v, want %+v", algorithm.traffic, want)
	}
}

type backfillTimeSeries struct {
	common.TimeSeriesStore
	counts []*common.TimeCount
}

func (s *backfillTimeSeries) RetrievePropertyStatsSince(context.Context, *common.BackfillRequest, time.Time) ([]*common.TimeCount, error) {
	return s.counts, nil
}

func TestBackfillDifficultyTrainsLeakRate(t *testing.T) {
	const (
		propertyID = int32(123)
		intervals  = 12
	)
	interval := 5 * time.Minute
	tnow := time.Now().UTC()

	for _, requests := range []uint32{50, 100, 1_000} {
		t.Run(fmt.Sprintf("%dRequestsPerInterval", requests), func(t *testing.T) {
			counts := make([]*common.TimeCount, intervals+1)
			for i := range counts {
				counts[i] = &common.TimeCount{
					Timestamp: tnow.Add(-time.Duration(len(counts)-i) * interval),
					Count:     requests,
				}
			}
			counts[0].Count = requests * 10

			levels := NewLevels(&backfillTimeSeries{counts: counts}, 1, interval)
			levels.propertyBuckets = leakybucket.NewManager[int32, leakybucket.VarLeakyBucket[int32]](1, 100_000, interval)
			levels.propertyBuckets.Add(propertyID, 1, tnow)
			levels.backfillChan <- &common.BackfillRequest{PropertyID: propertyID}
			close(levels.backfillChan)

			levels.backfillDifficulty(t.Context(), time.Hour)

			liveTime := time.Now().UTC()
			result := levels.propertyBuckets.Add(propertyID, 1, liveTime)
			if math.Abs(result.LeakRate-float64(requests)) > 1e-6 {
				t.Errorf("LeakRate after backfill = %v, want %v", result.LeakRate, requests)
			}

			wantLevel := uint32(2 + intervals*requests)
			if result.CurrLevel != wantLevel {
				t.Errorf("CurrLevel after backfill = %v, want %v", result.CurrLevel, wantLevel)
			}

			liveRequests := requests / 2
			levels.propertyBuckets.Add(propertyID, liveRequests-2, liveTime)
			nextInterval := liveTime.Add(interval + time.Second)
			levels.propertyBuckets.Add(propertyID, 1, nextInterval)
			result = levels.propertyBuckets.Add(propertyID, 1, nextInterval)
			wantLeakRate := float64(intervals*requests+liveRequests) / float64(intervals+1)
			if math.Abs(result.LeakRate-wantLeakRate) > 1e-6 {
				t.Errorf("LeakRate after the next interval = %v, want %v", result.LeakRate, wantLeakRate)
			}
		})
	}
}

func TestBackfillDifficultyCountsEmptyIntervals(t *testing.T) {
	const (
		propertyID = int32(123)
		requests   = uint32(1_200)
	)
	interval := 5 * time.Minute
	tnow := time.Now().UTC()
	levels := NewLevels(&backfillTimeSeries{counts: []*common.TimeCount{{
		Timestamp: tnow.Add(-interval),
		Count:     requests,
	}}}, 1, interval)
	levels.propertyBuckets = leakybucket.NewManager[int32, leakybucket.VarLeakyBucket[int32]](1, 100_000, interval)
	levels.propertyBuckets.Add(propertyID, 1, tnow)
	levels.backfillChan <- &common.BackfillRequest{PropertyID: propertyID}
	close(levels.backfillChan)

	levels.backfillDifficulty(t.Context(), time.Hour)

	result := levels.propertyBuckets.Add(propertyID, 1, time.Now().UTC())
	wantLeakRate := float64(requests) / propertyBackfillIntervalCount
	if math.Abs(result.LeakRate-wantLeakRate) > 1e-6 {
		t.Errorf("LeakRate after sparse backfill = %v, want %v", result.LeakRate, wantLeakRate)
	}
}
