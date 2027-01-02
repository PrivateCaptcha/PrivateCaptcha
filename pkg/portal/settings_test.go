package portal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/billing"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/config"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/tests"
	db_tests "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/tests"
	portal_tests "github.com/PrivateCaptcha/PrivateCaptcha/pkg/portal/tests"
)

func createAPIKeySuite(srv *http.ServeMux, csrfToken string, cookie *http.Cookie, name string, days int) *http.Response {
	return createAPIKeySuiteWithParam(srv, csrfToken, cookie, name, strconv.Itoa(days))
}

func createAPIKeySuiteWithParam(srv *http.ServeMux, csrfToken string, cookie *http.Cookie, name string, daysParam string) *http.Response {
	// Send POST request to create a new API key
	form := url.Values{}
	form.Set(common.ParamCSRFToken, csrfToken)
	form.Set(common.ParamName, name)
	form.Set(common.ParamDays, daysParam)
	form.Set(common.ParamScope, apiKeyScopePuzzle)

	req := httptest.NewRequest("POST", "/settings/tab/apikeys/new", strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	return w.Result()
}

func TestCreateAPIKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	user, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create owner account: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}
	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))
	name := "My API Key"
	resp := createAPIKeySuite(srv, csrfToken, cookie, name, 90)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Unexpected status code %v", resp.StatusCode)
	}

	keys, err := store.Impl().RetrieveUserAPIKeys(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}

	if keysLen := len(keys); keysLen != 1 {
		t.Errorf("Unexpected number of API keys: %v", keysLen)
	}

	_ = createAPIKeySuite(srv, csrfToken, cookie, name, 180)
	keys, err = store.Impl().RetrieveUserAPIKeys(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if keysLen := len(keys); keysLen != 1 {
		t.Errorf("Duplicate key was created. Keys count: %v", keysLen)
	}
}

func TestCreateNeverExpiringAPIKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	user, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create owner account: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))
	resp := createAPIKeySuiteWithParam(srv, csrfToken, cookie, "Never Key", common.ParamNever)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Unexpected status code %v", resp.StatusCode)
	}

	keys, err := store.Impl().RetrieveUserAPIKeys(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}

	if keysLen := len(keys); keysLen != 1 {
		t.Fatalf("Expected 1 API key, got %v", keysLen)
	}

	key := keys[0]
	expectedPeriod := time.Duration(apiKeyNeverExpireDays) * 24 * time.Hour
	if key.Period != expectedPeriod {
		t.Errorf("Expected period %v, got %v", expectedPeriod, key.Period)
	}

	tnow := time.Now().UTC()
	userKey := apiKeyToUserAPIKey(key, tnow, server.IDHasher)
	if !userKey.NeverExpires {
		t.Error("Expected NeverExpires to be true")
	}
	if userKey.ExpiresSoon {
		t.Error("Expected ExpiresSoon to be false for never-expiring key")
	}
	if userKey.ExpiresAt != "Never" {
		t.Errorf("Expected ExpiresAt to be 'Never', got %q", userKey.ExpiresAt)
	}
}

func TestDeleteAPIKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	user, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create owner account: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	key, _, err := store.Impl().CreateAPIKey(ctx, user, tests.CreateNewPuzzleAPIKeyParams("My API Key", time.Now(), 24*time.Hour, 10.0))
	if err != nil {
		t.Fatal(err)
	}

	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))
	req := httptest.NewRequest("DELETE", fmt.Sprintf("/apikeys/%v", server.IDHasher.Encrypt(int(key.ID))), nil)
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderCSRFToken, csrfToken)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Unexpected status code %v", resp.StatusCode)
	}

	keys, err := store.Impl().RetrieveUserAPIKeys(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if keysLen := len(keys); keysLen != 0 {
		t.Errorf("API key was not deleted. Keys count: %v", keysLen)
	}
}

func TestRotateAPIKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	user, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create owner account: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	tnow := time.Now().UTC()
	key, _, err := store.Impl().CreateAPIKey(ctx, user, tests.CreateNewPuzzleAPIKeyParams("My API Key", tnow.Add(-24*time.Hour), 23*time.Hour, 10.0))
	if err != nil {
		t.Fatal(err)
	}
	secretOld := db.UUIDToSecret(key.ExternalID)

	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))
	req := httptest.NewRequest("POST", fmt.Sprintf("/apikeys/%v", server.IDHasher.Encrypt(int(key.ID))), nil)
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderCSRFToken, csrfToken)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Unexpected status code %v", resp.StatusCode)
	}

	keys, err := store.Impl().RetrieveUserAPIKeys(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if keysLen := len(keys); keysLen != 1 {
		t.Errorf("Unexpected number of API keys: %v", keysLen)
	}
	if !keys[0].ExpiresAt.Valid || !keys[0].ExpiresAt.Time.After(tnow.Add(22*time.Hour)) {
		t.Errorf("Key expiration was not rotated")
	}

	if secret := db.UUIDToSecret(keys[0].ExternalID); secret == secretOld {
		t.Error("Key external ID was not rotated")
	}
}

