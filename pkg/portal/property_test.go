package portal

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/api"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/config"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	db_tests "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/tests"
	portal_tests "github.com/PrivateCaptcha/PrivateCaptcha/pkg/portal/tests"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/puzzle"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/session"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestPropertyToUserPropertyDisplayDomain(t *testing.T) {
	tests := []struct {
		name            string
		domain          string
		expected        string
		allowSubdomains bool
		hasDomain       bool
	}{
		{name: "EmptyDomain", domain: "", allowSubdomains: false, expected: "any domain (*)", hasDomain: false},
		{name: "EmptyDomainWithSubdomains", domain: "", allowSubdomains: true, expected: "any domain (*)", hasDomain: false},
		{name: "Subdomains", domain: "example.com", allowSubdomains: true, expected: "*.example.com", hasDomain: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			property := &dbgen.Property{
				ID:               1,
				OrgID:            db.Int(2),
				Domain:           tt.domain,
				AllowSubdomains:  tt.allowSubdomains,
				Level:            db.Int2(1),
				Growth:           dbgen.DifficultyGrowthMedium,
				ValidityInterval: 6 * time.Hour,
				MaxReplayCount:   1,
				ExternalID:       pgtype.UUID{Bytes: [16]byte{1}, Valid: true},
			}

			result := propertyToUserProperty(property, server.IDHasher)
			if result.Domain != tt.expected {
				t.Errorf("Domain = %q; want %q", result.Domain, tt.expected)
			}
			if result.HasDomain != tt.hasDomain {
				t.Errorf("HasDomain = %v; want %v", result.HasDomain, tt.hasDomain)
			}
		})
	}
}

func TestValidateDomainNameRejectsEmptyNormalization(t *testing.T) {
	srv := &Server{}
	ctx := t.Context()

	tests := []struct {
		name          string
		domain        string
		ignoreResolve bool
		wantStatus    common.StatusCode
	}{
		{name: "SoftHyphenIgnoredResolve", domain: "\u00ad", ignoreResolve: true, wantStatus: common.StatusPropertyDomainEmptyError},
		{name: "SoftHyphenRepeated", domain: "\u00ad\u00ad\u00ad", ignoreResolve: true, wantStatus: common.StatusPropertyDomainEmptyError},
		{name: "Localhost", domain: "localhost", ignoreResolve: true, wantStatus: common.StatusPropertyDomainLocalhostError},
		{name: "IPv4", domain: "8.8.8.8", ignoreResolve: true, wantStatus: common.StatusPropertyDomainIPAddrError},
		{name: "Empty", domain: "", ignoreResolve: true, wantStatus: common.StatusPropertyDomainEmptyError},
		{name: "InvalidIDNA", domain: "_.example.com", ignoreResolve: true, wantStatus: common.StatusPropertyDomainNameInvalidError},
		{name: "EmptyLabel", domain: "a..example.com", ignoreResolve: true, wantStatus: common.StatusPropertyDomainNameInvalidError},
		{name: "RepeatedRoot", domain: "example.com..", ignoreResolve: true, wantStatus: common.StatusPropertyDomainNameInvalidError},
		{name: "MixedDots", domain: "example.com\u3002.", ignoreResolve: true, wantStatus: common.StatusPropertyDomainNameInvalidError},
		{name: "RootDot", domain: "example.com.", ignoreResolve: true, wantStatus: common.StatusOK},
		{name: "ValidMixedCaseIgnoredResolve", domain: "Example.com", ignoreResolve: true, wantStatus: common.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status := srv.validateDomainName(ctx, tt.domain, tt.ignoreResolve)
			if status != tt.wantStatus {
				t.Errorf("status = %v; want %v", status, tt.wantStatus)
			}
		})
	}
}

func TestValidateDomainNameResolveBranch(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping test that performs external DNS resolution")
	}

	srv := &Server{}
	ctx := t.Context()

	t.Run("ResolveError", func(t *testing.T) {
		status := srv.validateDomainName(ctx, "nonexistent-domain.invalid", false)
		if status != common.StatusPropertyDomainResolveError {
			t.Errorf("status = %v; want %v", status, common.StatusPropertyDomainResolveError)
		}
	})

	t.Run("ResolveSuccess", func(t *testing.T) {
		status := srv.validateDomainName(ctx, "example.com", false)
		if status != common.StatusOK {
			t.Errorf("status = %v; want %v", status, common.StatusOK)
		}
	})
}

func TestValidateDomainBasics(t *testing.T) {
	ctx := t.Context()

	tests := []struct {
		name       string
		domain     string
		wantStatus common.StatusCode
		wantOK     bool
	}{
		{name: "Empty", domain: "", wantStatus: common.StatusPropertyDomainEmptyError, wantOK: false},
		{name: "Localhost", domain: "localhost", wantStatus: common.StatusPropertyDomainLocalhostError, wantOK: false},
		{name: "IPv4", domain: "8.8.8.8", wantStatus: common.StatusPropertyDomainIPAddrError, wantOK: false},
		{name: "Valid", domain: "example.com", wantStatus: common.StatusOK, wantOK: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			status, ok := validateDomainBasics(ctx, tt.domain)
			if status != tt.wantStatus {
				t.Errorf("status = %v; want %v", status, tt.wantStatus)
			}
			if ok != tt.wantOK {
				t.Errorf("ok = %v; want %v", ok, tt.wantOK)
			}
		})
	}
}

func TestPropertyToUserPropertyEdgeValidity(t *testing.T) {
	property := &dbgen.Property{ID: 1, OrgID: db.Int(2)}
	for i, duration := range puzzle.ValidityDurations {
		property.EdgeTokenValidityInterval = duration
		if got := propertyToUserProperty(property, server.IDHasher).EdgeTokenValidityInterval; got != i+1 {
			t.Errorf("exact duration %v: got index %d, want %d", duration, got, i+1)
		}
	}
	for _, tt := range []struct {
		period time.Duration
		want   int
	}{
		{0, 0},
		{-time.Minute, 0},
		{time.Minute, 1},
		{8 * time.Minute, 2},
		{20 * time.Minute, 2},
		{25 * time.Minute, 3},
		{2 * time.Hour, 4},
		{5 * time.Hour, 5},
		{48 * time.Hour, 7},
	} {
		property.EdgeTokenValidityInterval = tt.period
		if got := propertyToUserProperty(property, server.IDHasher).EdgeTokenValidityInterval; got != tt.want {
			t.Errorf("duration %v: got index %d, want %d", tt.period, got, tt.want)
		}
	}
}

func TestCanEditProperty(t *testing.T) {
	org := &dbgen.Organization{UserID: db.Int(1)}
	property := &dbgen.Property{CreatorID: db.Int(2)}

	tests := []struct {
		name string
		user *dbgen.User
		want bool
	}{
		{name: "org owner can edit", user: &dbgen.User{ID: 1}, want: true},
		{name: "property creator can edit", user: &dbgen.User{ID: 2}, want: true},
		{name: "org member cannot edit", user: &dbgen.User{ID: 3}, want: false},
		{name: "nil user cannot edit", user: nil, want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := canEditProperty(tt.user, org, property); got != tt.want {
				t.Fatalf("canEditProperty() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetNewOrgProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", fmt.Sprintf("/org/%s/property/new", server.IDHasher.Encrypt(int(org.ID))), nil)
	req.AddCookie(cookie)
	req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))

	w := httptest.NewRecorder()

	viewModel, err := server.getNewOrgProperty(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	if viewModel.View != propertyWizardTemplate {
		t.Errorf("Expected view to be %s, got %s", propertyWizardTemplate, viewModel.View)
	}

	if viewModel.Model == nil {
		t.Fatal("Expected Model to be populated, got nil")
	}

	renderCtx, ok := viewModel.Model.(*propertyWizardRenderContext)
	if !ok {
		t.Fatalf("Expected Model to be *propertyWizardRenderContext, got %T", viewModel.Model)
	}

	if renderCtx.CurrentOrg == nil {
		t.Fatal("Expected CurrentOrg to be populated, got nil")
	}

	if renderCtx.CurrentOrg.Name != org.Name {
		t.Errorf("Expected org name to be %s, got %s", org.Name, renderCtx.CurrentOrg.Name)
	}

	if renderCtx.CurrentOrg.ID != server.IDHasher.Encrypt(int(org.ID)) {
		t.Errorf("Expected org ID to be %s, got %s", server.IDHasher.Encrypt(int(org.ID)), renderCtx.CurrentOrg.ID)
	}

	if len(renderCtx.Token) == 0 {
		t.Error("Expected CSRF token to be populated")
	}
}

func TestPutPropertyInsufficientPermissions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	_, org1, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"_1", testPlan)
	if err != nil {
		t.Fatalf("Failed to create owner account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(org1.UserID.Int32, "example.com"), org1)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	user2, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"_2", testPlan)
	if err != nil {
		t.Fatalf("Failed to create intruder account: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user2.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	form := url.Values{}
	form.Set(common.ParamCSRFToken, server.XSRF.Token(strconv.Itoa(int(user2.ID))))
	form.Set(common.ParamName, "Updated Property Name")
	form.Set(common.ParamDifficulty, "0")
	form.Set(common.ParamGrowth, "2")

	req := httptest.NewRequest("PUT", fmt.Sprintf("/org/%s/property/%s/edit", server.IDHasher.Encrypt(int(org1.ID)), server.IDHasher.Encrypt(int(property.ID))),
		strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("Unexpected status code %v", resp.StatusCode)
	}

	url, _ := resp.Location()
	if path := url.String(); !strings.HasPrefix(path, "/"+common.ErrorEndpoint) {
		t.Errorf("Unexpected redirect: %s", path)
	}
}

func TestPostNewOrgProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	propertyName := t.Name() + "Property"
	const domain = "g\u00f6\u00f6gle.com"
	domainASCII := db.Text("xn--ggle-5qaa.com")

	form := url.Values{}
	form.Set(common.ParamCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))
	form.Set(common.ParamName, propertyName)
	form.Set(common.ParamDomain, domain)
	form.Set(common.ParamIgnoreError, "true")

	req := httptest.NewRequest("POST", fmt.Sprintf("/org/%s/property/new", server.IDHasher.Encrypt(int(org.ID))),
		strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Unexpected status code %v", resp.StatusCode)
	}

	pp, _, err := store.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org, 0, db.MaxOrgPropertiesPageSize)
	if err != nil {
		t.Fatal(err)
	}

	if count := len(pp); count != 1 {
		t.Fatalf("Unexpected number of properties in org: %v", count)
	}
	property := pp[0]
	if property.Name != propertyName {
		t.Errorf("Unexpected property in org: %v", property.Name)
	}
	if property.Domain != domain || property.DomainASCII != domainASCII {
		t.Errorf("Unexpected property domains: raw=%q ASCII=%v", property.Domain, property.DomainASCII)
	}
	sitekey := db.UUIDToSiteKey(property.ExternalID)
	cached, _, err := store.Impl().GetCachedPropertyBySitekey(ctx, sitekey)
	if err != nil {
		t.Fatal(err)
	}
	if cached.Domain != domain || cached.DomainASCII != domainASCII {
		t.Errorf("Unexpected cached property domains: raw=%q ASCII=%v", cached.Domain, cached.DomainASCII)
	}

	for _, tc := range []struct {
		name string
		read func() ([]*dbgen.Property, error)
	}{
		{
			name: "BySitekey",
			read: func() ([]*dbgen.Property, error) {
				p, err := store.Impl().RetrievePropertyBySitekey(ctx, sitekey)
				return []*dbgen.Property{p}, err
			},
		},
		{
			name: "ByOrg",
			read: func() ([]*dbgen.Property, error) {
				p, err := store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
				return []*dbgen.Property{p}, err
			},
		},
		{
			name: "ByName",
			read: func() ([]*dbgen.Property, error) {
				p, err := store.Impl().FindOrgProperty(ctx, propertyName, org)
				return []*dbgen.Property{p}, err
			},
		},
		{
			name: "BulkBySitekey",
			read: func() ([]*dbgen.Property, error) {
				return store.Impl().RetrievePropertiesBySitekey(ctx, map[string]uint{sitekey: 1}, 0)
			},
		},
		{
			name: "BulkByID",
			read: func() ([]*dbgen.Property, error) {
				return store.Impl().RetrievePropertiesByID(ctx, map[int32]uint{property.ID: 1})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.ClearCache()
			for range 2 {
				properties, err := tc.read()
				if err != nil {
					t.Fatal(err)
				}
				if len(properties) != 1 {
					t.Fatalf("Unexpected property count: %d", len(properties))
				}
				p := properties[0]
				if p.Domain != domain || p.DomainASCII != domainASCII {
					t.Errorf("Unexpected property domains: raw=%q ASCII=%v", p.Domain, p.DomainASCII)
				}
			}
		})
	}
	for _, tc := range []struct {
		name string
		sort db.OrgPropertiesSort
	}{
		{name: "DateAscending", sort: db.OrgPropertiesSortDateAscending},
		{name: "DateDescending", sort: db.OrgPropertiesSortDateDescending},
		{name: "NameAscending", sort: db.OrgPropertiesSortNameAscending},
		{name: "NameDescending", sort: db.OrgPropertiesSortNameDescending},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.ClearCache()
			for range 2 {
				properties, _, err := store.Impl().RetrieveOrgProperties(ctx, org, tc.sort, 0, db.MaxOrgPropertiesPageSize)
				if err != nil {
					t.Fatal(err)
				}
				if len(properties) != 1 {
					t.Fatalf("Unexpected property count: %d", len(properties))
				}
				p := properties[0]
				if p.Domain != domain || p.DomainASCII != domainASCII {
					t.Errorf("Unexpected property domains: raw=%q ASCII=%v", p.Domain, p.DomainASCII)
				}
			}
		})
	}
	t.Run("Update", func(t *testing.T) {
		updated, _, err := store.Impl().UpdateProperty(ctx, org, user, db.NewUpdatePropertyParams(property))
		if err != nil {
			t.Fatal(err)
		}
		if updated.Domain != domain || updated.DomainASCII != domainASCII {
			t.Errorf("Unexpected updated property domains: raw=%q ASCII=%v", updated.Domain, updated.DomainASCII)
		}
		cached, _, err := store.Impl().GetCachedPropertyBySitekey(ctx, sitekey)
		if err != nil {
			t.Fatal(err)
		}
		if cached.Domain != domain || cached.DomainASCII != domainASCII {
			t.Errorf("Unexpected cached property domains after update: raw=%q ASCII=%v", cached.Domain, cached.DomainASCII)
		}
	})
}

func TestTrialPropertyDomain(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	paid := db_tests.CreateNewSubscriptionParams(testPlan)
	paid.Source = dbgen.SubscriptionSourceExternal
	paid.Status = "active"
	owner, original, err := db_tests.CreateNewAccountForTestEx(ctx, store, t.Name()+"Owner", paid)
	if err != nil {
		t.Fatal(err)
	}
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	const domain = "xn--bcher-kva.portal-trial.example.com"
	const unicodeDomain = "B\u00dcCHER.portal-trial.example.com"
	if _, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(owner.ID, domain), original); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(mux)
	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, mux, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}
	orgID := server.IDHasher.Encrypt(int(org.ID))
	request := func(endpoint, host string) *http.Request {
		values := url.Values{
			common.ParamName:        {"Trial site"},
			common.ParamDomain:      {host},
			common.ParamIgnoreError: {"true"},
			common.ParamURL:         {"https://hooks.example.com/submit"},
		}
		path := server.PartsURL(common.OrgEndpoint, orgID, endpoint, common.NewEndpoint)
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
		req.AddCookie(cookie)
		req.SetPathValue(common.ParamOrg, orgID)
		req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
		return req
	}

	vm, err := server.postNewOrgProperty(httptest.NewRecorder(), request(common.PropertyEndpoint, unicodeDomain+".."))
	if err != nil || vm.View != createPropertyTemplate || vm.Model.(*propertyWizardRenderContext).DomainError != common.StatusPropertyDomainNameInvalidError.String() {
		t.Fatalf("expected invalid domain error for property, got %v, %v", vm, err)
	}
	vm, err = server.postNewOrgForm(httptest.NewRecorder(), request(common.FormEndpoint, unicodeDomain+".."))
	if err != nil || vm.View != formWizardNewTemplate || vm.Model.(*formWizardRenderContext).DomainError != common.StatusPropertyDomainNameInvalidError.String() {
		t.Fatalf("expected invalid domain error for form, got %v, %v", vm, err)
	}
	vm, err = server.postNewOrgProperty(httptest.NewRecorder(), request(common.PropertyEndpoint, unicodeDomain+"."))
	if err != nil || vm.View != createPropertyTemplate || vm.Model.(*propertyWizardRenderContext).ErrorMessage != common.StatusPropertyDomainTakenError.String() {
		t.Fatalf("expected duplicate domain error for property, got %v, %v", vm, err)
	}
	vm, err = server.postNewOrgForm(httptest.NewRecorder(), request(common.FormEndpoint, unicodeDomain))
	if err != nil || vm.View != formWizardNewTemplate || vm.Model.(*formWizardRenderContext).ErrorMessage != common.StatusPropertyDomainTakenError.String() {
		t.Fatalf("expected duplicate domain error for form, got %v, %v", vm, err)
	}
	if count, err := store.Impl().RetrieveOrgPropertiesCount(ctx, org.ID); err != nil || count != 0 {
		t.Fatalf("expected no properties, count=%d, err=%v", count, err)
	}

	related, _, err := store.Impl().CreateNewOrganization(ctx, "Related", owner.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Impl().InviteUserToOrg(ctx, owner, related, user); err != nil {
		t.Fatal(err)
	}
	vm, err = server.postNewOrgProperty(httptest.NewRecorder(), request(common.PropertyEndpoint, unicodeDomain))
	if err != nil || vm.View != propertyWizardClientSetupTemplate {
		t.Fatalf("expected invite to allow domain reuse, got %v, %v", vm, err)
	}
}

