package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	db_tests "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/tests"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/monitoring"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"golang.org/x/net/idna"
)

func TestUserLimiterClearCache(t *testing.T) {
	ctx := t.Context()
	limiter := NewUserLimiter(nil, nil)
	const limitedUserID, unrestrictedUserID = 1, 2
	if err := limiter.userLimits.Set(ctx, limitedUserID, true); err != nil {
		t.Fatal(err)
	}
	if err := limiter.userLimits.SetMissing(ctx, unrestrictedUserID); err != nil {
		t.Fatal(err)
	}

	limiter.ClearCache()

	for _, userID := range []int32{limitedUserID, unrestrictedUserID} {
		if _, err := limiter.EvaluateAPIAccess(ctx, userID); err != db.ErrCacheMiss {
			t.Errorf("user %d: expected cache miss after clearing limiter, got %v", userID, err)
		}
	}
}

type edgeBackfillQuerier struct {
	*db.QuerierStub
	rows          []*dbgen.GetEdgeSettingsBySitekeyRow
	singleQueries int
	batchQueries  int
	batchSize     int
}

func (q *edgeBackfillQuerier) GetEdgeSettingsBySitekey(_ context.Context, key pgtype.UUID) (*dbgen.GetEdgeSettingsBySitekeyRow, error) {
	q.singleQueries++
	if q.Error != nil {
		return nil, q.Error
	}
	for _, row := range q.rows {
		if row.ExternalID == key {
			return row, nil
		}
	}
	return nil, pgx.ErrNoRows
}

func (q *edgeBackfillQuerier) GetEdgeSettingsBySitekeys(_ context.Context, keys []pgtype.UUID) ([]*dbgen.GetEdgeSettingsBySitekeysRow, error) {
	q.batchQueries++
	q.batchSize = len(keys)
	rows := make([]*dbgen.GetEdgeSettingsBySitekeysRow, len(q.rows))
	for i, row := range q.rows {
		rows[i] = (*dbgen.GetEdgeSettingsBySitekeysRow)(row)
	}
	return rows, q.Error
}

func TestRulesBackfillResolvesMissingOrganization(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	for _, withRule := range []bool{false, true} {
		name := "NoOrganizationRules"
		if withRule {
			name = "DisabledOrganizationEdgeValidity"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
			if err != nil {
				t.Fatal(err)
			}
			property, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "backfill-org.example.com"), org)
			if err != nil {
				t.Fatal(err)
			}
			if withRule {
				if _, _, err := store.Impl().CreateDifficultyRule(ctx, user, &dbgen.CreateDifficultyRuleParams{
					Name:              "Disable edge access",
					OrgID:             db.Int(org.ID),
					CreatorID:         db.Int(user.ID),
					Enabled:           true,
					ConditionProperty: dbgen.RuleConditionPropertyAlways,
					ConditionOperator: dbgen.RuleConditionOperatorEquals,
					ActionProperty:    dbgen.RuleActionPropertyEdgeTokenValidityInterval,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := cache.SetMissing(ctx, db.CompiledPropertyRulesCacheKey(property.ID)); err != nil {
				t.Fatal(err)
			}
			cache.Delete(ctx, db.CompiledOrgRulesCacheKey(org.ID))
			cache.Delete(ctx, db.RawOrgRulesCacheKey(org.ID))
			if err := server.Auth.backfillRulesImpl(ctx, map[int32]uint{property.ID: 1}); err != nil {
				t.Fatal(err)
			}
			compiled, _, err := store.Impl().GetCachedCompiledOrgRules(ctx, org.ID)
			if withRule {
				if err != nil || compiled.Empty() {
					t.Fatalf("organization restriction was not backfilled: %v", err)
				}
			} else if err != db.ErrNegativeCacheHit {
				t.Fatalf("empty organization rules were not negatively cached: %v", err)
			}
		})
	}
}

