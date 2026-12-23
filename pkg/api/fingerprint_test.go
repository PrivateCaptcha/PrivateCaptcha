package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	common_test "github.com/PrivateCaptcha/PrivateCaptcha/pkg/common/tests"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/config"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	db_tests "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/tests"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/difficulty"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/leakybucket"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/maintenance"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/rules"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestFingerprintHeaderReload(t *testing.T) {
	profile := config.NewStaticValue(common.FingerprintHeaderKey, "X-Profile")
	clientIP := config.NewStaticValue(common.FingerprintHeaderKey, "X-Custom-IP")
	ipHeader := "X-Custom-IP"
	env := config.NewEnvConfig(func(string) string { return ipHeader })
	cfg := config.NewBaseConfig(testsConfigStore())
	cfg.Add(env.Get(common.RateLimitHeaderKey))
	v := NewVerifier(cfg, nil, profile, nil)
	req := httptest.NewRequest(http.MethodGet, "/puzzle", nil)
	req.Header.Set("X-Profile", "browser:1.2")
	req.Header.Set("X-Custom-IP", "192.0.2.1")
	remote := netip.MustParseAddr("203.0.113.1")
	if _, _, track := v.requestFingerprint(req, remote); track {
		t.Fatal("fingerprint tracking was enabled before the first update")
	}
	if err := v.Update(t.Context()); err != nil {
		t.Fatal(err)
	}
	profileID, userKey, track := v.requestFingerprint(req, remote)
	if !track {
		t.Fatal("initial update did not enable tracking")
	}
	keys := map[common.TFingerprint]bool{userKey: true}
	for _, addr := range []string{"2001:db8::1", "2001:db8::2", "2001:db8:1::1"} {
		id, key, _ := v.requestFingerprint(req, netip.MustParseAddr(addr))
		if id != profileID || keys[key] {
			t.Fatalf("expected shared history and a distinct user bucket for %s", addr)
		}
		keys[key] = true
	}
	req.Header.Set("X-Profile", "browser:2.0")
	if _, otherKey, _ := v.requestFingerprint(req, remote); otherKey == userKey {
		t.Fatal("distinct profiles on the same IP shared a live bucket")
	}
	req.Header.Set("X-Profile", "browser:1.2")
	// The rate limiter still reads X-Custom-IP until restart.
	ipHeader = "X-Profile"
	env.Update(t.Context())
	v.FingerprintHeaderKey = clientIP
	v.UpdateConfigs(t.Context())
	ipID, ipKey, track := v.requestFingerprint(req, remote)
	if track || ipID == profileID || ipKey != ipID {
		t.Fatal("IP header did not replace the profile header")
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 1000 {
			id, _, track := v.requestFingerprint(req, remote)
			if (track && id != profileID) || (!track && id != ipID) {
				t.Errorf("inconsistent fingerprint and tracking flag: %d, %t", id, track)
				return
			}
		}
	})
	for range 50 {
		v.FingerprintHeaderKey = profile
		v.UpdateConfigs(t.Context())
		v.FingerprintHeaderKey = clientIP
		v.UpdateConfigs(t.Context())
	}
	wg.Wait()
}

func TestFingerprintAndChallengeReadsDoNotWaitForAdmission(t *testing.T) {
	v := NewVerifier(testsConfigStore(), nil, config.NewStaticValue(common.FingerprintHeaderKey, "X-Profile"), nil)
	if err := v.Update(t.Context()); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/puzzle", nil)
	req.Header.Set("X-Profile", "browser:1.2")
	remote := netip.MustParseAddr("203.0.113.1")

	v.verificationMu.Lock()
	defer v.verificationMu.Unlock()
	done := make(chan bool, 1)
	go func() {
		_, _, track := v.requestFingerprint(req, remote)
		done <- track && v.argon2IDEnabled()
	}()
	select {
	case enabled := <-done:
		if !enabled {
			t.Fatal("expected network tracking and Argon2id to be enabled")
		}
	case <-time.After(time.Second):
		t.Fatal("puzzle settings blocked on the verification admission lock")
	}
}

