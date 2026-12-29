//go:build enterprise

package api

import (
	"fmt"
	"maps"
	"net/http"
	"testing"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	dbtest "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/tests"
)

func TestAPIStatsExport(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, apiKey, err := setupAPISuiteEx(ctx, t.Name(), dbgen.ApiKeyScopePortal, true, true)
	if err != nil {
		t.Fatal(err)
	}
	property, _, err := store.Impl().CreateNewProperty(ctx, dbtest.CreateNewPropertyParams(user.ID, "stats.example.com"), org)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := store.Impl().CreateNewProperty(ctx, dbtest.CreateNewPropertyParams(user.ID, "other-stats.example.com"), org)
	if err != nil {
		t.Fatal(err)
	}
	orgPath := fmt.Sprintf("/org/%s", server.IDHasher.Encrypt(int(org.ID)))
	propertySegment := fmt.Sprintf("/property/%s", server.IDHasher.Encrypt(int(property.ID)))
	propertyPath := orgPath + propertySegment

	recent := time.Now().UTC().Truncate(time.Hour).Add(-35 * time.Minute)
	earlier := recent.Add(-time.Hour)
	lastWeek := recent.AddDate(0, 0, -10)
	if err := timeSeries.WriteAccessLogBatch(ctx, []*common.AccessRecord{
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			Timestamp:  recent,
		},
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: other.ID,
			Timestamp:  recent,
		},
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: other.ID,
			Timestamp:  earlier,
		},
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			Timestamp:  lastWeek,
		},
	}); err != nil {
		t.Fatal(err)
	}
	verifications := make([]*common.VerifyRecord, 0, 5)
	for i := range 5 {
		record := &common.VerifyRecord{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			Timestamp:  recent,
			PuzzleID:   uint64(i + 1),
		}
		if i >= 2 {
			record.Status = 1
		}
		verifications = append(verifications, record)
	}
	if err := timeSeries.WriteVerifyLogBatch(ctx, verifications); err != nil {
		t.Fatal(err)
	}

	type statsSeries = []map[string]int
	type propertyStats struct {
		Requested statsSeries `json:"requested"`
		Verified  statsSeries `json:"verified"`
		Failed    statsSeries `json:"failed"`
	}
	checkSeries := func(t *testing.T, series statsSeries, want map[string]int) {
		t.Helper()
		if series == nil {
			t.Fatal("expected a JSON array")
		}
		got := make(map[string]int)
		var previous string
		for _, point := range series {
			if len(point) != 1 {
				t.Fatalf("expected one timestamp per point, got %v", point)
			}
			for timestamp, value := range point {
				date, err := time.Parse(time.RFC3339, timestamp)
				if err != nil || date.UTC().Format(time.RFC3339) != timestamp {
					t.Fatalf("expected a UTC RFC3339 timestamp, got %q", timestamp)
				}
				if timestamp <= previous {
					t.Fatalf("timestamps out of order: %s then %s", previous, timestamp)
				}
				previous = timestamp
				if value != 0 {
					got[timestamp] = value
				}
			}
		}
		if !maps.Equal(got, want) {
			t.Errorf("got %v, want %v", got, want)
		}
	}

	for _, period := range []string{"24h", "7d", "30d", "1y"} {
		t.Run(period, func(t *testing.T) {
			bucket := func(ts time.Time) string {
				switch period {
				case "24h":
					ts = ts.Truncate(time.Hour)
				case "7d", "30d":
					ts = ts.Truncate(24 * time.Hour)
				case "1y":
					ts = time.Date(ts.Year(), ts.Month(), 1, 0, 0, 0, 0, time.UTC)
				}
				return ts.Format(time.RFC3339)
			}

			stats, meta, err := requestResponseAPISuite[propertyStats](ctx, nil, http.MethodGet, propertyPath+"/stats/"+period, apiKey)
			if err != nil || !meta.Code.Success() {
				t.Fatalf("property stats failed: %v, %v", meta, err)
			}
			totals, meta, err := requestResponseAPISuite[statsSeries](ctx, nil, http.MethodGet, orgPath+"/stats/"+period, apiKey)
			if err != nil || !meta.Code.Success() {
				t.Fatalf("organization stats failed: %v, %v", meta, err)
			}
			wantRequested := map[string]int{bucket(recent): 1}
			wantOrg := map[string]int{bucket(recent): 2}
			wantOrg[bucket(earlier)]++
			if period == "30d" || period == "1y" {
				wantRequested[bucket(lastWeek)]++
				wantOrg[bucket(lastWeek)]++
			}
			checkSeries(t, stats.Requested, wantRequested)
			checkSeries(t, stats.Verified, map[string]int{bucket(recent): 2})
			checkSeries(t, stats.Failed, map[string]int{bucket(recent): 3})
			checkSeries(t, totals, wantOrg)
		})
	}

	t.Run("Requesters", func(t *testing.T) {
		ts, ok := timeSeries.(*db.TimeSeriesDB)
		if !ok {
			t.Skip("requires ClickHouse")
		}
		yesterday := time.Now().UTC().AddDate(0, 0, -1).Format(time.DateOnly)
		if _, err := ts.Clickhouse.ExecContext(ctx, `INSERT INTO privatecaptcha.puzzle_stats_finalized
			(expires_on, user_id, org_id, property_id, os, browser, browser_major, ip_family, ip_prefix,
			 issued_puzzles, attempted_puzzles, successful_puzzles)
			VALUES (?, ?, ?, ?, 'Linux', 'Firefox', 120, 4, 12582914, 3, 2, 1)`,
			yesterday, user.ID, org.ID, property.ID); err != nil {
			t.Fatal(err)
		}
		type requesterStats struct {
			Requesters     []common.RequesterStat `json:"requesters"`
			UniqueClients  uint64                 `json:"uniqueClients"`
			UniqueNetworks uint64                 `json:"uniqueNetworks"`
		}
		stats, meta, err := requestResponseAPISuite[requesterStats](ctx, nil, http.MethodGet, propertyPath+"/reqstats/24h", apiKey)
		if err != nil || !meta.Code.Success() {
			t.Fatalf("requester stats failed: %v, %v", meta, err)
		}
		if stats.UniqueClients != 1 || stats.UniqueNetworks != 1 || len(stats.Requesters) != 2 {
			t.Fatalf("unexpected requester stats: %+v", stats)
		}
		client, network := stats.Requesters[0], stats.Requesters[1]
		if client.Browser != "Firefox" || client.BrowserMajor != 120 || network.Network != "192.0.0.0/16" ||
			client.Issued != 3 || network.Issued != 3 || client.Verified != 1 || network.Verified != 1 {
			t.Errorf("unexpected requester counts: %+v", stats.Requesters)
		}
	})

	t.Run("AccessAndValidation", func(t *testing.T) {
		unscopedOrg, _, err := store.Impl().CreateNewOrganization(ctx, "Outside stats key scope", user.ID)
		if err != nil {
			t.Fatal(err)
		}
		unscopedPath := fmt.Sprintf("/org/%s", server.IDHasher.Encrypt(int(unscopedOrg.ID)))
		for _, tc := range []struct {
			path, key string
			status    int
		}{
			{orgPath + "/stats/24h", "", http.StatusBadRequest},
			{unscopedPath + "/stats/24h", apiKey, http.StatusForbidden},
			{unscopedPath + propertySegment + "/stats/24h", apiKey, http.StatusForbidden},
			{unscopedPath + propertySegment + "/reqstats/24h", apiKey, http.StatusForbidden},
			{orgPath + "/stats/invalid", apiKey, http.StatusBadRequest},
			{propertyPath + "/stats/invalid", apiKey, http.StatusBadRequest},
			{propertyPath + "/reqstats/invalid", apiKey, http.StatusBadRequest},
		} {
			resp, err := apiRequestSuite(ctx, nil, http.MethodGet, tc.path, tc.key)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Errorf("%s: got status %d, want %d", tc.path, resp.StatusCode, tc.status)
			}
		}
	})
}