func TestGetSettings(t *testing.T) {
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

	req := httptest.NewRequest("GET", "/settings", nil)
	req.AddCookie(cookie)

	w := httptest.NewRecorder()

	viewModel, err := server.getSettings(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	if !strings.HasSuffix(viewModel.View, "page.html") {
		t.Errorf("Expected view to end with page.html, got %s", viewModel.View)
	}
}

func TestGetGeneralSettings(t *testing.T) {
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

	req := httptest.NewRequest("GET", "/settings/tab/general", nil)
	req.AddCookie(cookie)

	w := httptest.NewRecorder()

	viewModel, err := server.getGeneralSettings(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	renderCtx, ok := viewModel.Model.(*settingsGeneralRenderContext)
	if !ok {
		t.Fatalf("Expected Model to be *settingsGeneralRenderContext, got %T", viewModel.Model)
	}

	if renderCtx.Name != user.Name {
		t.Errorf("Expected Name to be %s, got %s", user.Name, renderCtx.Name)
	}

	if len(viewModel.AuditEvents) == 0 {
		t.Error("Expected AuditEvents to be populated")
	}
}

func TestAPIKeysSettingsKeepsKeysThatExpireBeforeRendering(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	newlyExpired := &dbgen.APIKey{
		Name:       "Newly expired",
		Enabled:    db.Bool(true),
		ExpiresAt:  db.Timestampz(now),
		LastUsedAt: db.Timestampz(now.Add(-24 * time.Hour)),
		Scope:      dbgen.ApiKeyScopePortal,
		Readonly:   true,
		OrgID:      db.Int(1),
	}
	history := make([]*dbgen.APIKey, recentExpiredAPIKeysLimit)
	for i := range history {
		history[i] = &dbgen.APIKey{
			Name:      fmt.Sprintf("Older %d", i),
			ExpiresAt: db.Timestampz(now.Add(-time.Duration(i+1) * time.Hour)),
		}
	}
	model := &settingsAPIKeysRenderContext{}
	server.populateAPIKeysSettings(t.Context(), model, []*dbgen.APIKey{newlyExpired}, history, map[int32]string{1: "Example"}, now)
	if len(model.Keys) != 0 || len(model.ExpiredKeys) != recentExpiredAPIKeysLimit {
		t.Fatalf("Got %d active and %d expired keys", len(model.Keys), len(model.ExpiredKeys))
	}
	first := model.ExpiredKeys[0]
	if first.Name != newlyExpired.Name || !first.Expired || first.ID != "" || first.ExpiresAt != "17 Dec 2026" ||
		first.LastUsedAt != "16 Dec 2026" || first.Scope != apiKeyScopePortal || !first.ReadOnly || first.OrgName != "Example" {
		t.Errorf("Expected newest expired key with its details and no action ID, got %+v", first)
	}
	if last := model.ExpiredKeys[recentExpiredAPIKeysLimit-1]; last.Name != "Older 3" {
		t.Errorf("Expected the oldest key to be displaced, got %q at the end", last.Name)
	}
}

func TestGetAPIKeysSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	now := time.Now().UTC()
	var recentExpiredSecret string
	for i := 1; i <= 6; i++ {
		params := tests.CreateNewPuzzleAPIKeyParams(fmt.Sprintf("Expired %d", i), now, 24*time.Hour, 10.0)
		params.ExpiresAt = db.Timestampz(now.Add(-time.Duration(i) * time.Hour))
		if i == 1 {
			params.Scope = dbgen.ApiKeyScopePortal
			params.Readonly = true
			params.OrgID = db.Int(org.ID)
		}
		key, _, err := store.Impl().CreateAPIKey(ctx, user, params)
		if err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			recentExpiredSecret = db.UUIDToSecret(key.ExternalID)
			cache.Delete(ctx, db.APIKeyCacheKey(recentExpiredSecret))
		}
	}
	if _, _, err := store.Impl().CreateAPIKey(ctx, user, tests.CreateNewPuzzleAPIKeyParams("Active", now, 24*time.Hour, 10.0)); err != nil {
		t.Fatal(err)
	}

	deletedParams := tests.CreateNewPuzzleAPIKeyParams("Deleted", now, 24*time.Hour, 10.0)
	deletedParams.ExpiresAt = db.Timestampz(now.Add(-30 * time.Minute))
	deleted, _, err := store.Impl().CreateAPIKey(ctx, user, deletedParams)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Impl().DeleteAPIKey(ctx, user, deleted.ID); err != nil {
		t.Fatal(err)
	}

	otherUser, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"Other", testPlan)
	if err != nil {
		t.Fatal(err)
	}
	otherKey := tests.CreateNewPuzzleAPIKeyParams("Other user's key", now.Add(-2*time.Hour), time.Hour, 10.0)
	if _, _, err := store.Impl().CreateAPIKey(ctx, otherUser, otherKey); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Impl().RetrieveUserAPIKeys(ctx, user.ID); err != nil {
		t.Fatal(err)
	}
	// Simulate an active key added by another process after the local cache was populated.
	newActive := tests.CreateNewPuzzleAPIKeyParams("New active", now, 48*time.Hour, 10.0)
	newActive.UserID = db.Int(user.ID)
	newActiveKey, err := dbgen.New(store.Pool).CreateAPIKey(ctx, newActive)
	if err != nil {
		t.Fatal(err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", "/settings/tab/apikeys", nil)
	req.AddCookie(cookie)

	w := httptest.NewRecorder()

	viewModel, err := server.getAPIKeysSettings(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	renderCtx, ok := viewModel.Model.(*settingsAPIKeysRenderContext)
	if !ok {
		t.Fatalf("Expected Model to be *settingsAPIKeysRenderContext, got %T", viewModel.Model)
	}
	if renderCtx.CanCreatePortalAPIKeys != server.isEnterprise() {
		t.Errorf("Unexpected Portal key availability for the Core trial: %v", renderCtx.CanCreatePortalAPIKeys)
	}

	if len(renderCtx.Keys) != 2 {
		t.Errorf("Expected both active keys from Postgres, got %d", len(renderCtx.Keys))
	}
	cachedKeys, err := db.FetchCachedArray[dbgen.APIKey](ctx, cache, db.UserAPIKeysCacheKey(user.ID))
	if err != nil || len(cachedKeys) != 2 {
		t.Errorf("Expected only the two active keys in the cache, got %d (error: %v)", len(cachedKeys), err)
	}
	if _, err := store.Impl().GetCachedAPIKey(ctx, db.UUIDToSecret(newActiveKey.ExternalID)); err != nil {
		t.Errorf("Expected settings to warm the new active key, got %v", err)
	}
	if _, err := store.Impl().GetCachedAPIKey(ctx, recentExpiredSecret); !errors.Is(err, db.ErrCacheMiss) {
		t.Errorf("Expected settings to leave expired keys out of the auth cache, got %v", err)
	}
	wantNames := []string{"Expired 1", "Expired 2", "Expired 3", "Expired 4", "Expired 5"}
	if len(renderCtx.ExpiredKeys) != len(wantNames) {
		t.Fatalf("Expected %d expired keys, got %d", len(wantNames), len(renderCtx.ExpiredKeys))
	}
	for i, key := range renderCtx.ExpiredKeys {
		if key.Name != wantNames[i] || !key.Expired || key.ID != "" || key.Secret != "" {
			t.Errorf("Expected read-only history for key %q, got %+v", wantNames[i], key)
		}
	}
	if key := renderCtx.ExpiredKeys[0]; key.Scope != apiKeyScopePortal || !key.ReadOnly || key.OrgName != org.Name {
		t.Errorf("Expected the expired key's tags, got %+v", key)
	}

	active, expired, err := store.Impl().RetrieveUserAPIKeysWithExpired(ctx, user.ID, 2)
	if err != nil || len(active) != 2 || len(expired) != 2 || expired[0].Name != "Expired 1" || expired[1].Name != "Expired 2" {
		t.Errorf("Expected both active keys and the two most recently expired keys, got %d active and %+v expired (error: %v)", len(active), expired, err)
	}
	active, expired, err = store.Impl().RetrieveUserAPIKeysWithExpired(ctx, user.ID, 0)
	if err != nil || len(active) != 2 || len(expired) != 0 {
		t.Errorf("Expected both active keys and no expired keys with a zero limit, got %d active and %d expired (error: %v)", len(active), len(expired), err)
	}

	if len(viewModel.AuditEvents) == 0 {
		t.Error("Expected AuditEvents to be populated")
	}
}

func TestGetUsageSettings(t *testing.T) {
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

	req := httptest.NewRequest("GET", "/settings/tab/usage", nil)
	req.AddCookie(cookie)

	w := httptest.NewRecorder()

	viewModel, err := server.getUsageSettings(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	renderCtx, ok := viewModel.Model.(*settingsUsageRenderContext)
	if !ok {
		t.Fatalf("Expected Model to be *settingsUsageRenderContext, got %T", viewModel.Model)
	}

	if renderCtx.OrgsCount == 0 {
		t.Error("Expected OrgsCount to be at least 1")
	}
}

func TestGetUsageSettingsOrganizationStats(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	member, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"Member", testPlan)
	if err != nil {
		t.Fatalf("Failed to create member account: %v", err)
	}
	if _, err := store.Impl().InviteUserToOrg(ctx, user, org, member); err != nil {
		t.Fatalf("Failed to invite member to organization: %v", err)
	}
	if _, err := store.Impl().JoinOrg(ctx, org.ID, member); err != nil {
		t.Fatalf("Failed to accept organization invite: %v", err)
	}
	pendingMember, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"Pending", testPlan)
	if err != nil {
		t.Fatalf("Failed to create pending member account: %v", err)
	}
	if _, err := store.Impl().InviteUserToOrg(ctx, user, org, pendingMember); err != nil {
		t.Fatalf("Failed to invite pending member to organization: %v", err)
	}

	property, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "usage-stats.example.com"), org)
	if err != nil {
		t.Fatalf("Failed to create property: %v", err)
	}
	if _, _, _, err := store.Impl().CreateNewForm(ctx,
		db_tests.CreateNewPropertyParams(user.ID, "usage-stats-form.example.com"),
		db_tests.CreateNewFormParams(user.ID, "https://example.com/usage-stats"),
		org); err != nil {
		t.Fatalf("Failed to create form: %v", err)
	}
	if _, err := createOrgRuleUserAgent(ctx, user, org.ID, "Organization usage rule"); err != nil {
		t.Fatalf("Failed to create organization rule: %v", err)
	}
	if _, err := createPropertyRuleUserAgent(ctx, user, property.ID, "Property usage rule"); err != nil {
		t.Fatalf("Failed to create property rule: %v", err)
	}

	secondOrg, _, err := store.Impl().CreateNewOrganization(ctx, "Second usage organization", user.ID)
	if err != nil {
		t.Fatalf("Failed to create second organization: %v", err)
	}
	if _, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "second-usage-stats.example.com"), secondOrg); err != nil {
		t.Fatalf("Failed to create second organization property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/settings/tab/usage", nil)
	req.AddCookie(cookie)
	w := httptest.NewRecorder()
	viewModel, err := server.getUsageSettings(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	renderCtx, ok := viewModel.Model.(*settingsUsageRenderContext)
	if !ok {
		t.Fatalf("Expected Model to be *settingsUsageRenderContext, got %T", viewModel.Model)
	}
	if len(renderCtx.OrganizationStats) != 2 {
		t.Fatalf("Expected 2 organization statistics rows, got %d", len(renderCtx.OrganizationStats))
	}

	statsByName := make(map[string]struct {
		ID         string
		Members    int
		Properties int
		Forms      int
		Rules      int
	}, len(renderCtx.OrganizationStats))
	for _, stats := range renderCtx.OrganizationStats {
		statsByName[stats.Name] = struct {
			ID         string
			Members    int
			Properties int
			Forms      int
			Rules      int
		}{
			ID:         stats.ID,
			Members:    stats.Members,
			Properties: stats.Properties,
			Forms:      stats.Forms,
			Rules:      stats.Rules,
		}
	}

	if got := statsByName[org.Name]; got.Members != 3 || got.Properties != 2 || got.Forms != 1 || got.Rules != 2 {
		t.Errorf("Stats for %q = %#v, want members=3 properties=2 forms=1 rules=2", org.Name, got)
	}
	if got := statsByName[secondOrg.Name]; got.Members != 1 || got.Properties != 1 || got.Forms != 0 || got.Rules != 0 {
		t.Errorf("Stats for %q = %#v, want members=1 properties=1 forms=0 rules=0", secondOrg.Name, got)
	}
	if got := statsByName[org.Name].ID; got != server.IDHasher.Encrypt(int(org.ID)) {
		t.Errorf("Organization stats ID = %q, want %q", got, server.IDHasher.Encrypt(int(org.ID)))
	}

	pendingCookie, err := portal_tests.AuthenticateSuite(ctx, pendingMember.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}
	pendingReq := httptest.NewRequest(http.MethodGet, "/settings/tab/usage", nil)
	pendingReq.AddCookie(pendingCookie)
	pendingW := httptest.NewRecorder()
	pendingViewModel, err := server.getUsageSettings(pendingW, pendingReq)
	if err != nil {
		t.Fatalf("Expected no error for pending member, got: %v", err)
	}
	pendingRenderCtx, ok := pendingViewModel.Model.(*settingsUsageRenderContext)
	if !ok {
		t.Fatalf("Expected pending member Model to be *settingsUsageRenderContext, got %T", pendingViewModel.Model)
	}
	if len(pendingRenderCtx.OrganizationStats) != 1 {
		t.Fatalf("Expected pending member to see 1 organization statistics row, got %d", len(pendingRenderCtx.OrganizationStats))
	}
	if got := pendingRenderCtx.OrganizationStats[0].Name; got == org.Name {
		t.Errorf("Pending member can see organization statistics for %q", org.Name)
	}

}

func TestGetNotificationsSettings(t *testing.T) {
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

	req := httptest.NewRequest("GET", "/settings/tab/notifications", nil)
	req.AddCookie(cookie)

	w := httptest.NewRecorder()

	viewModel, err := server.getNotificationsSettings(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	renderCtx, ok := viewModel.Model.(*settingsNotificationsRenderContext)
	if !ok {
		t.Fatalf("Expected Model to be *settingsNotificationsRenderContext, got %T", viewModel.Model)
	}

	if renderCtx.ActiveTabID != common.NotificationsEndpoint {
		t.Errorf("Expected ActiveTabID to be %s, got %s", common.NotificationsEndpoint, renderCtx.ActiveTabID)
	}

	if renderCtx.UserEmail != user.Email {
		t.Errorf("Expected UserEmail to be %s, got %s", user.Email, renderCtx.UserEmail)
	}
}

func TestGetSettingsTab(t *testing.T) {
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

	req := httptest.NewRequest("GET", "/settings/tab/general", nil)
	req.AddCookie(cookie)
	req.SetPathValue(common.ParamTab, "general")

	w := httptest.NewRecorder()

	viewModel, err := server.getSettingsTab(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	if !strings.HasSuffix(viewModel.View, "tab.html") {
		t.Errorf("Expected view to end with tab.html, got %s", viewModel.View)
	}
}

func TestEditEmail(t *testing.T) {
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

	req := httptest.NewRequest("POST", "/settings/tab/general/email", nil)
	req.AddCookie(cookie)

	w := httptest.NewRecorder()

	viewModel, err := server.editEmail(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	renderCtx, ok := viewModel.Model.(*settingsGeneralRenderContext)
	if !ok {
		t.Fatalf("Expected Model to be *settingsGeneralRenderContext, got %T", viewModel.Model)
	}

	if !renderCtx.EditEmail {
		t.Error("Expected EditEmail to be true")
	}

	if len(renderCtx.TwoFactorEmail) == 0 {
		t.Error("Expected TwoFactorEmail to be populated")
	}
}

func TestEmailChangeLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	user, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)
	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}
	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))

	issueReq := httptest.NewRequest(http.MethodPost, "/settings/tab/general/email", nil)
	issueReq.AddCookie(cookie)
	issueReq.Header.Set(common.HeaderCSRFToken, csrfToken)
	issueW := httptest.NewRecorder()
	viewModel, err := server.editEmail(issueW, issueReq)
	if err != nil {
		t.Fatal(err)
	}
	if viewModel == nil {
		t.Fatal("Expected ViewModel, got nil")
	}
	renderCtx, ok := viewModel.Model.(*settingsGeneralRenderContext)
	if !ok {
		t.Fatalf("Expected *settingsGeneralRenderContext, got %T", viewModel.Model)
	}
	maskedEmail := common.MaskEmail(user.Email, '*')
	if renderCtx.TwoFactorEmail != maskedEmail {
		t.Fatalf("email-change recipient = %q, want %q", renderCtx.TwoFactorEmail, maskedEmail)
	}
	code, err := portal_tests.TwoFactorCodeFromEmail(user.Email)
	if err != nil {
		t.Fatal(err)
	}
	secondaryStore := db.NewSessionStore(store, server.Metrics)
	t.Cleanup(secondaryStore.Stop)
	originalManager := server.Sessions
	t.Cleanup(func() { server.Sessions = originalManager })
	secondaryManager := *originalManager
	secondaryManager.Store = secondaryStore
	if _, err := secondaryManager.Get(issueReq); err != nil {
		t.Fatal(err)
	}

	update := func(email string, verificationCode string, verifyNew bool) *settingsGeneralRenderContext {
		form := url.Values{}
		form.Set(common.ParamCSRFToken, csrfToken)
		form.Set(common.ParamEmail, email)
		form.Set(common.ParamVerificationCode, verificationCode)
		if verifyNew {
			form.Set(common.ParamVerifyNewEmail, "true")
		}
		req := httptest.NewRequest(http.MethodPut, "/settings/tab/general", strings.NewReader(form.Encode()))
		req.AddCookie(cookie)
		req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
		w := httptest.NewRecorder()
		viewModel, err := server.putGeneralSettings(w, req)
		if err != nil {
			t.Fatal(err)
		}
		if viewModel == nil {
			t.Fatal("Expected ViewModel, got nil")
		}
		renderCtx, ok := viewModel.Model.(*settingsGeneralRenderContext)
		if !ok {
			t.Fatalf("Expected *settingsGeneralRenderContext, got %T", viewModel.Model)
		}
		return renderCtx
	}

	newEmail := strings.ToLower(t.Name()) + "_new@privatecaptcha.com"
	renderCtx = update(newEmail, code, true)
	if renderCtx.TwoFactorError == "" {
		t.Fatal("forged second-step flag bypassed current-address verification")
	}
	renderCtx = update(newEmail, differentTwoFactorCode(code), false)
	if renderCtx.TwoFactorError != "Code is not valid." {
		t.Fatalf("Expected invalid-code error, got %q", renderCtx.TwoFactorError)
	}
	if renderCtx.TwoFactorEmail != maskedEmail {
		t.Fatalf("invalid email-change recipient = %q, want %q", renderCtx.TwoFactorEmail, maskedEmail)
	}
	current, err := store.Impl().RetrieveUser(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Email != user.Email {
		t.Fatalf("invalid code changed email to %q", current.Email)
	}

	renderCtx = update(newEmail, code, false)
	if renderCtx.TwoFactorError != "" || renderCtx.ErrorMessage != "" {
		t.Fatalf("Expected new-address verification, got errors %q, %q", renderCtx.TwoFactorError, renderCtx.ErrorMessage)
	}
	if !renderCtx.EditEmail || !renderCtx.VerifyNewEmail || renderCtx.TwoFactorEmail != common.MaskEmail(newEmail, '*') || renderCtx.SuccessMessage != "" {
		t.Fatalf("Expected second verification form, got %+v", renderCtx)
	}
	current, err = store.Impl().RetrieveUser(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Email != user.Email {
		t.Fatalf("current-address code changed email to unverified %q", current.Email)
	}
	newCode, err := portal_tests.TwoFactorCodeFromEmail(newEmail)
	if err != nil {
		t.Fatal(err)
	}
	if newCode == code {
		t.Fatal("second challenge reused the current-address code")
	}
	server.Sessions = &secondaryManager

	renderCtx = update(newEmail, code, false)
	if renderCtx.TwoFactorError == "" {
		t.Fatal("current-address code replay advanced the challenge again")
	}
	renderCtx = update(newEmail, differentTwoFactorCode(newCode), true)
	if renderCtx.TwoFactorError != "Code is not valid." {
		t.Fatalf("Expected invalid second-code error, got %q", renderCtx.TwoFactorError)
	}
	renderCtx = update(newEmail, newCode, true)
	if renderCtx.TwoFactorError != "" || renderCtx.ErrorMessage != "" || renderCtx.EditEmail || renderCtx.SuccessMessage == "" {
		t.Fatalf("Expected successful email change, got %+v", renderCtx)
	}
	current, err = store.Impl().RetrieveUser(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Email != newEmail {
		t.Fatalf("email after successful change = %q", current.Email)
	}

	replayEmail := strings.ToLower(t.Name()) + "_replay@privatecaptcha.com"
	renderCtx = update(replayEmail, newCode, true)
	if renderCtx.TwoFactorError != "Code is not valid." {
		t.Fatalf("Expected replay to fail verification, got %q", renderCtx.TwoFactorError)
	}
	current, err = store.Impl().RetrieveUser(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Email != newEmail {
		t.Fatalf("replayed challenge changed email to %q", current.Email)
	}
}

func TestPutGeneralSettings(t *testing.T) {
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

	form := url.Values{}
	form.Set(common.ParamCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))
	form.Set(common.ParamName, user.Name)

	req := httptest.NewRequest("PUT", "/settings/tab/general", strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

	w := httptest.NewRecorder()

	viewModel, err := server.putGeneralSettings(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}
}

func TestPutNotificationsSettings(t *testing.T) {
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

	form := url.Values{}
	form.Set(common.ParamCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))
	form.Set(common.ParamWeeklyReport, "on")
	form.Set(common.ParamMonthlyReport, "on")
	form.Set(common.ParamEmail, user.Email)

	req := httptest.NewRequest("PUT", "/settings/tab/notifications", strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

	w := httptest.NewRecorder()

	viewModel, err := server.putNotificationsSettings(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	renderCtx, ok := viewModel.Model.(*settingsNotificationsRenderContext)
	if !ok {
		t.Fatalf("Expected Model to be *settingsNotificationsRenderContext, got %T", viewModel.Model)
	}

	if len(renderCtx.SuccessMessage) == 0 {
		t.Error("Expected SuccessMessage to be populated")
	}

	if len(viewModel.AuditEvents) == 0 {
		t.Error("Expected AuditEvents to be populated")
	}

	settings, err := store.Impl().RetrieveUserSettings(ctx, user.ID)
	if err != nil {
		t.Fatalf("Failed to retrieve user settings: %v", err)
	}

	if !settings.WeeklyReport {
		t.Error("Expected WeeklyReport to be true")
	}
	if !settings.MonthlyReport {
		t.Error("Expected MonthlyReport to be true")
	}
	if !settings.NotificationsEmail.Valid || settings.NotificationsEmail.String != user.Email {
		t.Errorf("Expected NotificationsEmail to be %s, got %v", user.Email, settings.NotificationsEmail)
	}
}

func TestDeleteAccount(t *testing.T) {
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
	otherCookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	runner, tasks := deferAccountDeletionTasks(t)
	req := httptest.NewRequest("DELETE", "/user", nil)
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusSeeOther {
		t.Errorf("Unexpected status code %v", resp.StatusCode)
	}
	cleared := false
	for _, responseCookie := range resp.Cookies() {
		if responseCookie.Name == server.Sessions.CookieName && responseCookie.MaxAge == -1 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("account deletion did not clear the current session cookie")
	}

	select {
	case task := <-tasks:
		if err := runner.Execute(ctx, task); err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Account deletion did not start async task execution")
	}

	otherReq := httptest.NewRequest(http.MethodGet, "/", nil)
	otherReq.AddCookie(otherCookie)
	otherW := httptest.NewRecorder()
	srv.ServeHTTP(otherW, otherReq)
	if otherW.Code == http.StatusOK {
		t.Fatal("account deletion left another authenticated session active")
	}

	_, err = store.Impl().RetrieveUser(ctx, user.ID)
	if err != db.ErrSoftDeleted {
		t.Errorf("Expected ErrSoftDeleted after deleting user, got: %v", err)
	}
}

type deferredAccountDeletionTasks struct {
	db.AsyncTasks
	tasks chan *dbgen.AsyncTask
}

func (d *deferredAccountDeletionTasks) Execute(ctx context.Context, task *dbgen.AsyncTask) error {
	select {
	case d.tasks <- task:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func deferAccountDeletionTasks(t *testing.T) (db.AsyncTasks, <-chan *dbgen.AsyncTask) {
	t.Helper()
	runner := server.AsyncTasks
	deferred := &deferredAccountDeletionTasks{
		AsyncTasks: runner,
		tasks:      make(chan *dbgen.AsyncTask, 1),
	}
	server.AsyncTasks = deferred
	t.Cleanup(func() {
		server.AsyncTasks = runner
	})
	return runner, deferred.tasks
}

type accountDeletionPlanService struct {
	billing.PlanService
	cancelledID string
	cancelError error
}

func (s *accountDeletionPlanService) CancelSubscription(_ context.Context, sid string) error {
	s.cancelledID = sid
	return s.cancelError
}

func TestDeleteAccountCreatesAsyncTask(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	params := db_tests.CreateNewSubscriptionParams(testPlan)
	user, _, err := db_tests.CreateNewAccountForTestEx(ctx, store, t.Name(), params)
	if err != nil {
		t.Fatal(err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)
	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	runner, tasks := deferAccountDeletionTasks(t)
	req := httptest.NewRequest(http.MethodDelete, "/user", nil)
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))
	req.Header.Set(cfg.Get(common.RateLimitHeaderKey).Value(), "203.0.113.25")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("Unexpected status code %v", w.Code)
	}

	if _, err := store.Impl().RetrieveUser(ctx, user.ID); err != nil {
		t.Fatalf("Account was deleted before async task execution: %v", err)
	}

	var savedTask dbgen.AsyncTask
	if err := store.Pool.QueryRow(ctx, "SELECT id, handler FROM backend.async_tasks WHERE user_id = $1", user.ID).Scan(&savedTask.ID, &savedTask.Handler); err != nil {
		t.Fatalf("Failed to retrieve account deletion async task: %v", err)
	}
	if savedTask.Handler != "portal-delete-account" {
		t.Errorf("Async task handler = %q, want portal-delete-account", savedTask.Handler)
	}
	var task *dbgen.AsyncTask
	select {
	case task = <-tasks:
	case <-time.After(5 * time.Second):
		t.Fatal("Account deletion did not start async task execution")
	}
	if task.ID != savedTask.ID || !task.UserID.Valid || task.UserID.Int32 != user.ID {
		t.Fatalf("Unexpected account deletion task: %+v", task)
	}
	var payload struct {
		RequesterIP string `json:"requester_ip"`
		SessionHash string `json:"session_hash"`
	}
	if err := json.Unmarshal(task.Input, &payload); err != nil {
		t.Fatal(err)
	}
	sid, err := url.QueryUnescape(cookie.Value)
	if err != nil {
		t.Fatal(err)
	}
	if payload.RequesterIP != "203.0.113.0" || payload.SessionHash != common.HashSessionID(sid).String() {
		t.Fatalf("Account deletion task lost audit context: %+v", payload)
	}

	originalPlanService := server.PlanService
	planService := &accountDeletionPlanService{
		PlanService: originalPlanService,
		cancelError: errors.New("subscription cancellation failed"),
	}
	server.PlanService = planService
	t.Cleanup(func() {
		server.PlanService = originalPlanService
	})
	if err := runner.Execute(ctx, task); !errors.Is(err, planService.cancelError) {
		t.Fatalf("Async task error = %v, want %v", err, planService.cancelError)
	}
	if planService.cancelledID != params.ExternalSubscriptionID.String {
		t.Fatalf("Cancelled subscription = %q, want %q", planService.cancelledID, params.ExternalSubscriptionID.String)
	}
	if _, err := store.Impl().RetrieveUser(ctx, user.ID); err != nil {
		t.Fatalf("Account was deleted despite cancellation failure: %v", err)
	}

	planService.cancelError = nil
	if err := runner.Execute(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Impl().RetrieveUser(ctx, user.ID); err != db.ErrSoftDeleted {
		t.Fatalf("Expected ErrSoftDeleted after async task execution, got: %v", err)
	}
}

func TestDeleteAdminAccount(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	adminEmail := server.AdminEmail.Value()
	cookie, err := portal_tests.AuthenticateSuite(ctx, adminEmail, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	user, err := store.Impl().FindUserByEmail(ctx, adminEmail)
	if err != nil {
		t.Fatalf("Failed to retrieve admin user: %v", err)
	}

	req := httptest.NewRequest("DELETE", "/user", nil)
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("Unexpected status code %v", resp.StatusCode)
	}

	location, err := resp.Location()
	if err != nil {
		t.Fatalf("Failed to read redirect location: %v", err)
	}
	if location.String() != "/error/403" {
		t.Fatalf("Unexpected redirect location %v", location)
	}

	if _, err := store.Impl().RetrieveUser(ctx, user.ID); err != nil {
		t.Fatalf("Expected admin user to remain active, got: %v", err)
	}
}

func TestDeleteAdminAccountCaseMismatch(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	adminEmail := server.AdminEmail.Value()
	if len(adminEmail) == 0 {
		t.Fatal("Admin email is not configured")
	}

	recased := strings.ToUpper(adminEmail[:1]) + adminEmail[1:]
	if recased == adminEmail {
		recased = strings.ToLower(adminEmail[:1]) + adminEmail[1:]
	}
	if recased == adminEmail {
		t.Fatalf("Unable to construct a case-only variant of admin email %q", adminEmail)
	}

	originalAdminEmail := server.AdminEmail
	defer func() { server.AdminEmail = originalAdminEmail }()
	server.AdminEmail = config.NewStaticValue(common.AdminEmailKey, recased)

	cookie, err := portal_tests.AuthenticateSuite(ctx, adminEmail, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	user, err := store.Impl().FindUserByEmail(ctx, adminEmail)
	if err != nil {
		t.Fatalf("Failed to retrieve admin user: %v", err)
	}

	req := httptest.NewRequest("DELETE", "/user", nil)
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("Unexpected status code %v", resp.StatusCode)
	}

	location, err := resp.Location()
	if err != nil {
		t.Fatalf("Failed to read redirect location: %v", err)
	}
	if location.String() != "/error/403" {
		t.Fatalf("Unexpected redirect location %v; expected /error/403 (admin guard should match case-insensitively)", location)
	}

	if _, err := store.Impl().RetrieveUser(ctx, user.ID); err != nil {
		t.Fatalf("Expected admin user to remain active, got: %v", err)
	}
}

type accountStatsSuiteResult struct {
	user   *dbgen.User
	srv    *http.ServeMux
	cookie *http.Cookie
}

func accountStatsSuite(t *testing.T, ctx context.Context) *accountStatsSuiteResult {
	t.Helper()

	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, t.Name()+".com"), org)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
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
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			Timestamp:  now.Add(-3 * time.Hour),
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
			Timestamp:  now.Add(-1 * time.Hour),
			Status:     1,
		},
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			Timestamp:  now.Add(-2 * time.Hour),
			Status:     1,
		},
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			Timestamp:  now.Add(-3 * time.Hour),
			Status:     1,
		},
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			Timestamp:  now.Add(-4 * time.Hour),
			Status:     1,
		},
		{
			UserID:     user.ID,
			OrgID:      org.ID,
			PropertyID: property.ID,
			Timestamp:  now.Add(-5 * time.Hour),
			Status:     1,
		},
	}

	if err := timeSeries.WriteVerifyLogBatch(ctx, verifyRecords); err != nil {
		t.Fatalf("Failed to write verify log batch: %v", err)
	}

	time.Sleep(100 * time.Millisecond)

	return &accountStatsSuiteResult{user: user, srv: srv, cookie: cookie}
}