func TestFingerprintNetworkObservation(t *testing.T) {
	property := &dbgen.Property{
		ID:               42,
		ExternalID:       pgtype.UUID{Valid: true, Bytes: [16]byte{1}},
		ValidityInterval: time.Hour,
	}
	cfg := config.NewBaseConfig(testsConfigStore())
	cfg.Add(config.NewStaticValue(common.RateLimitHeaderKey, "X-Custom-IP"))
	verifier := NewVerifier(cfg, nil, config.NewStaticValue(common.FingerprintHeaderKey, ""), nil)
	ctx := context.WithValue(t.Context(), common.PropertyContextKey, property)
	for _, tc := range []struct {
		name   string
		header string
		value  string
		track  bool
	}{
		{"client profile", "X-Fingerprint", "t13d1516h2_8daaf6152771_02713d6af862", true},
		{"IPv4", "X-Client-IP", "192.0.2.1", false},
		{"IPv6", "CF-Connecting-IP", "2001:db8::1", false},
		{"case insensitive", "x-ReAl-Ip", "opaque", false},
		{"proxy", "Forwarded-For", "opaque", false},
		{"forwarded chain", "X-Forwarded-For", "opaque", false},
		{"configured IP header", "x-custom-ip", "opaque", false},
		{"disabled", "", "", false},
		{"IP fallback", "X-Fingerprint", "", false},
		{"oversized fallback", "X-Fingerprint", strings.Repeat("x", 257), false},
		{"punctuated profile", "X-Profile", "browser:1.2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verifier.FingerprintHeaderKey = config.NewStaticValue(common.FingerprintHeaderKey, tc.header)
			if err := verifier.Update(t.Context()); err != nil {
				t.Fatal(err)
			}
			algorithm := &rateCapturingAlgorithm{}
			levels := difficulty.NewLevelsEx(db.NewMemoryTimeSeries(), algorithm, 1, time.Minute)
			if _, err := levels.UpdateFingerprints(ctx, time.Now(), 1); err != nil {
				t.Fatal(err)
			}
			for i, ip := range []string{"192.0.2.1", "192.0.2.1", "192.0.2.55", "198.51.100.1"} {
				reqCtx := context.WithValue(ctx, common.RateLimitKeyContextKey, netip.MustParseAddr(ip))
				req := httptest.NewRequestWithContext(reqCtx, http.MethodGet, "/puzzle", nil)
				if tc.value != "" {
					req.Header.Set(tc.header, tc.value)
				}
				if _, _, err := verifier.PuzzleForRequest(req, levels, nil, rules.NewRequestInfo(req, "")); err != nil {
					t.Fatal(err)
				}
				want := common.FingerprintStats{}
				if i > 0 && tc.track {
					want.DailyPrefixes = 1 // Previous requests were all in the same /24
				}
				if algorithm.history != want {
					t.Fatalf("request %d: history = %+v, want %+v", i, algorithm.history, want)
				}
				wantLevel := leakybucket.TLevel(i + 1) // Fixed IP header for all requests.
				if tc.track || tc.value == "" || len(tc.value) > 256 {
					wantLevel = []leakybucket.TLevel{1, 2, 1, 1}[i]
				}
				if algorithm.userLevel != wantLevel {
					t.Fatalf("request %d from %s: user level = %d, want %d", i, ip, algorithm.userLevel, wantLevel)
				}
			}
		})
	}
}

func TestGetPuzzleWithFingerprintHeader(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()

	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}

	property, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, testPropertyDomain), org)
	if err != nil {
		t.Fatal(err)
	}

	original := server.Verifier.FingerprintHeaderKey
	server.Verifier.FingerprintHeaderKey = config.NewStaticValue(common.FingerprintHeaderKey, "X-Fingerprint")
	server.Update(ctx)
	t.Cleanup(func() {
		server.Verifier.FingerprintHeaderKey = original
		server.Update(ctx)
	})

	sitekey := db.UUIDToSiteKey(property.ExternalID)

	req, w, srv := buildPuzzleRequest(t, sitekey)
	req.Header.Set("Origin", common_test.PrependProtocol(property.Domain))
	req.Header.Set("X-Fingerprint", "test-fingerprint-value-12345")
	if _, _, track := server.Verifier.requestFingerprint(req, netip.MustParseAddr("192.0.2.1")); !track {
		t.Fatal("reloaded fingerprint header did not enable tracking")
	}

	srv.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Unexpected status code %d", resp.StatusCode)
	}

	p, _, err := parsePuzzle(resp)
	if err != nil {
		t.Fatal(err)
	}

	if p.IsZero() {
		t.Error("Response puzzle is zero")
	}
}

