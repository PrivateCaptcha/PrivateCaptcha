package db

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"

	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const testEmail = "foo@bar.com"
const testDomain = "example.com"

var testAPIKeyUUID = pgtype.UUID{Bytes: [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}, Valid: true}
var testAPIKeySecret = UUIDToSecret(testAPIKeyUUID)
var testCacheKeyStr = "test/valid-key"

type createPropertyQuerierStub struct {
	*QuerierStub
	property *dbgen.Property
}

type createFormQuerierStub struct {
	*QuerierStub
	property       *dbgen.Property
	form           *dbgen.Form
	createdFormArg *dbgen.CreateFormParams
	calls          []string
}

type retrieveUserFormsQuerierStub struct {
	*QuerierStub
	forms          []*dbgen.Form
	count          int64
	getOrgFormsArg *dbgen.GetOrgFormsParams
	formsCalls     int
	countCalls     int
}

type retrieveSortedOrgPropertiesQuerierStub struct {
	*QuerierStub
	properties map[OrgPropertiesSort][]*dbgen.Property
	calls      map[OrgPropertiesSort]int
}

type retrieveOrgSearchQuerierStub struct {
	*QuerierStub
	results []*dbgen.SearchOrgRow
	params  *dbgen.SearchOrgParams
}

type deactivateFormsQuerierStub struct {
	*QuerierStub
	forms []*dbgen.Form
	ids   []int32
}

type transferOrganizationQuerierStub struct {
	*QuerierStub
	members    []*dbgen.GetOrganizationUsersRow
	properties []*dbgen.Property
}

func (s *transferOrganizationQuerierStub) GetOrganizationUsers(context.Context, int32) ([]*dbgen.GetOrganizationUsersRow, error) {
	return s.members, nil
}

func (s *transferOrganizationQuerierStub) GetOrgPropertiesByDateAscending(context.Context, *dbgen.GetOrgPropertiesByDateAscendingParams) ([]*dbgen.Property, error) {
	return s.properties, nil
}

func (s *createPropertyQuerierStub) CreateProperty(ctx context.Context, arg *dbgen.CreatePropertyParams) (*dbgen.Property, error) {
	return s.property, s.Error
}

func (s *createFormQuerierStub) CreateProperty(ctx context.Context, arg *dbgen.CreatePropertyParams) (*dbgen.Property, error) {
	s.calls = append(s.calls, "CreateProperty")
	return s.property, s.Error
}

func (s *createFormQuerierStub) CreateForm(ctx context.Context, arg *dbgen.CreateFormParams) (*dbgen.Form, error) {
	s.calls = append(s.calls, "CreateForm")
	s.createdFormArg = arg
	return s.form, s.Error
}

type partialFailureFormStub struct {
	*QuerierStub
	property       *dbgen.Property
	createdFormArg *dbgen.CreateFormParams
	calls          []string
	formErr        error
}

func (s *partialFailureFormStub) CreateProperty(ctx context.Context, arg *dbgen.CreatePropertyParams) (*dbgen.Property, error) {
	s.calls = append(s.calls, "CreateProperty")
	return s.property, nil
}

func (s *partialFailureFormStub) CreateForm(ctx context.Context, arg *dbgen.CreateFormParams) (*dbgen.Form, error) {
	s.calls = append(s.calls, "CreateForm")
	s.createdFormArg = arg
	return nil, s.formErr
}

func (s *retrieveUserFormsQuerierStub) GetOrgForms(ctx context.Context, arg *dbgen.GetOrgFormsParams) ([]*dbgen.Form, error) {
	s.getOrgFormsArg = arg
	s.formsCalls++
	return s.forms, s.Error
}

func (s *retrieveUserFormsQuerierStub) GetUserFormsCount(ctx context.Context, orgID pgtype.Int4) (int64, error) {
	s.countCalls++
	return s.count, s.Error
}

func (s *retrieveSortedOrgPropertiesQuerierStub) GetOrgPropertiesByDateAscending(ctx context.Context, arg *dbgen.GetOrgPropertiesByDateAscendingParams) ([]*dbgen.Property, error) {
	s.calls[OrgPropertiesSortDateAscending]++
	return s.properties[OrgPropertiesSortDateAscending], s.Error
}

func (s *retrieveSortedOrgPropertiesQuerierStub) GetOrgPropertiesByDateDescending(ctx context.Context, arg *dbgen.GetOrgPropertiesByDateDescendingParams) ([]*dbgen.Property, error) {
	s.calls[OrgPropertiesSortDateDescending]++
	return s.properties[OrgPropertiesSortDateDescending], s.Error
}

func (s *retrieveSortedOrgPropertiesQuerierStub) GetOrgPropertiesByNameAscending(ctx context.Context, arg *dbgen.GetOrgPropertiesByNameAscendingParams) ([]*dbgen.Property, error) {
	s.calls[OrgPropertiesSortNameAscending]++
	return s.properties[OrgPropertiesSortNameAscending], s.Error
}

func (s *retrieveSortedOrgPropertiesQuerierStub) GetOrgPropertiesByNameDescending(ctx context.Context, arg *dbgen.GetOrgPropertiesByNameDescendingParams) ([]*dbgen.Property, error) {
	s.calls[OrgPropertiesSortNameDescending]++
	return s.properties[OrgPropertiesSortNameDescending], s.Error
}

func (s *retrieveOrgSearchQuerierStub) SearchOrg(ctx context.Context, arg *dbgen.SearchOrgParams) ([]*dbgen.SearchOrgRow, error) {
	s.params = arg
	return s.results, s.Error
}

func (s *deactivateFormsQuerierStub) DeactivateForms(ctx context.Context, ids []int32) ([]*dbgen.Form, error) {
	s.ids = ids
	return s.forms, s.Error
}

func setupTestStore(t *testing.T, expectedErr error) *BusinessStoreImpl {
	stub := &QuerierStub{Error: expectedErr}
	cache := NewStaticCache[CacheKey, any](1000, &CacheMissingValue{})
	return &BusinessStoreImpl{
		querier: stub,
		cache:   cache,
	}
}

func TestParseOrgPropertiesSort(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  OrgPropertiesSort
	}{
		{name: "DateAscending", value: "date_asc", want: OrgPropertiesSortDateAscending},
		{name: "DateDescending", value: "date_desc", want: OrgPropertiesSortDateDescending},
		{name: "NameAscending", value: "name_asc", want: OrgPropertiesSortNameAscending},
		{name: "NameDescending", value: "name_desc", want: OrgPropertiesSortNameDescending},
		{name: "MissingDefaultsToDateAscending", want: OrgPropertiesSortDateAscending},
		{name: "InvalidDefaultsToDateAscending", value: "unexpected", want: OrgPropertiesSortDateAscending},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if actual := ParseOrgPropertiesSort(tt.value); actual != tt.want {
				t.Errorf("ParseOrgPropertiesSort(%q) = %q, want %q", tt.value, actual, tt.want)
			}
		})
	}
}