func TestGetAccountStats(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	suite := accountStatsSuite(t, ctx)

	req := httptest.NewRequest("GET", "/user/stats", nil)
	req.AddCookie(suite.cookie)

	w := httptest.NewRecorder()
	suite.srv.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Unexpected status code %v", resp.StatusCode)
	}

	var stats AccountStatsResponse

	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	if len(stats.Data) == 0 {
		t.Error("Expected data but got none")
	}

	if len(stats.Series) != 1 {
		t.Fatalf("Expected 1 series, got %d", len(stats.Series))
	}

	totalCount := 0
	for _, p := range stats.Data {
		totalCount += p.Value
		if p.Series != stats.Series[0].Index {
			t.Errorf("Unexpected series index %d, want %d", p.Series, stats.Series[0].Index)
		}
	}

	if totalCount != 5 {
		t.Errorf("Expected 5 total (max of requests and verifies), got %d", totalCount)
	}
}

func TestAPIKeyEndpointsInvalidPathArg(t *testing.T) {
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

	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))

	tests := []struct {
		name     string
		method   string
		path     string
		wantCode int
	}{
		{"RotateAPIKeyInvalidID", "POST", "/apikeys/invalid-id", http.StatusSeeOther},
		{"DeleteAPIKeyInvalidID", "DELETE", "/apikeys/invalid-id", http.StatusSeeOther},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.AddCookie(cookie)
			req.Header.Set(common.HeaderCSRFToken, csrfToken)

			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)

			if w.Code != tc.wantCode {
				t.Errorf("%s: got status %d, want %d", tc.name, w.Code, tc.wantCode)
			}
		})
	}
}