func TestPostNewOrgPropertyNormalizesDomainCase(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	propertyName := t.Name() + "Property"

	form := url.Values{}
	form.Set(common.ParamCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))
	form.Set(common.ParamName, propertyName)
	form.Set(common.ParamDomain, "Property.Example.com")
	form.Set(common.ParamIgnoreError, "true")

	req := httptest.NewRequest("POST", fmt.Sprintf("/org/%s/property/new", server.IDHasher.Encrypt(int(org.ID))),
		strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Unexpected status code %v", resp.StatusCode)
	}

	pp, _, err := store.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org, 0, db.MaxOrgPropertiesPageSize)
	if err != nil {
		t.Fatal(err)
	}
	if count := len(pp); count != 1 {
		t.Fatalf("Unexpected number of properties in org: %v", count)
	}
	if pp[0].Domain != "property.example.com" {
		t.Errorf("Expected normalized domain %q, got %q", "property.example.com", pp[0].Domain)
	}
	if pp[0].DomainASCII != db.Text("") {
		t.Errorf("Expected an empty ASCII override, got %v", pp[0].DomainASCII)
	}
}

func TestOnboardingWizardAPIKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	for _, tc := range []struct {
		name             string
		firstSession     bool
		onboarding       bool
		existingProperty bool
		wantKey          bool
	}{
		{name: "first wizard from onboarding", firstSession: true, onboarding: true, wantKey: true},
		{
			name:         "first wizard from dashboard",
			firstSession: true,
			wantKey:      !server.isEnterprise(),
		},
		{name: "returning session", onboarding: true},
		{name: "second property in first session", firstSession: true, onboarding: true, existingProperty: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			server.Setup(portalDomain(), common.NoopMiddleware).Register(mux)
			cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, mux, server.XSRF, server.Sessions)
			if err != nil {
				t.Fatal(err)
			}
			orgID := server.IDHasher.Encrypt(int(org.ID))
			orgPath := server.PartsURL(common.OrgEndpoint, orgID)
			get := requestWithSessionCookie(http.MethodGet, orgPath, cookie).WithContext(ctx)
			sess, err := server.Sessions.Get(get)
			if err != nil {
				t.Fatal(err)
			}
			if tc.firstSession {
				if err := sess.Set(ctx, session.KeyFirstSession, true); err != nil {
					t.Fatal(err)
				}
			}
			mux.ServeHTTP(httptest.NewRecorder(), get) // Warm the same caches as opening the dashboard.
			if tc.existingProperty {
				params := db.NewDefaultPropertyParams("Existing site", "existing.example.com", user.ID)
				if _, _, err := store.Impl().CreateNewProperty(ctx, params, org); err != nil {
					t.Fatal(err)
				}
			}

			form := url.Values{
				common.ParamName:        {"First website"},
				common.ParamDomain:      {fmt.Sprintf("onboarding-%d.example.com", org.ID)},
				common.ParamIgnoreError: {"on"},
			}
			if tc.onboarding {
				form.Set(common.ParamOnboarding, "true")
			}
			post := func(path string, values url.Values) *http.Request {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode())).WithContext(ctx)
				req.AddCookie(cookie)
				req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
				req.SetPathValue(common.ParamOrg, orgID)
				return req
			}
			newPropertyPath := server.PartsURL(common.OrgEndpoint, orgID, common.PropertyEndpoint, common.NewEndpoint)
			vm, err := server.postNewOrgProperty(httptest.NewRecorder(), post(newPropertyPath, form))
			if err != nil || vm.View != propertyWizardClientSetupTemplate {
				t.Fatalf("creating property did not reach client setup: %v", err)
			}
			client := vm.Model.(*propertyIntegrationsRenderContext)
			if (client.OnboardingToken != "") != tc.wantKey {
				t.Fatalf("onboarding token present = %t, want %t", client.OnboardingToken != "", tc.wantKey)
			}
			setupPath := server.PartsURL(common.OrgEndpoint, orgID, common.PropertyEndpoint, client.Property.ID, common.ServerSetupEndpoint)
			setup := func(method string, token string) string {
				t.Helper()
				req := post(setupPath, url.Values{common.ParamOnboarding: {token}})
				req.Method = method
				req.SetPathValue(common.ParamProperty, client.Property.ID)
				vm, err := server.getPropertyWizardServerStep(httptest.NewRecorder(), req)
				if err != nil {
					t.Fatal(err)
				}
				return vm.Model.(*propertyIntegrationsRenderContext).APIKeySecret
			}
			if setup(http.MethodGet, client.OnboardingToken) != "" || setup(http.MethodPost, "invalid") != "" {
				t.Fatal("server setup disclosed a key without an authorized onboarding POST")
			}
			postSetup := func(csrf string) *httptest.ResponseRecorder {
				req := post(setupPath, url.Values{common.ParamOnboarding: {client.OnboardingToken}})
				req.Header.Set(common.HeaderHtmxRequest, "true")
				if csrf != "" {
					req.Header.Set(common.HeaderCSRFToken, csrf)
				}
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, req)
				return w
			}
			if tc.wantKey {
				if w := postSetup(""); w.Code != http.StatusUnauthorized {
					t.Fatalf("server setup without CSRF token returned %d, want 401", w.Code)
				}
			}
			secret := setup(http.MethodPost, client.OnboardingToken)
			if (secret != "") != tc.wantKey {
				t.Fatalf("key secret present = %t, want %t", secret != "", tc.wantKey)
			}
			// Replay before retrieving the user key list, which would populate its cache.
			if setup(http.MethodPost, client.OnboardingToken) != "" {
				t.Fatal("replaying server setup returned a key")
			}
			if w := postSetup(server.XSRF.Token(strconv.Itoa(int(user.ID)))); w.Code != http.StatusOK || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
				t.Fatalf("server setup response status = %d, cache policy = %q", w.Code, w.Header().Get("Cache-Control"))
			}
			keys, err := store.Impl().RetrieveUserAPIKeys(ctx, user.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.wantKey {
				if len(keys) != 0 {
					t.Fatal("ineligible wizard created a key")
				}
				return
			}
			if len(keys) != 1 {
				t.Fatalf("created %d keys, want 1", len(keys))
			}
			key := keys[0]
			if key.Name != "Quickstart API key" || key.Scope != dbgen.ApiKeyScopePuzzle || key.OrgID != db.Int(org.ID) {
				t.Fatalf("unexpected key metadata: name=%q, scope=%q, org=%v", key.Name, key.Scope, key.OrgID)
			}
			if !key.ExpiresAt.Valid || key.Period != 365*24*time.Hour || time.Until(key.ExpiresAt.Time) < 364*24*time.Hour {
				t.Fatal("created key does not expire in one year")
			}
			if secret != db.UUIDToSecret(key.ExternalID) {
				t.Fatal("shown secret does not match the created key")
			}
		})
	}
}

func TestMoveProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org1, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(org1.UserID.Int32, "example.com"), org1)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	org2, _, err := store.Impl().CreateNewOrganization(ctx, t.Name()+"-another-org", user.ID)
	if err != nil {
		t.Fatalf("Failed to create extra org: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	form := url.Values{}
	form.Set(common.ParamCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))
	form.Set(common.ParamOrg, server.IDHasher.Encrypt(int(org2.ID)))

	req := httptest.NewRequest("POST", fmt.Sprintf("/org/%s/property/%s/move", server.IDHasher.Encrypt(int(org1.ID)), server.IDHasher.Encrypt(int(property.ID))), strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("Unexpected status code %v", resp.StatusCode)
	}

	properties, _, err := store.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org2, 0, db.MaxOrgPropertiesPageSize)
	if len(properties) != 1 || properties[0].ID != property.ID {
		t.Errorf("Property was not moved")
	}
}

func TestRetrieveProperties(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	for i := 0; i < 3*db.MaxOrgPropertiesPageSize/2; i++ {
		if _, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, fmt.Sprintf("example%v.com", i)), org); err != nil {
			t.Fatalf("Failed to create new property: %v", err)
		}
	}

	testCases := []struct {
		offset   int
		count    int
		expected int
		hasMore  bool
	}{
		{0, db.MaxOrgPropertiesPageSize, db.MaxOrgPropertiesPageSize, true},
		{0, 1, 1, true},
		{0, db.MaxOrgPropertiesPageSize * 100, db.MaxOrgPropertiesPageSize, true},
		{db.MaxOrgPropertiesPageSize, db.MaxOrgPropertiesPageSize, db.MaxOrgPropertiesPageSize / 2, false},
		{db.MaxOrgPropertiesPageSize, db.MaxOrgPropertiesPageSize/2 - 1, db.MaxOrgPropertiesPageSize/2 - 1, true},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("properties_offset_%v_count_%v", tc.offset, tc.count), func(t *testing.T) {
			properties, hasMore, err := server.Store.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org, tc.offset, tc.count)
			if err != nil {
				t.Fatal(err)
			}

			if actual := len(properties); actual != tc.expected {
				t.Errorf("Received %v properties, but expected %v", actual, tc.expected)
			}

			if hasMore != tc.hasMore {
				t.Errorf("Received %v more, but expected %v", hasMore, tc.hasMore)
			}
		})
	}
}

func TestRetrievePropertiesSorted(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}

	properties := make([]*dbgen.Property, 0, 3)
	for _, name := range []string{"Zulu", "Alpha", "Middle"} {
		params := db_tests.CreateNewPropertyParams(user.ID, strings.ToLower(name)+".example.com")
		params.Name = name
		property, _, err := server.Store.Impl().CreateNewProperty(ctx, params, org)
		if err != nil {
			t.Fatal(err)
		}
		properties = append(properties, property)
	}

	tests := []struct {
		name string
		sort db.OrgPropertiesSort
		want []int32
	}{
		{name: "DateAscending", sort: db.OrgPropertiesSortDateAscending, want: []int32{properties[0].ID, properties[1].ID, properties[2].ID}},
		{name: "DateDescending", sort: db.OrgPropertiesSortDateDescending, want: []int32{properties[2].ID, properties[1].ID, properties[0].ID}},
		{name: "NameAscending", sort: db.OrgPropertiesSortNameAscending, want: []int32{properties[1].ID, properties[2].ID, properties[0].ID}},
		{name: "NameDescending", sort: db.OrgPropertiesSortNameDescending, want: []int32{properties[0].ID, properties[2].ID, properties[1].ID}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			actual, _, err := server.Store.Impl().RetrieveOrgProperties(ctx, org, tt.sort, 0, db.MaxOrgPropertiesPageSize)
			if err != nil {
				t.Fatal(err)
			}
			if len(actual) != len(tt.want) {
				t.Fatalf("got %d properties, want %d", len(actual), len(tt.want))
			}
			for i, property := range actual {
				if property.ID != tt.want[i] {
					t.Errorf("property %d ID = %d, want %d", i, property.ID, tt.want[i])
				}
			}
		})
	}

	actual, hasMore, err := server.Store.Impl().RetrieveOrgProperties(ctx, org, db.OrgPropertiesSortNameAscending, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(actual) != 1 || actual[0].ID != properties[2].ID {
		t.Fatalf("unexpected second name-sorted property: %#v", actual)
	}
	if !hasMore {
		t.Fatal("expected a third name-sorted property")
	}
}

func TestPropertyStatsWithOnlyFailures(t *testing.T) {
	if !common.HasPropertyStatsData([]*common.TimePeriodStat{{FailedVerifiesCount: 1}}) {
		t.Fatal("a period with only failed verifications should show chart data")
	}
}

func TestGetPropertyStats(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	verifyOnlyTime := now.Add(-3 * time.Hour)
	accessRecords := []*common.AccessRecord{
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			Timestamp:  now.Add(-1 * time.Hour),
		},
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			Timestamp:  now.Add(-2 * time.Hour),
		},
	}

	if err := timeSeries.WriteAccessLogBatch(ctx, accessRecords); err != nil {
		t.Fatalf("Failed to write access log batch: %v", err)
	}

	verifyRecords := []*common.VerifyRecord{
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			PuzzleID:   1,
			Timestamp:  now.Add(-1 * time.Hour),
			Status:     int8(puzzle.VerifyNoError),
		},
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			PuzzleID:   2,
			Timestamp:  now.Add(-2 * time.Hour),
			Status:     int8(puzzle.VerifyNoError),
		},
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			PuzzleID:   3,
			Timestamp:  verifyOnlyTime,
			Status:     int8(puzzle.VerifyNoError),
		},
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			PuzzleID:   4,
			Timestamp:  verifyOnlyTime,
			Status:     int8(puzzle.InvalidSolutionError),
			UserAgent:  "go",
		},
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			PuzzleID:   5,
			Timestamp:  verifyOnlyTime,
			Status:     int8(puzzle.PuzzleExpiredError),
			UserAgent:  "php",
		},
	}

	if err := timeSeries.WriteVerifyLogBatch(ctx, verifyRecords); err != nil {
		t.Fatalf("Failed to write verify log batch: %v", err)
	}

	// Give the time series database a moment to process the writes
	time.Sleep(100 * time.Millisecond)

	// Test all time periods
	periods := []struct {
		endpoint string
		period   common.TimePeriod
	}{
		{PeriodEndpointToday, common.TimePeriodToday},
		{PeriodEndpointWeek, common.TimePeriodWeek},
		{PeriodEndpointMonth, common.TimePeriodMonth},
		{PeriodEndpointYear, common.TimePeriodYear},
	}

	for _, p := range periods {
		t.Run(p.endpoint, func(t *testing.T) {
			req := httptest.NewRequest("GET", fmt.Sprintf("/org/%s/property/%s/stats/%s",
				server.IDHasher.Encrypt(int(org.ID)),
				server.IDHasher.Encrypt(int(property.ID)),
				p.endpoint), nil)
			req.AddCookie(cookie)

			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)

			resp := w.Result()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("Unexpected status code %v for period %s", resp.StatusCode, p.endpoint)
			}

			var stats struct {
				Requested []*PropertyStatsPoint
				Verified  []*PropertyStatsPoint
				Failed    []*PropertyStatsPoint
				UserAgent json.RawMessage
			}
			if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
				t.Fatalf("Failed to decode response for period %s: %v", p.endpoint, err)
			}
			if len(stats.UserAgent) != 0 {
				t.Fatal("main chart response must not include the user agent breakdown")
			}

			// All periods should have data since records are recent and included in all periods
			if len(stats.Requested) == 0 {
				t.Errorf("Expected requested data but got none for %s period", p.endpoint)
			}

			if len(stats.Verified) != len(stats.Requested) || len(stats.Failed) != len(stats.Requested) {
				t.Fatalf("mismatched bucket counts: requested %d, verified %d, failed %d",
					len(stats.Requested), len(stats.Verified), len(stats.Failed))
			}

			var totalRequested, totalVerified, totalFailed int
			for i, pt := range stats.Requested {
				if stats.Verified[i].Date != pt.Date || stats.Failed[i].Date != pt.Date {
					t.Fatalf("misaligned verification timestamps at bucket %d", i)
				}
				totalRequested += pt.Value
				totalVerified += stats.Verified[i].Value
				totalFailed += stats.Failed[i].Value
			}

			if totalRequested != 2 {
				t.Errorf("Expected 2 total requested for %s period, got %d", p.endpoint, totalRequested)
			}

			if totalVerified != 3 {
				t.Errorf("Expected 3 total verified for %s period, got %d", p.endpoint, totalVerified)
			}

			if totalFailed != 2 {
				t.Errorf("Expected 2 total failed for %s period, got %d", p.endpoint, totalFailed)
			}

			if p.period == common.TimePeriodToday {
				verifyOnlyBucket := verifyOnlyTime.Truncate(time.Hour).Unix()
				i := slices.IndexFunc(stats.Requested, func(pt *PropertyStatsPoint) bool { return pt.Date == verifyOnlyBucket })
				if i < 0 {
					t.Fatal("missing verify-only bucket")
				}
				if stats.Requested[i].Value != 0 || stats.Verified[i].Value != 1 || stats.Failed[i].Value != 2 {
					t.Errorf("verify-only bucket: got %d requested, %d verified, %d failed, want 0, 1, 2",
						stats.Requested[i].Value, stats.Verified[i].Value, stats.Failed[i].Value)
				}
			}

			if p.period == common.TimePeriodWeek {
				// ClickHouse fills empty days; the in-memory store only returns days with records.
				const day = 24 * time.Hour
				const secondsPerDay = int64(day / time.Second)
				minBuckets, maxBuckets := 7, 8
				if _, ok := timeSeries.(*db.MemoryTimeSeries); ok {
					firstDay := verifyOnlyTime.Truncate(day)
					lastDay := accessRecords[0].Timestamp.Truncate(day)
					minBuckets = int(lastDay.Sub(firstDay)/day) + 1
					maxBuckets = minBuckets
				}
				for _, pt := range stats.Requested {
					if pt.Date%secondsPerDay != 0 {
						t.Errorf("Week requested bucket %d not aligned to UTC midnight", pt.Date)
					}
				}
				for _, pt := range stats.Verified {
					if pt.Date%secondsPerDay != 0 {
						t.Errorf("Week verified bucket %d not aligned to UTC midnight", pt.Date)
					}
				}
				if n := len(stats.Requested); n < minBuckets || n > maxBuckets {
					t.Errorf("Week requested bucket count = %d, want %d-%d daily buckets", n, minBuckets, maxBuckets)
				}
				if n := len(stats.Verified); n < minBuckets || n > maxBuckets {
					t.Errorf("Week verified bucket count = %d, want %d-%d daily buckets", n, minBuckets, maxBuckets)
				}
			}
		})
	}
}