func TestBusinessStoreImplValidateFormName(t *testing.T) {
	store := setupTestStore(t, nil)
	tests := []struct {
		name     string
		formName string
		org      *dbgen.Organization
		want     common.StatusCode
	}{
		{name: "Empty", want: common.StatusFormNameEmptyError},
		{name: "TooLong", formName: strings.Repeat("a", 256), want: common.StatusFormNameTooLongError},
		{name: "InvalidSymbols", formName: "invalid/form", want: common.StatusFormNameInvalidSymbolsError},
		{name: "Duplicate", formName: "duplicate", org: &dbgen.Organization{ID: 1}, want: common.StatusFormNameDuplicateError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := store.ValidateFormName(t.Context(), tt.formName, tt.org); got != tt.want {
				t.Errorf("ValidateFormName() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestBusinessStoreImplRetrieveOrgProperties(t *testing.T) {
	ctx := context.Background()
	org := &dbgen.Organization{ID: 1}
	sorts := []OrgPropertiesSort{
		OrgPropertiesSortDateAscending,
		OrgPropertiesSortDateDescending,
		OrgPropertiesSortNameAscending,
		OrgPropertiesSortNameDescending,
	}
	querier := &retrieveSortedOrgPropertiesQuerierStub{
		QuerierStub: &QuerierStub{},
		properties: map[OrgPropertiesSort][]*dbgen.Property{
			OrgPropertiesSortDateAscending:  {{ID: 1}, {ID: 10}},
			OrgPropertiesSortDateDescending: {{ID: 2}, {ID: 20}},
			OrgPropertiesSortNameAscending:  {{ID: 3}, {ID: 30}},
			OrgPropertiesSortNameDescending: {{ID: 4}, {ID: 40}},
		},
		calls: make(map[OrgPropertiesSort]int),
	}
	store := &BusinessStoreImpl{
		querier: querier,
		cache:   NewStaticCache[CacheKey, any](1000, &CacheMissingValue{}),
	}

	for i, sort := range sorts {
		properties, hasMore, err := store.RetrieveOrgProperties(ctx, org, sort, 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(properties) != 1 || properties[0].ID != int32(i+1) {
			t.Fatalf("unexpected %s properties: %#v", sort, properties)
		}
		if !hasMore {
			t.Fatalf("expected more %s properties", sort)
		}
	}

	cached, err := store.GetCachedOrgProperties(ctx, org.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cached) != 2 || cached[0].ID != 1 {
		t.Fatalf("unexpected default cached properties: %#v", cached)
	}

	if _, _, err := store.RetrieveOrgProperties(ctx, org, OrgPropertiesSortNameAscending, 0, 1); err != nil {
		t.Fatal(err)
	}
	if actual := querier.calls[OrgPropertiesSortNameAscending]; actual != 1 {
		t.Fatalf("expected first name-ascending page to be cached, got %d queries", actual)
	}

	if _, _, err := store.RetrieveOrgProperties(ctx, org, OrgPropertiesSortNameAscending, 1, 1); err != nil {
		t.Fatal(err)
	}
	if actual := querier.calls[OrgPropertiesSortNameAscending]; actual != 2 {
		t.Fatalf("expected later name-ascending page to bypass cache, got %d queries", actual)
	}

	store.invalidateOrgPropertiesCache(ctx, org.ID, nil /*all properties*/)

	for _, sort := range sorts {
		if _, _, err := store.RetrieveOrgProperties(ctx, org, sort, 0, 1); err != nil {
			t.Fatal(err)
		}
	}

	for _, sort := range sorts {
		want := 2
		if sort == OrgPropertiesSortNameAscending {
			want = 3
		}
		if actual := querier.calls[sort]; actual != want {
			t.Errorf("expected invalidated %s cache to query %d times, got %d", sort, want, actual)
		}
	}

	t.Run("RejectsOffsetExceedingInt32", func(t *testing.T) {
		_, _, err := store.RetrieveOrgProperties(ctx, org, OrgPropertiesSortDateAscending, int(math.MaxInt32)+1, 1)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveOrgSearch(t *testing.T) {
	querier := &retrieveOrgSearchQuerierStub{
		QuerierStub: &QuerierStub{},
		results: []*dbgen.SearchOrgRow{
			{ID: 1}, {ID: 2}, {ID: 3},
		},
	}
	store := &BusinessStoreImpl{querier: querier}

	results, hasMore, err := store.RetrieveOrgSearch(context.Background(), &dbgen.Organization{ID: 7}, "search", 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || !hasMore {
		t.Fatalf("expected two results with more available, got %d and %t", len(results), hasMore)
	}
	if querier.params == nil || querier.params.OrgID != 7 || querier.params.ResultOffset != 2 || querier.params.ResultLimit != 3 {
		t.Fatalf("unexpected search params: %#v", querier.params)
	}

	for _, tt := range []struct {
		name   string
		org    *dbgen.Organization
		offset int
		limit  int
	}{
		{name: "NilOrg", offset: 0, limit: 1},
		{name: "NegativeOffset", org: &dbgen.Organization{ID: 1}, offset: -1, limit: 1},
		{name: "LargeOffset", org: &dbgen.Organization{ID: 1}, offset: int(math.MaxInt32) + 1, limit: 1},
		{name: "ZeroLimit", org: &dbgen.Organization{ID: 1}, offset: 0, limit: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := store.RetrieveOrgSearch(context.Background(), tt.org, "search", tt.offset, tt.limit)
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("expected ErrInvalidInput, got %v", err)
			}
		})
	}

	t.Run("NoRowsReturnsEmptyResult", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		results, hasMore, err := store.RetrieveOrgSearch(context.Background(), &dbgen.Organization{ID: 1}, "search", 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(results) != 0 || hasMore {
			t.Fatalf("expected empty result without more, got %#v and %t", results, hasMore)
		}
	})
}

func TestBusinessStoreImplRetrieveFromCache(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveFromCache(context.Background(), testCacheKeyStr)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveFromCache(context.Background(), testCacheKeyStr)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("DefaultsRequestsPerMinuteWhenMissing", func(t *testing.T) {
		property := &dbgen.Property{
			ID:         123,
			Name:       "form property",
			CreatorID:  Int(12),
			OrgID:      Int(1),
			OrgOwnerID: Int(99),
		}
		form := &dbgen.Form{
			ID:                456,
			ExternalID:        TestPropertyUUID,
			URL:               "https://example.com/submit",
			PropertyID:        property.ID,
			Enabled:           true,
			RequestsPerMinute: 60,
			Method:            dbgen.FormMethodPost,
		}
		querier := &createFormQuerierStub{
			QuerierStub: &QuerierStub{},
			property:    property,
			form:        form,
		}
		store := &BusinessStoreImpl{
			querier: querier,
			cache:   NewStaticCache[CacheKey, any](1000, &CacheMissingValue{}),
		}

		createdForm, _, _, err := store.CreateNewForm(context.Background(), &dbgen.CreatePropertyParams{
			CreatorID: Int(12),
			Domain:    "example.com",
		}, &dbgen.CreateFormParams{
			Name:   t.Name(),
			URL:    "https://example.com/submit",
			Fields: []byte(`{"email":"text"}`),
		}, &dbgen.Organization{ID: 1, UserID: Int(99)})
		if err != nil {
			t.Fatalf("expected form creation to succeed, got %v", err)
		}
		if querier.createdFormArg == nil {
			t.Fatal("expected form create args to be captured")
		}
		if querier.createdFormArg.RequestsPerMinute != 10 {
			t.Fatalf("expected default requests per minute 10, got %d", querier.createdFormArg.RequestsPerMinute)
		}
		if createdForm.RedirectCount != 0 {
			t.Fatalf("expected redirect count to default to 0, got %d", createdForm.RedirectCount)
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.RetrieveFromCache(context.Background(), "")
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplStoreInCache(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.StoreInCache(context.Background(), testCacheKeyStr, []byte("val"), time.Minute)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.StoreInCache(context.Background(), testCacheKeyStr, []byte("val"), time.Minute)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		err := store.StoreInCache(context.Background(), "", nil, 0)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplDeleteExpiredCache(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.DeleteExpiredCache(context.Background())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.DeleteExpiredCache(context.Background())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplCreateNewSubscription(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.CreateNewSubscription(context.Background(), &dbgen.CreateSubscriptionParams{})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.CreateNewSubscription(context.Background(), &dbgen.CreateSubscriptionParams{})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplCreateNewOrganization(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.CreateNewOrganization(context.Background(), "", 0)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.CreateNewOrganization(context.Background(), "", 0)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplSoftDeleteUser(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.SoftDeleteUser(context.Background(), &dbgen.User{})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.SoftDeleteUser(context.Background(), &dbgen.User{})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestCanonicalPropertyDomain(t *testing.T) {
	for _, tc := range []struct {
		domain string
		ascii  string
	}{
		{domain: "", ascii: ""},
		{domain: "Example.com", ascii: "example.com"},
		{domain: "Example.com.", ascii: "example.com"},
		{domain: "Example.com\u3002", ascii: "example.com"},
		{domain: "\u0130.example", ascii: "xn--i-9bb.example"},
		{domain: "i\u0307.example", ascii: "xn--i-9bb.example"},
		{domain: "g\u00f6\u00f6gle.com", ascii: "xn--ggle-5qaa.com"},
		{domain: "xn--ggle-5qaa.com", ascii: "xn--ggle-5qaa.com"},
		{domain: "bu\u0308cher.example", ascii: "xn--bcher-kva.example"},
	} {
		if got, ok := CanonicalPropertyDomain(t.Context(), tc.domain); !ok || got != tc.ascii {
			t.Errorf("CanonicalPropertyDomain(%q) = %q, want %q", tc.domain, got, tc.ascii)
		}
	}
	if propertyDomainOverride(t.Context(), "invalid\xff.com").Valid {
		t.Error("invalid IDNA must remain unchecked")
	}
}

func TestServiceDomains(t *testing.T) {
	store := NewBusinessEx(nil, nil)
	store.ConfigureServiceDomains(t.Context(), "API.Example.co.uk.", "portal.team.github.io", "cdn.b\u00fccher.example")
	for _, domain := range []string{"example.co.uk", "api.example.co.uk", "a.b.example.co.uk", "team.github.io", "xn--bcher-kva.example"} {
		if !store.Impl().isServiceDomain(domain) {
			t.Errorf("expected %q to be reserved", domain)
		}
	}
	for _, domain := range []string{"", "co.uk", "otherexample.co.uk", "example.co.uk.other", "github.io", "other.github.io"} {
		if store.Impl().isServiceDomain(domain) {
			t.Errorf("unexpected reservation for %q", domain)
		}
	}
	store.ConfigureServiceDomains(t.Context(), "example.com", "example.com", "example.com")
	if got := store.Impl().serviceDomains; !slices.Equal(got, []string{"example.com"}) {
		t.Errorf("unexpected service domains: %v", got)
	}
}

func TestPropertyParentDomains(t *testing.T) {
	for _, tc := range []struct {
		domain string
		want   []string
	}{
		{domain: ""},
		{domain: "example.com"},
		{domain: "tenant.github.io"},
		{domain: "a.b.example.co.uk", want: []string{"b.example.co.uk", "example.co.uk"}},
		{domain: "app.tenant.github.io", want: []string{"tenant.github.io"}},
	} {
		if got := propertyParentDomains(tc.domain); !slices.Equal(got, tc.want) {
			t.Errorf("propertyParentDomains(%q) = %v, want %v", tc.domain, got, tc.want)
		}
	}
}

func TestBusinessStoreImplRetrievePropertyBySitekey(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrievePropertyBySitekey(context.Background(), TestPropertySitekey)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrievePropertyBySitekey(context.Background(), TestPropertySitekey)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrievePropertiesBySitekey(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrievePropertiesBySitekey(context.Background(), map[string]uint{TestPropertySitekey: 1}, 1)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrievePropertiesBySitekey(context.Background(), map[string]uint{TestPropertySitekey: 1}, 1)
		if !errors.Is(err, expectedErr) {
			t.Errorf("expected expectedErr, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrievePropertiesByID(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrievePropertiesByID(context.Background(), map[int32]uint{1: 1})
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrievePropertiesByID(context.Background(), map[int32]uint{1: 1})
		if !errors.Is(err, expectedErr) {
			t.Errorf("expected expectedErr, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveFormsByExternalID(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveFormsByExternalID(context.Background(), map[string]uint{TestPropertySitekey: 1}, 1)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveFormsByExternalID(context.Background(), map[string]uint{TestPropertySitekey: 1}, 1)
		if !errors.Is(err, expectedErr) {
			t.Errorf("expected expectedErr, got %v", err)
		}
	})
}

func TestBusinessStoreImplGetCachedAPIKey(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.GetCachedAPIKey(context.Background(), testAPIKeySecret)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.GetCachedAPIKey(context.Background(), testAPIKeySecret)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplFindUserAPIKeyByName(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.FindUserAPIKeyByName(context.Background(), &dbgen.User{ID: 1}, "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.FindUserAPIKeyByName(context.Background(), &dbgen.User{ID: 1}, "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.FindUserAPIKeyByName(context.Background(), &dbgen.User{}, "")
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveAPIKey(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveAPIKey(context.Background(), testAPIKeySecret)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveAPIKey(context.Background(), testAPIKeySecret)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplFindUserByEmail(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.FindUserByEmail(context.Background(), testEmail)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.FindUserByEmail(context.Background(), testEmail)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.FindUserByEmail(context.Background(), "")
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveUserOrganizations(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveUserOrganizations(context.Background(), 1)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveUserOrganizations(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplGetCachedOrgProperties(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.GetCachedOrgProperties(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.GetCachedOrgProperties(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveSubscription(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveSubscription(context.Background(), 1, false /*skip cache*/)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveSubscription(context.Background(), 1, false /*skip cache*/)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplFindOrgProperty(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.FindOrgProperty(context.Background(), "valid", &dbgen.Organization{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.FindOrgProperty(context.Background(), "valid", &dbgen.Organization{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.FindOrgProperty(context.Background(), "", &dbgen.Organization{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplFindOrgForm(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.FindOrgForm(context.Background(), "valid", &dbgen.Organization{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.FindOrgForm(context.Background(), "valid", &dbgen.Organization{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.FindOrgForm(context.Background(), "", &dbgen.Organization{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplFindOrg(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.FindOrg(context.Background(), "valid", &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.FindOrg(context.Background(), "valid", &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.FindOrg(context.Background(), "", &dbgen.User{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplValidatePropertyDomain(t *testing.T) {
	store := setupTestStore(t, pgx.ErrNoRows)
	for _, tc := range []struct {
		domain string
		trial  bool
		want   common.StatusCode
	}{
		{domain: strings.Repeat("a.", 128) + "example.com", trial: true, want: common.StatusPropertyDomainNameInvalidError},
		{domain: "invalid\xff.com", trial: true, want: common.StatusPropertyDomainNameInvalidError},
		{domain: ".example.com", trial: true, want: common.StatusPropertyDomainNameInvalidError},
		{domain: "a..example.com", trial: true, want: common.StatusPropertyDomainNameInvalidError},
		{domain: "a.\u00ad.example.com", trial: true, want: common.StatusPropertyDomainNameInvalidError},
		{domain: "example.com..", trial: false, want: common.StatusPropertyDomainNameInvalidError},
		{domain: "example.com\u3002.", trial: false, want: common.StatusPropertyDomainNameInvalidError},
		{domain: "example.com.", trial: false, want: common.StatusOK},
		{domain: "example.com", trial: true, want: common.StatusFailure},
		{domain: "example.com", trial: false, want: common.StatusOK},
		{domain: "", trial: true, want: common.StatusOK},
	} {
		if got := store.ValidatePropertyDomain(t.Context(), tc.domain, 1, 2, tc.trial); got != tc.want {
			t.Errorf("ValidatePropertyDomain(%q, trial=%t) = %v, want %v", tc.domain, tc.trial, got, tc.want)
		}
	}
}

func TestBusinessStoreImplCreateNewProperty(t *testing.T) {
	t.Run("AllowsEmptyDomain", func(t *testing.T) {
		querier := &createPropertyQuerierStub{
			QuerierStub: &QuerierStub{},
			property: &dbgen.Property{
				ID:              1,
				Name:            "valid",
				Domain:          "",
				CreatorID:       Int(12),
				OrgID:           Int(1),
				OrgOwnerID:      Int(99),
				AllowSubdomains: true,
				AllowLocalhost:  true,
			},
		}
		store := &BusinessStoreImpl{
			querier: querier,
			cache:   NewStaticCache[CacheKey, any](1000, &CacheMissingValue{}),
		}

		property, _, err := store.CreateNewProperty(context.Background(), &dbgen.CreatePropertyParams{
			Name:            "valid",
			CreatorID:       Int(12),
			Domain:          "",
			AllowSubdomains: true,
			AllowLocalhost:  true,
		}, &dbgen.Organization{ID: 1, UserID: Int(99)})
		if err != nil {
			t.Fatalf("expected empty domain to be allowed, got %v", err)
		}
		if property == nil {
			t.Fatal("expected property to be returned")
		}
		if property.Domain != "" {
			t.Fatalf("expected empty domain, got %q", property.Domain)
		}
	})

	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.CreateNewProperty(context.Background(), &dbgen.CreatePropertyParams{Name: "valid", Domain: testDomain}, &dbgen.Organization{ID: 1})
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("expected ErrNoRows, got %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.CreateNewProperty(context.Background(), &dbgen.CreatePropertyParams{Name: "valid", Domain: testDomain}, &dbgen.Organization{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, err := store.CreateNewProperty(context.Background(), &dbgen.CreatePropertyParams{}, &dbgen.Organization{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplCreateNewForm(t *testing.T) {
	t.Run("CreatesPropertyBeforeForm", func(t *testing.T) {
		propertyParams := &dbgen.CreatePropertyParams{
			CreatorID: Int(12),
			Domain:    "example.com",
		}
		formParams := &dbgen.CreateFormParams{
			Name:              t.Name(),
			URL:               "https://example.com/submit",
			Fields:            []byte(`{"email":"text"}`),
			RequestsPerMinute: 60,
			RetryRequestCount: 2,
			Method:            dbgen.FormMethodPost,
		}
		property := &dbgen.Property{
			ID:         123,
			Name:       "form property",
			CreatorID:  Int(12),
			OrgID:      Int(1),
			OrgOwnerID: Int(99),
		}
		form := &dbgen.Form{
			ID:         456,
			ExternalID: TestPropertyUUID,
			URL:        "https://example.com/submit",
			PropertyID: property.ID,
			Enabled:    true,
			Method:     dbgen.FormMethodPost,
		}
		querier := &createFormQuerierStub{
			QuerierStub: &QuerierStub{},
			property:    property,
			form:        form,
		}
		store := &BusinessStoreImpl{
			querier: querier,
			cache:   NewStaticCache[CacheKey, any](1000, &CacheMissingValue{}),
		}

		createdForm, createdProperty, auditEvents, err := store.CreateNewForm(context.Background(), propertyParams, formParams, &dbgen.Organization{ID: 1, UserID: Int(99)})
		if err != nil {
			t.Fatalf("expected form creation to succeed, got %v", err)
		}
		if propertyParams.Name != formParams.Name+formPropertyNameSuffix {
			t.Fatalf("expected generated property name %q, got %q", formParams.Name+formPropertyNameSuffix, propertyParams.Name)
		}
		if createdProperty != property {
			t.Fatalf("expected created property to be returned")
		}
		if createdForm != form {
			t.Fatalf("expected created form to be returned")
		}
		if len(auditEvents) != 2 {
			t.Fatalf("expected property and form audit events, got %d", len(auditEvents))
		}
		if auditEvents[0].TableName != TableNameProperties || auditEvents[1].TableName != TableNameForms {
			t.Fatalf("expected property and form audit events, got %s and %s", auditEvents[0].TableName, auditEvents[1].TableName)
		}
		if len(querier.calls) != 2 || querier.calls[0] != "CreateProperty" || querier.calls[1] != "CreateForm" {
			t.Fatalf("expected property to be created before form, got %v", querier.calls)
		}
		if querier.createdFormArg == nil || querier.createdFormArg.PropertyID != property.ID {
			t.Fatalf("expected created form property ID to be %d, got %#v", property.ID, querier.createdFormArg)
		}
		if createdForm.RedirectCount != 0 {
			t.Fatalf("expected created form redirect count 0, got %d", createdForm.RedirectCount)
		}
		cachedForm, needsRefresh, err := store.GetCachedFormByExternalID(context.Background(), UUIDToString(form.ExternalID))
		if err != nil {
			t.Fatalf("expected cached form, got %v", err)
		}
		if needsRefresh {
			t.Fatalf("expected cached form not to need refresh")
		}
		if cachedForm != form {
			t.Fatalf("expected cached form to match created form")
		}
		if cachedForm.RedirectCount != 0 {
			t.Fatalf("expected cached form redirect count 0, got %d", cachedForm.RedirectCount)
		}
	})

	t.Run("SkipsPropertyNameSuffixWhenItWouldOverflow", func(t *testing.T) {
		formName := strings.Repeat("a", maxPropertyNameLength)
		property := &dbgen.Property{
			ID:         123,
			Name:       formName,
			CreatorID:  Int(12),
			OrgID:      Int(1),
			OrgOwnerID: Int(99),
		}
		querier := &createFormQuerierStub{
			QuerierStub: &QuerierStub{},
			property:    property,
			form: &dbgen.Form{
				ID:         456,
				ExternalID: TestPropertyUUID,
				URL:        "https://example.com/submit",
				PropertyID: property.ID,
				Enabled:    true,
				Method:     dbgen.FormMethodPost,
			},
		}
		store := &BusinessStoreImpl{
			querier: querier,
			cache:   NewStaticCache[CacheKey, any](1000, &CacheMissingValue{}),
		}
		propertyParams := &dbgen.CreatePropertyParams{
			CreatorID: Int(12),
			Domain:    "example.com",
		}
		formParams := &dbgen.CreateFormParams{
			Name:   formName,
			URL:    "https://example.com/submit",
			Fields: []byte(`{"email":"text"}`),
		}

		createdForm, _, _, err := store.CreateNewForm(context.Background(), propertyParams, formParams, &dbgen.Organization{ID: 1, UserID: Int(99)})
		if err != nil {
			t.Fatalf("expected form creation to succeed, got %v", err)
		}
		if propertyParams.Name != formName {
			t.Fatalf("expected generated property name %q, got %q", formName, propertyParams.Name)
		}
		if createdForm.RedirectCount != 0 {
			t.Fatalf("expected created form redirect count 0, got %d", createdForm.RedirectCount)
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, _, err := store.CreateNewForm(context.Background(), &dbgen.CreatePropertyParams{Name: "valid"}, &dbgen.CreateFormParams{}, &dbgen.Organization{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})

	t.Run("OrphanOnPartialFailureWithoutTxCache", func(t *testing.T) {
		property := &dbgen.Property{
			ID:         123,
			Name:       "contact (form)",
			ExternalID: TestPropertyUUID,
			CreatorID:  Int(12),
			OrgID:      Int(1),
			OrgOwnerID: Int(99),
		}
		formErr := errors.New("simulated transient CreateForm failure")
		querier := &partialFailureFormStub{
			QuerierStub: &QuerierStub{},
			property:    property,
			formErr:     formErr,
		}
		store := &BusinessStoreImpl{
			querier: querier,
			cache:   NewStaticCache[CacheKey, any](1000, &CacheMissingValue{}),
		}
		propertyParams := &dbgen.CreatePropertyParams{CreatorID: Int(12), Domain: "example.com"}
		formParams := &dbgen.CreateFormParams{
			Name:              "contact",
			URL:               "https://example.com/submit",
			Fields:            []byte(`{}`),
			RequestsPerMinute: 10,
			Method:            dbgen.FormMethodPost,
		}

		form, returnedProperty, _, err := store.CreateNewForm(context.Background(), propertyParams, formParams,
			&dbgen.Organization{ID: 1, UserID: Int(99)})
		if !errors.Is(err, formErr) {
			t.Fatalf("expected error %v, got %v", formErr, err)
		}
		if form != nil || returnedProperty != nil {
			t.Fatalf("expected nil form and property on failure, got form=%v property=%v", form, returnedProperty)
		}
		if len(querier.calls) != 2 || querier.calls[0] != "CreateProperty" || querier.calls[1] != "CreateForm" {
			t.Fatalf("expected CreateProperty then CreateForm, got %v", querier.calls)
		}
		cached, _ := store.GetCachedPropertyByID(context.Background(), property.ID)
		if cached == nil || cached.ID != property.ID {
			t.Fatalf("expected orphan property cached by ID %d, got %v", property.ID, cached)
		}
		sitekey := UUIDToSiteKey(property.ExternalID)
		cachedBySitekey, _ := FetchCachedOne[dbgen.Property](context.Background(), store.cache,
			PropertyBySitekeyCacheKey(sitekey))
		if cachedBySitekey == nil || cachedBySitekey.ID != property.ID {
			t.Fatalf("expected orphan property cached by sitekey, got %v", cachedBySitekey)
		}
		if _, derr := FetchCachedArray[dbgen.Property](context.Background(), store.cache,
			orgPropertiesCacheKey(1, OrgPropertiesSortDateAscending)); derr == nil {
			t.Fatalf("expected org properties cache to be invalidated after partial failure")
		}
	})

	t.Run("PartialFailureTxCacheDoesNotCommitOrphan", func(t *testing.T) {
		property := &dbgen.Property{
			ID:         456,
			Name:       "contact (form)",
			ExternalID: TestPropertyUUID,
			CreatorID:  Int(12),
			OrgID:      Int(1),
			OrgOwnerID: Int(99),
		}
		formErr := errors.New("simulated transient CreateForm failure")
		querier := &partialFailureFormStub{
			QuerierStub: &QuerierStub{},
			property:    property,
			formErr:     formErr,
		}
		shared := NewStaticCache[CacheKey, any](1000, &CacheMissingValue{})
		tmpCache := NewTxCache(shared)
		store := &BusinessStoreImpl{querier: querier, cache: tmpCache}
		propertyParams := &dbgen.CreatePropertyParams{CreatorID: Int(12), Domain: "example.com"}
		formParams := &dbgen.CreateFormParams{
			Name:              "contact",
			URL:               "https://example.com/submit",
			Fields:            []byte(`{}`),
			RequestsPerMinute: 10,
			Method:            dbgen.FormMethodPost,
		}

		if _, _, _, err := store.CreateNewForm(context.Background(), propertyParams, formParams,
			&dbgen.Organization{ID: 1, UserID: Int(99)}); !errors.Is(err, formErr) {
			t.Fatalf("expected error %v, got %v", formErr, err)
		}
		if cached, _ := FetchCachedOne[dbgen.Property](context.Background(), shared,
			PropertyByIDCacheKey(property.ID)); cached != nil {
			t.Fatalf("expected shared cache untouched by ID before Commit, got %v", cached)
		}
		sitekey := UUIDToSiteKey(property.ExternalID)
		if cached, _ := FetchCachedOne[dbgen.Property](context.Background(), shared,
			PropertyBySitekeyCacheKey(sitekey)); cached != nil {
			t.Fatalf("expected shared cache untouched by sitekey before Commit, got %v", cached)
		}
		tmpCache.Commit(context.Background())
		if cached, _ := FetchCachedOne[dbgen.Property](context.Background(), shared,
			PropertyByIDCacheKey(property.ID)); cached == nil || cached.ID != property.ID {
			t.Fatalf("expected orphan to surface in shared cache after Commit, got %v", cached)
		}
	})
}

func TestCreateFormFromUpdatePreservesRedirectCount(t *testing.T) {
	updated := createFormFromUpdate(&dbgen.UpdateFormRow{
		ID:                123,
		Name:              "contact",
		ExternalID:        TestPropertyUUID,
		OrgID:             Int(10),
		CreatorID:         Int(11),
		OrgOwnerID:        Int(12),
		URL:               "https://example.com/submit",
		PropertyID:        13,
		Fields:            []byte(`{}`),
		RequestsPerMinute: 10,
		RetryRequestCount: 0,
		Method:            dbgen.FormMethodPost,
		RedirectCount:     3,
		Enabled:           true,
		Active:            true,
	})

	if updated == nil {
		t.Fatal("expected form")
	}
	if updated.RedirectCount != 3 {
		t.Fatalf("expected redirect count to be preserved, got %d", updated.RedirectCount)
	}
}

func TestCreatePropertyFromUpdatePreservesChallenge(t *testing.T) {
	updated := createPropertyFromUpdate(&dbgen.UpdatePropertyRow{
		Challenge: dbgen.ChallengeTypeArgon2ID,
	})

	if updated.Challenge != dbgen.ChallengeTypeArgon2ID {
		t.Fatalf("challenge = %q, want %q", updated.Challenge, dbgen.ChallengeTypeArgon2ID)
	}
}

func TestBusinessStoreImplUpdateProperty(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.UpdateProperty(context.Background(), &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1}, &dbgen.UpdatePropertyParams{Name: "valid"})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.UpdateProperty(context.Background(), &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1}, &dbgen.UpdatePropertyParams{Name: "valid"})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, err := store.UpdateProperty(context.Background(), nil, nil, nil)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplUpdateForm(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.UpdateForm(context.Background(), &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1}, &dbgen.UpdateFormParams{Name: "valid"})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.UpdateForm(context.Background(), &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1}, &dbgen.UpdateFormParams{Name: "valid"})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, err := store.UpdateForm(context.Background(), nil, nil, nil)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplSoftDeleteProperty(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.SoftDeleteProperty(context.Background(), &dbgen.Property{ID: 1}, &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.SoftDeleteProperty(context.Background(), &dbgen.Property{ID: 1}, &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplSoftDeleteProperties(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.SoftDeleteProperties(context.Background(), []int32{1}, &dbgen.User{ID: 1}, &dbgen.Organization{ID: 1})
		if !errors.Is(err, ErrPermissions) {
			t.Errorf("expected ErrPermissions, got %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.SoftDeleteProperties(context.Background(), []int32{1}, &dbgen.User{ID: 1}, &dbgen.Organization{ID: 1})
		if !errors.Is(err, expectedErr) {
			t.Errorf("expected expectedErr, got %v", err)
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, err := store.SoftDeleteProperties(context.Background(), []int32{1}, nil, &dbgen.Organization{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveOrgPropertiesByDateAscending(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.RetrieveOrgPropertiesByDateAscending(context.Background(), &dbgen.Organization{ID: 1}, 1, 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.RetrieveOrgPropertiesByDateAscending(context.Background(), &dbgen.Organization{ID: 1}, 1, 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, err := store.RetrieveOrgPropertiesByDateAscending(context.Background(), &dbgen.Organization{}, 0, 0)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveOrgForms(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.RetrieveOrgForms(context.Background(), &dbgen.Organization{ID: 1}, 1, 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.RetrieveOrgForms(context.Background(), &dbgen.Organization{ID: 1}, 1, 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, err := store.RetrieveOrgForms(context.Background(), &dbgen.Organization{}, 0, 0)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})

	t.Run("OffsetExceedingInt32", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, err := store.RetrieveOrgForms(context.Background(), &dbgen.Organization{}, int(math.MaxInt32)+1, 1)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})

	t.Run("FirstPageReturnsLimitedResultsAndHasMore", func(t *testing.T) {
		querier := &retrieveUserFormsQuerierStub{
			QuerierStub: &QuerierStub{},
			forms: []*dbgen.Form{
				{ID: 1, URL: "https://one.example/submit", Enabled: true},
				{ID: 2, URL: "https://two.example/submit", Enabled: true},
				{ID: 3, URL: "https://three.example/submit", Enabled: true},
			},
		}

		store := &BusinessStoreImpl{
			querier: querier,
			cache:   NewStaticCache[CacheKey, any](1000, &CacheMissingValue{}),
		}

		forms, hasMore, err := store.RetrieveOrgForms(context.Background(), &dbgen.Organization{ID: 1}, 0, 2)
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if len(forms) != 2 {
			t.Fatalf("expected 2 forms, got %d", len(forms))
		}
		if !hasMore {
			t.Fatalf("expected hasMore to be true")
		}
		if querier.getOrgFormsArg == nil {
			t.Fatalf("expected GetOrgForms to receive args")
		}
		if querier.getOrgFormsArg.OrgID.Int32 != 1 {
			t.Fatalf("expected org ID 1, got %d", querier.getOrgFormsArg.OrgID.Int32)
		}
		if querier.getOrgFormsArg.Offset != 0 {
			t.Fatalf("expected offset 0, got %d", querier.getOrgFormsArg.Offset)
		}
	})
}

func TestBusinessStoreImplUpdateOrganization(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.UpdateOrganization(context.Background(), &dbgen.User{ID: 1}, &dbgen.Organization{ID: 1}, "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.UpdateOrganization(context.Background(), &dbgen.User{ID: 1}, &dbgen.Organization{ID: 1}, "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplSoftDeleteOrganization(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.SoftDeleteOrganization(context.Background(), &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.SoftDeleteOrganization(context.Background(), &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveOrganizationUsers(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveOrganizationUsers(context.Background(), 1)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveOrganizationUsers(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveOrganizationUsersWithEmailInvites(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveOrganizationUsersWithEmailInvites(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveOrganizationUsersWithEmailInvites(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplInviteUserToOrg(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.InviteUserToOrg(context.Background(), &dbgen.User{ID: 1}, &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.InviteUserToOrg(context.Background(), &dbgen.User{ID: 1}, &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplInviteEmailToOrg(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.InviteEmailToOrg(context.Background(), &dbgen.User{ID: 1}, &dbgen.Organization{ID: 1}, "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.InviteEmailToOrg(context.Background(), &dbgen.User{ID: 1}, &dbgen.Organization{ID: 1}, "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplGetCachedOrgInviteByID(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.GetCachedOrgInviteByID(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.GetCachedOrgInviteByID(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveOrgInviteByID(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveOrgInviteByID(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveOrgInviteByID(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplLinkOrgInviteToUser(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.LinkOrgInviteToUser(context.Background(), 1, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.LinkOrgInviteToUser(context.Background(), 1, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplJoinOrg(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.JoinOrg(context.Background(), 1, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.JoinOrg(context.Background(), 1, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplLeaveOrg(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.LeaveOrg(context.Background(), 1, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.LeaveOrg(context.Background(), 1, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRemoveUserFromOrg(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RemoveUserFromOrg(context.Background(), &dbgen.User{ID: 1}, &dbgen.Organization{ID: 1}, 1)
		if !errors.Is(err, ErrRecordNotFound) {
			t.Errorf("expected ErrRecordNotFound, got %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RemoveUserFromOrg(context.Background(), &dbgen.User{ID: 1}, &dbgen.Organization{ID: 1}, 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRemoveEmailInviteFromOrg(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RemoveEmailInviteFromOrg(context.Background(), &dbgen.User{ID: 1}, &dbgen.Organization{ID: 1}, 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RemoveEmailInviteFromOrg(context.Background(), &dbgen.User{ID: 1}, &dbgen.Organization{ID: 1}, 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplUpdateUserSubscription(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		user := &dbgen.User{
			ID:             1,
			SubscriptionID: Int(2),
		}
		subscription := &dbgen.Subscription{
			ID: 3,
		}
		updatedUser, event, err := store.UpdateUserSubscription(t.Context(), user, subscription)
		if !errors.Is(err, ErrSubscriptionLinkChanged) {
			t.Fatalf("expected pgx.ErrNoRows, got %v", err)
		}
		if updatedUser != nil || event != nil {
			t.Fatalf("expected no updated user or audit event, got %v and %v", updatedUser, event)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.UpdateUserSubscription(context.Background(), &dbgen.User{ID: 1}, &dbgen.Subscription{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, err := store.UpdateUserSubscription(context.Background(), &dbgen.User{}, nil)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplUpdateUser(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.UpdateUser(context.Background(), &dbgen.User{ID: 1}, "valid", "valid", "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.UpdateUser(context.Background(), &dbgen.User{ID: 1}, "valid", "valid", "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveUserAPIKeys(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveUserAPIKeys(context.Background(), 1)
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveUserAPIKeys(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplCreateAPIKey(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.CreateAPIKey(context.Background(), &dbgen.User{ID: 1}, &dbgen.CreateAPIKeyParams{})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.CreateAPIKey(context.Background(), &dbgen.User{ID: 1}, &dbgen.CreateAPIKeyParams{})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, err := store.CreateAPIKey(context.Background(), &dbgen.User{}, &dbgen.CreateAPIKeyParams{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRotateAPIKey(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.RotateAPIKey(context.Background(), &dbgen.User{ID: 1}, 1)
		if !errors.Is(err, ErrRecordNotFound) {
			t.Errorf("expected ErrRecordNotFound, got %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.RotateAPIKey(context.Background(), &dbgen.User{ID: 1}, 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplDeleteAPIKey(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.DeleteAPIKey(context.Background(), &dbgen.User{ID: 1}, 1)
		if !errors.Is(err, ErrRecordNotFound) {
			t.Errorf("expected ErrRecordNotFound, got %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.DeleteAPIKey(context.Background(), &dbgen.User{ID: 1}, 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplUpdateAPIKeysLastUsedAt(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.UpdateAPIKeysLastUsedAt(context.Background(), []int32{1, 2})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.UpdateAPIKeysLastUsedAt(context.Background(), []int32{1, 2})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveUsersWithoutSubscription(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveUsersWithoutSubscription(context.Background(), []int32{1}, "expired")
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveUsersWithoutSubscription(context.Background(), []int32{1}, "expired")
		if !errors.Is(err, expectedErr) {
			t.Errorf("expected expectedErr, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveLock(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveLock(context.Background(), "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveLock(context.Background(), "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.RetrieveLock(context.Background(), "")
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplAcquireLock(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.AcquireLock(context.Background(), "valid", []byte("val"), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.AcquireLock(context.Background(), "valid", []byte("val"), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.AcquireLock(context.Background(), "", nil, time.Time{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplReleaseLock(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.ReleaseLock(context.Background(), "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.ReleaseLock(context.Background(), "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplDeleteDeletedRecords(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.DeleteDeletedRecords(context.Background(), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.DeleteDeletedRecords(context.Background(), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		err := store.DeleteDeletedRecords(context.Background(), time.Time{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveSoftDeletedProperties(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveSoftDeletedProperties(context.Background(), time.Now(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveSoftDeletedProperties(context.Background(), time.Now(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.RetrieveSoftDeletedProperties(context.Background(), time.Time{}, 0)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplDeleteProperties(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.DeleteProperties(context.Background(), []int32{1, 2})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.DeleteProperties(context.Background(), []int32{1, 2})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveSoftDeletedForms(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveSoftDeletedForms(context.Background(), time.Now(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveSoftDeletedForms(context.Background(), time.Now(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.RetrieveSoftDeletedForms(context.Background(), time.Time{}, 0)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplDeleteForms(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.DeleteForms(context.Background(), []int32{1, 2})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.DeleteForms(context.Background(), []int32{1, 2})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveSoftDeletedOrganizations(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveSoftDeletedOrganizations(context.Background(), time.Now(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveSoftDeletedOrganizations(context.Background(), time.Now(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.RetrieveSoftDeletedOrganizations(context.Background(), time.Time{}, 0)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplDeleteOrganizations(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.DeleteOrganizations(context.Background(), []int32{1, 2})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.DeleteOrganizations(context.Background(), []int32{1, 2})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveSoftDeletedUsers(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveSoftDeletedUsers(context.Background(), time.Now(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveSoftDeletedUsers(context.Background(), time.Now(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.RetrieveSoftDeletedUsers(context.Background(), time.Time{}, 0)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplDeleteUsers(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.DeleteUsers(context.Background(), []int32{1, 2})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.DeleteUsers(context.Background(), []int32{1, 2})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveSystemNotification(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveSystemNotification(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveSystemNotification(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveSystemUserNotification(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveSystemUserNotification(context.Background(), time.Now(), 1)
		if !errors.Is(err, ErrRecordNotFound) {
			t.Errorf("expected ErrRecordNotFound, got %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveSystemUserNotification(context.Background(), time.Now(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplCreateSystemNotification(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.CreateSystemNotification(context.Background(), "valid", time.Now(), nil, nil)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.CreateSystemNotification(context.Background(), "valid", time.Now(), nil, nil)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.CreateSystemNotification(context.Background(), "", time.Time{}, nil, nil)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveProperties(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveProperties(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveProperties(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveUserPropertiesCount(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveUserPropertiesCount(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveUserPropertiesCount(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplGetCachedPropertyBySitekey(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.GetCachedPropertyBySitekey(context.Background(), TestPropertySitekey)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.GetCachedPropertyBySitekey(context.Background(), TestPropertySitekey)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, err := store.GetCachedPropertyBySitekey(context.Background(), "")
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveUser(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveUser(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveUser(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveUserOrganization(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.RetrieveUserOrganization(context.Background(), &dbgen.User{ID: 1}, 1)
		if !errors.Is(err, ErrRecordNotFound) {
			t.Errorf("expected ErrRecordNotFound, got %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.RetrieveUserOrganization(context.Background(), &dbgen.User{ID: 1}, 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveOrgProperty(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveOrgProperty(context.Background(), &dbgen.Organization{ID: 1}, 1)
		if !errors.Is(err, ErrRecordNotFound) {
			t.Errorf("expected ErrRecordNotFound, got %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveOrgProperty(context.Background(), &dbgen.Organization{ID: 1}, 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplCreateNewAccount(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, _, err := store.CreateNewAccount(context.Background(), &dbgen.CreateSubscriptionParams{ExternalSubscriptionID: Text("123")}, testEmail, "valid", "valid", 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, _, err := store.CreateNewAccount(context.Background(), &dbgen.CreateSubscriptionParams{ExternalSubscriptionID: Text("123")}, testEmail, "valid", "valid", 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, _, err := store.CreateNewAccount(context.Background(), &dbgen.CreateSubscriptionParams{}, "", "", "", 0)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplCreateNotificationTemplate(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.CreateNotificationTemplate(context.Background(), "valid", "valid", "valid", "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.CreateNotificationTemplate(context.Background(), "valid", "valid", "valid", "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveNotificationTemplate(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveNotificationTemplate(context.Background(), "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveNotificationTemplate(context.Background(), "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplCreateUserNotification(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.CreateUserNotification(context.Background(), nil)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.CreateUserNotification(context.Background(), nil)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.CreateUserNotification(context.Background(), &common.ScheduledNotification{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrievePendingUserNotifications(t *testing.T) {
	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.RetrievePendingUserNotifications(context.Background(), time.Time{}, 0, 0)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplMarkUserNotificationsAttempted(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.MarkUserNotificationsAttempted(context.Background(), []int32{1, 2})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.MarkUserNotificationsAttempted(context.Background(), []int32{1, 2})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplMarkUserNotificationsProcessed(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.MarkUserNotificationsProcessed(context.Background(), []int32{1, 2}, time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.MarkUserNotificationsProcessed(context.Background(), []int32{1, 2}, time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplDeleteUnusedNotificationTemplates(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.DeleteUnusedNotificationTemplates(context.Background(), time.Now(), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.DeleteUnusedNotificationTemplates(context.Background(), time.Now(), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplDeleteSentUserNotifications(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.DeleteSentUserNotifications(context.Background(), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.DeleteSentUserNotifications(context.Background(), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		err := store.DeleteSentUserNotifications(context.Background(), time.Time{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplDeleteUnsentUserNotifications(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.DeleteUnsentUserNotifications(context.Background(), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.DeleteUnsentUserNotifications(context.Background(), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		err := store.DeleteUnsentUserNotifications(context.Background(), time.Time{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplDeletePendingUserNotification(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.DeletePendingUserNotification(context.Background(), &dbgen.User{ID: 1}, "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.DeletePendingUserNotification(context.Background(), &dbgen.User{ID: 1}, "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplExpireInternalTrials(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.ExpireInternalTrials(context.Background(), time.Now(), time.Now(), "valid", "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.ExpireInternalTrials(context.Background(), time.Now(), time.Now(), "valid", "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplMoveProperty(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.MoveProperty(context.Background(), &dbgen.User{ID: 1}, &dbgen.Property{ID: 1}, &dbgen.GetUserOrganizationsRow{})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.MoveProperty(context.Background(), &dbgen.User{ID: 1}, &dbgen.Property{ID: 1}, &dbgen.GetUserOrganizationsRow{})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, err := store.MoveProperty(context.Background(), &dbgen.User{}, &dbgen.Property{}, &dbgen.GetUserOrganizationsRow{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplDeactivateForms(t *testing.T) {
	ctx := context.Background()
	form := &dbgen.Form{
		ID:         1,
		ExternalID: testAPIKeyUUID,
		OrgID:      Int(10),
		Active:     false,
		Enabled:    true,
	}
	stub := &deactivateFormsQuerierStub{
		QuerierStub: &QuerierStub{},
		forms:       []*dbgen.Form{form},
	}
	store := &BusinessStoreImpl{
		querier: stub,
		cache:   NewStaticCache[CacheKey, any](1000, &CacheMissingValue{}),
	}
	store.cacheForm(ctx, form)
	if err := store.cache.Set(ctx, OrgFormsCacheKey(10, orgFormsCacheKeyStr), []*dbgen.Form{form}); err != nil {
		t.Fatal(err)
	}
	if err := store.cache.Set(ctx, orgFormsCountCacheKey(10), int64(1)); err != nil {
		t.Fatal(err)
	}

	forms, err := store.DeactivateForms(ctx, []int32{1})
	if err != nil {
		t.Fatal(err)
	}
	if len(forms) != 1 {
		t.Fatalf("DeactivateForms() returned %d forms, want 1", len(forms))
	}
	if len(stub.ids) != 1 || stub.ids[0] != 1 {
		t.Fatalf("DeactivateForms() ids = %v, want [1]", stub.ids)
	}
	if _, err := store.cache.Get(ctx, OrgFormsCacheKey(10, orgFormsCacheKeyStr)); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("DeactivateForms() org forms cache err = %v, want ErrCacheMiss", err)
	}
	if _, err := store.cache.Get(ctx, orgFormsCountCacheKey(10)); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("DeactivateForms() org forms count cache err = %v, want ErrCacheMiss", err)
	}
}

func TestBusinessStoreImplMoveForm(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, _, err := store.MoveForm(
			context.Background(),
			&dbgen.User{ID: 1},
			&dbgen.Form{ID: 1, PropertyID: 2, OrgID: Int(1)},
			&dbgen.Property{ID: 2},
			&dbgen.GetUserOrganizationsRow{Organization: dbgen.Organization{ID: 2, UserID: Int(9)}},
		)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, _, err := store.MoveForm(context.Background(), &dbgen.User{ID: 1}, &dbgen.Form{ID: 1, PropertyID: 2}, &dbgen.Property{ID: 2}, &dbgen.GetUserOrganizationsRow{})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, _, err := store.MoveForm(context.Background(), &dbgen.User{}, &dbgen.Form{}, &dbgen.Property{}, &dbgen.GetUserOrganizationsRow{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplSoftDeleteForm(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.SoftDeleteForm(context.Background(), &dbgen.Form{ID: 1, PropertyID: 2}, &dbgen.Property{ID: 2}, &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.SoftDeleteForm(context.Background(), &dbgen.Form{ID: 1, PropertyID: 2}, &dbgen.Property{ID: 2}, &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.SoftDeleteForm(context.Background(), nil, nil, nil, nil)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplTransferOrganization(t *testing.T) {
	t.Run("InvalidatesAuthorizationCaches", func(t *testing.T) {
		ctx := t.Context()
		memberID := int32(3)
		property := &dbgen.Property{ID: 4, ExternalID: pgtype.UUID{Bytes: [16]byte{1}, Valid: true}}
		querier := &transferOrganizationQuerierStub{
			QuerierStub: &QuerierStub{},
			members: []*dbgen.GetOrganizationUsersRow{
				{User: dbgen.User{ID: memberID}},
			},
			properties: []*dbgen.Property{property},
		}
		cache := NewStaticCache[CacheKey, any](1000, &CacheMissingValue{})
		store := &BusinessStoreImpl{querier: querier, cache: cache}
		_ = cache.Set(ctx, UserOrgsCacheKey(memberID), []*dbgen.GetUserOrganizationsRow{{}})
		cache.Set(ctx, OrgPropertiesCacheKey(2, string(OrgPropertiesSortDateDescending)), querier.properties)
		cache.Set(ctx, orgUsersCacheKey(2), querier.members)
		store.cacheProperty(ctx, property)

		_, err := store.TransferOrganization(ctx,
			&dbgen.User{ID: 1},
			&dbgen.Organization{ID: 2, UserID: Int(1)},
			&dbgen.User{ID: 5},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		for _, key := range []CacheKey{
			UserOrgsCacheKey(memberID),
			PropertyByIDCacheKey(property.ID),
			PropertyBySitekeyCacheKey(UUIDToSiteKey(property.ExternalID)),
		} {
			if _, err := cache.Get(ctx, key); !errors.Is(err, ErrCacheMiss) {
				t.Errorf("expected cache key %s to be invalidated, got %v", key.String(), err)
			}
		}
	})

	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.TransferOrganization(context.Background(), &dbgen.User{ID: 1}, &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.TransferOrganization(context.Background(), &dbgen.User{ID: 1}, &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.TransferOrganization(context.Background(), &dbgen.User{}, &dbgen.Organization{}, &dbgen.User{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplDeleteOldAuditLogs(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.DeleteOldAuditLogs(context.Background(), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.DeleteOldAuditLogs(context.Background(), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		err := store.DeleteOldAuditLogs(context.Background(), time.Time{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplGetCachedAuditLogs(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.GetCachedAuditLogs(context.Background(), &dbgen.User{ID: 1}, 1, time.Now(), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.GetCachedAuditLogs(context.Background(), &dbgen.User{ID: 1}, 1, time.Now(), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.GetCachedAuditLogs(context.Background(), &dbgen.User{}, 0, time.Time{}, time.Time{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveUserAuditLogs(t *testing.T) {
	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.RetrieveUserAuditLogs(context.Background(), &dbgen.User{}, 0, time.Time{}, false)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrievePropertyAuditLogs(t *testing.T) {
	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.RetrievePropertyAuditLogs(context.Background(), &dbgen.Property{}, 0)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveOrganizationAuditLogs(t *testing.T) {
	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.RetrieveOrganizationAuditLogs(context.Background(), &dbgen.Organization{}, 0)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplCreateNewAsyncTask(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.CreateNewAsyncTask(context.Background(), nil, "valid", &dbgen.User{ID: 1}, time.Now(), "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.CreateNewAsyncTask(context.Background(), nil, "valid", &dbgen.User{ID: 1}, time.Now(), "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.CreateNewAsyncTask(context.Background(), nil, "", nil, time.Time{}, "")
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveAsyncTask(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveAsyncTask(context.Background(), pgtype.UUID{Bytes: [16]byte{1}, Valid: true}, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveAsyncTask(context.Background(), pgtype.UUID{Bytes: [16]byte{1}, Valid: true}, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrievePendingAsyncTasks(t *testing.T) {
	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.RetrievePendingAsyncTasks(context.Background(), 0, time.Time{}, nil)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplDeleteOldAsyncTasks(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.DeleteOldAsyncTasks(context.Background(), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.DeleteOldAsyncTasks(context.Background(), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		err := store.DeleteOldAsyncTasks(context.Background(), time.Time{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplUpdateAsyncTask(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.UpdateAsyncTask(context.Background(), pgtype.UUID{Bytes: [16]byte{1}, Valid: true}, []byte("val"), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.UpdateAsyncTask(context.Background(), pgtype.UUID{Bytes: [16]byte{1}, Valid: true}, []byte("val"), time.Now())
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		err := store.UpdateAsyncTask(context.Background(), pgtype.UUID{}, nil, time.Time{})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveOrgOwnerWithSubscription(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.RetrieveOrgOwnerWithSubscription(context.Background(), &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1}, false /*skip cache*/)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.RetrieveOrgOwnerWithSubscription(context.Background(), &dbgen.Organization{ID: 1}, &dbgen.User{ID: 1}, false /*skip cache*/)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveOrgPropertiesCount(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveOrgPropertiesCount(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveOrgPropertiesCount(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveOrgFormsCount(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveOrgFormsCount(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveOrgFormsCount(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("CachesCount", func(t *testing.T) {
		querier := &retrieveUserFormsQuerierStub{
			QuerierStub: &QuerierStub{},
			count:       7,
		}

		store := &BusinessStoreImpl{
			querier: querier,
			cache:   NewStaticCache[CacheKey, any](1000, &CacheMissingValue{}),
		}

		count, err := store.RetrieveUserFormsCount(context.Background(), 1)
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}
		if count != 7 {
			t.Fatalf("expected count 7, got %d", count)
		}

		querier.count = 13

		cachedCount, err := store.RetrieveUserFormsCount(context.Background(), 1)
		if err != nil {
			t.Fatalf("expected cached count without error, got %v", err)
		}
		if cachedCount != 7 {
			t.Fatalf("expected cached count 7, got %d", cachedCount)
		}
		if querier.countCalls != 1 {
			t.Fatalf("expected count query to run once, got %d", querier.countCalls)
		}
	})
}

func TestBusinessStoreImplRetrieveDifficultyRulesByPropertyIDs(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveDifficultyRulesByPropertyIDs(context.Background(), map[int32]uint{1: 1})
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveDifficultyRulesByPropertyIDs(context.Background(), map[int32]uint{1: 1})
		if !errors.Is(err, expectedErr) {
			t.Errorf("expected expectedErr, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveDifficultyRulesByOrgIDs(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveDifficultyRulesByOrgIDs(context.Background(), map[int32]uint{1: 1})
		if err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveDifficultyRulesByOrgIDs(context.Background(), map[int32]uint{1: 1})
		if !errors.Is(err, expectedErr) {
			t.Errorf("expected expectedErr, got %v", err)
		}
	})
}

func TestBusinessStoreImplGetCachedOrgRules(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.GetCachedOrgRules(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.GetCachedOrgRules(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplGetCachedPropertyRules(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.GetCachedPropertyRules(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.GetCachedPropertyRules(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplCreateDifficultyRule(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.CreateDifficultyRule(context.Background(), nil, nil)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.CreateDifficultyRule(context.Background(), nil, nil)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, err := store.CreateDifficultyRule(context.Background(), nil, nil)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplGetCachedCompiledPropertyRules(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.GetCachedCompiledPropertyRules(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.GetCachedCompiledPropertyRules(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplGetCachedCompiledOrgRules(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.GetCachedCompiledOrgRules(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.GetCachedCompiledOrgRules(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveDifficultyRule(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveDifficultyRule(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveDifficultyRule(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplUpdateDifficultyRule(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.UpdateDifficultyRule(context.Background(), nil, nil, nil, nil)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.UpdateDifficultyRule(context.Background(), nil, nil, nil, nil)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, err := store.UpdateDifficultyRule(context.Background(), nil, nil, nil, nil)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplDeleteDifficultyRule(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.DeleteDifficultyRule(context.Background(), nil, nil, nil)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.DeleteDifficultyRule(context.Background(), nil, nil, nil)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.DeleteDifficultyRule(context.Background(), nil, nil, nil)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplMoveDifficultyRule(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.MoveDifficultyRule(context.Background(), nil, nil, 0, nil)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.MoveDifficultyRule(context.Background(), nil, nil, 0, nil)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, _, err := store.MoveDifficultyRule(context.Background(), nil, nil, 0, nil)
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRebalanceDifficultyRulesForProperty(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.RebalanceDifficultyRulesForProperty(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.RebalanceDifficultyRulesForProperty(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRebalanceDifficultyRulesForOrg(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		err := store.RebalanceDifficultyRulesForOrg(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		err := store.RebalanceDifficultyRulesForOrg(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplMoveDifficultyRuleWithRebalancing(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.MoveDifficultyRuleWithRebalancing(context.Background(), &dbgen.Organization{ID: 1}, &dbgen.DifficultyRule{ID: 1}, 1, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.MoveDifficultyRuleWithRebalancing(context.Background(), &dbgen.Organization{ID: 1}, &dbgen.DifficultyRule{ID: 1}, 1, &dbgen.User{ID: 1})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveUserSettings(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, err := store.RetrieveUserSettings(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveUserSettings(context.Background(), 1)
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplUpsertUserSettings(t *testing.T) {
	t.Run("ErrNoRows", func(t *testing.T) {
		store := setupTestStore(t, pgx.ErrNoRows)
		_, _, err := store.UpsertUserSettings(context.Background(), &dbgen.UpsertUserSettingsParams{})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, _, err := store.UpsertUserSettings(context.Background(), &dbgen.UpsertUserSettingsParams{})
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})
}

func TestBusinessStoreImplRetrieveUsersWithPendingWeeklyReport(t *testing.T) {

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveUsersWithPendingWeeklyReport(context.Background(), 1, 1, "valid", "valid", "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.RetrieveUsersWithPendingWeeklyReport(context.Background(), 0, 0, "", "", "")
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

func TestBusinessStoreImplRetrieveUsersWithPendingMonthlyReport(t *testing.T) {

	t.Run("GenericError", func(t *testing.T) {
		expectedErr := errors.New("db error")
		store := setupTestStore(t, expectedErr)
		_, err := store.RetrieveUsersWithPendingMonthlyReport(context.Background(), 1, 1, "valid", "valid", "valid")
		if err == nil {
			t.Errorf("expected error, got nil")
		}
	})

	t.Run("InvalidInput", func(t *testing.T) {
		store := setupTestStore(t, nil)
		_, err := store.RetrieveUsersWithPendingMonthlyReport(context.Background(), 0, 0, "", "", "")
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("expected ErrInvalidInput, got %v", err)
		}
	})
}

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