func TestBackfillEdgeUsesOneBatchQuery(t *testing.T) {
	first := "11111111222233334444555555555555"
	second := "22222222222233334444555555555555"
	missing := "33333333222233334444555555555555"
	databaseError := errors.New("database unavailable")
	for _, tc := range []struct {
		name    string
		batch   map[string]uint
		err     error
		queries int
	}{
		{"multiple sitekeys", map[string]uint{first: 1, second: 1, missing: 1}, nil, 1},
		{"database error", map[string]uint{first: 1, second: 1}, databaseError, 1},
		{"empty batch", nil, nil, 0},
		{"invalid sitekey", map[string]uint{"invalid": 1}, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			querier := &edgeBackfillQuerier{
				QuerierStub: &db.QuerierStub{Error: tc.err},
				rows: []*dbgen.GetEdgeSettingsBySitekeyRow{
					{ExternalID: db.UUIDFromSiteKey(first), EdgeWidgetStartMode: dbgen.EdgeWidgetStartModeLoad},
					{ExternalID: db.UUIDFromSiteKey(second), EdgeWidgetStartMode: dbgen.EdgeWidgetStartModeClick},
				},
			}
			cache := db.NewStaticCache[db.CacheKey, any](10, &db.CacheMissingValue{})
			business := db.NewBusinessWithQuerier(nil, querier, cache)
			auth := &AuthMiddleware{Store: business, UsersChan: make(chan int32, 4), Metrics: monitoring.NewStub(), backpressureTimeout: time.Second}
			if err := auth.backfillEdgeImpl(t.Context(), tc.batch); err != tc.err {
				t.Fatalf("backfill error=%v, want %v", err, tc.err)
			}
			if querier.batchQueries != tc.queries || querier.singleQueries != 0 || len(auth.UsersChan) != 0 {
				t.Fatalf("batch queries=%d single queries=%d users queued=%d", querier.batchQueries, querier.singleQueries, len(auth.UsersChan))
			}
			if tc.queries > 0 && querier.batchSize != len(tc.batch) {
				t.Fatalf("batch size=%d, want %d", querier.batchSize, len(tc.batch))
			}
			if tc.name == "multiple sitekeys" {
				for _, expected := range querier.rows {
					got, _, err := business.Impl().GetCachedEdgeSettingsBySitekey(t.Context(), db.UUIDToSiteKey(expected.ExternalID))
					if err != nil || got.EdgeWidgetStartMode != expected.EdgeWidgetStartMode {
						t.Fatalf("cached settings=%+v err=%v", got, err)
					}
				}
				if _, _, err := business.Impl().GetCachedEdgeSettingsBySitekey(t.Context(), missing); err != db.ErrNegativeCacheHit {
					t.Fatalf("missing settings cache=%v", err)
				}
			}
		})
	}
}

func TestIsAPIKeyValidNil(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tnow := time.Now().UTC()

	if isAPIKeyValid(ctx, nil, tnow) {
		t.Error("Expected nil key to be invalid")
	}
}

func TestIsAPIKeyValidDisabled(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tnow := time.Now().UTC()

	key := &dbgen.APIKey{
		ID:        1,
		Enabled:   pgtype.Bool{Valid: true, Bool: false},
		ExpiresAt: pgtype.Timestamptz{Valid: true, Time: tnow.Add(1 * time.Hour)},
	}

	if isAPIKeyValid(ctx, key, tnow) {
		t.Error("Expected disabled key to be invalid")
	}
}

func TestIsAPIKeyValidEnabledNull(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tnow := time.Now().UTC()

	key := &dbgen.APIKey{
		ID:        1,
		Enabled:   pgtype.Bool{Valid: false}, // NULL
		ExpiresAt: pgtype.Timestamptz{Valid: true, Time: tnow.Add(1 * time.Hour)},
	}

	if isAPIKeyValid(ctx, key, tnow) {
		t.Error("Expected key with NULL enabled to be invalid")
	}
}

func TestIsAPIKeyValidExpired(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tnow := time.Now().UTC()

	key := &dbgen.APIKey{
		ID:        1,
		Enabled:   pgtype.Bool{Valid: true, Bool: true},
		ExpiresAt: pgtype.Timestamptz{Valid: true, Time: tnow.Add(-1 * time.Hour)}, // Expired
	}

	if isAPIKeyValid(ctx, key, tnow) {
		t.Error("Expected expired key to be invalid")
	}
}

func TestIsAPIKeyValidExpiresAtNull(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tnow := time.Now().UTC()

	key := &dbgen.APIKey{
		ID:        1,
		Enabled:   pgtype.Bool{Valid: true, Bool: true},
		ExpiresAt: pgtype.Timestamptz{Valid: false}, // NULL
	}

	if isAPIKeyValid(ctx, key, tnow) {
		t.Error("Expected key with NULL expiration to be invalid")
	}
}

func TestIsAPIKeyValidValid(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tnow := time.Now().UTC()

	key := &dbgen.APIKey{
		ID:        1,
		Enabled:   pgtype.Bool{Valid: true, Bool: true},
		ExpiresAt: pgtype.Timestamptz{Valid: true, Time: tnow.Add(1 * time.Hour)},
	}

	if !isAPIKeyValid(ctx, key, tnow) {
		t.Error("Expected valid key to be valid")
	}
}