func TestPropertyRuleCountsByID(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	property, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	day := today.AddDate(0, 0, -1)
	weekStart, _ := db.PropertyRuleStatsStart(today, common.TimePeriodWeek)
	for _, ids := range [][]int32{{5, 6, 0, -1, -2}, {5, -1, math.MaxInt32, math.MinInt32}} {
		var records []*common.AccessRecord
		for i, id := range ids {
			records = append(records, &common.AccessRecord{
				UserID:     user.ID,
				OrgID:      org.ID,
				PropertyID: property.ID,
				RuleID:     id,
				Timestamp:  day.Add(time.Duration(i+1) * time.Hour),
			})
		}
		if err := timeSeries.WriteAccessLogBatch(ctx, records); err != nil {
			t.Fatal(err)
		}
	}
	want := map[int32]uint64{5: 2, 6: 1, math.MaxInt32: 1}
	if ts, ok := timeSeries.(*db.TimeSeriesDB); ok {
		var clientSide, bot, unmatched uint64
		err := ts.Clickhouse.QueryRowContext(ctx, `SELECT
			sumIf(count, toInt32(rule_id) = -1), sumIf(count, toInt32(rule_id) = -2), sumIf(count, rule_id = 0)
			FROM privatecaptcha.rules_logs_1d WHERE property_id = ? AND timestamp = ?`, property.ID, day).
			Scan(&clientSide, &bot, &unmatched)
		if err != nil {
			t.Fatal(err)
		}
		if clientSide != 2 || bot != 1 || unmatched != 0 {
			t.Fatalf("stored counts: client-side=%d bot=%d unmatched=%d, want 2/1/0", clientSide, bot, unmatched)
		}

		// Before migration 21, customer rule counts were stored without a rule ID.
		if _, err := ts.Clickhouse.ExecContext(ctx, `INSERT INTO privatecaptcha.rules_logs_1d
			(user_id, org_id, property_id, timestamp, count, rule_id) VALUES (?, ?, ?, ?, 7, 0)`,
			user.ID, org.ID, property.ID, day); err != nil {
			t.Fatal(err)
		}
		want[0] = 7
	}
	points, err := timeSeries.RetrievePropertyRuleStatsByPeriod(ctx, user.ID, org.ID, property.ID, weekStart)
	if err != nil {
		t.Fatal(err)
	}
	if len(points) != len(want) {
		t.Fatalf("got %d points, want %d: %+v", len(points), len(want), points)
	}
	counts := make(map[int32]uint64)
	for _, point := range points {
		if !point.Timestamp.Equal(day) {
			t.Errorf("unexpected day %v, want %v", point.Timestamp, day)
		}
		counts[point.RuleID] = point.Count
	}
	if !maps.Equal(counts, want) {
		t.Errorf("got counts %v, want %v", counts, want)
	}

	t.Run("CacheAndInvalidation", func(t *testing.T) {
		if _, ok := timeSeries.(*db.TimeSeriesDB); !ok {
			t.Skip("requires ClickHouse")
		}
		checkRuleCount := func(period common.TimePeriod, want uint64) {
			t.Helper()
			from, _ := db.PropertyRuleStatsStart(today, period)
			points, err := timeSeries.RetrievePropertyRuleStatsByPeriod(ctx, user.ID, org.ID, property.ID, from)
			if err != nil {
				t.Fatal(err)
			}
			var count uint64
			for _, point := range points {
				if point.RuleID == 5 {
					count += point.Count
				}
			}
			if count != want {
				t.Errorf("rule 5 count for %v = %d, want %d", period, count, want)
			}
		}
		points, err := timeSeries.RetrievePropertyRuleStatsByPeriod(ctx, user.ID, org.ID+1, property.ID, weekStart)
		if err != nil || len(points) != 0 {
			t.Fatalf("read under different org returned %v, %v; want no data", points, err)
		}
		checkRuleCount(common.TimePeriodWeek, 2)
		if err := timeSeries.WriteAccessLogBatch(ctx, []*common.AccessRecord{{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			RuleID:     5,
			Timestamp:  day.Add(3 * time.Hour),
		}}); err != nil {
			t.Fatal(err)
		}
		checkRuleCount(common.TimePeriodWeek, 2)  // Warm cache.
		checkRuleCount(common.TimePeriodMonth, 3) // Cold cache for a different period.
		checkRuleCount(common.TimePeriodToday, 3)
		checkRuleCount(common.TimePeriodYear, 3)

		if err := timeSeries.DeletePropertiesData(ctx, []int32{property.ID}); err != nil {
			t.Fatal(err)
		}
		checkRuleCount(common.TimePeriodWeek, 0)
		checkRuleCount(common.TimePeriodMonth, 0)
		checkRuleCount(common.TimePeriodToday, 0)
		checkRuleCount(common.TimePeriodYear, 0)
	})
}