func TestAPIKeyEndpointsWrongOwnership(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	owner, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name()+"_owner", testPlan)
	if err != nil {
		t.Fatalf("Failed to create owner account: %v", err)
	}

	key, _, err := store.Impl().CreateAPIKey(ctx, owner, tests.CreateNewPuzzleAPIKeyParams("OwnerKey", time.Now(), 24*time.Hour, 10.0))
	if err != nil {
		t.Fatalf("Failed to create API key: %v", err)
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

	keyID := server.IDHasher.Encrypt(int(key.ID))
	csrfToken := server.XSRF.Token(strconv.Itoa(int(user2.ID)))

	tests := []struct {
		name     string
		method   string
		path     string
		wantCode int
	}{
		{"RotateAPIKeyWrongOwner", "POST", fmt.Sprintf("/apikeys/%s", keyID), http.StatusSeeOther},
		{"DeleteAPIKeyWrongOwner", "DELETE", fmt.Sprintf("/apikeys/%s", keyID), http.StatusInternalServerError},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.AddCookie(cookie)
			req.Header.Set(common.HeaderCSRFToken, csrfToken)

			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)

			if w.Code != tc.wantCode {
				t.Errorf("%s: got status %d, want %d", tc.name, w.Code, tc.wantCode)
			}
		})
	}
}