func TestIsAPIKeyValidExactlyExpired(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	tnow := time.Now().UTC()

	// Key expires exactly at tnow - according to the code, this is valid
	// because ExpiresAt.Before(tnow) is false when they are equal
	key := &dbgen.APIKey{
		ID:        1,
		Enabled:   pgtype.Bool{Valid: true, Bool: true},
		ExpiresAt: pgtype.Timestamptz{Valid: true, Time: tnow},
	}

	if !isAPIKeyValid(ctx, key, tnow) {
		t.Error("Expected key expiring exactly at tnow to be valid (equal is not before)")
	}
}

func TestIsOriginAllowed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		origin       string
		domain       string
		allowLocal   bool
		allowSubdoms bool
		expected     bool
	}{
		{
			name:         "EmptyDomainAllowsAnyOrigin",
			origin:       "example.com",
			domain:       "",
			allowLocal:   false,
			allowSubdoms: false,
			expected:     true,
		},
		{
			name:         "ExactDomainMatch",
			origin:       "example.com",
			domain:       "example.com",
			allowLocal:   false,
			allowSubdoms: false,
			expected:     true,
		},
		{
			name:         "DomainMismatch",
			origin:       "other.com",
			domain:       "example.com",
			allowLocal:   false,
			allowSubdoms: false,
			expected:     false,
		},
		{
			name:         "SubdomainNotAllowed",
			origin:       "sub.example.com",
			domain:       "example.com",
			allowLocal:   false,
			allowSubdoms: false,
			expected:     false,
		},
		{
			name:         "SubdomainAllowed",
			origin:       "sub.example.com",
			domain:       "example.com",
			allowLocal:   false,
			allowSubdoms: true,
			expected:     true,
		},
		{
			name:         "DeepSubdomainAllowed",
			origin:       "deep.sub.example.com",
			domain:       "example.com",
			allowLocal:   false,
			allowSubdoms: true,
			expected:     true,
		},
		{
			name:         "LocalhostNotAllowed",
			origin:       "localhost",
			domain:       "example.com",
			allowLocal:   false,
			allowSubdoms: false,
			expected:     false,
		},
		{
			name:         "LocalhostAllowed",
			origin:       "localhost",
			domain:       "example.com",
			allowLocal:   true,
			allowSubdoms: false,
			expected:     true,
		},
		{
			name:         "LocalhostSubdomainOneLevelAllowed",
			origin:       "captcha.localhost",
			domain:       "example.com",
			allowLocal:   true,
			allowSubdoms: false,
			expected:     true,
		},
		{
			name:         "LocalhostSubdomainTwoLevelsAllowed",
			origin:       "my.captcha.localhost",
			domain:       "example.com",
			allowLocal:   true,
			allowSubdoms: false,
			expected:     true,
		},
		{
			name:         "LocalhostSubdomainNotAllowed",
			origin:       "my.captcha.localhost",
			domain:       "example.com",
			allowLocal:   false,
			allowSubdoms: false,
			expected:     false,
		},
		{
			name:         "LocalhostIP127Allowed",
			origin:       "127.0.0.1",
			domain:       "example.com",
			allowLocal:   true,
			allowSubdoms: false,
			expected:     true,
		},
		{
			name:         "LocalhostIP127NotAllowed",
			origin:       "127.0.0.1",
			domain:       "example.com",
			allowLocal:   false,
			allowSubdoms: false,
			expected:     false,
		},
		{
			name:         "LocalhostIPv6Allowed",
			origin:       "::1",
			domain:       "example.com",
			allowLocal:   true,
			allowSubdoms: false,
			expected:     true,
		},
		{
			name:         "SubdomainMatchExact",
			origin:       "example.com",
			domain:       "example.com",
			allowLocal:   false,
			allowSubdoms: true,
			expected:     true,
		},
		{
			name:         "SubdomainWithSimilarSuffix",
			origin:       "notexample.com",
			domain:       "example.com",
			allowLocal:   false,
			allowSubdoms: true,
			expected:     false,
		},
		{
			name:         "MixedCaseDomainExactMatch",
			origin:       "example.com",
			domain:       "Example.com",
			allowLocal:   false,
			allowSubdoms: false,
			expected:     true,
		},
		{
			name:         "MixedCaseOriginExactMatch",
			origin:       "Example.com",
			domain:       "example.com",
			allowLocal:   false,
			allowSubdoms: false,
			expected:     true,
		},
		{
			name:         "AllCapsDomainExactMatch",
			origin:       "example.com",
			domain:       "EXAMPLE.COM",
			allowLocal:   false,
			allowSubdoms: false,
			expected:     true,
		},
		{
			name:         "MixedCaseDomainSubdomainAllowed",
			origin:       "sub.example.com",
			domain:       "Example.com",
			allowLocal:   false,
			allowSubdoms: true,
			expected:     true,
		},
		{
			name:         "MixedCaseDomainSubdomainMismatch",
			origin:       "sub.other.com",
			domain:       "Example.com",
			allowLocal:   false,
			allowSubdoms: true,
			expected:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			property := &dbgen.Property{
				Domain:          tt.domain,
				AllowLocalhost:  tt.allowLocal,
				AllowSubdomains: tt.allowSubdoms,
			}

			result := isOriginAllowed(tt.origin, property)
			if result != tt.expected {
				t.Errorf("isOriginAllowed(%q, property{Domain:%q, AllowLocalhost:%v, AllowSubdomains:%v}) = %v, want %v",
					tt.origin, tt.domain, tt.allowLocal, tt.allowSubdoms, result, tt.expected)
			}
		})
	}
}

