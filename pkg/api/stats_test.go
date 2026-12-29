//go:build enterprise

package api

import (
	"fmt"
	"maps"
	"net/http"
	"testing"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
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

	type statsPoint struct {
		Timestamp string `json:"timestamp"`
		Requested *int   `json:"requested"`
		Verified  *int   `json:"verified"`
		Failed    *int   `json:"failed"`
	}
	t.Run("Empty", func(t *testing.T) {
		for _, path := range []string{propertyPath, orgPath} {
			data, meta, err := requestResponseAPISuite[[]statsPoint](ctx, nil, http.MethodGet, path+"/stats/7d", apiKey)
			if err != nil || !meta.Code.Success() || data == nil || len(data) != 0 {
				t.Fatalf("%s: expected an empty array, got %#v, %v, %v", path, data, meta, err)
			}
		}
		for _, tag := range []string{"property_stats_period", "org_stats_period"} {
			if err := timeSeries.DropCache(ctx, tag); err != nil {
				t.Fatal(err)
			}
		}
	})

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

	type counts struct {
		requested int
		verified  int
		failed    int
	}
	checkSeries := func(t *testing.T, series []statsPoint, property bool, want map[string]counts) {
		t.Helper()
		got := make(map[string]counts)
		var previous string
		for _, point := range series {
			timestamp := point.Timestamp
			date, err := time.Parse(time.RFC3339, timestamp)
			if err != nil || date.UTC().Format(time.RFC3339) != timestamp {
				t.Fatalf("expected a UTC RFC3339 timestamp, got %q", timestamp)
			}
			if timestamp <= previous {
				t.Fatalf("timestamps out of order: %s then %s", previous, timestamp)
			}
			previous = timestamp
			if point.Requested == nil || (point.Verified != nil) != property || (point.Failed != nil) != property {
				t.Fatalf("unexpected fields for property=%t: %+v", property, point)
			}
			c := counts{requested: *point.Requested}
			if property {
				c.verified = *point.Verified
				c.failed = *point.Failed
			}
			if c != (counts{}) {
				got[timestamp] = c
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

			stats, meta, err := requestResponseAPISuite[[]statsPoint](ctx, nil, http.MethodGet, propertyPath+"/stats/"+period, apiKey)
			if err != nil || !meta.Code.Success() {
				t.Fatalf("property stats failed: %v, %v", meta, err)
			}
			totals, meta, err := requestResponseAPISuite[[]statsPoint](ctx, nil, http.MethodGet, orgPath+"/stats/"+period, apiKey)
			if err != nil || !meta.Code.Success() {
				t.Fatalf("organization stats failed: %v, %v", meta, err)
			}
			wantProperty := map[string]counts{
				bucket(recent): {
					requested: 1,
					verified:  2,
					failed:    3,
				},
			}
			wantOrg := map[string]counts{bucket(recent): {requested: 2}}
			addRequest := func(series map[string]counts, ts time.Time) {
				c := series[bucket(ts)]
				c.requested++
				series[bucket(ts)] = c
			}
			addRequest(wantOrg, earlier)
			if period == "30d" || period == "1y" {
				addRequest(wantProperty, lastWeek)
				addRequest(wantOrg, lastWeek)
			}
			checkSeries(t, stats, true, wantProperty)
			checkSeries(t, totals, false, wantOrg)
		})
	}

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
			{orgPath + "/stats/invalid", apiKey, http.StatusBadRequest},
			{propertyPath + "/stats/invalid", apiKey, http.StatusBadRequest},
			{propertyPath + "/reqstats/24h", apiKey, http.StatusNotFound},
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