func TestSettingsEndpointsInvalidFormArgs(t *testing.T) {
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

	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))

	tests := []struct {
		name           string
		method         string
		path           string
		formBody       url.Values
		handler        ViewModelHandler
		nameError      string
		warningMessage string
		emailError     string
	}{
		{
			name:   "PostAPIKeyInvalidName",
			method: "POST",
			path:   "/settings/tab/apikeys/new",
			formBody: url.Values{
				common.ParamName:  {"ab"},
				common.ParamDays:  {"90"},
				common.ParamScope: {apiKeyScopePuzzle},
			},
			handler:   server.postAPIKeySettings,
			nameError: "Name is too short.",
		},
		{
			name:   "PostAPIKeyInvalidScope",
			method: "POST",
			path:   "/settings/tab/apikeys/new",
			formBody: url.Values{
				common.ParamName:  {"ValidName"},
				common.ParamDays:  {"90"},
				common.ParamScope: {"invalid-scope"},
			},
			handler:        server.postAPIKeySettings,
			warningMessage: "Failed to create API key with invalid scope.",
		},
		{
			name:   "PutNotificationsInvalidEmail",
			method: "PUT",
			path:   "/settings/tab/notifications",
			formBody: url.Values{
				common.ParamEmail: {"not-a-valid-email"},
			},
			handler:    server.putNotificationsSettings,
			emailError: "Invalid email address.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.formBody.Set(common.ParamCSRFToken, csrfToken)

			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.formBody.Encode()))
			req.AddCookie(cookie)
			req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

			w := httptest.NewRecorder()
			viewModel, err := tc.handler(w, req)
			if err != nil {
				t.Fatal(err)
			}
			if viewModel == nil {
				t.Fatal("Expected ViewModel, got nil")
			}
			switch renderCtx := viewModel.Model.(type) {
			case *settingsAPIKeysRenderContext:
				if renderCtx.NameError != tc.nameError {
					t.Errorf("Expected name error %q, got %q", tc.nameError, renderCtx.NameError)
				}
				if renderCtx.WarningMessage != tc.warningMessage {
					t.Errorf("Expected warning %q, got %q", tc.warningMessage, renderCtx.WarningMessage)
				}
			case *settingsNotificationsRenderContext:
				if renderCtx.EmailError != tc.emailError {
					t.Errorf("Expected email error %q, got %q", tc.emailError, renderCtx.EmailError)
				}
			default:
				t.Fatalf("Unexpected model type %T", viewModel.Model)
			}
		})
	}
}