func TestGetPropertyUserAgentStats(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	ts, ok := timeSeries.(*db.TimeSeriesDB)
	if !ok {
		t.Skip("requires ClickHouse")
	}
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	property, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(mux)
	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, mux, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	expiresAt := now.Add(12 * time.Hour)
	insertDaily := func(date time.Time, orgID, propertyID int32, browser, os, device string, major, count int) {
		t.Helper()
		if _, err := ts.Clickhouse.ExecContext(ctx, `INSERT INTO privatecaptcha.puzzle_stats_user_agent_daily
			(expires_on, user_id, org_id, property_id, browser, os, device, browser_major, issued_puzzles)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, date.Format(time.DateOnly), user.ID, orgID, propertyID, browser, os, device, major, count); err != nil {
			t.Fatal(err)
		}
	}
	for i, browser := range []string{"Chrome", "Firefox", "Safari", "Edge", "Opera", "Vivaldi", "Brave", "Chromium"} {
		insertDaily(now.AddDate(0, 0, -3), org.ID, property.ID, browser, "Linux", "Desktop", 1, 8-i)
	}
	insertDaily(now.AddDate(0, 0, -3), org.ID, property.ID, "Chrome", "Android", "Mobile", 2, 1)
	insertDaily(now.AddDate(0, 0, -3), org.ID, property.ID+1, "Unrelated", "Linux", "Desktop", 1, 99)
	insertDaily(now.AddDate(0, 0, -3), org.ID+1, property.ID, "Old org", "Linux", "Desktop", 1, 99)
	insertDaily(now.AddDate(0, 0, -14), org.ID, property.ID, "Safari", "iOS", "Mobile", 1, 10)
	// The same client on a different day and device still counts once.
	insertDaily(now.AddDate(0, 0, -90), org.ID, property.ID, "Firefox", "Linux", "Tablet", 1, 20)
	// An in-progress finalization can leave data in both the daily and recent tables.
	insertDaily(expiresAt, org.ID, property.ID, "Chrome", "Android", "Mobile", 2, 1)
	if err := ts.WriteAccessLogBatch(ctx, []*common.AccessRecord{{
		UserID:     user.ID,
		OrgID:      org.ID,
		PropertyID: property.ID,
		PuzzleID:   uint64(property.ID),
		Timestamp:  now,
		ExpiresAt:  expiresAt,
		Browser:    "Chrome",
		OS:         "Android",
		Device:     "Mobile",
	}}); err != nil {
		t.Fatal(err)
	}

	type bucket struct {
		Name  string
		Count uint64
	}
	for _, tc := range []struct {
		period                  string
		uniqueClients           uint64
		browsers, oses, devices []bucket
	}{
		{"24h", 1, []bucket{{"Chrome", 1}}, []bucket{{"Android", 1}}, []bucket{{"Mobile", 1}}},
		{"7d", 10, []bucket{{"Chrome", 10}, {"Firefox", 7}, {"Safari", 6}, {"Edge", 5}, {"Opera", 4}, {"Other", 6}},
			[]bucket{{"Linux", 36}, {"Android", 2}}, []bucket{{"Desktop", 36}, {"Mobile", 2}}},
		{"30d", 11, []bucket{{"Safari", 16}, {"Chrome", 10}, {"Firefox", 7}, {"Edge", 5}, {"Opera", 4}, {"Other", 6}},
			[]bucket{{"Linux", 36}, {"iOS", 10}, {"Android", 2}}, []bucket{{"Desktop", 36}, {"Mobile", 12}}},
		{"1y", 11, []bucket{{"Firefox", 27}, {"Safari", 16}, {"Chrome", 10}, {"Edge", 5}, {"Opera", 4}, {"Other", 6}},
			[]bucket{{"Linux", 56}, {"iOS", 10}, {"Android", 2}}, []bucket{{"Desktop", 36}, {"Tablet", 20}, {"Mobile", 12}}},
	} {
		fetch := func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/org/%s/property/%s/uastats/%s",
				server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID)), tc.period), nil)
			req.AddCookie(cookie)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("got status %d, want 200", w.Code)
			}
			var stats struct {
				Browsers, OSes, Devices []bucket
				UniqueClients           uint64
				Requested, Verified     json.RawMessage
			}
			if err := json.Unmarshal(w.Body.Bytes(), &stats); err != nil {
				t.Fatal(err)
			}
			if len(stats.Requested) != 0 || len(stats.Verified) != 0 {
				t.Error("breakdown response must not include the main chart data")
			}
			if stats.UniqueClients != tc.uniqueClients {
				t.Errorf("got %d unique clients, want %d", stats.UniqueClients, tc.uniqueClients)
			}
			if !slices.Equal(stats.Browsers, tc.browsers) || !slices.Equal(stats.OSes, tc.oses) || !slices.Equal(stats.Devices, tc.devices) {
				t.Errorf("unexpected breakdown: %+v; want browsers %v, OSes %v, devices %v", stats, tc.browsers, tc.oses, tc.devices)
			}
		}
		t.Run(tc.period, fetch)
		if tc.period == "1y" {
			// Fresh database data must not replace the cached breakdown before its TTL.
			insertDaily(now.AddDate(0, 0, -180), org.ID, property.ID, "New data", "Linux", "Desktop", 1, 100)
			if err := ts.DropCache(ctx, "property_user_agent_stats"); err != nil {
				t.Fatal(err)
			}
			t.Run("cached year", fetch)
		}
	}

	t.Run("CachedEmptyMainChart", func(t *testing.T) {
		emptyProperty, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "empty.example.com"), org)
		if err != nil {
			t.Fatal(err)
		}
		insertDaily(now, org.ID, emptyProperty.ID, "Chrome", "Linux", "Desktop", 1, 2)

		get := func(endpoint string, response any) {
			t.Helper()
			req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/org/%s/property/%s/%s/24h",
				server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(emptyProperty.ID)), endpoint), nil)
			req.AddCookie(cookie)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("%s: got status %d, want 200", endpoint, w.Code)
			}
			if err := json.Unmarshal(w.Body.Bytes(), response); err != nil {
				t.Fatal(err)
			}
		}
		var breakdown PropertyUserAgentStatsResponse
		get(common.UserAgentStatsEndpoint, &breakdown)
		if len(breakdown.Browsers) != 1 || breakdown.Browsers[0].Count != 2 {
			t.Fatalf("expected available breakdown on main chart cache miss, got %+v", breakdown)
		}

		var main PropertyStatsResponse
		get(common.StatsEndpoint, &main)
		if len(main.Requested) != 0 || len(main.Verified) != 0 || len(main.Failed) != 0 {
			t.Fatalf("expected an empty main chart, got %+v", main)
		}
		get(common.UserAgentStatsEndpoint, &breakdown)
		if breakdown.UniqueClients != 0 || len(breakdown.Browsers) != 0 || len(breakdown.OSes) != 0 || len(breakdown.Devices) != 0 {
			t.Fatalf("expected an empty breakdown after the empty main chart was cached, got %+v", breakdown)
		}
		var requesters PropertyRequesterStatsResponse
		get(common.RequesterStatsEndpoint, &requesters)
		if requesters.UniqueClients != 0 || requesters.UniqueNetworks != 0 || len(requesters.Requesters) != 0 {
			t.Fatalf("expected no published requesters, got %+v", requesters)
		}
	})
}

func TestGetPropertyRequesterStats(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ts, ok := timeSeries.(*db.TimeSeriesDB)
	if !ok {
		t.Skip("requires ClickHouse")
	}
	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	property, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(mux)
	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, mux, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}
	fetch := func(period string, status int, clients, networks uint64) []common.RequesterStat {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/org/%s/property/%s/reqstats/%s",
			server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID)), period), nil)
		req.AddCookie(cookie)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("%s: got status %d, want %d", period, w.Code, status)
		}
		var data PropertyRequesterStatsResponse
		if status == http.StatusOK {
			if strings.Contains(w.Body.String(), `"failed":`) {
				t.Error("unexpected failed count in requester response")
			}
			if err := json.Unmarshal(w.Body.Bytes(), &data); err != nil || data.Requesters == nil {
				t.Fatalf("invalid requester response: %s (%v)", w.Body, err)
			}
			if data.UniqueClients != clients || data.UniqueNetworks != networks {
				t.Errorf("%s: got %d clients and %d networks, want %d and %d", period, data.UniqueClients, data.UniqueNetworks, clients, networks)
			}
		}
		return data.Requesters
	}
	fetch("invalid", http.StatusBadRequest, 0, 0)

	today := time.Now().UTC().Truncate(24 * time.Hour)
	insert := func(days int, orgID, propID int32, version, family, prefix, issued, attempted, verified int) {
		t.Helper()
		_, err := ts.Clickhouse.ExecContext(ctx, `INSERT INTO privatecaptcha.puzzle_stats_finalized
			(expires_on, user_id, org_id, property_id, os, browser, browser_major, ip_family, ip_prefix,
			 issued_puzzles, attempted_puzzles, successful_puzzles)
			VALUES (?, ?, ?, ?, 'Linux', 'Firefox', ?, ?, ?, ?, ?, ?)`,
			today.AddDate(0, 0, -days).Format(time.DateOnly), user.ID, orgID, propID, version, family, prefix, issued, attempted, verified)
		if err != nil {
			t.Fatal(err)
		}
	}
	insert(0, org.ID, property.ID, 1, 4, 1, 1000, 0, 0)
	insert(8, org.ID, property.ID, 1, 4, 1, 1000, 0, 0)
	insert(1, org.ID+1, property.ID, 1, 4, 1, 1000, 0, 0)
	insert(1, org.ID, property.ID+1, 1, 4, 1, 1000, 0, 0)
	insert(1, org.ID, property.ID, 120, 4, 0xc00002, 10, 5, 5)
	insert(1, org.ID, property.ID, 120, 4, 0xc00003, 10, 0, 0)
	// Requests without a network still contribute to the denominator for both kinds of requester.
	insert(1, org.ID, property.ID, 120, 0, 0, 1, 0, 0)
	insert(1, org.ID, property.ID, 121, 6, 0x20010db8abcd, 2, 2, 0)
	rows := fetch("24h", http.StatusOK, 2, 2)
	if len(rows) != 4 || rows[0].OS != "Linux" || rows[0].Browser != "Firefox" || rows[0].BrowserMajor != 120 ||
		rows[0].Issued != 21 || rows[0].Verified != 5 || rows[1].Issued != 2 || rows[1].Verified != 0 ||
		rows[0].RequestShare != 21.0/23 || rows[2].RequestShare != 20.0/23 ||
		rows[2].Network != "192.0.0.0/16" || rows[2].Issued != 20 || rows[3].Network != "2001:db8::/32" {
		t.Fatalf("unexpected daily requesters: %+v", rows)
	}
	if other, err := ts.RetrievePropertyRequesterStats(ctx, user.ID+1, org.ID, property.ID, common.TimePeriodToday); err != nil || len(other) != 0 {
		t.Fatalf("unexpected requesters for another owner: %+v, %v", other, err)
	}
	// The network view can be published before the client view.
	if _, err := ts.Clickhouse.ExecContext(ctx, `INSERT INTO privatecaptcha.puzzle_stats_ip_daily
		(expires_on, user_id, org_id, property_id, ip_family, ip_prefix, issued_puzzles)
		VALUES (?, ?, ?, ?, 4, 1, 3)`, today.AddDate(0, 0, -1).Format(time.DateOnly), user.ID, org.ID, property.ID+2); err != nil {
		t.Fatal(err)
	}
	partial, err := ts.RetrievePropertyRequesterStats(ctx, user.ID, org.ID, property.ID+2, common.TimePeriodToday)
	if err != nil || len(partial) != 1 || partial[0].RequestShare != 1 {
		t.Fatalf("expected a full share for the only published network, got %+v, %v", partial, err)
	}
	for i := range 6 {
		insert(7, org.ID, property.ID, i+1, 4, 0xa0000+i*256, 100, 50, 50)
	}
	// Only published daily counts contribute, even if recent outcomes for the day still exist.
	insert(2, org.ID, property.ID, 120, 4, 0xc00002, 7, 1, 1)
	if _, err := ts.Clickhouse.ExecContext(ctx, `INSERT INTO privatecaptcha.puzzle_outcomes_recent
		SELECT toDate(?), toUInt32(?), toUInt64(42), argMaxState(toUInt32(?), toUInt8(1)),
			argMaxState(toUInt32(?), toUInt8(1)), maxState(toUInt64(0)), maxState(toUInt8(4)), maxState(toUInt64(0xc00002)),
			maxState('Firefox'), maxState(toUInt16(120)), maxState('Linux'), maxState('Desktop'), maxState(toUInt8(1)),
			sumMapState([toUInt8(0), toUInt8(1)], [toUInt64(1), toUInt64(2)])`,
		today.AddDate(0, 0, -2).Format(time.DateOnly), property.ID, user.ID, org.ID); err != nil {
		t.Fatal(err)
	}
	rows = fetch("7d", http.StatusOK, 8, 8)
	if len(rows) != 10 {
		t.Fatalf("expected both groups of five, got %+v", rows)
	}
	for i := range 5 {
		client, network := rows[i], rows[i+5]
		if client.BrowserMajor != uint16(i+1) || network.Network != fmt.Sprintf("10.%d.0.0/16", i) ||
			client.RequestShare != 100.0/630 || network.RequestShare != 100.0/630 {
			t.Fatalf("unexpected weekly requesters: %+v, %+v", client, network)
		}
	}
	insert(3, org.ID, property.ID, 99, 4, 1, 1000, 0, 0)
	if err := ts.DropCache(ctx, "property_requester_stats"); err != nil {
		t.Fatal(err)
	}
	if cached := fetch("7d", http.StatusOK, 8, 8); !slices.Equal(cached, rows) {
		t.Fatalf("expected cached requesters, got %+v", cached)
	}
	insert(180, org.ID, property.ID, 98, 4, 0xcb0071, 1900, 1000, 500)
	insert(180, org.ID, property.ID, 97, 4, 0xcb0072, 100, 0, 0)
	insert(180, org.ID, property.ID+1, 97, 4, 0xcb0071, 5000, 4000, 3000)
	for _, tc := range []struct {
		period            string
		total             float64
		clients, networks uint64
	}{
		{"30d", 2630, 9, 9},
		{"1y", 4630, 11, 10},
	} {
		rows := fetch(tc.period, http.StatusOK, tc.clients, tc.networks)
		if len(rows) != 10 {
			t.Fatalf("%s: expected both groups of five, got %+v", tc.period, rows)
		}
		for _, row := range rows {
			if row.RequestShare != float64(row.Issued)/tc.total {
				t.Errorf("%s: incorrect share of %.0f requests: %+v", tc.period, tc.total, row)
			}
		}
	}
}

func TestGetPropertyRuleStats(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	day := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	var accessRecords []*common.AccessRecord
	var evictedRuleIDs []int32
	addMatches := func(id int32, date time.Time, count int) {
		for i := 0; i < count; i++ {
			accessRecords = append(accessRecords, &common.AccessRecord{
				UserID:     user.ID,
				OrgID:      org.ID,
				PropertyID: property.ID,
				RuleID:     id,
				Timestamp:  date.Add(time.Duration(i+1) * time.Minute),
			})
		}
	}
	for i := 1; i <= 7; i++ {
		name := fmt.Sprintf("Rule %d", i)
		params := &dbgen.CreateDifficultyRuleParams{
			Name:              name,
			CreatorID:         db.Int(user.ID),
			ConditionProperty: dbgen.RuleConditionPropertyAlways,
			ConditionOperator: dbgen.RuleConditionOperatorEquals,
			ActionProperty:    dbgen.RuleActionPropertyBreak,
			Terminal:          true,
			Enabled:           true,
		}
		if i == 1 || i == 3 || i == 5 {
			params.OrgID = db.Int(org.ID)
		} else {
			params.PropertyID = db.Int(property.ID)
		}
		rule, _, err := store.Impl().CreateDifficultyRule(ctx, user, params)
		if err != nil {
			t.Fatal(err)
		}
		if i == 2 || i == 3 || i == 5 {
			evictedRuleIDs = append(evictedRuleIDs, rule.ID)
		}
		addMatches(rule.ID, day, 8-i)
		if i == 7 {
			addMatches(rule.ID, day.AddDate(0, 0, -14), 9)
			addMatches(rule.ID, day.AddDate(0, 0, -180), 10)
		}
	}
	// Rule 1 is cached individually, Rule 2 only in the raw property list,
	// and Rules 3 and 5 still exist in Postgres but are absent from both caches.
	if _, err := store.Impl().RetrieveDifficultyRulesByPropertyIDs(ctx, map[int32]uint{property.ID: 1}); err != nil {
		t.Fatal(err)
	}
	for _, id := range evictedRuleIDs {
		if !cache.Delete(ctx, db.DifficultyRuleCacheKey(id)) {
			t.Fatalf("expected rule %d in individual cache before eviction", id)
		}
	}
	addMatches(0, day, 1)   // No rule matched.
	addMatches(-1, day, 11) // System rules must not displace customer rules or contribute to Other.

	if err := timeSeries.WriteAccessLogBatch(ctx, accessRecords); err != nil {
		t.Fatalf("Failed to write access log batch: %v", err)
	}

	periods := []struct {
		endpoint string
		names    []string
		counts   []uint64
	}{
		{PeriodEndpointToday, []string{"Rule 1", "Rule 2", "Unknown Rule #1", "Rule 4", "Unknown Rule #2", "Other"}, []uint64{7, 6, 5, 4, 3, 3}},
		{PeriodEndpointWeek, []string{"Rule 1", "Rule 2", "Unknown Rule #1", "Rule 4", "Unknown Rule #2", "Other"}, []uint64{7, 6, 5, 4, 3, 3}},
		{PeriodEndpointMonth, []string{"Rule 7", "Rule 1", "Rule 2", "Unknown Rule #1", "Rule 4", "Other"}, []uint64{10, 7, 6, 5, 4, 5}},
		{PeriodEndpointYear, []string{"Rule 7", "Rule 1", "Rule 2", "Unknown Rule #1", "Rule 4", "Other"}, []uint64{20, 7, 6, 5, 4, 5}},
	}

	for _, p := range periods {
		t.Run(p.endpoint, func(t *testing.T) {
			req := httptest.NewRequest("GET", fmt.Sprintf("/org/%s/property/%s/rulestats/%s",
				server.IDHasher.Encrypt(int(org.ID)),
				server.IDHasher.Encrypt(int(property.ID)),
				p.endpoint), nil)
			req.AddCookie(cookie)

			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)

			resp := w.Result()
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("Unexpected status code %v for period %s", resp.StatusCode, p.endpoint)
			}

			var stats PropertyRuleStatsResponse
			if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
				t.Fatalf("Failed to decode response for period %s: %v", p.endpoint, err)
			}

			if len(stats.Series) != len(p.names) {
				t.Fatalf("got series %+v, want %v", stats.Series, p.names)
			}
			counts := make([]uint64, len(stats.Series))
			for _, point := range stats.Data {
				if point.Series < 0 || point.Series >= len(counts) {
					t.Fatalf("invalid point series: %+v", point)
				}
				counts[point.Series] += uint64(point.Value)
			}
			var wantTotal uint64
			for i, series := range stats.Series {
				if series.Name != p.names[i] || series.Index != i || counts[i] != p.counts[i] {
					t.Errorf("series %d = %+v with %d matches, want %q with %d", i, series, counts[i], p.names[i], p.counts[i])
				}
				wantTotal += p.counts[i]
			}
			var total uint64
			for _, point := range stats.Usage {
				total += uint64(point.Value)
			}
			if total != wantTotal {
				t.Errorf("got %d matches, want %d", total, wantTotal)
			}
			switch p.endpoint {
			case PeriodEndpointToday:
				if len(stats.Usage) != 1 || stats.Usage[0].Date != day.Unix() {
					t.Errorf("expected yesterday's bucket, got %+v", stats.Usage)
				}
			case PeriodEndpointYear:
				if len(stats.Usage) < 6 || len(stats.Usage) > 13 || time.Unix(stats.Usage[0].Date, 0).UTC().Day() != 1 {
					t.Errorf("expected monthly buckets, got %+v", stats.Usage)
				}
			default:
				if len(stats.Usage) < 7 {
					t.Errorf("expected zero-filled days, got %d", len(stats.Usage))
				}
			}
		})
	}
	for _, id := range evictedRuleIDs {
		if _, err := cache.Get(ctx, db.DifficultyRuleCacheKey(id)); err != db.ErrCacheMiss {
			t.Errorf("rule %d cache lookup after report: got %v, want cache miss", id, err)
		}
	}
}

func TestGetOrgProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", fmt.Sprintf("/org/%s/property/%s", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))), nil)
	req.AddCookie(cookie)
	req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))

	w := httptest.NewRecorder()

	renderCtx, dbProperty, err := server.getOrgProperty(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if renderCtx == nil {
		t.Fatal("Expected render context to be populated, got nil")
	}

	if dbProperty == nil {
		t.Fatal("Expected property to be populated, got nil")
	}

	if dbProperty.ID != property.ID {
		t.Errorf("Expected property ID to be %d, got %d", property.ID, dbProperty.ID)
	}

	if renderCtx.Property == nil {
		t.Fatal("Expected Property in render context to be populated, got nil")
	}

	if !renderCtx.CanEdit {
		t.Error("Expected CanEdit to be true for property creator")
	}
}

func TestGetOrgPropertySettings(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	params := db_tests.CreateNewPropertyParams(user.ID, "example.com")
	params.EdgeTokenValidityInterval = time.Hour
	property, _, err := server.Store.Impl().CreateNewProperty(ctx, params, org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", fmt.Sprintf("/org/%s/property/%s/tab/settings", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))), nil)
	req.AddCookie(cookie)
	req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))

	w := httptest.NewRecorder()

	renderCtx, auditEvent, err := server.getOrgPropertySettings(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if renderCtx == nil {
		t.Fatal("Expected render context to be populated, got nil")
	}

	if renderCtx.Tab != propertySettingsTabIndex {
		t.Errorf("Expected tab to be %d, got %d", propertySettingsTabIndex, renderCtx.Tab)
	}
	if renderCtx.EdgeWidgetStartMode != "click" {
		t.Fatalf("missing edge settings did not use defaults: %q", renderCtx.EdgeWidgetStartMode)
	}

	if auditEvent == nil {
		t.Error("Expected audit event to be populated")
	}
}

func TestGetOrgPropertySettingsOrgOwner(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	owner, org1, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"_owner", testPlan)
	if err != nil {
		t.Fatalf("Failed to create owner account: %v", err)
	}

	// owner also owns a second org so there is a valid move target
	org2, _, err := store.Impl().CreateNewOrganization(ctx, t.Name()+"-another-org", owner.ID)
	if err != nil {
		t.Fatalf("Failed to create extra org: %v", err)
	}

	// a member (distinct from the org owner) creates the property within the owner's org,
	// so property.CreatorID == member.ID and property.OrgOwnerID == owner.ID
	member, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"_member", testPlan)
	if err != nil {
		t.Fatalf("Failed to create member account: %v", err)
	}
	if _, err := store.Impl().InviteUserToOrg(ctx, owner, org1, member); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Impl().JoinOrg(ctx, org1.ID, member); err != nil {
		t.Fatal(err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx,
		db_tests.CreateNewPropertyParams(member.ID, "get-org-property-settings-owner.example.com"), org1)
	if err != nil {
		t.Fatalf("Failed to create property: %v", err)
	}

	if property.CreatorID.Int32 != member.ID {
		t.Fatalf("expected property.CreatorID to be member (%d), got %d", member.ID, property.CreatorID.Int32)
	}
	if property.OrgOwnerID.Int32 != owner.ID {
		t.Fatalf("expected property.OrgOwnerID to be owner (%d), got %d", owner.ID, property.OrgOwnerID.Int32)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	t.Run("OrgOwnerNonCreator", func(t *testing.T) {
		cookie, err := portal_tests.AuthenticateSuite(ctx, owner.Email, srv, server.XSRF, server.Sessions)
		if err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest("GET", fmt.Sprintf("/org/%s/property/%s/tab/settings", server.IDHasher.Encrypt(int(org1.ID)), server.IDHasher.Encrypt(int(property.ID))), nil)
		req.AddCookie(cookie)
		req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org1.ID)))
		req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))

		w := httptest.NewRecorder()
		renderCtx, auditEvent, err := server.getOrgPropertySettings(w, req)
		if err != nil {
			t.Fatalf("Expected no error, got: %v", err)
		}
		if renderCtx == nil {
			t.Fatal("Expected render context to be populated, got nil")
		}
		if renderCtx.Tab != propertySettingsTabIndex {
			t.Errorf("Expected tab to be %d, got %d", propertySettingsTabIndex, renderCtx.Tab)
		}
		if !renderCtx.CanMove {
			t.Error("Expected org owner (non-creator) to be able to move the property, got CanMove=false")
		}
		if len(renderCtx.Orgs) == 0 {
			t.Error("Expected org owner (non-creator) to see move target orgs, got empty Orgs")
		}
		if auditEvent == nil {
			t.Error("Expected audit event to be populated")
		}
	})

	t.Run("Creator", func(t *testing.T) {
		cookie, err := portal_tests.AuthenticateSuite(ctx, member.Email, srv, server.XSRF, server.Sessions)
		if err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest("GET", fmt.Sprintf("/org/%s/property/%s/tab/settings", server.IDHasher.Encrypt(int(org1.ID)), server.IDHasher.Encrypt(int(property.ID))), nil)
		req.AddCookie(cookie)
		req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org1.ID)))
		req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))

		w := httptest.NewRecorder()
		renderCtx, _, err := server.getOrgPropertySettings(w, req)
		if err != nil {
			t.Fatalf("Expected no error, got: %v", err)
		}
		if renderCtx == nil {
			t.Fatal("Expected render context to be populated, got nil")
		}
		if !renderCtx.CanMove {
			t.Error("Expected property creator to be able to move the property, got CanMove=false")
		}
		if len(renderCtx.Orgs) == 0 {
			t.Error("Expected property creator to see move target orgs, got empty Orgs")
		}
	})

	// sanity-check the unused org was created and is distinct from the property's org
	if org2.ID == org1.ID {
		t.Fatalf("expected distinct orgs, both are %d", org1.ID)
	}
}

func TestGetPropertyDashboard(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", fmt.Sprintf("/org/%s/property/%s", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))), nil)
	req.AddCookie(cookie)
	req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))

	w := httptest.NewRecorder()

	viewModel, err := server.getPropertyDashboard(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	if viewModel.View != propertyDashboardTemplate {
		t.Errorf("Expected view to be %s, got %s", propertyDashboardTemplate, viewModel.View)
	}
}

func TestGetPropertyReportsTab(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", fmt.Sprintf("/org/%s/property/%s/tab/reports", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))), nil)
	req.AddCookie(cookie)
	req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))

	w := httptest.NewRecorder()

	viewModel, err := server.getPropertyReportsTab(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	if viewModel.View != propertyDashboardReportsTemplate {
		t.Errorf("Expected view to be %s, got %s", propertyDashboardReportsTemplate, viewModel.View)
	}
}

func TestGetPropertySettingsTab(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", fmt.Sprintf("/org/%s/property/%s/tab/settings", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))), nil)
	req.AddCookie(cookie)
	req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))

	w := httptest.NewRecorder()

	viewModel, err := server.getPropertySettingsTab(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	if viewModel.View != propertyDashboardSettingsTemplate {
		t.Errorf("Expected view to be %s, got %s", propertyDashboardSettingsTemplate, viewModel.View)
	}

	if len(viewModel.AuditEvents) == 0 {
		t.Error("Expected AuditEvents to be populated")
	}
}

func TestGetPropertyIntegrationsTab(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", fmt.Sprintf("/org/%s/property/%s/tab/integrations", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))), nil)
	req.AddCookie(cookie)
	req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))

	w := httptest.NewRecorder()

	viewModel, err := server.getPropertyIntegrationsTab(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	if viewModel.View != propertyDashboardIntegrationsTemplate {
		t.Errorf("Expected view to be %s, got %s", propertyDashboardIntegrationsTemplate, viewModel.View)
	}
}

func TestGetPropertyAuditLogsTab(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", fmt.Sprintf("/org/%s/property/%s/tab/events", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))), nil)
	req.AddCookie(cookie)
	req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))

	w := httptest.NewRecorder()

	viewModel, err := server.getPropertyAuditLogsTab(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	if viewModel.View != propertyDashboardAuditLogsTemplate {
		t.Errorf("Expected view to be %s, got %s", propertyDashboardAuditLogsTemplate, viewModel.View)
	}
}

func TestDeleteProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("DELETE", fmt.Sprintf("/org/%s/property/%s/delete", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))), nil)
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("Unexpected status code %v", resp.StatusCode)
	}

	properties, _, err := store.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org, 0, db.MaxOrgPropertiesPageSize)
	if err != nil {
		t.Fatal(err)
	}

	if len(properties) != 0 {
		t.Error("Property should have been deleted")
	}
}

func TestGrowthLevelToIndex(t *testing.T) {
	tests := []struct {
		level    dbgen.DifficultyGrowth
		expected int
	}{
		{dbgen.DifficultyGrowthConstant, 0},
		{dbgen.DifficultyGrowthSlow, 1},
		{dbgen.DifficultyGrowthMedium, 2},
		{dbgen.DifficultyGrowthFast, 3},
		{dbgen.DifficultyGrowth("unknown"), 2},
	}

	for _, tt := range tests {
		t.Run(string(tt.level), func(t *testing.T) {
			result := growthLevelToIndex(tt.level)
			if result != tt.expected {
				t.Errorf("growthLevelToIndex(%s) = %d, want %d", tt.level, result, tt.expected)
			}
		})
	}
}

func TestGrowthLevelFromIndex(t *testing.T) {
	ctx := t.Context()
	tests := []struct {
		index    string
		expected dbgen.DifficultyGrowth
	}{
		{"0", dbgen.DifficultyGrowthConstant},
		{"1", dbgen.DifficultyGrowthSlow},
		{"2", dbgen.DifficultyGrowthMedium},
		{"3", dbgen.DifficultyGrowthFast},
		{"99", dbgen.DifficultyGrowthMedium},
		{"-1", dbgen.DifficultyGrowthMedium},
		{"invalid", dbgen.DifficultyGrowthMedium},
	}

	for _, tt := range tests {
		t.Run(tt.index, func(t *testing.T) {
			result := growthLevelFromValue(ctx, tt.index)
			if result != tt.expected {
				t.Errorf("growthLevelFromValue(%s) = %s, want %s", tt.index, result, tt.expected)
			}
		})
	}
}

func TestParseMaxReplayCount(t *testing.T) {
	ctx := t.Context()
	tests := []struct {
		value    string
		expected int32
	}{
		{"1", 1},
		{"100", 100},
		{"1000000", 1000000},
		{"0", 1},
		{"-1", 1},
		{"2000000", 1000000},
		{"invalid", 1},
		{"", 1},
	}

	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			result := parseMaxReplayCount(ctx, tt.value)
			if result != tt.expected {
				t.Errorf("parseMaxReplayCount(%s) = %d, want %d", tt.value, result, tt.expected)
			}
		})
	}
}

func TestDifficultyLevelFromValue(t *testing.T) {
	ctx := t.Context()
	tests := []struct {
		value    string
		minLevel int
		maxLevel int
		expected common.DifficultyLevel
	}{
		{"5", 1, 10, 5},
		{"1", 1, 10, 1},
		{"10", 1, 10, 10},
		{"0", 1, 10, common.DifficultyLevelMedium},
		{"-1", 1, 10, common.DifficultyLevelMedium},
		{"invalid", 1, 10, common.DifficultyLevelMedium},
		{"3", 5, 10, 5},
		{"15", 1, 10, 10},
		{"50", 1, 10, 10},
	}

	for i, tt := range tests {
		t.Run(fmt.Sprintf("case_%d", i), func(t *testing.T) {
			result := difficultyLevelFromValue(ctx, tt.value, tt.minLevel, tt.maxLevel)
			if result != tt.expected {
				t.Errorf("difficultyLevelFromValue(%s, %d, %d) = %d, want %d", tt.value, tt.minLevel, tt.maxLevel, result, tt.expected)
			}
		})
	}
}

type echoPuzzleCapture struct {
	*portal_tests.StubPuzzleEngine
	puzzle puzzle.Puzzle
}

func (e *echoPuzzleCapture) Write(_ context.Context, p puzzle.Puzzle, _ []byte, _ http.ResponseWriter) error {
	e.puzzle = p
	return nil
}

func TestEchoPuzzle(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	user, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}
	previousEngine := server.PuzzleEngine
	capture := &echoPuzzleCapture{StubPuzzleEngine: &portal_tests.StubPuzzleEngine{}}
	server.PuzzleEngine = capture
	t.Cleanup(func() { server.PuzzleEngine = previousEngine })

	req := httptest.NewRequest("GET", "/echopuzzle/5", nil)
	req.AddCookie(cookie)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected status 200, got %d", w.Code)
	}
	if capture.puzzle == nil {
		t.Fatal("portal echo issued no puzzle")
	}
	body, err := capture.puzzle.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if len(body) != 47 || body[0] != 1 || capture.puzzle.Challenge() != puzzle.ChallengeBlake2b || !capture.puzzle.IsStub() {
		t.Fatalf("portal echo puzzle = %+v, bytes = %x; want Blake v1 stub", capture.puzzle, body)
	}
}

func TestPropertyEndpointsInvalidPathArg(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	orgID := server.IDHasher.Encrypt(int(org.ID))

	prop, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(org.UserID.Int32, t.Name()+".example.com"), org)
	if err != nil {
		t.Fatalf("Failed to create property: %v", err)
	}
	propertyID := server.IDHasher.Encrypt(int(prop.ID))

	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))

	tests := []struct {
		name     string
		method   string
		path     string
		wantCode int
	}{
		{"GetPropertyDashboardInvalidProperty", "GET", fmt.Sprintf("/org/%s/property/invalid-id", orgID), http.StatusSeeOther},
		{"GetPropertySettingsInvalidProperty", "GET", fmt.Sprintf("/org/%s/property/invalid-id/tab/settings", orgID), http.StatusSeeOther},
		{"GetPropertyReportsInvalidProperty", "GET", fmt.Sprintf("/org/%s/property/invalid-id/tab/reports", orgID), http.StatusSeeOther},
		{"GetPropertyIntegrationsInvalidProperty", "GET", fmt.Sprintf("/org/%s/property/invalid-id/tab/integrations", orgID), http.StatusSeeOther},
		{"GetPropertyAuditLogsInvalidProperty", "GET", fmt.Sprintf("/org/%s/property/invalid-id/tab/events", orgID), http.StatusSeeOther},
		{"GetPropertyStatsInvalidProperty", "GET", fmt.Sprintf("/org/%s/property/invalid-id/stats/24h", orgID), http.StatusBadRequest},
		{"GetPropertyRuleStatsInvalidProperty", "GET", fmt.Sprintf("/org/%s/property/invalid-id/rulestats/7d", orgID), http.StatusBadRequest},
		{"GetPropertyNewRuleInvalidProperty", "GET", fmt.Sprintf("/org/%s/property/invalid-id/rules/new", orgID), http.StatusSeeOther},
		{"PostPropertyNewRuleInvalidProperty", "POST", fmt.Sprintf("/org/%s/property/invalid-id/rules/new", orgID), http.StatusSeeOther},
		{"GetPropertyEditRuleInvalidRule", "GET", fmt.Sprintf("/org/%s/property/%s/rules/invalid-rule/edit", orgID, propertyID), http.StatusSeeOther},
		{"PostPropertyEditRuleInvalidRule", "POST", fmt.Sprintf("/org/%s/property/%s/rules/invalid-rule/edit", orgID, propertyID), http.StatusSeeOther},
		{"PostPropertyMoveRuleInvalidRule", "POST", fmt.Sprintf("/org/%s/property/%s/rules/invalid-rule/move", orgID, propertyID), http.StatusSeeOther},
		{"DeletePropertyRuleInvalidRule", "DELETE", fmt.Sprintf("/org/%s/property/%s/rules/invalid-rule/delete", orgID, propertyID), http.StatusSeeOther},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var req *http.Request
			switch tc.method {
			case "POST":
				form := url.Values{}
				form.Set(common.ParamCSRFToken, csrfToken)
				req = httptest.NewRequest(tc.method, tc.path, strings.NewReader(form.Encode()))
				req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
			case "DELETE":
				req = httptest.NewRequest(tc.method, tc.path, nil)
				req.Header.Set(common.HeaderCSRFToken, csrfToken)
			default:
				req = httptest.NewRequest(tc.method, tc.path, nil)
			}
			req.AddCookie(cookie)

			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)

			if w.Code != tc.wantCode {
				t.Errorf("%s: got status %d, want %d", tc.name, w.Code, tc.wantCode)
			}
		})
	}
}

func TestPropertyEndpointsWrongOwnership(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	owner, org1, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"_owner", testPlan)
	if err != nil {
		t.Fatalf("Failed to create owner account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(owner.ID, "example-wrong-owner.com"), org1)
	if err != nil {
		t.Fatalf("Failed to create property: %v", err)
	}

	user2, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"_intruder", testPlan)
	if err != nil {
		t.Fatalf("Failed to create intruder account: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user2.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	org1ID := server.IDHasher.Encrypt(int(org1.ID))
	propertyID := server.IDHasher.Encrypt(int(property.ID))
	csrfToken := server.XSRF.Token(strconv.Itoa(int(user2.ID)))

	tests := []struct {
		name     string
		method   string
		path     string
		wantCode int
		useCSRF  bool
	}{
		{"GetPropertyDashboardWrongOwner", "GET", fmt.Sprintf("/org/%s/property/%s", org1ID, propertyID), http.StatusSeeOther, false},
		{"GetPropertySettingsWrongOwner", "GET", fmt.Sprintf("/org/%s/property/%s/tab/settings", org1ID, propertyID), http.StatusSeeOther, false},
		{"GetPropertyReportsWrongOwner", "GET", fmt.Sprintf("/org/%s/property/%s/tab/reports", org1ID, propertyID), http.StatusSeeOther, false},
		{"GetPropertyRulesWrongOwner", "GET", fmt.Sprintf("/org/%s/property/%s/tab/rules", org1ID, propertyID), http.StatusSeeOther, false},
		{"DeletePropertyWrongOwner", "DELETE", fmt.Sprintf("/org/%s/property/%s/delete", org1ID, propertyID), http.StatusSeeOther, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.AddCookie(cookie)
			if tc.useCSRF {
				req.Header.Set(common.HeaderCSRFToken, csrfToken)
			}

			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)

			if w.Code != tc.wantCode {
				t.Errorf("%s: got status %d, want %d", tc.name, w.Code, tc.wantCode)
			}
		})
	}
}

func TestPropertyEndpointsMissingSubscription(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewBareAccount(ctx, store, t.Name())
	if err != nil {
		t.Fatalf("Failed to create account without subscription: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	orgID := server.IDHasher.Encrypt(int(org.ID))
	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))

	t.Run("PostNewPropertyMissingSubscription", func(t *testing.T) {
		form := url.Values{}
		form.Set(common.ParamCSRFToken, csrfToken)
		form.Set(common.ParamName, "NewPropertyNoSubscription")
		form.Set(common.ParamDomain, "nosub.example.com")
		form.Set(common.ParamIgnoreError, "true")

		req := httptest.NewRequest("POST", fmt.Sprintf("/org/%s/property/new", orgID), strings.NewReader(form.Encode()))
		req.AddCookie(cookie)
		req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
		req.SetPathValue(common.ParamOrg, orgID)

		w := httptest.NewRecorder()
		viewModel, err := server.postNewOrgProperty(w, req)
		if err != nil {
			t.Fatal(err)
		}
		if viewModel == nil {
			t.Fatal("Expected ViewModel, got nil")
		}

		renderCtx, ok := viewModel.Model.(*propertyWizardRenderContext)
		if !ok {
			t.Fatalf("Expected *propertyWizardRenderContext, got %T", viewModel.Model)
		}
		if renderCtx.ErrorMessage != activeSubscriptionForPropertyError {
			t.Errorf("Expected subscription error %q, got %q", activeSubscriptionForPropertyError, renderCtx.ErrorMessage)
		}
	})
}

func TestPropertyEndpointsInvalidFormArgs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example-form-test.com"), org)
	if err != nil {
		t.Fatalf("Failed to create property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	orgID := server.IDHasher.Encrypt(int(org.ID))
	propertyID := server.IDHasher.Encrypt(int(property.ID))
	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))

	t.Run("PutPropertyInvalidName", func(t *testing.T) {
		form := url.Values{}
		form.Set(common.ParamCSRFToken, csrfToken)
		form.Set(common.ParamName, "")
		form.Set(common.ParamDifficulty, "5")
		form.Set(common.ParamGrowth, "2")

		req := httptest.NewRequest("PUT", fmt.Sprintf("/org/%s/property/%s/edit", orgID, propertyID), strings.NewReader(form.Encode()))
		req.AddCookie(cookie)
		req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("Expected status OK, got %d", w.Code)
		}
	})

	t.Run("PostNewPropertyInvalidDomain", func(t *testing.T) {
		form := url.Values{}
		form.Set(common.ParamCSRFToken, csrfToken)
		form.Set(common.ParamName, "ValidName")
		form.Set(common.ParamDomain, "localhost")

		req := httptest.NewRequest("POST", fmt.Sprintf("/org/%s/property/new", orgID), strings.NewReader(form.Encode()))
		req.AddCookie(cookie)
		req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
		req.SetPathValue(common.ParamOrg, orgID)

		w := httptest.NewRecorder()
		viewModel, err := server.postNewOrgProperty(w, req)
		if err != nil {
			t.Fatal(err)
		}
		if viewModel == nil {
			t.Fatal("Expected ViewModel, got nil")
		}

		renderCtx, ok := viewModel.Model.(*propertyWizardRenderContext)
		if !ok {
			t.Fatalf("Expected *propertyWizardRenderContext, got %T", viewModel.Model)
		}
		if want := common.StatusPropertyDomainLocalhostError.String(); renderCtx.DomainError != want {
			t.Errorf("Expected domain error %q, got %q", want, renderCtx.DomainError)
		}
	})

	t.Run("PostNewPropertyEmptyName", func(t *testing.T) {
		form := url.Values{}
		form.Set(common.ParamCSRFToken, csrfToken)
		form.Set(common.ParamName, "")
		form.Set(common.ParamDomain, "valid.example.com")
		form.Set(common.ParamIgnoreError, "true")

		req := httptest.NewRequest("POST", fmt.Sprintf("/org/%s/property/new", orgID), strings.NewReader(form.Encode()))
		req.AddCookie(cookie)
		req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Errorf("Expected status OK, got %d", w.Code)
		}
	})
}

func TestMovePropertyInvalidPathArgs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "move-invalid.com"), org)
	if err != nil {
		t.Fatalf("Failed to create property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	orgID := server.IDHasher.Encrypt(int(org.ID))
	propertyID := server.IDHasher.Encrypt(int(property.ID))
	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))

	tests := []struct {
		name     string
		path     string
		formBody url.Values
		wantCode int
	}{
		{
			name: "MovePropertyInvalidOrgParam",
			path: fmt.Sprintf("/org/%s/property/%s/move", orgID, propertyID),
			formBody: url.Values{
				common.ParamOrg: {"invalid-org-id"},
			},
			wantCode: http.StatusSeeOther,
		},
		{
			name: "MovePropertyToSameOrg",
			path: fmt.Sprintf("/org/%s/property/%s/move", orgID, propertyID),
			formBody: url.Values{
				common.ParamOrg: {orgID},
			},
			wantCode: http.StatusBadRequest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.formBody.Set(common.ParamCSRFToken, csrfToken)

			req := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.formBody.Encode()))
			req.AddCookie(cookie)
			req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)

			if w.Code != tc.wantCode {
				t.Errorf("%s: got status %d, want %d", tc.name, w.Code, tc.wantCode)
			}
		})
	}
}

func TestMovePropertyInvalidForm(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "move-form-invalid.com"), org)
	if err != nil {
		t.Fatalf("Failed to create property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	orgID := server.IDHasher.Encrypt(int(org.ID))
	propertyID := server.IDHasher.Encrypt(int(property.ID))
	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))

	tests := []struct {
		name     string
		path     string
		formBody url.Values
		wantCode int
	}{
		{
			name:     "MovePropertyMissingOrgParam",
			path:     fmt.Sprintf("/org/%s/property/%s/move", orgID, propertyID),
			formBody: url.Values{
				// Missing org param
			},
			wantCode: http.StatusSeeOther,
		},
		{
			name: "MovePropertyEmptyOrgParam",
			path: fmt.Sprintf("/org/%s/property/%s/move", orgID, propertyID),
			formBody: url.Values{
				common.ParamOrg: {""},
			},
			wantCode: http.StatusSeeOther,
		},
		{
			name: "MovePropertyNonexistentOrg",
			path: fmt.Sprintf("/org/%s/property/%s/move", orgID, propertyID),
			formBody: url.Values{
				common.ParamOrg: {server.IDHasher.Encrypt(999999)},
			},
			wantCode: http.StatusBadRequest,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.formBody.Set(common.ParamCSRFToken, csrfToken)

			req := httptest.NewRequest("POST", tc.path, strings.NewReader(tc.formBody.Encode()))
			req.AddCookie(cookie)
			req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)

			if w.Code != tc.wantCode {
				t.Errorf("%s: got status %d, want %d", tc.name, w.Code, tc.wantCode)
			}
		})
	}
}

// runOrgMemberPropertyCreationPortalTest is the common test logic for portal property creation by org member
func runOrgMemberPropertyCreationPortalTest(t *testing.T, memberSubscrParams *dbgen.CreateSubscriptionParams) {
	t.Helper()
	ctx := t.Context()

	owner, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"_owner", testPlan)
	if err != nil {
		t.Fatalf("Failed to create owner account: %v", err)
	}

	member, _, err := db_tests.CreateNewAccountForTestEx(ctx, store, t.Name()+"_member", memberSubscrParams)
	if err != nil {
		t.Fatalf("Failed to create member account: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, member.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	orgID := server.IDHasher.Encrypt(int(org.ID))
	csrfToken := server.XSRF.Token(strconv.Itoa(int(member.ID)))
	propertyName := t.Name() + "Property"

	form := url.Values{}
	form.Set(common.ParamCSRFToken, csrfToken)
	form.Set(common.ParamName, propertyName)
	form.Set(common.ParamDomain, t.Name()+".example.com")
	form.Set(common.ParamIgnoreError, "true")

	// Step 1: Verify that non-member cannot create properties in the org
	req := httptest.NewRequest("POST", fmt.Sprintf("/org/%s/property/new", orgID), strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp := w.Result()
	// Portal redirects to error page on failure
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("Expected redirect status for non-member, got %v. Body: %s", resp.StatusCode, w.Body.String())
	}
	location, err := resp.Location()
	if err != nil {
		t.Fatalf("Expected redirect response but got error: %v", err)
	}
	if !strings.Contains(location.String(), "error") {
		t.Fatalf("Expected redirect to error page for non-member, got: %s", location.String())
	}

	// Step 2: Invite member to org
	if _, err := store.Impl().InviteUserToOrg(ctx, owner, org, member); err != nil {
		t.Fatalf("Failed to invite member to org: %v", err)
	}

	// Step 3: Verify that invited (but not joined) member cannot create properties
	req = httptest.NewRequest("POST", fmt.Sprintf("/org/%s/property/new", orgID), strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp = w.Result()
	// Portal redirects to error page on failure
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("Expected redirect status for invited but not joined member, got %v. Body: %s", resp.StatusCode, w.Body.String())
	}
	location, err = resp.Location()
	if err != nil {
		t.Fatalf("Expected redirect response but got error: %v", err)
	}
	if !strings.Contains(location.String(), "error") {
		t.Fatalf("Expected redirect to error page for invited but not joined member, got: %s", location.String())
	}

	// Step 4: Member joins the org
	if _, err := store.Impl().JoinOrg(ctx, org.ID, member); err != nil {
		t.Fatalf("Failed for member to join org: %v", err)
	}

	// Step 5: Now member should be able to create properties in org where owner has subscription
	req = httptest.NewRequest("POST", fmt.Sprintf("/org/%s/property/new", orgID), strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp = w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Expected OK status code, got %v. Body: %s", resp.StatusCode, w.Body.String())
	}

	// Step 6: Verify properties were created by the member
	properties, _, err := store.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org, 0, db.MaxOrgPropertiesPageSize)
	if err != nil {
		t.Fatal(err)
	}

	if count := len(properties); count != 1 {
		t.Errorf("Unexpected number of properties in org: %v", count)
	} else {
		if properties[0].Name != propertyName {
			t.Errorf("Unexpected property name: %v", properties[0].Name)
		}
		if properties[0].CreatorID.Int32 != member.ID {
			t.Errorf("Property was not created by member: creatorID=%v, memberID=%v", properties[0].CreatorID.Int32, member.ID)
		}
	}
}

func TestOrgMemberWithExpiredTrialCanCreateProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	// Create subscription params with expired trial
	subscrParams := db_tests.CreateNewSubscriptionParams(testPlan)
	subscrParams.TrialEndsAt = db.Timestampz(time.Now().UTC().AddDate(0, 0, -7)) // Trial ended 7 days ago

	runOrgMemberPropertyCreationPortalTest(t, subscrParams)
}

func TestOrgMemberWithNilSubscriptionCanCreateProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	runOrgMemberPropertyCreationPortalTest(t, nil)
}

func TestGetPropertyDashboardAllTabs(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "tabs-example.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	tabs := []struct {
		name string
		tab  string
	}{
		{"Reports", common.ReportsEndpoint},
		{"Integrations", common.IntegrationsEndpoint},
		{"Settings", common.SettingsEndpoint},
		{"Events", common.EventsEndpoint},
		{"Rules", common.RulesEndpoint},
		{"Default", ""},
		{"Unknown", "unknown-tab"},
	}

	for _, tc := range tabs {
		t.Run(tc.name, func(t *testing.T) {
			path := fmt.Sprintf("/org/%s/property/%s", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID)))
			if tc.tab != "" {
				path += "?" + common.ParamTab + "=" + tc.tab
			}

			req := httptest.NewRequest("GET", path, nil)
			req.AddCookie(cookie)
			req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
			req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))

			w := httptest.NewRecorder()
			viewModel, err := server.getPropertyDashboard(w, req)
			if err != nil {
				t.Fatalf("Expected no error for tab '%s', got: %v", tc.tab, err)
			}

			if viewModel == nil {
				t.Fatalf("Expected ViewModel for tab '%s', got nil", tc.tab)
			}

			if viewModel.View != propertyDashboardTemplate {
				t.Errorf("Expected view to be %s for tab '%s', got %s", propertyDashboardTemplate, tc.tab, viewModel.View)
			}
		})
	}
}

func TestNewPropertyAuditLogsArray(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	// Create property
	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "prop-audit.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	// Update property to create more audit logs
	if updated, _, _ := server.Store.Impl().UpdateProperty(ctx, org, user, &dbgen.UpdatePropertyParams{
		ID:               property.ID,
		Name:             "Updated Property",
		Level:            db.Int2(int16(common.DifficultyLevelMedium)),
		Growth:           dbgen.DifficultyGrowthMedium,
		ValidityInterval: 6 * time.Hour,
		AllowSubdomains:  false,
		AllowLocalhost:   false,
		MaxReplayCount:   1,
	}); !updated.Enabled {
		// it's a bit unrelated to this test, but useful
		t.Error("Property was disabled by update")
	}

	// Retrieve property audit logs
	logs, err := store.Impl().RetrievePropertyAuditLogs(ctx, property, 100)
	if err != nil {
		t.Fatalf("Failed to retrieve property audit logs: %v", err)
	}

	if len(logs) == 0 {
		t.Skip("No audit logs found for property - skipping test")
	}

	// Test newPropertyAuditLogs
	result := server.newPropertyAuditLogs(ctx, user, logs)

	if len(result) == 0 {
		t.Error("Expected non-empty result from newPropertyAuditLogs")
	}

	// Verify each log has expected fields
	for i, ul := range result {
		if ul.Time == "" {
			t.Errorf("Audit log %d: Expected Time to be set", i)
		}
		if ul.UserName == "" {
			t.Errorf("Audit log %d: Expected UserName to be set", i)
		}
	}
}

func TestPutPropertyCannotEdit(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()

	// Create owner
	owner, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"_owner", testPlan)
	if err != nil {
		t.Fatalf("Failed to create owner account: %v", err)
	}

	// Create property under owner
	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(owner.ID, "edit-restrict.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	// Create non-owner member and add to org
	member, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"_member", testPlan)
	if err != nil {
		t.Fatalf("Failed to create member account: %v", err)
	}

	_, err = store.Impl().InviteUserToOrg(ctx, owner, org, member)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.Impl().JoinOrg(ctx, org.ID, member)
	if err != nil {
		t.Fatal(err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	// Authenticate as member (not owner or property creator)
	cookie, err := portal_tests.AuthenticateSuite(ctx, member.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	csrfToken := server.XSRF.Token(strconv.Itoa(int(member.ID)))

	// Try to edit property
	form := url.Values{}
	form.Set(common.ParamCSRFToken, csrfToken)
	form.Set(common.ParamName, "Updated Name By Member")
	form.Set(common.ParamDifficulty, "100")
	form.Set(common.ParamGrowth, "2")
	form.Set(common.ParamValidityInterval, "4")

	req := httptest.NewRequest("PUT", fmt.Sprintf("/org/%s/property/%s", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))), strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
	req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))

	w := httptest.NewRecorder()
	viewModel, err := server.putProperty(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel, got nil")
	}

	// Should have error message about permissions
	renderCtx, ok := viewModel.Model.(*propertySettingsRenderContext)
	if !ok {
		t.Fatalf("Expected Model to be *propertySettingsRenderContext, got %T", viewModel.Model)
	}

	if renderCtx.ErrorMessage == "" {
		t.Error("Expected ErrorMessage to be set for permission denial")
	}
	if viewModel.View != propertySettingsBasicFormTemplate {
		t.Fatalf("basic settings view = %q, want %q", viewModel.View, propertySettingsBasicFormTemplate)
	}
	form.Set(common.ParamEdgeTokenValidityInterval, "4")
	form.Set(common.ParamEdgeWidgetStartMode, "load")
	edgeReq := httptest.NewRequest(http.MethodPut, req.URL.Path, strings.NewReader(form.Encode()))
	edgeReq.AddCookie(cookie)
	edgeReq.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
	edgeReq.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	edgeReq.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))
	edgeView, err := server.putPropertyEdgeSettings(httptest.NewRecorder(), edgeReq)
	if err != nil || edgeView.Model.(*edgePropertySettingsRenderContext).ErrorMessage == "" {
		t.Fatalf("member was allowed to edit edge settings: %+v, err=%v", edgeView, err)
	}
}

func TestPutPropertyChangeDifficulty(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "difficulty-test.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))

	// Change difficulty to a new value
	newDifficulty := int(common.DifficultyLevelSmall) + 10
	form := url.Values{}
	form.Set(common.ParamCSRFToken, csrfToken)
	form.Set(common.ParamName, property.Name)
	form.Set(common.ParamDifficulty, strconv.Itoa(newDifficulty))
	form.Set(common.ParamGrowth, "2")
	form.Set(common.ParamValidityInterval, "4")

	req := httptest.NewRequest("PUT", fmt.Sprintf("/org/%s/property/%s", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))), strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
	req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))

	w := httptest.NewRecorder()
	viewModel, err := server.putProperty(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel, got nil")
	}

	// Should have success message
	renderCtx, ok := viewModel.Model.(*propertySettingsRenderContext)
	if !ok {
		t.Fatalf("Expected Model to be *propertySettingsRenderContext, got %T", viewModel.Model)
	}

	if renderCtx.SuccessMessage == "" {
		t.Error("Expected SuccessMessage to be set after updating property")
	}
	if viewModel.View != propertySettingsBasicFormTemplate {
		t.Fatalf("basic settings view = %q, want %q", viewModel.View, propertySettingsBasicFormTemplate)
	}
}

func TestPutPropertyRenameOnlyPreservesOutOfDifficultyRange(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	cases := []struct {
		name        string
		storedLevel int16
		submitDiff  string
		newName     string
		wantLevel   int16
		wantUpdate  bool
	}{
		{name: "HighBandRenameOnly", storedLevel: 220, submitDiff: "200", newName: "renamed", wantLevel: 220, wantUpdate: true},
		{name: "LowBandRenameOnly", storedLevel: 72, submitDiff: "136", newName: "renamed", wantLevel: 72, wantUpdate: true},
		{name: "HighBandDifficultyChange", storedLevel: 220, submitDiff: "180", newName: "renamed", wantLevel: 180, wantUpdate: true},
		{name: "InRangeRenameOnly", storedLevel: 168, submitDiff: "168", newName: "renamed", wantLevel: 168, wantUpdate: true},
		{name: "HighBandNoChange", storedLevel: 220, submitDiff: "200", newName: "", wantLevel: 220, wantUpdate: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			user, org, err := db_tests.CreateNewAccountForTest(ctx, store, "PutPropertyRange"+tc.name, testPlan)
			if err != nil {
				t.Fatalf("Failed to create account: %v", err)
			}

			params := db_tests.CreateNewPropertyParams(user.ID, "difficulty-clamp-"+tc.name+".com")
			params.Level = db.Int2(tc.storedLevel)
			property, _, err := server.Store.Impl().CreateNewProperty(ctx, params, org)
			if err != nil {
				t.Fatalf("Failed to create new property: %v", err)
			}
			if property.Level.Int16 != tc.storedLevel {
				t.Fatalf("Setup failed: stored Level = %d, want %d", property.Level.Int16, tc.storedLevel)
			}

			srv := http.NewServeMux()
			server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)
			cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
			if err != nil {
				t.Fatal(err)
			}
			csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))

			submitName := property.Name
			if tc.newName != "" {
				submitName = property.Name + "-" + tc.newName
			}

			form := url.Values{}
			form.Set(common.ParamCSRFToken, csrfToken)
			form.Set(common.ParamName, submitName)
			form.Set(common.ParamDifficulty, tc.submitDiff)
			form.Set(common.ParamGrowth, "2")
			form.Set(common.ParamValidityInterval, "4")

			req := httptest.NewRequest("PUT", fmt.Sprintf("/org/%s/property/%s",
				server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))),
				strings.NewReader(form.Encode()))
			req.AddCookie(cookie)
			req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
			req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
			req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))

			w := httptest.NewRecorder()
			viewModel, err := server.putProperty(w, req)
			if err != nil {
				t.Fatalf("Expected no error, got: %v", err)
			}
			if viewModel == nil {
				t.Fatal("Expected ViewModel, got nil")
			}

			renderCtx, ok := viewModel.Model.(*propertySettingsRenderContext)
			if !ok {
				t.Fatalf("Expected Model to be *propertySettingsRenderContext, got %T", viewModel.Model)
			}

			if tc.wantUpdate && renderCtx.SuccessMessage == "" {
				t.Error("Expected SuccessMessage to be set after updating property")
			}
			if !tc.wantUpdate && renderCtx.SuccessMessage != "" {
				t.Errorf("Expected no update, but SuccessMessage was set: %q", renderCtx.SuccessMessage)
			}

			props, _, err := store.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org, 0, db.MaxOrgPropertiesPageSize)
			if err != nil {
				t.Fatalf("Failed to retrieve properties: %v", err)
			}

			var fetched *dbgen.Property
			for _, p := range props {
				if p.ID == property.ID {
					fetched = p
					break
				}
			}
			if fetched == nil {
				t.Fatalf("Property %d not found after update", property.ID)
			}

			if fetched.Level.Int16 != tc.wantLevel {
				t.Errorf("Stored Level corrupted: got %d, want %d", fetched.Level.Int16, tc.wantLevel)
			}

			if tc.newName != "" {
				wantName := property.Name + "-" + tc.newName
				if fetched.Name != wantName {
					t.Errorf("Property name not renamed: got %q, want %q", fetched.Name, wantName)
				}
			} else if fetched.Name != property.Name {
				t.Errorf("Property name changed unexpectedly: got %q, want %q", fetched.Name, property.Name)
			}
		})
	}
}

func TestPutPropertyEnableReplayWithDefaultCount(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	// Verifies that checking "Accept repeated solutions" (allow_replay) enables
	// replay even when the accompanying max_replay_count is left at the
	// disabled value of 1 (or empty). Before the fix, this combination was a
	// silent no-op: the handler persisted 1 and the checkbox reverted to
	// unchecked. After the fix, the checkbox intent is honored and a
	// replay-enabling count (2) is persisted.
	cases := []struct {
		name            string
		allowReplay     bool
		replayCount     string
		newName         string
		initialCount    int32
		wantAllowReplay bool
		wantStoredCount int32
		wantUpdate      bool
	}{
		{name: "NoRenameCountOne", allowReplay: true, replayCount: "1", newName: "", initialCount: 1, wantAllowReplay: true, wantStoredCount: 2, wantUpdate: true},
		{name: "NoRenameCountEmpty", allowReplay: true, replayCount: "", newName: "", initialCount: 1, wantAllowReplay: true, wantStoredCount: 2, wantUpdate: true},
		{name: "RenameCountOne", allowReplay: true, replayCount: "1", newName: "renamed", initialCount: 1, wantAllowReplay: true, wantStoredCount: 2, wantUpdate: true},
		{name: "EnableExplicitCount", allowReplay: true, replayCount: "5", newName: "", initialCount: 1, wantAllowReplay: true, wantStoredCount: 5, wantUpdate: true},
		{name: "DisableReplay", allowReplay: false, replayCount: "", newName: "", initialCount: 2, wantAllowReplay: false, wantStoredCount: 1, wantUpdate: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			user, org, err := db_tests.CreateNewAccountForTest(ctx, store, "EnableReplay"+tc.name, testPlan)
			if err != nil {
				t.Fatalf("Failed to create account: %v", err)
			}

			params := db_tests.CreateNewPropertyParams(user.ID, "replay-"+tc.name+".com")
			params.MaxReplayCount = tc.initialCount
			property, _, err := server.Store.Impl().CreateNewProperty(ctx, params, org)
			if err != nil {
				t.Fatalf("Failed to create new property: %v", err)
			}
			if property.MaxReplayCount != tc.initialCount {
				t.Fatalf("Setup failed: stored MaxReplayCount = %d, want %d", property.MaxReplayCount, tc.initialCount)
			}

			srv := http.NewServeMux()
			server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)
			cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
			if err != nil {
				t.Fatal(err)
			}
			csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))

			submitName := property.Name
			if tc.newName != "" {
				submitName = property.Name + "-" + tc.newName
			}

			form := url.Values{}
			form.Set(common.ParamCSRFToken, csrfToken)
			form.Set(common.ParamName, submitName)
			form.Set(common.ParamDifficulty, strconv.Itoa(int(property.Level.Int16)))
			form.Set(common.ParamGrowth, strconv.Itoa(growthLevelToIndex(property.Growth)))
			form.Set(common.ParamValidityInterval, strconv.Itoa(puzzle.ValidityIntervalToIndex(property.ValidityInterval)))
			if tc.allowReplay {
				form.Set(common.ParamAllowReplay, "on")
			}
			form.Set(common.ParamMaxReplayCount, tc.replayCount)

			req := httptest.NewRequest("PUT", fmt.Sprintf("/org/%s/property/%s",
				server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))),
				strings.NewReader(form.Encode()))
			req.AddCookie(cookie)
			req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
			req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
			req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))

			w := httptest.NewRecorder()
			viewModel, err := server.putProperty(w, req)
			if err != nil {
				t.Fatalf("Expected no error, got: %v", err)
			}
			if viewModel == nil {
				t.Fatal("Expected ViewModel, got nil")
			}

			renderCtx, ok := viewModel.Model.(*propertySettingsRenderContext)
			if !ok {
				t.Fatalf("Expected Model to be *propertySettingsRenderContext, got %T", viewModel.Model)
			}

			if tc.wantUpdate && renderCtx.SuccessMessage == "" {
				t.Error("Expected SuccessMessage to be set after updating property")
			}
			if !tc.wantUpdate && renderCtx.SuccessMessage != "" {
				t.Errorf("Expected no update, but SuccessMessage was set: %q", renderCtx.SuccessMessage)
			}

			if renderCtx.Property.AllowReplay != tc.wantAllowReplay {
				t.Errorf("AllowReplay = %v, want %v", renderCtx.Property.AllowReplay, tc.wantAllowReplay)
			}
			if renderCtx.Property.MaxReplayCount != int(tc.wantStoredCount) {
				t.Errorf("MaxReplayCount = %d, want %d", renderCtx.Property.MaxReplayCount, tc.wantStoredCount)
			}

			persisted, err := store.Impl().GetCachedPropertyByID(ctx, property.ID)
			if err != nil {
				t.Fatalf("Failed to fetch persisted property: %v", err)
			}
			if persisted.MaxReplayCount != tc.wantStoredCount {
				t.Errorf("persisted MaxReplayCount = %d, want %d", persisted.MaxReplayCount, tc.wantStoredCount)
			}
		})
	}
}

func TestPutPropertyEdgeSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	property, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "edge-settings.example.com"), org)
	if err != nil {
		t.Fatal(err)
	}
	if property.EdgeTokenValidityInterval != 0 {
		t.Fatalf("default TTL = %v", property.EdgeTokenValidityInterval)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privateDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	previous := server.EdgeTokens
	edgeConfig := config.NewBaseConfig(config.NewEnvConfig(func(string) string { return "" }))
	edgeConfig.Add(config.NewStaticValue(common.EdgeTokenSigningPrivateKeyKey, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER}))))
	edgeConfig.Add(config.NewStaticValue(common.EdgeTokenSigningPublicKeyKey, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER}))))
	server.EdgeTokens = api.NewEdgeTokenSigner("", edgeConfig)
	if err := server.EdgeTokens.Update(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { server.EdgeTokens = previous }()
	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)
	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{}
	form.Set(common.ParamCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))
	form.Set(common.ParamName, property.Name)
	form.Set(common.ParamDifficulty, strconv.Itoa(int(property.Level.Int16)))
	form.Set(common.ParamGrowth, strconv.Itoa(growthLevelToIndex(property.Growth)))
	form.Set(common.ParamValidityInterval, strconv.Itoa(puzzle.ValidityIntervalToIndex(property.ValidityInterval)))
	form.Set(common.ParamEdgeTokenValidityInterval, "4")
	form.Set(common.ParamEdgeWidgetStartMode, "load")
	req := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/org/%s/property/%s", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))), strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
	req.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	req.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))
	w := httptest.NewRecorder()
	view, err := server.putPropertyEdgeSettings(w, req)
	if err != nil {
		t.Fatal(err)
	}
	model := view.Model.(*edgePropertySettingsRenderContext)
	if model.SuccessMessage == "" || model.Property.EdgeTokenValidityInterval != 4 || model.EdgeWidgetStartMode != "load" {
		t.Fatalf("portal update: %+v", model)
	}
	if view.View != propertySettingsEdgeFormTemplate {
		t.Fatalf("edge settings view = %q, want %q", view.View, propertySettingsEdgeFormTemplate)
	}
	if len(view.AuditEvents) != 2 || view.AuditEvents[1].TableName != db.TableNameEdgeSettings {
		t.Fatalf("edge settings audit events = %+v", view.AuditEvents)
	}
	updated, err := store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
	if err != nil || updated.EdgeTokenValidityInterval != time.Hour || updated.Name != property.Name || updated.Level != property.Level {
		t.Fatalf("stored TTL = %v, err = %v", updated, err)
	}
	edge, err := store.Impl().RetrieveEdgeSettingsBySitekey(ctx, db.UUIDToSiteKey(property.ExternalID), false)
	if err != nil || edge.EdgeWidgetStartMode != "load" {
		t.Fatalf("stored edge settings = %+v, err=%v", edge, err)
	}

	for _, handler := range []string{"edge", "basic"} {
		for _, invalid := range []string{"missing", "", "invalid", "-1", strconv.Itoa(len(puzzle.ValidityDurations) + 1), "+0", "00"} {
			if handler == "basic" && invalid == "missing" {
				continue
			}
			t.Run(handler+" rejects validity "+invalid, func(t *testing.T) {
				form.Set(common.ParamEdgeTokenValidityInterval, invalid)
				if invalid == "missing" {
					form.Del(common.ParamEdgeTokenValidityInterval)
				}
				form.Set(common.ParamEdgeWidgetStartMode, "click")
				invalidReq := httptest.NewRequest(http.MethodPut, req.URL.Path, strings.NewReader(form.Encode()))
				invalidReq.AddCookie(cookie)
				invalidReq.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
				invalidReq.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
				invalidReq.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))
				var invalidView *ViewModel
				var err error
				if handler == "edge" {
					invalidView, err = server.putPropertyEdgeSettings(httptest.NewRecorder(), invalidReq)
				} else {
					invalidView, err = server.putProperty(httptest.NewRecorder(), invalidReq)
				}
				if err != nil {
					t.Fatal(err)
				}
				var errorMessage string
				switch model := invalidView.Model.(type) {
				case *edgePropertySettingsRenderContext:
					errorMessage = model.ErrorMessage
				case *propertySettingsRenderContext:
					errorMessage = model.ErrorMessage
				}
				if errorMessage == "" || len(invalidView.AuditEvents) != 0 {
					t.Errorf("malformed validity was accepted: %+v", invalidView)
				}
				stored, err := store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
				if err != nil || stored.EdgeTokenValidityInterval != time.Hour {
					t.Fatalf("malformed validity changed edge lifetime: %+v, err=%v", stored, err)
				}
				settings, err := store.Impl().RetrieveEdgeSettingsBySitekey(ctx, db.UUIDToSiteKey(property.ExternalID), false)
				if err != nil || settings.EdgeWidgetStartMode != "load" {
					t.Fatalf("malformed validity changed widget settings: %+v, err=%v", settings, err)
				}
			})
		}
	}
	form.Set(common.ParamEdgeTokenValidityInterval, "4")
	form.Set(common.ParamEdgeWidgetStartMode, "auto")
	invalidReq := httptest.NewRequest(http.MethodPut, req.URL.Path, strings.NewReader(form.Encode()))
	invalidReq.AddCookie(cookie)
	invalidReq.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
	invalidReq.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	invalidReq.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))
	view, err = server.putPropertyEdgeSettings(httptest.NewRecorder(), invalidReq)
	if err != nil {
		t.Fatal(err)
	}
	if view.Model.(*edgePropertySettingsRenderContext).ErrorMessage == "" {
		t.Fatal("unsupported start mode was accepted")
	}
	edge, err = store.Impl().RetrieveEdgeSettingsBySitekey(ctx, db.UUIDToSiteKey(property.ExternalID), true)
	if err != nil || edge.EdgeWidgetStartMode != "load" {
		t.Fatalf("unsupported mode changed settings: %+v, err=%v", edge, err)
	}
	form.Del(common.ParamEdgeTokenValidityInterval)
	form.Del(common.ParamEdgeWidgetStartMode)
	form.Set(common.ParamName, property.Name+" renamed")
	basicReq := httptest.NewRequest(http.MethodPut, req.URL.Path, strings.NewReader(form.Encode()))
	basicReq.AddCookie(cookie)
	basicReq.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
	basicReq.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	basicReq.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))
	if _, err := server.putProperty(httptest.NewRecorder(), basicReq); err != nil {
		t.Fatal(err)
	}
	stored, err := store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
	if err != nil || stored.EdgeTokenValidityInterval != time.Hour {
		t.Fatalf("basic settings changed edge validity: %+v, err=%v", stored, err)
	}
	form.Set(common.ParamEdgeTokenValidityInterval, "0")
	form.Set(common.ParamEdgeWidgetStartMode, "click")
	disableReq := httptest.NewRequest(
		http.MethodPut,
		fmt.Sprintf("/org/%s/property/%s/edge", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))),
		strings.NewReader(form.Encode()),
	)
	disableReq.AddCookie(cookie)
	disableReq.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
	disabledResponse := httptest.NewRecorder()
	srv.ServeHTTP(disabledResponse, disableReq)
	if disabledResponse.Code != http.StatusOK {
		t.Fatalf("edge route status=%d", disabledResponse.Code)
	}
	var retainedMode string
	if err := store.Pool.QueryRow(ctx, "SELECT edge_widget_start_mode FROM backend.edge_property_settings WHERE property_id=$1", property.ID).
		Scan(&retainedMode); err != nil ||
		retainedMode != "load" {
		t.Fatalf("disabling edge changed widget settings: %q, err=%v", retainedMode, err)
	}
	getReq := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/org/%s/property/%s", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))), nil)
	getReq.AddCookie(cookie)
	getReq.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	getReq.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))
	disabledModel, _, err := server.getOrgPropertySettings(httptest.NewRecorder(), getReq)
	if err != nil || disabledModel.EdgeWidgetStartMode != "click" {
		t.Fatalf("disabled edge defaults: %+v, err=%v", disabledModel, err)
	}

	noDomain, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, ""), org)
	if err != nil {
		t.Fatal(err)
	}
	form.Set(common.ParamName, noDomain.Name)
	form.Set(common.ParamEdgeTokenValidityInterval, "4")
	form.Set(common.ParamEdgeWidgetStartMode, "click")
	noDomainReq := httptest.NewRequest(
		http.MethodPut,
		fmt.Sprintf("/org/%s/property/%s", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(noDomain.ID))),
		strings.NewReader(form.Encode()),
	)
	noDomainReq.AddCookie(cookie)
	noDomainReq.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
	noDomainReq.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	noDomainReq.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(noDomain.ID)))
	view, err = server.putPropertyEdgeSettings(httptest.NewRecorder(), noDomainReq)
	if err != nil {
		t.Fatal(err)
	}
	if view.Model.(*edgePropertySettingsRenderContext).ErrorMessage == "" {
		t.Fatal("portal accepted edge lifetime for a property without a domain")
	}
	stored, err = store.Impl().RetrieveOrgProperty(ctx, org, noDomain.ID)
	if err != nil || stored.EdgeTokenValidityInterval != 0 {
		t.Fatalf("domainless property edge lifetime = %v, err = %v", stored, err)
	}
}

func TestPutPropertyPreservesConcurrentEdgeDisable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	property, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "edge-concurrent.example.com"), org)
	if err != nil {
		t.Fatal(err)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privateDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	previous := server.EdgeTokens
	edgeConfig := config.NewBaseConfig(config.NewEnvConfig(func(string) string { return "" }))
	edgeConfig.Add(config.NewStaticValue(common.EdgeTokenSigningPrivateKeyKey, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER}))))
	edgeConfig.Add(config.NewStaticValue(common.EdgeTokenSigningPublicKeyKey, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER}))))
	server.EdgeTokens = api.NewEdgeTokenSigner("", edgeConfig)
	if err := server.EdgeTokens.Update(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { server.EdgeTokens = previous }()

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)
	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	enableForm := url.Values{}
	enableForm.Set(common.ParamCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))
	enableForm.Set(common.ParamEdgeTokenValidityInterval, "4")
	enableForm.Set(common.ParamEdgeWidgetStartMode, "load")
	enableReq := httptest.NewRequest(
		http.MethodPut,
		fmt.Sprintf("/org/%s/property/%s/edge", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))),
		strings.NewReader(enableForm.Encode()),
	)
	enableReq.AddCookie(cookie)
	enableReq.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
	enableReq.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	enableReq.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))
	enableView, err := server.putPropertyEdgeSettings(httptest.NewRecorder(), enableReq)
	if err != nil {
		t.Fatal(err)
	}
	if enableView.Model.(*edgePropertySettingsRenderContext).SuccessMessage == "" {
		t.Fatalf("enabling edge protection failed: %+v", enableView)
	}
	enabled, err := store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
	if err != nil || enabled.EdgeTokenValidityInterval != time.Hour {
		t.Fatalf("edge protection not enabled with 1h validity: %+v, err=%v", enabled, err)
	}

	// Commit a concurrent authorized change that disables edge protection
	// directly against the DB, leaving the property cache holding the stale
	// 1-hour value that putProperty read at the start of its request. This
	// reproduces the race window between putProperty's initial read and its
	// UPDATE, without relying on goroutine timing.
	if _, err := store.Pool.Exec(ctx, "UPDATE backend.properties SET edge_token_validity_interval = INTERVAL '0 seconds', updated_at = NOW() WHERE id = $1", property.ID); err != nil {
		t.Fatal(err)
	}

	basicForm := url.Values{}
	basicForm.Set(common.ParamCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))
	basicForm.Set(common.ParamName, property.Name+" renamed")
	basicForm.Set(common.ParamDifficulty, strconv.Itoa(int(property.Level.Int16)))
	basicForm.Set(common.ParamGrowth, strconv.Itoa(growthLevelToIndex(property.Growth)))
	basicForm.Set(common.ParamValidityInterval, strconv.Itoa(puzzle.ValidityIntervalToIndex(property.ValidityInterval)))
	basicReq := httptest.NewRequest(
		http.MethodPut,
		fmt.Sprintf("/org/%s/property/%s", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))),
		strings.NewReader(basicForm.Encode()),
	)
	basicReq.AddCookie(cookie)
	basicReq.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
	basicReq.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	basicReq.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))
	view, err := server.putProperty(httptest.NewRecorder(), basicReq)
	if err != nil {
		t.Fatal(err)
	}
	if model := view.Model.(*propertySettingsRenderContext); model.ErrorMessage != "" {
		t.Fatalf("basic settings save returned error: %q", model.ErrorMessage)
	}

	stored, err := store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Name != property.Name+" renamed" {
		t.Errorf("basic settings save did not rename: got %q, want %q", stored.Name, property.Name+" renamed")
	}
	if stored.EdgeTokenValidityInterval != 0 {
		t.Fatalf("basic settings save reverted concurrent edge disable: edge validity = %v, want 0", stored.EdgeTokenValidityInterval)
	}
}

func TestPutPropertyEdgeSettingsPreservesConcurrentBasicRename(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	property, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "edge-basic-concurrent.example.com"), org)
	if err != nil {
		t.Fatal(err)
	}
	originalName := property.Name
	originalLevel := property.Level.Int16

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	privateDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	previous := server.EdgeTokens
	edgeConfig := config.NewBaseConfig(config.NewEnvConfig(func(string) string { return "" }))
	edgeConfig.Add(config.NewStaticValue(common.EdgeTokenSigningPrivateKeyKey, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER}))))
	edgeConfig.Add(config.NewStaticValue(common.EdgeTokenSigningPublicKeyKey, string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER}))))
	server.EdgeTokens = api.NewEdgeTokenSigner("", edgeConfig)
	if err := server.EdgeTokens.Update(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { server.EdgeTokens = previous }()

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)
	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	enableForm := url.Values{}
	enableForm.Set(common.ParamCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))
	enableForm.Set(common.ParamEdgeTokenValidityInterval, "4")
	enableForm.Set(common.ParamEdgeWidgetStartMode, "load")
	enableReq := httptest.NewRequest(
		http.MethodPut,
		fmt.Sprintf("/org/%s/property/%s/edge", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))),
		strings.NewReader(enableForm.Encode()),
	)
	enableReq.AddCookie(cookie)
	enableReq.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
	enableReq.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	enableReq.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))
	enableView, err := server.putPropertyEdgeSettings(httptest.NewRecorder(), enableReq)
	if err != nil {
		t.Fatal(err)
	}
	if enableView.Model.(*edgePropertySettingsRenderContext).SuccessMessage == "" {
		t.Fatalf("enabling edge protection failed: %+v", enableView)
	}
	enabled, err := store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
	if err != nil || enabled.EdgeTokenValidityInterval != time.Hour {
		t.Fatalf("edge protection not enabled with 1h validity: %+v, err=%v", enabled, err)
	}

	// Commit a concurrent authorized change directly against the DB that
	// renames the property and bumps the difficulty level, leaving the property
	// cache holding the stale pre-rename snapshot that putPropertyEdgeSettings
	// reads at the start of its request. This reproduces the race window between
	// putPropertyEdgeSettings's initial read and its UPDATE, without relying on
	// goroutine timing.
	concurrentName := originalName + " concurrent"
	concurrentLevel := originalLevel + 5
	if _, err := store.Pool.Exec(ctx, "UPDATE backend.properties SET name = $2, level = $3, updated_at = NOW() WHERE id = $1", property.ID, concurrentName, concurrentLevel); err != nil {
		t.Fatal(err)
	}

	edgeForm := url.Values{}
	edgeForm.Set(common.ParamCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))
	edgeForm.Set(common.ParamEdgeTokenValidityInterval, "3")
	edgeForm.Set(common.ParamEdgeWidgetStartMode, "load")
	edgeReq := httptest.NewRequest(
		http.MethodPut,
		fmt.Sprintf("/org/%s/property/%s/edge", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))),
		strings.NewReader(edgeForm.Encode()),
	)
	edgeReq.AddCookie(cookie)
	edgeReq.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
	edgeReq.SetPathValue(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))
	edgeReq.SetPathValue(common.ParamProperty, server.IDHasher.Encrypt(int(property.ID)))
	edgeView, err := server.putPropertyEdgeSettings(httptest.NewRecorder(), edgeReq)
	if err != nil {
		t.Fatal(err)
	}
	if model := edgeView.Model.(*edgePropertySettingsRenderContext); model.ErrorMessage != "" {
		t.Fatalf("edge settings save returned error: %q", model.ErrorMessage)
	}
	if model := edgeView.Model.(*edgePropertySettingsRenderContext); model.Property == nil || model.Property.Name != concurrentName {
		t.Fatalf("edge settings save did not reflect concurrent rename in view: %+v", model.Property)
	}

	stored, err := store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Name != concurrentName {
		t.Errorf("edge settings save reverted concurrent rename: got %q, want %q", stored.Name, concurrentName)
	}
	if stored.Level.Int16 != concurrentLevel {
		t.Errorf("edge settings save reverted concurrent level: got %d, want %d", stored.Level.Int16, concurrentLevel)
	}
	if stored.EdgeTokenValidityInterval != 30*time.Minute {
		t.Fatalf("edge settings save did not update edge validity: got %v, want %v", stored.EdgeTokenValidityInterval, 30*time.Minute)
	}
	if stored.Growth != property.Growth || stored.ValidityInterval != property.ValidityInterval || stored.MaxReplayCount != property.MaxReplayCount ||
		stored.AllowSubdomains != property.AllowSubdomains || stored.AllowLocalhost != property.AllowLocalhost || stored.Challenge != property.Challenge {
		t.Errorf("edge settings save altered basic settings: %+v", stored)
	}
}

func TestPortalPropertyUpdatesChallenge(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "portal-challenge.com"), org)
	if err != nil {
		t.Fatal(err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)
	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	orgID := server.IDHasher.Encrypt(int(org.ID))
	propertyID := server.IDHasher.Encrypt(int(property.ID))
	platformCtx := server.PlatformCtx.(*PlatformRenderContext)
	previousBudget := server.Argon2IDMemoryBudget
	previousFlags := server.FeatureFlags
	featuresEnabled := true
	server.FeatureFlags = featureFlagsFunc(func(_ context.Context, feature string, userID, checkedOrgID *int32) bool {
		if feature != common.FeatureArgon2ID || userID == nil || *userID != user.ID || checkedOrgID == nil || *checkedOrgID != org.ID {
			t.Error("feature check did not receive the authenticated user and property organization")
		}
		return featuresEnabled
	})
	setBudget := func(value string) {
		budget := config.NewStaticValue(common.Argon2IDMemoryBudgetKey, value)
		server.Argon2IDMemoryBudget = budget
		platformCtx.Argon2IDMemoryBudget = budget
	}
	setBudget("0")
	t.Cleanup(func() {
		server.FeatureFlags = previousFlags
		server.Argon2IDMemoryBudget = previousBudget
		platformCtx.Argon2IDMemoryBudget = previousBudget
	})

	form := url.Values{}
	form.Set(common.ParamCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))
	form.Set(common.ParamName, property.Name)
	form.Set(common.ParamDifficulty, strconv.Itoa(int(property.Level.Int16)))
	form.Set(common.ParamGrowth, "2")
	form.Set(common.ParamValidityInterval, "4")
	form.Set(common.ParamChallenge, string(dbgen.ChallengeTypeArgon2ID))

	sendUpdate := func() *httptest.ResponseRecorder {
		updateReq := httptest.NewRequest(http.MethodPut, fmt.Sprintf("/org/%s/property/%s/edit", orgID, propertyID), strings.NewReader(form.Encode()))
		updateReq.AddCookie(cookie)
		updateReq.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
		updateResponse := httptest.NewRecorder()
		srv.ServeHTTP(updateResponse, updateReq)
		return updateResponse
	}
	updateResponse := sendUpdate()
	if updateResponse.Code != http.StatusOK {
		t.Fatalf("update status = %d, want %d", updateResponse.Code, http.StatusOK)
	}

	updatedProperty, err := server.Store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updatedProperty.Challenge != dbgen.ChallengeTypeBlake2b {
		t.Fatalf("challenge while disabled = %q, want %q", updatedProperty.Challenge, dbgen.ChallengeTypeBlake2b)
	}

	setBudget("256")
	featuresEnabled = false
	updateResponse = sendUpdate()
	if updateResponse.Code != http.StatusOK {
		t.Fatalf("feature-disabled update status = %d, want %d", updateResponse.Code, http.StatusOK)
	}
	updatedProperty, err = server.Store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updatedProperty.Challenge != dbgen.ChallengeTypeBlake2b {
		t.Fatalf("challenge while feature disabled = %q, want Blake2b", updatedProperty.Challenge)
	}

	featuresEnabled = true
	updateResponse = sendUpdate()
	if updateResponse.Code != http.StatusOK {
		t.Fatalf("enabled update status = %d, want %d", updateResponse.Code, http.StatusOK)
	}

	updatedProperty, err = server.Store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updatedProperty.Challenge != dbgen.ChallengeTypeArgon2ID {
		t.Fatalf("updated property challenge = %q, want %q", updatedProperty.Challenge, dbgen.ChallengeTypeArgon2ID)
	}

	var persistedChallenge string
	if err := store.Pool.QueryRow(ctx, "SELECT challenge FROM backend.properties WHERE id = $1", property.ID).Scan(&persistedChallenge); err != nil {
		t.Fatal(err)
	}
	if dbgen.ChallengeType(persistedChallenge) != dbgen.ChallengeTypeArgon2ID {
		t.Fatalf("persisted challenge = %q, want %q", persistedChallenge, dbgen.ChallengeTypeArgon2ID)
	}

	setBudget("0")
	form.Del(common.ParamChallenge)
	form.Set(common.ParamGrowth, "3")
	updateResponse = sendUpdate()
	if updateResponse.Code != http.StatusOK {
		t.Fatalf("update without challenge status = %d, want %d", updateResponse.Code, http.StatusOK)
	}
	updatedProperty, err = server.Store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updatedProperty.Challenge != dbgen.ChallengeTypeArgon2ID || updatedProperty.Growth != dbgen.DifficultyGrowthFast {
		t.Fatalf("updated property = challenge %q, growth %q; want preserved Argon2id and fast growth", updatedProperty.Challenge, updatedProperty.Growth)
	}

	setBudget("256")
	featuresEnabled = false
	form.Set(common.ParamGrowth, "1")
	updateResponse = sendUpdate()
	if updateResponse.Code != http.StatusOK {
		t.Fatalf("feature-disabled unrelated update status = %d, want %d", updateResponse.Code, http.StatusOK)
	}
	updatedProperty, err = server.Store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updatedProperty.Challenge != dbgen.ChallengeTypeArgon2ID || updatedProperty.Growth != dbgen.DifficultyGrowthSlow {
		t.Fatal("unrelated update should preserve Argon2id when its feature flag is disabled")
	}
}

func TestDeletePropertyCannotDelete(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()

	// Create owner
	owner, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"_owner", testPlan)
	if err != nil {
		t.Fatalf("Failed to create owner account: %v", err)
	}

	// Create property under owner
	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(owner.ID, "delete-restrict.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	// Create non-owner member and add to org
	member, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"_member", testPlan)
	if err != nil {
		t.Fatalf("Failed to create member account: %v", err)
	}

	_, err = store.Impl().InviteUserToOrg(ctx, owner, org, member)
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.Impl().JoinOrg(ctx, org.ID, member)
	if err != nil {
		t.Fatal(err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	// Authenticate as member (not owner or property creator)
	cookie, err := portal_tests.AuthenticateSuite(ctx, member.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	csrfToken := server.XSRF.Token(strconv.Itoa(int(member.ID)))

	// Try to delete property
	req := httptest.NewRequest("DELETE", fmt.Sprintf("/org/%s/property/%s", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))), nil)
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderCSRFToken, csrfToken)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	// Member cannot delete property they don't own - should return 405 Method Not Allowed
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("Expected method not allowed (405), got %d", w.Code)
	}
}

func TestGetOrgPropertyDisabled(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	// First verify the property is accessible
	req := httptest.NewRequest("GET", fmt.Sprintf("/org/%s/property/%s",
		server.IDHasher.Encrypt(int(org.ID)),
		server.IDHasher.Encrypt(int(property.ID))), nil)
	req.AddCookie(cookie)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected status OK before disabling, got %d", w.Code)
	}

	// Now disable the property
	if err := db_tests.DisableProperty(ctx, store, property.ID); err != nil {
		t.Fatal(err)
	}

	// Clear cache so the next request fetches fresh data from DB
	cache.Delete(ctx, db.PropertyByIDCacheKey(property.ID))

	// Try to access the disabled property
	req = httptest.NewRequest("GET", fmt.Sprintf("/org/%s/property/%s",
		server.IDHasher.Encrypt(int(org.ID)),
		server.IDHasher.Encrypt(int(property.ID))), nil)
	req.AddCookie(cookie)

	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	// Should redirect to error page (status 303 See Other for forbidden)
	if w.Code != http.StatusSeeOther {
		t.Errorf("Expected redirect (303) for disabled property, got %d", w.Code)
	}

	location, _ := w.Result().Location()
	if location == nil || !strings.Contains(location.String(), common.ErrorEndpoint) {
		t.Errorf("Expected redirect to error endpoint, got %v", location)
	}
}

func TestDeletePropertyAttachedToFormFailsGracefully(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	form, property, _, err := store.Impl().CreateNewForm(ctx,
		db_tests.CreateNewPropertyParams(user.ID, "delete-attached.example.com"),
		db_tests.CreateNewFormParams(user.ID, "https://example.com/submit/delete-attached"),
		org)
	if err != nil {
		t.Fatalf("Failed to create form: %v", err)
	}
	_ = form

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("DELETE", fmt.Sprintf("/org/%s/property/%s/delete", server.IDHasher.Encrypt(int(org.ID)), server.IDHasher.Encrypt(int(property.ID))), nil)
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Errorf("Expected 409 Conflict for attached property delete, got %d", w.Code)
	}

	properties, _, err := store.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org, 0, db.MaxOrgPropertiesPageSize)
	if err != nil {
		t.Fatal(err)
	}
	if len(properties) != 1 || properties[0].ID != property.ID {
		t.Error("Property should not have been deleted")
	}
}

func TestMovePropertyAttachedToFormFailsGracefully(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org1, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	form, property, _, err := store.Impl().CreateNewForm(ctx,
		db_tests.CreateNewPropertyParams(user.ID, "move-attached.example.com"),
		db_tests.CreateNewFormParams(user.ID, "https://example.com/submit/move-attached"),
		org1)
	if err != nil {
		t.Fatalf("Failed to create form: %v", err)
	}
	_ = form

	org2, _, err := store.Impl().CreateNewOrganization(ctx, t.Name()+"-another-org", user.ID)
	if err != nil {
		t.Fatalf("Failed to create extra org: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	formData := url.Values{}
	formData.Set(common.ParamCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))
	formData.Set(common.ParamOrg, server.IDHasher.Encrypt(int(org2.ID)))

	req := httptest.NewRequest("POST", fmt.Sprintf("/org/%s/property/%s/move", server.IDHasher.Encrypt(int(org1.ID)), server.IDHasher.Encrypt(int(property.ID))), strings.NewReader(formData.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Errorf("Expected 409 Conflict for attached property move, got %d", w.Code)
	}

	properties, _, err := store.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org1, 0, db.MaxOrgPropertiesPageSize)
	if err != nil {
		t.Fatal(err)
	}
	if len(properties) != 1 || properties[0].ID != property.ID {
		t.Error("Property should not have been moved")
	}
}

type midnightRuleStatsStore struct {
	*db.MemoryTimeSeries
}

func (s midnightRuleStatsStore) RetrievePropertyRuleStatsByPeriod(
	ctx context.Context,
	userID, orgID, propertyID int32,
	from time.Time,
) ([]common.RuleTimeCount, error) {
	time.Sleep(time.Second)
	return s.MemoryTimeSeries.RetrievePropertyRuleStatsByPeriod(ctx, userID, orgID, propertyID, from)
}

func TestGetPropertyRuleStatsKeepsMonthEndWindow(t *testing.T) {
	cache := db.NewStaticCache[db.CacheKey, any](10, &db.CacheMissingValue{})
	ts := midnightRuleStatsStore{MemoryTimeSeries: db.NewMemoryTimeSeries()}
	s := &Server{
		Store:      db.NewBusinessEx(nil, cache),
		TimeSeries: ts,
		IDHasher:   common.NewIDHasher(config.NewStaticValue(common.IDHasherSaltKey, "salt")),
	}
	synctest.Test(t, func(t *testing.T) {
		const userID, orgID, propertyID = 1, 2, 3
		sess := session.NewSessionWithAuthority(session.Authority{
			State:  session.StateAuthenticated,
			UserID: userID,
		}, session.NewPayload(t.Name(), &session.StubSessionStore{}))
		ctx := context.WithValue(t.Context(), common.SessionContextKey, sess)
		for key, value := range map[db.CacheKey]any{
			db.UserCacheKey(userID): &dbgen.User{
				ID:      userID,
				Enabled: true,
			},
			db.OrgCacheKey(orgID): &dbgen.Organization{
				ID:     orgID,
				UserID: db.Int(userID),
			},
			db.PropertyByIDCacheKey(propertyID): &dbgen.Property{
				ID:         propertyID,
				OrgID:      db.Int(orgID),
				OrgOwnerID: db.Int(userID),
			},
		} {
			if err := cache.Set(ctx, key, value); err != nil {
				t.Fatal(err)
			}
		}
		midnight := time.Date(2026, time.April, 1, 0, 0, 0, 0, time.UTC)
		time.Sleep(midnight.Add(-time.Second).Sub(time.Now()))
		firstDay := time.Date(2026, time.March, 3, 0, 0, 0, 0, time.UTC)
		if err := ts.WriteAccessLogBatch(ctx, []*common.AccessRecord{{
			UserID:     userID,
			OrgID:      orgID,
			PropertyID: propertyID,
			Timestamp:  firstDay,
			RuleID:     5,
		}, {
			UserID:     userID,
			OrgID:      orgID,
			PropertyID: propertyID,
			Timestamp:  midnight,
			RuleID:     6,
		}}); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
		req.SetPathValue(common.ParamOrg, s.IDHasher.Encrypt(orgID))
		req.SetPathValue(common.ParamProperty, s.IDHasher.Encrypt(propertyID))
		req.SetPathValue(common.ParamPeriod, PeriodEndpointMonth)
		w := httptest.NewRecorder()
		s.getPropertyRuleStats(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("got status %d, want 200: %s", w.Code, w.Body)
		}
		var response PropertyRuleStatsResponse
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if got := len(response.Usage); got != 29 {
			t.Fatalf("got %d days, want 29 (March 3 through March 31)", got)
		}
		if len(response.Series) != 1 {
			t.Errorf("got %d series, want only the rule matched in March", len(response.Series))
		}
		if response.Usage[0].Date != firstDay.Unix() || response.Usage[0].Value != 1 || response.Usage[28].Date != midnight.AddDate(0, 0, -1).Unix() {
			t.Errorf("unexpected monthly boundaries or count: first=%+v last=%+v", response.Usage[0], response.Usage[28])
		}
	})
}

func TestPropertyRuleStatsYear(t *testing.T) {
	now := time.Date(2026, time.December, 22, 14, 0, 0, 0, time.UTC)
	from, err := db.PropertyRuleStatsStart(now, common.TimePeriodYear)
	until := now.Truncate(24*time.Hour).AddDate(0, 0, 1)
	if err != nil || until.Sub(from) != 365*24*time.Hour {
		t.Errorf("expected 365 days through today, got %v to %v: %v", from, until, err)
	}
	cache := db.NewStaticCache[db.CacheKey, any](10, &db.CacheMissingValue{})
	s := &Server{Store: db.NewBusinessEx(nil, cache)}
	october := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC)
	points := []common.RuleTimeCount{
		{
			Timestamp: october,
			Count:     2,
		},
		{
			Timestamp: october.AddDate(0, 0, 30),
			Count:     3,
		},
		{
			Timestamp: until.AddDate(0, 0, -1),
			Count:     4,
		},
		{
			Timestamp: until,
			Count:     10,
		},
	}
	response := s.buildPropertyRuleStatsResponse(t.Context(), &dbgen.Organization{ID: 1}, &dbgen.Property{ID: 2},
		common.TimePeriodYear, from, until, points)
	if len(response.Usage) != 3 {
		t.Fatalf("expected October through December, got %d months", len(response.Usage))
	}
	for i, want := range []int{5, 0, 4} {
		if got := response.Usage[i]; got.Date != october.AddDate(0, i, 0).Unix() || got.Value != want {
			t.Errorf("month %d: unexpected usage %+v", i, got)
		}
	}
}

func TestBuildPropertyRuleStatsResponseUsesCachedOrgRules(t *testing.T) {
	ctx := t.Context()
	cache := db.NewStaticCache[db.CacheKey, any](10, &db.CacheMissingValue{})
	s := &Server{Store: db.NewBusinessEx(nil, cache)}
	org := &dbgen.Organization{ID: 1}
	property := &dbgen.Property{ID: 2}
	if err := cache.Set(ctx, db.RawOrgRulesCacheKey(org.ID), []*dbgen.DifficultyRule{
		{
			ID:    3,
			OrgID: db.Int(org.ID),
			Name:  "Cached organization rule",
		},
		{
			ID:    4,
			OrgID: db.Int(org.ID + 1),
			Name:  "Another organization's rule",
		},
	}); err != nil {
		t.Fatal(err)
	}
	day := time.Now().UTC().Truncate(24 * time.Hour)
	response := s.buildPropertyRuleStatsResponse(ctx, org, property, common.TimePeriodToday, day, day.AddDate(0, 0, 1), []common.RuleTimeCount{
		{
			Timestamp: day,
			RuleID:    3,
			Count:     2,
		},
		{
			Timestamp: day,
			RuleID:    4,
			Count:     1,
		},
	})
	if len(response.Series) != 2 {
		t.Fatalf("got %d rule series, want 2", len(response.Series))
	}
	if got := response.Series[0].Name; got != "Cached organization rule" {
		t.Errorf("cached organization rule name = %q", got)
	}
	if got := response.Series[1].Name; got != "Unknown Rule #1" {
		t.Errorf("out-of-scope rule name = %q, want Unknown Rule #1", got)
	}
}

func TestBuildPropertyRuleStatsResponseRanksDisplayedDays(t *testing.T) {
	cache := db.NewStaticCache[db.CacheKey, any](10, &db.CacheMissingValue{})
	s := &Server{Store: db.NewBusinessEx(nil, cache)}
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		org := &dbgen.Organization{ID: 1}
		property := &dbgen.Property{ID: 2}
		const recentRuleID = 6
		if err := cache.Set(ctx, db.DifficultyRuleCacheKey(recentRuleID), &dbgen.DifficultyRule{
			ID:         recentRuleID,
			PropertyID: db.Int(property.ID),
			Name:       "Recent rule",
		}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(24*time.Hour - time.Second)
		today := time.Now().UTC().Truncate(24 * time.Hour)
		oldestDay := today.AddDate(0, 0, -7)
		var points []common.RuleTimeCount
		for id := int32(1); id < recentRuleID; id++ {
			points = append(points, common.RuleTimeCount{
				Timestamp: oldestDay,
				RuleID:    id,
				Count:     100,
			})
		}
		points = append(points, common.RuleTimeCount{
			Timestamp: today,
			RuleID:    recentRuleID,
			Count:     7,
		})

		until := today.AddDate(0, 0, 1)
		sameDay := s.buildPropertyRuleStatsResponse(ctx, org, property, common.TimePeriodWeek, oldestDay, until, points)
		if len(sameDay.Series) != 6 || sameDay.Series[5].Name != "Other" || len(sameDay.Usage) != 8 {
			t.Fatal("expected five named rules and Other across eight daily buckets")
		}
		if sameDay.Usage[0].Value != 500 || sameDay.Usage[7].Value != 7 {
			t.Errorf("same-day counts = %d and %d, want 500 and 7", sameDay.Usage[0].Value, sameDay.Usage[7].Value)
		}

		time.Sleep(time.Second)
		nextDay := s.buildPropertyRuleStatsResponse(ctx, org, property, common.TimePeriodWeek, oldestDay.AddDate(0, 0, 1), until.AddDate(0, 0, 1), points)
		if len(nextDay.Series) != 1 || nextDay.Series[0].Name != "Recent rule" {
			t.Fatalf("expected only the recent rule after midnight, got %d series", len(nextDay.Series))
		}
		if len(nextDay.Usage) != 8 || nextDay.Usage[0].Date != oldestDay.AddDate(0, 0, 1).Unix() {
			t.Fatal("expected the displayed window to advance by one day")
		}
		if len(nextDay.Data) != 8 || nextDay.Data[6].Date != today.Unix() || nextDay.Data[6].Value != 7 {
			t.Fatal("expected all seven recent matches to remain in the named series")
		}
	})
}