func fingerprintStores() []common.TimeSeriesStore {
	stores := []common.TimeSeriesStore{db.NewMemoryTimeSeries()}
	if _, ok := timeSeries.(*db.TimeSeriesDB); ok {
		stores = append(stores, timeSeries)
	}
	return stores
}

func TestFingerprintStats(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	// Query both sides of the next midnight so the earliest fixture is still retained.
	today := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, 1)
	now := today.In(time.FixedZone("west", -7*3600))
	fp := uint64(1<<63) | common.RandomFingerprint()
	sites, recurring, neutral := common.RandomFingerprint(), common.RandomFingerprint(), common.RandomFingerprint()
	historical, expired, stub := common.RandomFingerprint(), common.RandomFingerprint(), common.RandomFingerprint()
	var records []*common.AccessRecord
	add := func(id uint64, days int, property int32, family uint8, prefix uint64) {
		at := today.AddDate(0, 0, -days)
		puzzleID := uint64(len(records) + 1)
		if id == stub {
			puzzleID = 0
		}
		records = append(records, &common.AccessRecord{
			Fingerprint: id,
			PropertyID:  property,
			Timestamp:   at,
			PuzzleID:    puzzleID,
			ExpiresAt:   at.Add(24 * time.Hour),
			IPFamily:    family,
			IPPrefix:    prefix,
		})
	}
	for i := range 8 {
		add(fp, 0, 8900, 4, uint64(i))
		add(fp, 1, 8900, 4, uint64(i))
		add(fp, 3, 8901, 4, uint64(i))
		add(fp, 4, 8902, 6, uint64(i))
		add(recurring, 3, 8900, 4, uint64(i))
		add(historical, 1+i%3, int32(8900+i), 0, 0)
		add(expired, 4, 8900, 4, uint64(i))
		add(stub, 0, 8900, 4, uint64(i))
		add(0, 0, 8900, 4, uint64(i))
	}
	add(fp, 0, 8900, 6, 0)
	add(fp, 0, 8901, 0, 0)
	add(fp, 3, 8902, 6, 0)
	add(sites, 0, 8900, 0, 0)
	add(sites, 0, 8901, 0, 0)
	add(neutral, 0, 8900, 4, 1)
	add(neutral, 0, 8900, 4, 2)
	add(expired, 5, 8900, 4, 1)

	// Each historical day exceeds the old limit of 96. Their union has exactly 100 networks.
	overlap := common.RandomFingerprint()
	for i := range uint64(99) {
		add(overlap, 2, 8900, 4, i)
		add(overlap, 3, 8900, 4, i+1)
		add(overlap, 0, 8900, 4, i)
	}
	add(overlap, 0, 8900, 6, 0)

	// A day without known networks must not turn the upper median of 3 and 6 into 3.
	sparse := common.RandomFingerprint()
	for i := range uint64(6) {
		add(sparse, 1, 8900, 4, i)
		add(sparse, 3, 8900, 4, i%3)
	}
	add(sparse, 2, 8900, 0, 0)

	want := map[uint64]common.FingerprintStats{
		fp: {
			DailyPrefixes:        9,
			HistoricalPrefixes:   9,
			MedianDailyPrefixes:  9,
			DailyProperties:      2,
			HistoricalProperties: 3,
			SuspiciousDays:       2,
		},
		sites: {DailyProperties: 2},
		recurring: {
			HistoricalPrefixes:   8,
			MedianDailyPrefixes:  8,
			HistoricalProperties: 1,
			SuspiciousDays:       1,
		},
		historical: {HistoricalProperties: 8},
		overlap: {
			DailyPrefixes:        100,
			HistoricalPrefixes:   100,
			MedianDailyPrefixes:  99,
			DailyProperties:      1,
			HistoricalProperties: 1,
			SuspiciousDays:       2,
		},
		sparse: {
			HistoricalPrefixes:   6,
			MedianDailyPrefixes:  6,
			HistoricalProperties: 1,
		},
	}
	for _, store := range fingerprintStores() {
		// Split dates over several inserts, including a retry. The result must not depend on background part merges.
		for _, batch := range [][]*common.AccessRecord{records[:40], records[40:], records[:40]} {
			if err := store.WriteAccessLogBatch(ctx, batch); err != nil {
				t.Fatal(err)
			}
		}
		if ts, ok := store.(*db.TimeSeriesDB); ok {
			// Check ingestion directly: the snapshot query filters out old rows independently.
			assertFingerprintCounts(t, ctx, ts, "issued_on = {day:Date} AND fingerprint = {id:UInt64}", []any{
				clickhouse.Named("day", today.AddDate(0, 0, -5).Format(time.DateOnly)),
				clickhouse.Named("id", expired),
			}, 0, 0)
		}
		query := common.FingerprintQueryParams{
			Limit:              100_000,
			SuspiciousPrefixes: 8,
		}
		got, err := store.RetrieveFingerprintStats(ctx, now, query)
		if err != nil {
			t.Fatal(err)
		}
		for id, expected := range want {
			if got[id] != expected {
				t.Errorf("%T fingerprint %d = %+v, want %+v", store, id, got[id], expected)
			}
		}
		for _, id := range []uint64{0, expired, neutral, stub} {
			if _, found := got[id]; found {
				t.Errorf("%T included ineligible fingerprint %d", store, id)
			}
		}
		query.SuspiciousPrefixes = 9
		got, err = store.RetrieveFingerprintStats(ctx, today.Add(-time.Nanosecond), query)
		if err != nil || got[fp].DailyPrefixes != 8 || got[fp].HistoricalPrefixes != 16 || got[fp].SuspiciousDays != 1 {
			t.Errorf("%T before UTC midnight: %+v, %v", store, got[fp], err)
		}
	}
}