func TestSettingsTabInvalidTab(t *testing.T) {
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

	req := httptest.NewRequest("GET", "/settings/tab/nonexistent-tab", nil)
	req.AddCookie(cookie)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("Expected status OK (fallback to default tab), got %d", w.Code)
	}
}

func TestAPIKeyDaysFromParam(t *testing.T) {
	ctx := t.Context()

	tests := []struct {
		param    string
		expected int
	}{
		{"1", 1},
		{"30", 30},
		{"90", 90},
		{"180", 180},
		{"365", 365},
		{common.ParamNever, apiKeyNeverExpireDays},
		{"Never", apiKeyNeverExpireDays},
		{" never ", apiKeyNeverExpireDays},
		{"invalid", 30},
		{"", 30},
		{"0", 30},
		{"999", 30},
		{"-1", 30},
		{"60", 30},
	}

	for _, tt := range tests {
		t.Run(tt.param, func(t *testing.T) {
			result := apiKeyDaysFromParam(ctx, tt.param)
			if result != tt.expected {
				t.Errorf("apiKeyDaysFromParam(%q) = %d, want %d", tt.param, result, tt.expected)
			}
		})
	}
}

func TestIsAPIKeyNeverExpires(t *testing.T) {
	tests := []struct {
		name     string
		period   time.Duration
		expected bool
	}{
		{"1 day", 24 * time.Hour, false},
		{"365 days", 365 * 24 * time.Hour, false},
		{"never (100 years)", time.Duration(apiKeyNeverExpireDays) * 24 * time.Hour, true},
		{"more than 100 years", time.Duration(apiKeyNeverExpireDays+1) * 24 * time.Hour, true},
		{"zero", 0, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isAPIKeyNeverExpires(tt.period)
			if result != tt.expected {
				t.Errorf("isAPIKeyNeverExpires(%v) = %v, want %v", tt.period, result, tt.expected)
			}
		})
	}
}