func TestIsOriginAllowedNormalizedDomain(t *testing.T) {
	t.Parallel()

	property := &dbgen.Property{
		Domain:          "g\u00f6\u00f6gle.com",
		DomainASCII:     "xn--ggle-5qaa.com",
		AllowSubdomains: true,
	}
	for _, tc := range []struct {
		origin  string
		allowed bool
	}{
		{origin: "xn--ggle-5qaa.com", allowed: true},
		{origin: "sub.xn--ggle-5qaa.com", allowed: true},
		{origin: "g\u00f6\u00f6gle.com", allowed: false},
		{origin: "sub.g\u00f6\u00f6gle.com", allowed: false},
		{origin: "notxn--ggle-5qaa.com", allowed: false},
		{origin: "xn--ggle-5qaa.com.example.com", allowed: false},
	} {
		if got := isOriginAllowed(tc.origin, property); got != tc.allowed {
			t.Errorf("isOriginAllowed(%q) = %v, want %v", tc.origin, got, tc.allowed)
		}
	}
}

// TestIsOriginAllowedTrailingDotDomain reproduces the bug where a property
// domain entered with a trailing root dot (DNS FQDN notation, e.g.
// "example.com.") is stored verbatim and then breaks every puzzle request,
// because dot-less browser origins never match the dotted stored domain.
// The fix lives in common.ParseDomainName, which both creation paths (portal
// and management API) use, so feeding a dotted input through ParseDomainName
// must yield a dot-less domain whose DomainASCII derivation also drops the dot.
func TestIsOriginAllowedTrailingDotDomain(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{"example.com.", "https://example.com.", "Example.Com."} {
		parsed, err := common.ParseDomainName(raw)
		if err != nil {
			t.Fatalf("ParseDomainName(%q) returned error: %v", raw, err)
		}
		if strings.HasSuffix(parsed, ".") {
			t.Fatalf("ParseDomainName(%q) = %q, trailing root dot must be stripped", raw, parsed)
		}
		// ParseDomainName strips only the trailing dot; case is preserved so
		// callers (portal/API) can lowercase the result themselves.
		if raw == "Example.Com." && parsed != "Example.Com" {
			t.Fatalf("ParseDomainName(%q) = %q, want %q (case preserved)", raw, parsed, "Example.Com")
		}
		if raw != "Example.Com." && parsed != "example.com" {
			t.Fatalf("ParseDomainName(%q) = %q, want %q", raw, parsed, "example.com")
		}

		// Mirror normalizePropertyDomain (pkg/db/business_impl.go): the stored
		// domain is fed to idna.Lookup.ToASCII to derive DomainASCII, which
		// isOriginAllowed prefers over Domain.
		ascii, err := idna.Lookup.ToASCII(parsed)
		if err != nil {
			t.Fatalf("ToASCII(%q) returned error: %v", parsed, err)
		}
		if strings.HasSuffix(ascii, ".") {
			t.Fatalf("DomainASCII %q still has a trailing root dot for input %q", ascii, raw)
		}

		property := &dbgen.Property{
			Domain:          parsed,
			DomainASCII:     ascii,
			AllowSubdomains: true,
		}
		for _, tc := range []struct {
			origin  string
			allowed bool
		}{
			{origin: "example.com", allowed: true},
			{origin: "www.example.com", allowed: true},
			{origin: "deep.sub.example.com", allowed: true},
			{origin: "notexample.com", allowed: false},
			{origin: "example.com.evil.com", allowed: false},
			{origin: "other.com", allowed: false},
		} {
			if got := isOriginAllowed(tc.origin, property); got != tc.allowed {
				t.Errorf("isOriginAllowed(%q, property from %q) = %v, want %v", tc.origin, raw, got, tc.allowed)
			}
		}
	}
}

