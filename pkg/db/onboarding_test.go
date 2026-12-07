package db

import (
	"testing"

	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
)

func TestGetCachedOnboardingAPIKeyEligibility(t *testing.T) {
	const userID, orgID, propertyID = 10, 20, 30
	org := &dbgen.GetUserOrganizationsRow{
		Organization: dbgen.Organization{ID: orgID, UserID: Int(userID)},
		Level:        dbgen.AccessLevelOwner,
	}
	otherOrg := &dbgen.GetUserOrganizationsRow{Organization: dbgen.Organization{ID: orgID + 1}}
	for _, tc := range []struct {
		name       string
		key        CacheKey
		value      any
		propertyID int32
		want       bool
	}{
		{name: "first wizard before property creation", want: true},
		{name: "empty property count", key: userPropertiesCountCacheKey(userID), value: new(int64), want: true},
		{name: "previous org property", key: orgPropertiesCacheKey(orgID, OrgPropertiesSortNameDescending), value: []*dbgen.Property{{ID: propertyID}}},
		{name: "org form", key: OrgFormsCacheKey(orgID, orgFormsCacheKeyStr), value: []*dbgen.Form{{ID: 1}}},
		{name: "user property count", key: userPropertiesCountCacheKey(userID), value: new(int64(1))},
		{name: "user form count", key: userFormsCountCacheKey(userID), value: new(int64(1))},
		{name: "user key", key: UserAPIKeysCacheKey(userID), value: []*dbgen.APIKey{{ID: 1}}},
		{name: "no cached orgs", key: UserOrgsCacheKey(userID)},
		{name: "multiple orgs", key: UserOrgsCacheKey(userID), value: []*dbgen.GetUserOrganizationsRow{org, otherOrg}},
		{name: "wrong org", key: UserOrgsCacheKey(userID), value: []*dbgen.GetUserOrganizationsRow{otherOrg}},
		{name: "current wizard property", key: orgPropertiesCacheKey(orgID, OrgPropertiesSortDateAscending), value: []*dbgen.Property{{ID: propertyID}}, propertyID: propertyID, want: true},
		{name: "current wizard property count", key: userPropertiesCountCacheKey(userID), value: new(int64(1)), propertyID: propertyID, want: true},
		{name: "additional property count", key: userPropertiesCountCacheKey(userID), value: new(int64(2)), propertyID: propertyID},
		{name: "other property", key: orgPropertiesCacheKey(orgID, OrgPropertiesSortDateAscending), value: []*dbgen.Property{{ID: propertyID + 1}}, propertyID: propertyID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cache := NewStaticCache[CacheKey, any](16, &CacheMissingValue{})
			if tc.key != UserOrgsCacheKey(userID) {
				if err := cache.Set(ctx, UserOrgsCacheKey(userID), []*dbgen.GetUserOrganizationsRow{org}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.value != nil {
				if err := cache.Set(ctx, tc.key, tc.value); err != nil {
					t.Fatal(err)
				}
			}

			// No database is needed even when some cache entries are absent.
			impl := &BusinessStoreImpl{cache: cache}
			if got := impl.GetCachedOnboardingAPIKeyEligibility(ctx, userID, orgID, tc.propertyID); got != tc.want {
				t.Errorf("eligibility = %t, want %t", got, tc.want)
			}
		})
	}
}