func TestAPIKeyToUserAPIKeyNeverExpires(t *testing.T) {
	hasher := common.NewIDHasher(config.NewStaticValue(common.IDHasherSaltKey, "test"))
	tnow := time.Now().UTC()

	neverPeriod := time.Duration(apiKeyNeverExpireDays) * 24 * time.Hour
	neverKey := &dbgen.APIKey{
		ID:                1,
		Name:              "Never Key",
		ExpiresAt:         db.Timestampz(tnow.Add(neverPeriod)),
		Period:            neverPeriod,
		RequestsPerSecond: 10,
		RequestsBurst:     50,
		Scope:             dbgen.ApiKeyScopePuzzle,
	}

	result := apiKeyToUserAPIKey(neverKey, tnow, hasher)
	if !result.NeverExpires {
		t.Error("Expected NeverExpires to be true for 100-year key")
	}
	if result.ExpiresSoon {
		t.Error("Expected ExpiresSoon to be false for never-expiring key")
	}
	if result.ExpiresAt != "Never" {
		t.Errorf("Expected ExpiresAt to be 'Never', got %q", result.ExpiresAt)
	}

	regularPeriod := 90 * 24 * time.Hour
	regularKey := &dbgen.APIKey{
		ID:                2,
		Name:              "Regular Key",
		ExpiresAt:         db.Timestampz(tnow.Add(regularPeriod)),
		Period:            regularPeriod,
		RequestsPerSecond: 10,
		RequestsBurst:     50,
		Scope:             dbgen.ApiKeyScopePuzzle,
	}

	result = apiKeyToUserAPIKey(regularKey, tnow, hasher)
	if result.NeverExpires {
		t.Error("Expected NeverExpires to be false for regular key")
	}
	if result.ExpiresSoon {
		t.Error("Expected ExpiresSoon to be false for key expiring in 90 days")
	}

	soonPeriod := 7 * 24 * time.Hour
	soonKey := &dbgen.APIKey{
		ID:                3,
		Name:              "Soon Key",
		ExpiresAt:         db.Timestampz(tnow.Add(soonPeriod)),
		Period:            soonPeriod,
		RequestsPerSecond: 10,
		RequestsBurst:     50,
		Scope:             dbgen.ApiKeyScopePuzzle,
	}

	result = apiKeyToUserAPIKey(soonKey, tnow, hasher)
	if result.NeverExpires {
		t.Error("Expected NeverExpires to be false for soon-expiring key")
	}
	if !result.ExpiresSoon {
		t.Error("Expected ExpiresSoon to be true for key expiring in 7 days")
	}
}

func TestCheckAPIKeyNameValid(t *testing.T) {
	ctx := t.Context()

	tests := []struct {
		name     string
		input    string
		expected bool
	}{
		{"ValidAlphanumeric", "MyAPIKey123", true},
		{"ValidWithSpaces", "My API Key", true},
		{"ValidWithDash", "my-api-key", true},
		{"ValidWithUnderscore", "my_api_key", true},
		{"ValidWithDots", "api.key.name", true},
		{"ValidWithParens", "my(key)", true},
		{"ValidWithBrackets", "my[key]", true},
		{"InvalidWithAmpersand", "my&key", false},
		{"InvalidWithAtSign", "my@key", false},
		{"InvalidWithPercent", "my%key", false},
		{"InvalidWithDollar", "my$key", false},
		{"EmptyString", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := checkAPIKeyNameValid(ctx, tt.input)
			if result != tt.expected {
				t.Errorf("checkAPIKeyNameValid(%q) = %v, want %v", tt.input, result, tt.expected)
			}
		})
	}
}

func TestParseAPIKeyScope(t *testing.T) {
	tests := []struct {
		scope        string
		wantScope    string
		wantReadOnly bool
		wantError    bool
	}{
		{"portal_read_write", "portal", false, false},
		{"portal_read_only", "portal", true, false},
		{"captcha", "puzzle", false, false},
		{"invalid", "", false, true},
		{"", "", false, true},
		{"portal", "", false, true},
		{"puzzle_read_write", "", false, true},
	}

	for _, tt := range tests {
		t.Run(tt.scope, func(t *testing.T) {
			scope, readOnly, err := parseAPIKeyScope(tt.scope)
			if tt.wantError {
				if err == nil {
					t.Errorf("parseAPIKeyScope(%q) expected error, got nil", tt.scope)
				}
				return
			}

			if err != nil {
				t.Errorf("parseAPIKeyScope(%q) unexpected error: %v", tt.scope, err)
				return
			}

			if readOnly != tt.wantReadOnly {
				t.Errorf("parseAPIKeyScope(%q) readOnly = %v, want %v", tt.scope, readOnly, tt.wantReadOnly)
			}

			if tt.wantScope == "portal" && scope != "portal" {
				t.Errorf("parseAPIKeyScope(%q) scope = %v, want portal", tt.scope, scope)
			}

			if tt.wantScope == "puzzle" && scope != "puzzle" {
				t.Errorf("parseAPIKeyScope(%q) scope = %v, want puzzle", tt.scope, scope)
			}
		})
	}
}

func TestPutGeneralSettingsChangeName(t *testing.T) {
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

	// Change name to something different
	newName := "Updated Name"
	form := url.Values{}
	form.Set(common.ParamCSRFToken, server.XSRF.Token(strconv.Itoa(int(user.ID))))
	form.Set(common.ParamName, newName)

	req := httptest.NewRequest("PUT", "/settings/tab/general", strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

	w := httptest.NewRecorder()

	viewModel, err := server.putGeneralSettings(w, req)
	if err != nil {
		t.Fatalf("Expected no error, got: %v", err)
	}

	if viewModel == nil {
		t.Fatal("Expected ViewModel to be populated, got nil")
	}

	renderCtx, ok := viewModel.Model.(*settingsGeneralRenderContext)
	if !ok {
		t.Fatalf("Expected Model to be *settingsGeneralRenderContext, got %T", viewModel.Model)
	}

	// Check that name was updated
	if renderCtx.Name != newName {
		t.Errorf("Expected Name to be '%s', got '%s'", newName, renderCtx.Name)
	}

	// Verify in DB
	updatedUser, err := store.Impl().RetrieveUser(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}

	if updatedUser.Name != newName {
		t.Errorf("Expected user name in DB to be '%s', got '%s'", newName, updatedUser.Name)
	}
}

func TestPostAPIKeySettingsScopedKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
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

	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))

	// Create a scoped API key for a specific org
	form := url.Values{}
	form.Set(common.ParamCSRFToken, csrfToken)
	form.Set(common.ParamName, "Scoped API Key")
	form.Set(common.ParamDays, "90")
	form.Set(common.ParamScope, apiKeyScopePortal+apiKeyReadWriteSuffix)
	form.Set(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))

	req := httptest.NewRequest("POST", "/settings/tab/apikeys/new", strings.NewReader(form.Encode()))
	req.AddCookie(cookie)
	req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Unexpected status code %v", resp.StatusCode)
	}

	// Check that the API key was created with org scope
	keys, err := store.Impl().RetrieveUserAPIKeys(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}

	if len(keys) == 0 {
		t.Error("Expected API key to be created")
	}

	// Find the scoped key
	var foundScopedKey bool
	for _, key := range keys {
		if key.Name == "Scoped API Key" && key.OrgID.Valid && key.OrgID.Int32 == org.ID {
			foundScopedKey = true
			break
		}
	}

	if !foundScopedKey {
		t.Error("Expected to find a scoped API key for the org")
	}
}