type errUserLimiter struct{}

func (errUserLimiter) CheckUsers(context.Context, map[int32]uint) error {
	return errors.New("no limits")
}

func (errUserLimiter) EvaluatePropertyAccess(context.Context, int32) (bool, error) {
	return false, errors.New("no limits")
}

func (errUserLimiter) EvaluateFormAccess(context.Context, int32) (bool, error) {
	return false, errors.New("no limits")
}

func (errUserLimiter) EvaluateAPIAccess(context.Context, int32) (bool, error) {
	return false, errors.New("no limits")
}

func (errUserLimiter) DropUser(context.Context, int32) {}

func TestAuthMiddlewareFormNormalizesExternalIDToLowerCase(t *testing.T) {
	form := &dbgen.Form{
		ID:         123,
		PropertyID: 456,
		OrgOwnerID: db.Int(7),
		OrgID:      db.Int(8),
		ExternalID: db.TestPropertyUUID,
		Enabled:    true,
		Active:     true,
	}
	lowerID := db.UUIDToString(form.ExternalID)
	upperID := strings.ToUpper(lowerID)
	if !db.CanBeValidSitekey(upperID) {
		t.Fatalf("uppercase external ID should pass CanBeValidSitekey")
	}
	if got := db.UUIDFromString(upperID); got != form.ExternalID {
		t.Fatalf("uppercase external ID should decode to the same UUID")
	}

	newMiddleware := func(cache common.Cache[db.CacheKey, any]) *AuthMiddleware {
		store := db.NewBusinessWithQuerier(nil, &db.QuerierStub{}, cache)
		return &AuthMiddleware{
			Store:               store,
			Limiter:             errUserLimiter{},
			FormChan:            make(chan string, 1),
			backpressureTimeout: time.Second,
			Metrics:             monitoring.NewStub(),
		}
	}

	t.Run("CacheHitCanonicalizesLookupAndContextValue", func(t *testing.T) {
		cache := db.NewStaticCache[db.CacheKey, any](1000, &db.CacheMissingValue{})
		if err := cache.Set(context.Background(), db.FormByExternalIDCacheKey(lowerID), form); err != nil {
			t.Fatalf("Failed to seed cache: %v", err)
		}
		am := newMiddleware(cache)

		var capturedForm *dbgen.Form
		var capturedFormID string
		handler := am.Form(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			capturedForm, _ = r.Context().Value(common.FormContextKey).(*dbgen.Form)
			capturedFormID, _ = r.Context().Value(common.FormIDContextKey).(string)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodPost, "/"+common.FormEndpoint+"/"+upperID, nil)
		req.SetPathValue(common.ParamForm, upperID)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d (uppercase path should be accepted and served)", w.Code, http.StatusOK)
		}
		if capturedForm == nil {
			t.Fatal("FormContextKey not set; expected cache hit after normalizing uppercase path to the lowercase cache key")
		}
		if capturedFormID != lowerID {
			t.Fatalf("FormIDContextKey = %q, want lowercase %q", capturedFormID, lowerID)
		}
		select {
		case refreshed := <-am.FormChan:
			t.Fatalf("did not expect refresh backfill on cache hit, got %q", refreshed)
		default:
		}
	})

	t.Run("CacheMissCanonicalizesContextValueAndBackfill", func(t *testing.T) {
		cache := db.NewStaticCache[db.CacheKey, any](1000, &db.CacheMissingValue{})
		am := newMiddleware(cache)

		var capturedForm *dbgen.Form
		var capturedFormID string
		handler := am.Form(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			capturedForm, _ = r.Context().Value(common.FormContextKey).(*dbgen.Form)
			capturedFormID, _ = r.Context().Value(common.FormIDContextKey).(string)
			w.WriteHeader(http.StatusOK)
		}))

		req := httptest.NewRequest(http.MethodPost, "/"+common.FormEndpoint+"/"+upperID, nil)
		req.SetPathValue(common.ParamForm, upperID)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
		}
		if capturedForm != nil {
			t.Fatal("did not expect FormContextKey to be set on cache miss")
		}
		if capturedFormID != lowerID {
			t.Fatalf("FormIDContextKey = %q, want lowercase %q (path should be canonicalized before being stored in context)", capturedFormID, lowerID)
		}
		select {
		case refreshed := <-am.FormChan:
			if refreshed != lowerID {
				t.Fatalf("refreshForm backfill received %q, want lowercase %q", refreshed, lowerID)
			}
		default:
			t.Fatal("expected refreshForm to be queued on cache miss")
		}
	})
}