func TestFingerprintStatsAfterNetworkReset(t *testing.T) {
	ts, ok := timeSeries.(*db.TimeSeriesDB)
	if !ok {
		t.Skip("requires ClickHouse")
	}
	ctx := t.Context()
	today := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	fp := common.RandomFingerprint()
	args := []any{
		clickhouse.Named("day", today.Format(time.DateOnly)),
		clickhouse.Named("id", fp),
	}
	// Parts written before migration 27 have property counts but no network state in the new column.
	if _, err := ts.Clickhouse.ExecContext(ctx, `
INSERT INTO privatecaptcha.puzzle_stats_fingerprint_issued_daily (issued_on, fingerprint, property_uniq)
SELECT {day:Date} - number AS issued_on, {id:UInt64}, uniqState(toInt32(8901))
FROM numbers(2) GROUP BY issued_on`, args...); err != nil {
		t.Fatal(err)
	}
	if err := ts.WriteAccessLogBatch(ctx, []*common.AccessRecord{{
		Fingerprint: fp,
		PropertyID:  8900,
		Timestamp:   today,
		PuzzleID:    1,
		ExpiresAt:   today.Add(24 * time.Hour),
		IPFamily:    4,
		IPPrefix:    96,
	}}); err != nil {
		t.Fatal(err)
	}
	got, err := ts.RetrieveFingerprintStats(ctx, today, common.FingerprintQueryParams{
		Limit:              100_000,
		SuspiciousPrefixes: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := common.FingerprintStats{
		DailyPrefixes:        1,
		DailyProperties:      2,
		HistoricalProperties: 1,
	}
	if got[fp] != want {
		t.Fatalf("stats after network reset = %+v, want %+v", got[fp], want)
	}
}

func TestFingerprintWarmup(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	high, low, historical := common.RandomFingerprint(), common.RandomFingerprint(), common.RandomFingerprint()
	var records []*common.AccessRecord
	add := func(id uint64, at time.Time, count int) {
		for i := range count {
			records = append(records, &common.AccessRecord{
				Fingerprint: id,
				PropertyID:  8902,
				PuzzleID:    uint64(len(records) + 1),
				Timestamp:   at,
				ExpiresAt:   at.Add(24 * time.Hour),
				IPFamily:    4,
				IPPrefix:    uint64(i),
			})
		}
	}
	yesterday := now.AddDate(0, 0, -1)
	add(high, now, 100)
	add(high, yesterday, 25)
	add(high, now.AddDate(0, 0, -2), 50)
	add(high, now.AddDate(0, 0, -3), 4)
	add(low, now, 8)
	add(low, yesterday, 2)
	add(historical, yesterday, 300)
	for _, store := range fingerprintStores() {
		if err := store.WriteAccessLogBatch(ctx, records); err != nil {
			t.Fatal(err)
		}
		query := common.FingerprintQueryParams{
			Limit:              1,
			SuspiciousPrefixes: 8,
		}
		top, err := store.RetrieveFingerprintStats(ctx, now, query)
		if err != nil || len(top) != 1 || top[high].DailyPrefixes != 100 || top[high].HistoricalPrefixes != 50 || top[high].MedianDailyPrefixes != 25 {
			t.Fatalf("%T top profile = %+v, %v", store, top, err)
		}
		// Yesterday's saturated profile outranks eight networks today.
		query.Limit = 2
		top, err = store.RetrieveFingerprintStats(ctx, now, query)
		if err != nil || len(top) != 2 || top[historical].HistoricalPrefixes != 101 || top[high].DailyPrefixes != 100 {
			t.Fatalf("%T top two profiles = %+v, %v", store, top, err)
		}
		levels := difficulty.NewLevels(store, 1, time.Minute)
		job := &maintenance.FingerprintWarmupJob{Levels: levels}
		params := job.NewParams().(*maintenance.FingerprintWarmupParams)
		params.Now = now
		if err := job.RunOnce(ctx, params); err != nil {
			t.Fatal(err)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := job.RunOnce(canceled, params); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled refresh returned %v", err)
		}
		prop := difficulty.NewStubProperty(8902, true, 1, 1, 100, dbgen.DifficultyGrowthMedium)
		traffic := leakybucket.PropertyTraffic{VerificationRate: 1}
		asOf := now
		request := func(id uint64) uint8 {
			asOf = asOf.Add(time.Minute)
			return levels.Difficulty(ctx, id, prop, asOf, traffic)
		}
		base := request(common.RandomFingerprint())
		// Today's 100 networks quadruple the median of 25, 50 and 4.
		if got := request(high); got != base+8 {
			t.Errorf("%T first request = %d, want %d", store, got, base+8)
		}
		if got := request(low); got != base+8 {
			t.Errorf("%T low-rate request = %d, want %d", store, got, base+8)
		}
		asOf = now.Add(job.Interval())
		if err := job.RunOnce(ctx, &maintenance.FingerprintWarmupParams{
			Count: 1,
			Now:   asOf,
		}); err != nil {
			t.Fatal(err)
		}
		if request(high) != base+8 || request(low) != base {
			t.Errorf("%T limited warmup did not retain only the highest-ranked profile", store)
		}
		asOf = now.AddDate(0, 0, 1)
		params.Now = asOf
		if err := job.RunOnce(ctx, params); err != nil {
			t.Fatal(err)
		}
		if request(high) != base || request(low) != base {
			t.Errorf("%T did not replace daily counts with the historical baseline at midnight", store)
		}
	}
}

func TestFingerprintSnapshotHighCardinality(t *testing.T) {
	ts, ok := timeSeries.(*db.TimeSeriesDB)
	if !ok {
		t.Skip("requires ClickHouse")
	}
	ctx := t.Context()
	// Future partitions isolate the workload from live snapshots and TTL merges.
	asOf := time.Now().UTC().AddDate(0, 0, 14)
	// Each completed day adds 350k candidates that touched two properties but are neutral across the window.
	// Split them across batches to bound insert memory and exercise reads from unmerged parts.
	for batch := range 4 * difficulty.FingerprintHistoryDays {
		day := 1 + batch%difficulty.FingerprintHistoryDays
		if _, err := ts.Clickhouse.ExecContext(ctx, `
INSERT INTO privatecaptcha.puzzle_stats_fingerprint_issued_daily (issued_on, fingerprint, property_uniq, ip_uniq_100)
SELECT {day:Date}, {fingerprint_offset:UInt64} + id, uniqState(toInt32(1 + number % 2)), uniqUpToState(100)(toUInt8(4), id)
FROM (SELECT intDiv(number, 2) AS id, number FROM numbers(175000))
GROUP BY id SETTINGS max_threads = 2`,
			clickhouse.Named("day", asOf.AddDate(0, 0, -day).Format(time.DateOnly)),
			clickhouse.Named("fingerprint_offset", uint64((batch+1)*87_500))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ts.Clickhouse.ExecContext(ctx, `
INSERT INTO privatecaptcha.puzzle_stats_fingerprint_issued_daily (issued_on, fingerprint, property_uniq, ip_uniq_100)
SELECT {day:Date}, id, uniqState(toInt32(1)), uniqUpToState(100)(toUInt8(4), number)
FROM (SELECT 1 + intDiv(number, 8) AS id, number FROM numbers(40000))
GROUP BY id`, clickhouse.Named("day", asOf.Format(time.DateOnly))); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	got, err := ts.RetrieveFingerprintStats(ctx, asOf, common.FingerprintQueryParams{
		Limit:              100_000,
		SuspiciousPrefixes: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("snapshot of 1,055,000 candidates took %v", time.Since(start))
	if len(got) != 5000 {
		t.Fatalf("got %d profiles, want 5000", len(got))
	}
	want := common.FingerprintStats{
		DailyPrefixes:   8,
		DailyProperties: 1,
	}
	for id := uint64(1); id <= 5000; id++ {
		if got[id] != want {
			t.Fatalf("fingerprint %d = %+v, want %+v", id, got[id], want)
		}
	}
}

func TestFingerprintSnapshotHighSpread(t *testing.T) {
	ts, ok := timeSeries.(*db.TimeSeriesDB)
	if !ok {
		t.Skip("requires ClickHouse")
	}
	ctx := t.Context()
	asOf := time.Now().UTC().AddDate(0, 0, 28)
	// Split equal traffic between 1,024 profiles with 1,024 networks each and 16 with 65,536 each per day.
	for day := 0; day <= difficulty.FingerprintHistoryDays; day++ {
		if _, err := ts.Clickhouse.ExecContext(ctx, `
INSERT INTO privatecaptcha.puzzle_stats_fingerprint_issued_daily (issued_on, fingerprint, property_uniq, ip_uniq_100)
SELECT {day:Date}, id, uniqState(toInt32(1)), uniqUpToState(100)(toUInt8(4), number)
FROM (SELECT if(number < 1048576, 1 + number % 1024, 1025 + number % 16) AS id, number FROM numbers(2097152))
GROUP BY id SETTINGS max_threads = 2`, clickhouse.Named("day", asOf.AddDate(0, 0, -day).Format(time.DateOnly))); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ts.RetrieveFingerprintStats(ctx, asOf, common.FingerprintQueryParams{
		Limit:              100_000,
		SuspiciousPrefixes: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := common.FingerprintStats{
		DailyPrefixes:        101,
		HistoricalPrefixes:   101,
		MedianDailyPrefixes:  101,
		DailyProperties:      1,
		HistoricalProperties: 1,
		SuspiciousDays:       3,
	}
	if len(got) != 1040 {
		t.Fatalf("got %d profiles, want 1040", len(got))
	}
	for id := uint64(1); id <= 1040; id++ {
		if got[id] != want {
			t.Fatalf("fingerprint %d = %+v, want %+v", id, got[id], want)
		}
	}
}