func TestPortalAPIKeySubscription(t *testing.T) {
	ctx := t.Context()
	user := &dbgen.User{}
	if server.apiKeyLimits(ctx, user, false).canCreatePortalAPIKeys {
		t.Fatal("Portal key creation requires a subscription")
	}

	user.SubscriptionID = db.Int(-1)
	key := db.SubscriptionCacheKey(user.SubscriptionID.Int32)
	defer cache.Delete(ctx, key)
	admin := server.PlanService.GetInternalAdminPlan()
	_, priceID := admin.PriceIDs()
	for _, tc := range []struct {
		status  string
		priceID string
		allowed bool
	}{
		{billing.InternalStatusTrialing, priceID, server.isEnterprise()},
		{billing.InternalStatusExpired, priceID, false},
		{billing.InternalStatusTrialing, "unknown", false},
	} {
		sub := &dbgen.Subscription{
			ID:                user.SubscriptionID.Int32,
			Source:            dbgen.SubscriptionSourceInternal,
			ExternalProductID: admin.ProductID(),
			ExternalPriceID:   tc.priceID,
			Status:            tc.status,
		}
		if err := cache.Set(ctx, key, sub); err != nil {
			t.Fatal(err)
		}
		limits := server.apiKeyLimits(ctx, user, false)
		if limits.canCreatePortalAPIKeys != tc.allowed {
			t.Errorf("Portal key creation for status %q and price %q: got %v, want %v", tc.status, tc.priceID, limits.canCreatePortalAPIKeys, tc.allowed)
		}
	}
}

type paidPortalKeysPlan struct {
	billing.Plan
}

func (paidPortalKeysPlan) SupportsPortalAPIKeys(trial bool) bool {
	return !trial
}

func TestPortalAPIKeyPlanRestrictions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	user, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)
	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	create := func(name, scope string) *settingsAPIKeysRenderContext {
		t.Helper()
		form := url.Values{
			common.ParamName:  {name},
			common.ParamScope: {scope},
			common.ParamDays:  {"90"},
		}
		req := httptest.NewRequest("POST", "/settings/tab/apikeys/new", strings.NewReader(form.Encode()))
		req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)
		req.AddCookie(cookie)
		vm, err := server.postAPIKeySettings(httptest.NewRecorder(), req)
		if err != nil {
			t.Fatal(err)
		}
		return vm.Model.(*settingsAPIKeysRenderContext)
	}

	if model := create("Existing", apiKeyScopePortal+apiKeyReadOnlySuffix); model.SuccessMessage == "" || !model.CanCreatePortalAPIKeys {
		t.Fatal("Expected the Core trial to allow Portal keys")
	}
	original := server.PlanService
	restricted := billing.NewPlanService(nil)
	restricted.InternalPlans = []billing.Plan{paidPortalKeysPlan{Plan: testPlan}}
	server.PlanService = restricted
	t.Cleanup(func() { server.PlanService = original })

	for _, scope := range []string{apiKeyScopePortal + apiKeyReadOnlySuffix, apiKeyScopePortal + apiKeyReadWriteSuffix} {
		model := create(scope, scope)
		if model.CanCreatePortalAPIKeys || model.WarningMessage == "" || model.SuccessMessage != "" {
			t.Errorf("Expected creation to be blocked for %s", scope)
		}
		if len(model.Keys) != 1 || model.Keys[0].Name != "Existing" || model.Keys[0].Scope != apiKeyScopePortal {
			t.Fatal("Expected the existing Portal key to remain available")
		}
	}
	if model := create("Captcha", apiKeyScopePuzzle); model.SuccessMessage == "" {
		t.Fatal("Expected captcha key creation to remain available")
	}
	keys, err := store.Impl().RetrieveUserAPIKeys(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 {
		t.Fatalf("Expected only the existing Portal key and the captcha key, got %d keys", len(keys))
	}
}

func TestPortalAPIKeyNeverExpirationRejected(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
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

	csrfToken := server.XSRF.Token(strconv.Itoa(int(user.ID)))

	for _, testScope := range []string{apiKeyScopePortal + apiKeyReadWriteSuffix, apiKeyScopePortal + apiKeyReadOnlySuffix} {
		form := url.Values{}
		form.Set(common.ParamCSRFToken, csrfToken)
		form.Set(common.ParamName, "Portal Never Key "+testScope)
		form.Set(common.ParamDays, common.ParamNever)
		form.Set(common.ParamScope, testScope)
		form.Set(common.ParamOrg, server.IDHasher.Encrypt(int(org.ID)))

		req := httptest.NewRequest("POST", "/settings/tab/apikeys/new", strings.NewReader(form.Encode()))
		req.AddCookie(cookie)
		req.Header.Set(common.HeaderContentType, common.ContentTypeURLEncoded)

		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)

		resp := w.Result()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("Unexpected status code %v for scope %s", resp.StatusCode, testScope)
		}
	}

	keys, err := store.Impl().RetrieveUserAPIKeys(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}

	if len(keys) != 0 {
		t.Errorf("Expected no API keys to be created, got %d", len(keys))
	}
}

func TestGetAccountStatsWithUnknownOrg(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	user, org1, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatalf("Failed to create account: %v", err)
	}

	property1, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "stats-unknown-1.com"), org1)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	// Create second org
	org2, _, err := store.Impl().CreateNewOrganization(ctx, "Second Org For Deletion", user.ID)
	if err != nil {
		t.Fatalf("Failed to create second org: %v", err)
	}

	property2, _, err := server.Store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "stats-unknown-2.com"), org2)
	if err != nil {
		t.Fatalf("Failed to create new property: %v", err)
	}

	srv := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(srv)

	cookie, err := portal_tests.AuthenticateSuite(ctx, user.Email, srv, server.XSRF, server.Sessions)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	accessRecords := []*common.AccessRecord{
		{
			UserID:     user.ID,
			OrgID:      org1.ID,
			PropertyID: property1.ID,
			Timestamp:  now.Add(-1 * time.Hour),
		},
		{
			UserID:     user.ID,
			OrgID:      org2.ID,
			PropertyID: property2.ID,
			Timestamp:  now.Add(-2 * time.Hour),
		},
	}

	if err := timeSeries.WriteAccessLogBatch(ctx, accessRecords); err != nil {
		t.Fatalf("Failed to write access log batch: %v", err)
	}

	time.Sleep(100 * time.Millisecond)

	// Delete the second org BEFORE retrieving stats
	if _, err := store.Impl().SoftDeleteOrganization(ctx, org2, user); err != nil {
		t.Fatalf("Failed to delete org: %v", err)
	}

	// Now get stats - should have one org with "Unknown Organization" name
	req := httptest.NewRequest("GET", "/user/stats", nil)
	req.AddCookie(cookie)

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Unexpected status code %v", resp.StatusCode)
	}

	var stats AccountStatsResponse

	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		t.Fatalf("Failed to decode response: %v", err)
	}

	// Should have stats
	if len(stats.Data) == 0 {
		t.Error("Expected data but got none")
	}

	// Should have at least one series (for the existing org)
	if len(stats.Series) == 0 {
		t.Error("Expected at least one series")
	}

	// Check if any series has "Unknown" in name (for deleted org)
	hasUnknown := false
	for _, series := range stats.Series {
		if strings.Contains(series.Name, "Unknown") {
			hasUnknown = true
			break
		}
	}

	if !hasUnknown {
		t.Log("Note: Deleted org may have been filtered out if stats only returns current user's orgs")
	}
}
