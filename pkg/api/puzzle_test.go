package api

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/billing"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	common_test "github.com/PrivateCaptcha/PrivateCaptcha/pkg/common/tests"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/config"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	db_tests "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/tests"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/difficulty"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/leakybucket"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/maintenance"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/monitoring"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/puzzle"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/rules"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/medama-io/go-useragent"
)

const (
	normalUserAgent    = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36"
	testPropertyDomain = "example.com"
)

type propertyLevelDifficulty struct{}

func (propertyLevelDifficulty) Difficulty(_ *leakybucket.AddResult, _ *leakybucket.AddResult, property difficulty.Property, _ leakybucket.PropertyTraffic, _ common.FingerprintStats) uint8 {
	return uint8(property.Level())
}

func newStubSystemRules(ctx context.Context) *rules.CompiledRules {
	return rules.NewRulesCompiler(nil).Compile(ctx, []*dbgen.DifficultyRule{{
		Enabled:           true,
		ConditionProperty: dbgen.RuleConditionPropertyClientSideDetection,
		ConditionOperator: dbgen.RuleConditionOperatorIn,
		ConditionValueStr: db.Text("automation"),
		ActionProperty:    dbgen.RuleActionPropertyDifficultyLevelPercent,
		ActionValue:       300,
	}})
}

func TestPuzzleHandlerDefaultRules(t *testing.T) {
	for _, tc := range []struct {
		name         string
		hints        string
		propertyRule bool
		orgRule      bool
		block        bool
		nonmatch     bool
		nonterminal  bool
		cold         bool
		wantLevel    uint8
		wantRuleID   int32
	}{
		{
			name:      "AutomationFallback",
			hints:     "automation",
			wantLevel: uint8(common.DifficultyLevelMedium + 3*common.DifficultyDelta/2),
		},
		{
			name:      "CustomDoesNotTriggerFallback",
			hints:     "custom",
			wantLevel: uint8(common.DifficultyLevelMedium),
		},
		{
			name:      "CombinedDetectionFallback",
			hints:     "automation,custom",
			wantLevel: uint8(common.DifficultyLevelMedium + 3*common.DifficultyDelta/2),
		},
		{
			name:      "NoHints",
			wantLevel: uint8(common.DifficultyLevelMedium),
		},
		{
			name:      "UnknownHint",
			hints:     "unknown",
			wantLevel: uint8(common.DifficultyLevelMedium),
		},
		{
			name:         "PropertyRule",
			hints:        "automation",
			propertyRule: true,
			wantLevel:    uint8(common.DifficultyLevelMedium + common.DifficultyDelta/2),
			wantRuleID:   42,
		},
		{
			name:         "PropertyRuleWithoutHints",
			propertyRule: true,
			wantLevel:    uint8(common.DifficultyLevelMedium + common.DifficultyDelta/2),
			wantRuleID:   42,
		},
		{
			name:       "OrganizationRule",
			hints:      "automation",
			orgRule:    true,
			wantLevel:  uint8(common.DifficultyLevelMedium + common.DifficultyDelta/2),
			wantRuleID: 43,
		},
		{
			name:         "NonterminalPropertyRule",
			hints:        "automation",
			propertyRule: true,
			nonterminal:  true,
			wantLevel:    uint8(common.DifficultyLevelMedium + common.DifficultyDelta/2),
			wantRuleID:   42,
		},
		{
			name:        "NonterminalOrganizationRule",
			hints:       "automation",
			orgRule:     true,
			nonterminal: true,
			wantLevel:   uint8(common.DifficultyLevelMedium + common.DifficultyDelta/2),
			wantRuleID:  43,
		},
		{
			name:         "PropertyAndOrganizationRules",
			hints:        "automation",
			propertyRule: true,
			orgRule:      true,
			wantLevel:    uint8(common.DifficultyLevelMedium + common.DifficultyDelta),
			wantRuleID:   43,
		},
		{
			name:         "NonmatchingPropertyRule",
			hints:        "automation",
			propertyRule: true,
			nonmatch:     true,
			wantLevel:    uint8(common.DifficultyLevelMedium),
		},
		{
			name:      "NonmatchingOrganizationRule",
			hints:     "automation",
			orgRule:   true,
			nonmatch:  true,
			wantLevel: uint8(common.DifficultyLevelMedium),
		},
		{
			name:         "NonmatchingPropertyAndOrganizationRules",
			hints:        "automation",
			propertyRule: true,
			orgRule:      true,
			nonmatch:     true,
			wantLevel:    uint8(common.DifficultyLevelMedium),
		},
		{
			name:         "Blocked",
			hints:        "automation",
			propertyRule: true,
			block:        true,
		},
		{
			name:    "OrganizationBlock",
			hints:   "automation",
			orgRule: true,
			block:   true,
		},
		{
			name:      "ColdProperty",
			hints:     "automation",
			cold:      true,
			wantLevel: uint8(common.DifficultyLevelMedium),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			property := &dbgen.Property{
				ID: 1,
				ExternalID: pgtype.UUID{
					Valid: true,
					Bytes: [16]byte{1},
				},
				OrgID:            db.Int(2),
				OrgOwnerID:       db.Int(3),
				Level:            db.Int2(int16(common.DifficultyLevelMedium)),
				Growth:           dbgen.DifficultyGrowthMedium,
				ValidityInterval: puzzle.MaxValidityPeriod,
			}
			cache := db.NewStaticCache[db.CacheKey, any](10, &db.CacheMissingValue{})
			if err := cache.SetMissing(ctx, db.CompiledPropertyRulesCacheKey(property.ID)); err != nil {
				t.Fatal(err)
			}
			if err := cache.SetMissing(ctx, db.CompiledOrgRulesCacheKey(property.OrgID.Int32)); err != nil {
				t.Fatal(err)
			}
			parser := useragent.NewParser()
			for _, source := range []struct {
				enabled bool
				key     db.CacheKey
				ruleID  int32
			}{
				{
					enabled: tc.propertyRule,
					key:     db.CompiledPropertyRulesCacheKey(property.ID),
					ruleID:  42,
				},
				{
					enabled: tc.orgRule,
					key:     db.CompiledOrgRulesCacheKey(property.OrgID.Int32),
					ruleID:  43,
				},
			} {
				if !source.enabled {
					continue
				}
				rule := &dbgen.DifficultyRule{
					ID:                source.ruleID,
					Enabled:           true,
					ConditionProperty: dbgen.RuleConditionPropertyAlways,
					ActionProperty:    dbgen.RuleActionPropertyDifficultyLevelPercent,
					ActionValue:       100,
					Terminal:          !tc.nonterminal,
				}
				if tc.nonmatch {
					rule.ConditionProperty = dbgen.RuleConditionPropertyClientSideDetection
					rule.ConditionOperator = dbgen.RuleConditionOperatorIn
					rule.ConditionOperatorNegated = true
					rule.ConditionValueStr = db.Text("automation")
				}
				if tc.block {
					rule.ActionProperty = dbgen.RuleActionPropertyHTTPRequest
				}
				compiled := rules.NewRulesCompiler(parser).Compile(ctx, []*dbgen.DifficultyRule{rule})
				if err := cache.Set(ctx, source.key, compiled); err != nil {
					t.Fatal(err)
				}
			}
			memory := db.NewMemoryTimeSeries()
			capture := &capturingTimeSeries{
				TimeSeriesStore: memory,
				accessRecords:   make(chan *common.AccessRecord, 1),
			}
			levels := difficulty.NewLevelsEx(capture, propertyLevelDifficulty{}, 1, time.Minute)
			levels.Init(time.Hour, time.Hour, time.Second, &sync.WaitGroup{})
			defer levels.Stop()
			config := testsConfigStore()
			verifier := NewVerifier(config, nil, config.Get(common.FingerprintHeaderKey), parser)
			if err := verifier.Update(ctx); err != nil {
				t.Fatal(err)
			}
			srv := &Server{
				BusinessDB:  db.NewBusinessEx(nil, cache),
				Verifier:    verifier,
				Levels:      levels,
				Metrics:     monitoring.NewStub(),
				SystemRules: newSystemRulesServer(t).SystemRules,
			}
			if !tc.cold {
				ctx = context.WithValue(ctx, common.PropertyContextKey, property)
			}
			ctx = context.WithValue(ctx, common.SitekeyContextKey, db.UUIDToSiteKey(property.ExternalID))
			ctx = context.WithValue(ctx, common.RateLimitKeyContextKey, netip.MustParseAddr("192.0.2.1"))
			req := httptest.NewRequest(http.MethodGet, "/puzzle", nil).WithContext(ctx)
			req.Header.Set("User-Agent", normalUserAgent)
			req.Header.Set(common.HeaderClientHints, tc.hints)
			w := httptest.NewRecorder()
			srv.puzzleHandler(w, req)
			if tc.block {
				if w.Code != http.StatusForbidden {
					t.Fatalf("status = %d, want forbidden", w.Code)
				}
				return
			}
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want OK", w.Code)
			}
			issued, _, err := parsePuzzle(w.Result())
			if err != nil {
				t.Fatal(err)
			}
			if issued.Difficulty() != tc.wantLevel {
				t.Errorf("difficulty = %d, want %d", issued.Difficulty(), tc.wantLevel)
			}
			if tc.cold {
				return
			}
			select {
			case record := <-capture.accessRecords:
				if record.RuleID != tc.wantRuleID {
					t.Errorf("access rule ID = %d, want %d", record.RuleID, tc.wantRuleID)
				}
				if err := memory.WriteAccessLogBatch(ctx, []*common.AccessRecord{record}); err != nil {
					t.Fatal(err)
				}
				day := record.Timestamp.UTC().Truncate(24 * time.Hour)
				stats, err := memory.RetrievePropertyRuleStatsByPeriod(ctx, 3, 2, 1, day)
				if err != nil {
					t.Fatal(err)
				}
				if tc.wantRuleID == 0 && len(stats) != 0 {
					t.Fatalf("fallback counted in rule statistics: %+v", stats)
				}
				if tc.wantRuleID > 0 && (len(stats) != 1 || stats[0].RuleID != tc.wantRuleID || stats[0].Count != 1) {
					t.Fatalf("custom rule %d missing from statistics: %+v", tc.wantRuleID, stats)
				}
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for access record")
			}
		})
	}
}

func TestRetrievePropertyRulesSystemRules(t *testing.T) {
	compiler := rules.NewRulesCompiler(useragent.NewParser())
	propertyRules := compiler.Compile(t.Context(), []*dbgen.DifficultyRule{{
		ID:                42,
		Enabled:           true,
		ConditionProperty: dbgen.RuleConditionPropertyAlways,
		ActionProperty:    dbgen.RuleActionPropertyDifficultyGrowth,
		ActionValue:       1,
	}})
	orgRules := compiler.Compile(t.Context(), []*dbgen.DifficultyRule{{
		ID:                43,
		Enabled:           true,
		ConditionProperty: dbgen.RuleConditionPropertyAlways,
		ActionProperty:    dbgen.RuleActionPropertyDifficultyGrowth,
		ActionValue:       2,
	}})
	for _, tc := range []struct {
		name            string
		propertyRules   *rules.CompiledRules
		orgRules        *rules.CompiledRules
		wantSystemRules bool
	}{
		{
			name:            "NoCustomRules",
			wantSystemRules: true,
		},
		{
			name:            "EmptyPropertyRules",
			propertyRules:   rules.NewCompiledRules(nil),
			wantSystemRules: true,
		},
		{
			name:            "EmptyOrganizationRules",
			orgRules:        rules.NewCompiledRules(nil),
			wantSystemRules: true,
		},
		{
			name:            "BothEmptyRuleSources",
			propertyRules:   rules.NewCompiledRules(nil),
			orgRules:        rules.NewCompiledRules(nil),
			wantSystemRules: true,
		},
		{
			name:          "PropertyRules",
			propertyRules: propertyRules,
		},
		{
			name:     "OrganizationRules",
			orgRules: orgRules,
		},
		{
			name:          "BothCustomRuleSources",
			propertyRules: propertyRules,
			orgRules:      orgRules,
		},
		{
			name:          "PropertyRulesWithEmptyOrganizationRules",
			propertyRules: propertyRules,
			orgRules:      rules.NewCompiledRules(nil),
		},
		{
			name:          "EmptyPropertyRulesWithOrganizationRules",
			propertyRules: rules.NewCompiledRules(nil),
			orgRules:      orgRules,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cache := db.NewStaticCache[db.CacheKey, any](10, &db.CacheMissingValue{})
			for key, compiled := range map[db.CacheKey]*rules.CompiledRules{
				db.CompiledPropertyRulesCacheKey(1): tc.propertyRules,
				db.CompiledOrgRulesCacheKey(2):      tc.orgRules,
			} {
				var err error
				if compiled == nil {
					err = cache.SetMissing(ctx, key)
				} else {
					err = cache.Set(ctx, key, compiled)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			srv := &Server{
				BusinessDB:  db.NewBusinessEx(nil, cache),
				SystemRules: newStubSystemRules(ctx),
			}
			pair := srv.retrievePropertyRules(ctx, &dbgen.Property{
				ID:    1,
				OrgID: db.Int(2),
			})
			if got := !pair.SystemRules.Empty(); got != tc.wantSystemRules {
				t.Fatalf("has system rules = %v, want %v", got, tc.wantSystemRules)
			}
			if pair.PropertyRules != tc.propertyRules || pair.OrgRules != tc.orgRules {
				t.Fatal("system rules replaced a custom rule source")
			}
		})
	}
}

func TestPuzzleEdgeValidityUsesCachedRules(t *testing.T) {
	for _, tc := range []struct {
		name            string
		missingProperty bool
		missingOrg      bool
		invalidCache    bool
		disabledRule    bool
		want            time.Duration
	}{
		{
			name:            "PropertyRulesPending",
			missingProperty: true,
			want:            24 * time.Hour,
		},
		{
			name:       "OrganizationRulesPending",
			missingOrg: true,
			want:       24 * time.Hour,
		},
		{
			name:         "InvalidCachedPropertyRules",
			invalidCache: true,
			want:         24 * time.Hour,
		},
		{
			name: "KnownEmptyRules",
			want: 24 * time.Hour,
		},
		{
			name:         "KnownDisabledRule",
			disabledRule: true,
		},
		{
			name:         "CachedDisablingRuleWithPendingOrgRules",
			missingOrg:   true,
			disabledRule: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cache := db.NewStaticCache[db.CacheKey, any](20, &db.CacheMissingValue{})
			for key, missing := range map[db.CacheKey]bool{
				db.CompiledPropertyRulesCacheKey(1): tc.missingProperty,
				db.CompiledOrgRulesCacheKey(2):      tc.missingOrg,
			} {
				if !missing {
					if err := cache.SetMissing(ctx, key); err != nil {
						t.Fatal(err)
					}
				}
			}
			parser := useragent.NewParser()
			if tc.invalidCache {
				if err := cache.Set(ctx, db.CompiledPropertyRulesCacheKey(1), "invalid"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.disabledRule {
				compiled := rules.NewRulesCompiler(parser).Compile(ctx, []*dbgen.DifficultyRule{{
					Enabled:           true,
					ConditionProperty: dbgen.RuleConditionPropertyAlways,
					ActionProperty:    dbgen.RuleActionPropertyEdgeTokenValidityInterval,
				}})
				if err := cache.Set(ctx, db.CompiledPropertyRulesCacheKey(1), compiled); err != nil {
					t.Fatal(err)
				}
			}
			cfg := testsConfigStore()
			verifier := NewVerifier(cfg, nil, cfg.Get(common.FingerprintHeaderKey), parser)
			if err := verifier.Update(ctx); err != nil {
				t.Fatal(err)
			}
			srv := &Server{
				BusinessDB: db.NewBusinessEx(nil, cache),
				Verifier:   verifier,
				Levels:     difficulty.NewLevelsEx(db.NewMemoryTimeSeries(), fixedPuzzleDifficulty(100), 1, time.Minute),
				Metrics:    monitoring.NewStub(),
				Auth: &AuthMiddleware{
					RulesChan:           make(chan int32, 1),
					backpressureTimeout: time.Second,
					Metrics:             monitoring.NewStub(),
				},
			}
			property := &dbgen.Property{
				ID:                        1,
				ExternalID:                db.UUIDFromSiteKey("11111111222233334444555555555555"),
				OrgID:                     db.Int(2),
				OrgOwnerID:                db.Int(3),
				ValidityInterval:          time.Hour,
				EdgeTokenValidityInterval: 24 * time.Hour,
			}
			ctx = context.WithValue(ctx, common.PropertyContextKey, property)
			ctx = context.WithValue(ctx, common.RateLimitKeyContextKey, netip.MustParseAddr("192.0.2.1"))
			req := httptest.NewRequest(http.MethodGet, "/puzzle", nil).WithContext(ctx)
			req.Header.Set(common.HeaderCaptchaVersion, "1")
			req.Header.Set(common.HeaderPuzzleVersion, "3")
			w := httptest.NewRecorder()
			srv.puzzleHandler(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("puzzle status = %d, want OK", w.Code)
			}
			issued, _, err := parsePuzzle(w.Result())
			if err != nil {
				t.Fatal(err)
			}
			if issued.Version() != puzzle.PuzzleVersion3 || issued.EdgeTokenValidity() != tc.want {
				t.Fatalf("puzzle version=%d validity=%v, want v3 validity=%v", issued.Version(), issued.EdgeTokenValidity(), tc.want)
			}
			if got := len(srv.Auth.RulesChan) > 0; got != (tc.missingProperty || tc.missingOrg) {
				t.Errorf("backfill queued = %v", got)
			}
		})
	}
}

func createArgonAPIProperty(t *testing.T) (*dbgen.User, *dbgen.Organization, *dbgen.Property, string) {
	t.Helper()
	user, org, err := db_tests.CreateNewAccountForTest(t.Context(), store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	params := db_tests.CreateNewPropertyParams(user.ID, testPropertyDomain)
	params.Level = db.Int2(int16(common.DifficultyLevelSmall))
	property, _, err := store.Impl().CreateNewProperty(t.Context(), params, org)
	if err != nil {
		t.Fatal(err)
	}
	return user, org, property, db.UUIDToSiteKey(property.ExternalID)
}

func setArgonAPIPropertyChallenge(t *testing.T, property *dbgen.Property, challenge dbgen.ChallengeType) *dbgen.Property {
	t.Helper()
	ctx := t.Context()
	sitekey := db.UUIDToSiteKey(property.ExternalID)
	if _, err := store.Pool.Exec(ctx, "UPDATE backend.properties SET challenge = $1 WHERE id = $2", challenge, property.ID); err != nil {
		t.Fatal(err)
	}
	cache.Delete(ctx, db.PropertyBySitekeyCacheKey(sitekey))
	refreshed, err := store.Impl().RetrievePropertyBySitekey(ctx, sitekey)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.Challenge != challenge {
		t.Fatalf("cached challenge = %q, want %q", refreshed.Challenge, challenge)
	}
	return refreshed
}

func TestArgonPropertyIssuesVersionTwoPuzzle(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	_, _, property, sitekey := createArgonAPIProperty(t)
	if property.Challenge != dbgen.ChallengeTypeBlake2b {
		t.Fatalf("new property challenge = %q", property.Challenge)
	}
	response, err := puzzleSuite(t.Context(), sitekey, property.Domain)
	if err != nil {
		t.Fatal(err)
	}
	initial, _, err := parsePuzzle(response)
	if err != nil || initial.Challenge() != puzzle.ChallengeBlake2b || initial.PuzzleID() == 0 {
		t.Fatalf("initial puzzle = %v, error = %v", initial, err)
	}

	setArgonAPIPropertyChallenge(t, property, dbgen.ChallengeTypeArgon2ID)
	response, err = puzzleSuiteEx(t.Context(), http.MethodGet, sitekey, property.Domain, "1")
	if err != nil {
		t.Fatal(err)
	}
	legacy, _, err := parsePuzzle(response)
	if err != nil || legacy.Challenge() != puzzle.ChallengeBlake2b || legacy.PuzzleID() == 0 {
		t.Fatalf("legacy widget puzzle = %v, error = %v", legacy, err)
	}
	if notice := response.Header.Get(common.HeaderWidgetNotice); notice == "" {
		t.Fatal("legacy widget is missing compatibility notice")
	}
	response, err = puzzleSuiteEx(t.Context(), http.MethodGet, sitekey, property.Domain, "2")
	if err != nil {
		t.Fatal(err)
	}
	extended, _, err := parsePuzzle(response)
	if err != nil || extended.Challenge() != puzzle.ChallengeArgon2ID {
		t.Fatalf("extended widget puzzle = %v, error = %v", extended, err)
	}
	response, err = puzzleSuite(t.Context(), sitekey, property.Domain)
	if err != nil {
		t.Fatal(err)
	}
	issued, _, err := parsePuzzle(response)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := issued.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if issued.Challenge() != puzzle.ChallengeArgon2ID || len(encoded) != 48 || issued.PuzzleID() == 0 || issued.SolutionsCount() != puzzle.Argon2IDSolutionsCount {
		t.Fatalf("opted-in puzzle: challenge = %d, bytes = %d, ID = %d, count = %d", issued.Challenge(), len(encoded), issued.PuzzleID(), issued.SolutionsCount())
	}

	cache.Delete(t.Context(), db.PropertyBySitekeyCacheKey(sitekey))
	response, err = puzzleSuite(t.Context(), sitekey, property.Domain)
	if err != nil {
		t.Fatal(err)
	}
	stub, _, err := parsePuzzle(response)
	if err != nil || stub.Challenge() != puzzle.ChallengeBlake2b || stub.PuzzleID() != 0 {
		t.Fatalf("cache-miss stub = %v, error = %v", stub, err)
	}
	loaded, err := store.Impl().RetrievePropertyBySitekey(t.Context(), sitekey)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), common.PropertyContextKey, loaded)
	ctx = context.WithValue(ctx, common.RateLimitKeyContextKey, netip.MustParseAddr("192.0.2.1"))
	levels := difficulty.NewLevelsEx(db.NewMemoryTimeSeries(), fixedPuzzleDifficulty(151), 1, time.Minute)
	low, _, err := server.Verifier.PuzzleForRequest(httptest.NewRequest(http.MethodGet, "/puzzle", nil).WithContext(ctx), levels, nil, nil)
	if err != nil || low.Challenge() != puzzle.ChallengeBlake2b || low.Difficulty() != 151 {
		t.Fatalf("low-end fallback = %v, error = %v", low, err)
	}
}

func TestArgonPropertyWithDisabledBudgetIssuesBlakePuzzle(t *testing.T) {
	if testing.Short() {
		t.Skip("requires PostgreSQL")
	}
	_, _, property, sitekey := createArgonAPIProperty(t)
	setArgonAPIPropertyChallenge(t, property, dbgen.ChallengeTypeArgon2ID)

	previousBudget := server.Verifier.Argon2IDMemoryBudgetKey
	server.Verifier.Argon2IDMemoryBudgetKey = config.NewStaticValue(common.Argon2IDMemoryBudgetKey, "0")
	server.Verifier.UpdateConfigs(t.Context())
	t.Cleanup(func() {
		server.Verifier.Argon2IDMemoryBudgetKey = previousBudget
		server.Verifier.UpdateConfigs(t.Context())
	})

	response, err := puzzleSuiteEx(t.Context(), http.MethodGet, sitekey, property.Domain, "2")
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("puzzle status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	issued, _, err := parsePuzzle(response)
	if err != nil {
		t.Fatal(err)
	}
	if issued.Challenge() != puzzle.ChallengeBlake2b || issued.PuzzleID() == 0 {
		t.Fatalf("disabled Argon2id puzzle = %v, want non-stub Blake2b", issued)
	}
	if notice := response.Header.Get(common.HeaderWidgetNotice); notice != "" {
		t.Fatalf("disabled Argon2id notice = %q, want empty", notice)
	}
}

func puzzleSuite(ctx context.Context, sitekey, domain string) (*http.Response, error) {
	return puzzleSuiteEx(ctx, http.MethodGet, sitekey, domain)
}

func puzzleSuiteEx(ctx context.Context, method, sitekey, domain string, version ...string) (*http.Response, error) {
	slog.Log(ctx, common.LevelTrace, "Running puzzle suite", "domain", domain, "sitekey", sitekey)
	srv := http.NewServeMux()
	server.Setup("", true /*verbose*/, common.NoopMiddleware).Register(srv)

	//srv.HandleFunc("/", catchAll)

	req, err := http.NewRequest(method, "/"+common.PuzzleEndpoint, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Origin", common_test.PrependProtocol(domain))
	req.Header.Set(cfg.Get(common.RateLimitHeaderKey).Value(), common_test.GenerateRandomIPv4())
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36")
	if len(version) > 0 {
		req.Header.Set(common.HeaderCaptchaVersion, version[0])
	}
	if len(version) > 1 {
		req.Header.Set(common.HeaderPuzzleVersion, version[1])
	}

	q := req.URL.Query()
	q.Add(common.ParamSiteKey, sitekey)
	req.URL.RawQuery = q.Encode()

	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	resp := w.Result()
	return resp, nil
}

func randomUUID() *pgtype.UUID {
	eid := &pgtype.UUID{Valid: true}

	for i := range eid.Bytes {
		eid.Bytes[i] = byte(rand.Int())
	}

	return eid
}

func buildPuzzleRequest(t *testing.T, sitekey string) (*http.Request, *httptest.ResponseRecorder, *http.ServeMux) {
	t.Helper()

	srv := http.NewServeMux()
	server.Setup("", true /*verbose*/, common.NoopMiddleware).Register(srv)

	req, err := http.NewRequest(http.MethodGet, "/"+common.PuzzleEndpoint, nil)
	if err != nil {
		t.Fatal(err)
	}

	req.Header.Set(cfg.Get(common.RateLimitHeaderKey).Value(), common_test.GenerateRandomIPv4())

	q := req.URL.Query()
	q.Add(common.ParamSiteKey, sitekey)
	req.URL.RawQuery = q.Encode()

	w := httptest.NewRecorder()
	return req, w, srv
}

func puzzleSuiteWithBackfillWait(t *testing.T, ctx context.Context, sitekey, domain string, waiter func()) {
	t.Helper()

	resp, err := puzzleSuite(ctx, sitekey, domain)
	if err != nil {
		t.Fatal(err)
	}

	// first request is successful, until we backfill
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Unexpected status code %d", resp.StatusCode)
	}

	waiter()

	resp, err = puzzleSuite(ctx, sitekey, domain)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("Unexpected status code %d", resp.StatusCode)
	}
}

func TestGetPuzzleWithoutAccount(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	t.Parallel()

	sitekey := db.UUIDToSiteKey(*randomUUID())
	ctx := t.Context()

	puzzleSuiteWithBackfillWait(t, ctx, sitekey, testPropertyDomain, func() {
		for i := 0; i < 10; i++ {
			time.Sleep(authBackfillDelay)

			if _, _, err := store.Impl().GetCachedPropertyBySitekey(ctx, sitekey); err != db.ErrCacheMiss {
				break
			} else {
				slog.DebugContext(ctx, "Waiting for property to be cached", "attempt", i, common.ErrAttr(err))
			}
		}
	})
}

func TestGetPuzzleWithoutSubscription(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	t.Parallel()

	ctx := t.Context()

	user, org, err := db_tests.CreateNewBareAccount(ctx, store, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	property, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, testPropertyDomain), org)
	if err != nil {
		t.Fatal(err)
	}

	sitekey := db.UUIDToSiteKey(property.ExternalID)
	if found := cache.Delete(ctx, db.PropertyBySitekeyCacheKey(sitekey)); !found {
		t.Fatal("property was not found in cache")
	}

	puzzleSuiteWithBackfillWait(t, ctx, sitekey, property.Domain, func() {
		// the reason we have this flaky delay is that otherwise we need access to
		// internal cache of user limiter in auth middleware (to check like WithoutAccount test does)
		time.Sleep(5 * authBackfillDelay)
	})
}

func TestGetPuzzleDisabledUser(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	t.Parallel()

	ctx := t.Context()

	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}

	property, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, testPropertyDomain), org)
	if err != nil {
		t.Fatal(err)
	}

	if err := db_tests.DisableUserForTest(ctx, store, user.ID); err != nil {
		t.Fatal(err)
	}

	sitekey := db.UUIDToSiteKey(property.ExternalID)
	if found := cache.Delete(ctx, db.PropertyBySitekeyCacheKey(sitekey)); !found {
		t.Fatal("property was not found in cache")
	}

	puzzleSuiteWithBackfillWait(t, ctx, sitekey, property.Domain, func() {
		time.Sleep(5 * authBackfillDelay)
	})
}

func parsePuzzle(resp *http.Response) (*puzzle.ComputePuzzle, string, error) {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", err
	}
	responseStr := string(body)
	puzzleStr, _, _ := strings.Cut(responseStr, ".")
	decodedData, err := base64.StdEncoding.DecodeString(puzzleStr)
	if err != nil {
		return nil, "", err
	}

	p := new(puzzle.ComputePuzzle)
	err = p.UnmarshalBinary(decodedData)
	if err != nil {
		return nil, "", err
	}

	return p, responseStr, nil
}

func TestOptionsPuzzle(t *testing.T) {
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

	resp, err := puzzleSuiteEx(ctx, http.MethodOptions, db.UUIDToSiteKey(property.ExternalID), property.Domain)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("Unexpected status code %d", resp.StatusCode)
	}
}

func TestGetPuzzle(t *testing.T) {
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

	resp, err := puzzleSuite(ctx, db.UUIDToSiteKey(property.ExternalID), property.Domain)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Unexpected status code %d", resp.StatusCode)
	}

	p, _, err := parsePuzzle(resp)
	if err != nil {
		t.Fatal(err)
	}

	if p.IsZero() {
		t.Errorf("Response puzzle is zero")
	}

	noticeHeader := resp.Header.Values(common.HeaderWidgetNotice)
	if len(noticeHeader) > 0 {
		t.Errorf("Expected no notice header, got %q", noticeHeader)
	}
}

func TestFingerprintHeaderReload(t *testing.T) {
	profile := config.NewStaticValue(common.FingerprintHeaderKey, "X-Profile")
	clientIP := config.NewStaticValue(common.FingerprintHeaderKey, "X-Client-IP")
	v := NewVerifier(testsConfigStore(), nil, profile, nil)
	req := httptest.NewRequest(http.MethodGet, "/puzzle", nil)
	req.Header.Set("X-Profile", "browser:1.2")
	req.Header.Set("X-Client-IP", "192.0.2.1")
	remote := netip.MustParseAddr("203.0.113.1")
	if _, track := v.requestFingerprint(req, remote); track {
		t.Fatal("fingerprint tracking was enabled before the first update")
	}
	if err := v.Update(t.Context()); err != nil {
		t.Fatal(err)
	}
	profileID, track := v.requestFingerprint(req, remote)
	if !track {
		t.Fatal("initial update did not enable tracking")
	}
	v.FingerprintHeaderKey = clientIP
	v.UpdateConfigs(t.Context())
	ipID, track := v.requestFingerprint(req, remote)
	if track || ipID == profileID {
		t.Fatal("IP header did not replace the profile header")
	}

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 1000 {
			id, track := v.requestFingerprint(req, remote)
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
	if _, track := server.Verifier.requestFingerprint(req, netip.MustParseAddr("192.0.2.1")); !track {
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
	today := time.Now().UTC().Truncate(24 * time.Hour)
	now := today.In(time.FixedZone("west", -7*3600))
	fp := uint64(1<<63) | common.RandomFingerprint()
	sites, recurring, neutral := common.RandomFingerprint(), common.RandomFingerprint(), common.RandomFingerprint()
	weekly, expired, stub := common.RandomFingerprint(), common.RandomFingerprint(), common.RandomFingerprint()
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
		add(fp, 7, 8901, 4, uint64(i))
		add(fp, 8, 8902, 6, uint64(i))
		add(recurring, 3, 8900, 4, uint64(i))
		add(weekly, 1+i%7, int32(8900+i), 0, 0)
		add(expired, 8, 8900, 4, uint64(i))
		add(stub, 0, 8900, 4, uint64(i))
		add(0, 0, 8900, 4, uint64(i))
	}
	add(fp, 0, 8900, 6, 0)
	add(fp, 0, 8901, 0, 0)
	add(fp, 7, 8902, 6, 0)
	add(sites, 0, 8900, 0, 0)
	add(sites, 0, 8901, 0, 0)
	add(neutral, 0, 8900, 4, 1)
	add(neutral, 0, 8900, 4, 2)

	want := map[uint64]common.FingerprintStats{
		fp: {
			DailyPrefixes:    9,
			WeeklyPrefixes:   9,
			DailyProperties:  2,
			WeeklyProperties: 3,
			SuspiciousDays:   2,
		},
		sites: {DailyProperties: 2},
		recurring: {
			WeeklyPrefixes:   8,
			WeeklyProperties: 1,
			SuspiciousDays:   1,
		},
		weekly: {WeeklyProperties: 8},
	}
	for _, store := range fingerprintStores() {
		// Split dates over several inserts, including a retry. The result must not depend on background part merges.
		for _, batch := range [][]*common.AccessRecord{records[:40], records[40:], records[:40]} {
			if err := store.WriteAccessLogBatch(ctx, batch); err != nil {
				t.Fatal(err)
			}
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
		if err != nil || got[fp].DailyPrefixes != 8 || got[fp].WeeklyPrefixes != 16 || got[fp].SuspiciousDays != 1 {
			t.Errorf("%T before UTC midnight: %+v, %v", store, got[fp], err)
		}
	}
}

func TestFingerprintWarmup(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	high, low := common.RandomFingerprint(), common.RandomFingerprint()
	var records []*common.AccessRecord
	for i := range 300 {
		for _, days := range []int{0, 1} {
			id := high
			if i < 4 {
				id = low
			}
			at := now.AddDate(0, 0, -days)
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
	for _, store := range fingerprintStores() {
		if err := store.WriteAccessLogBatch(ctx, records); err != nil {
			t.Fatal(err)
		}
		top, err := store.RetrieveFingerprintStats(ctx, now, common.FingerprintQueryParams{
			Limit:              1,
			SuspiciousPrefixes: 8,
		})
		if err != nil || len(top) != 1 || top[high].DailyPrefixes != 32 || top[high].WeeklyPrefixes != 224 {
			t.Fatalf("%T top profile = %+v, %v", store, top, err)
		}
		levels := difficulty.NewLevels(store, 1, time.Minute)
		asOf := now
		job := &maintenance.FingerprintWarmupJob{
			Levels: levels,
			Now:    func() time.Time { return asOf },
		}
		if err := job.RunOnce(ctx, job.NewParams()); err != nil {
			t.Fatal(err)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := job.RunOnce(canceled, job.NewParams()); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled refresh returned %v", err)
		}
		prop := difficulty.NewStubProperty(8902, true, 1, 1, 100, dbgen.DifficultyGrowthMedium)
		traffic := leakybucket.PropertyTraffic{VerificationRate: 1}
		request := func(id uint64) uint8 {
			asOf = asOf.Add(time.Minute)
			return levels.Difficulty(ctx, id, prop, asOf, traffic)
		}
		base := request(common.RandomFingerprint())
		// Saturated today plus one preceding day above the eight-network threshold
		if got := request(high); got != base+17 {
			t.Errorf("%T first request = %d, want %d", store, got, base+17)
		}
		if got := request(low); got != base+4 {
			t.Errorf("%T low-rate request = %d, want %d", store, got, base+4)
		}
		asOf = now.AddDate(0, 0, 1)
		if err := job.RunOnce(ctx, job.NewParams()); err != nil {
			t.Fatal(err)
		}
		if request(high) != base+16 || request(low) != base {
			t.Errorf("%T did not replace daily counts with the weekly baseline at midnight", store)
		}
	}
}

func TestFingerprintSnapshotHighCardinality(t *testing.T) {
	ts, ok := timeSeries.(*db.TimeSeriesDB)
	if !ok {
		t.Skip("requires ClickHouse")
	}
	ctx := t.Context()
	// Keep this workload outside the live snapshot window of other tests
	asOf := time.Now().UTC().AddDate(0, 0, -14)
	// Each day adds 150k candidates that touched two properties but are neutral across the week.
	// LIMIT alone cannot bound GROUP BY.
	for day := 1; day <= 7; day++ {
		if _, err := ts.Clickhouse.ExecContext(ctx, `
INSERT INTO privatecaptcha.puzzle_stats_fingerprint_issued_daily
SELECT {day:Date}, {offset:UInt64} + id, uniqState(toInt32(1 + number % 2)), uniqState(toUInt8(4), id)
FROM (SELECT intDiv(number, 2) AS id, number FROM numbers(300000))
GROUP BY id SETTINGS max_threads = 2`,
			clickhouse.Named("day", asOf.AddDate(0, 0, -day).Format(time.DateOnly)),
			clickhouse.Named("offset", uint64(day*150_000))); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ts.Clickhouse.ExecContext(ctx, `
INSERT INTO privatecaptcha.puzzle_stats_fingerprint_issued_daily
SELECT {day:Date}, id, uniqState(toInt32(1)), uniqState(toUInt8(4), number)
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

func TestGetTestPuzzle(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()

	resp, err := puzzleSuite(ctx, db.TestPropertySitekey, "localhost" /*domain*/)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Unexpected status code %d", resp.StatusCode)
	}

	p, _, err := parsePuzzle(resp)
	if err != nil {
		t.Fatal(err)
	}

	if !p.IsZero() {
		t.Errorf("Test puzzle response is not zero puzzle")
	}
}

// setup is the same as for successful test, but we tombstone key in cache
func TestPuzzleCachePriority(t *testing.T) {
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

	sitekey := db.UUIDToSiteKey(property.ExternalID)

	err = cache.SetMissing(ctx, db.PropertyBySitekeyCacheKey(sitekey))
	if err != nil {
		t.Fatal(err)
	}

	resp, err := puzzleSuite(ctx, sitekey, property.Domain)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("Unexpected status code %d", resp.StatusCode)
	}
}

// Test puzzle endpoint with invalid origin (mismatched domain)
func TestGetPuzzleInvalidOrigin(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()

	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}

	// Create property for one domain
	property, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "correct-domain.com"), org)
	if err != nil {
		t.Fatal(err)
	}

	sitekey := db.UUIDToSiteKey(property.ExternalID)

	// Ensure property is cached first
	_, err = store.Impl().RetrievePropertyBySitekey(ctx, sitekey)
	if err != nil {
		t.Fatal(err)
	}

	// Try to access puzzle with wrong origin (different domain)
	resp, err := puzzleSuite(ctx, sitekey, "wrong-domain.com")
	if err != nil {
		t.Fatal(err)
	}

	// Should be forbidden because origin doesn't match property domain
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("Expected status forbidden for invalid origin, got %d", resp.StatusCode)
	}

	resp, err = puzzleSuite(ctx, sitekey, property.Domain)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected status OK for correct origin, got %d", resp.StatusCode)
	}
}

func TestGetPuzzleInvalidSitekeyLength(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()

	// Valid sitekey length is db.SitekeyLen. Truncate one character to make it invalid.
	validSitekey := db.UUIDToSiteKey(*randomUUID())
	truncatedSitekey := validSitekey[:len(validSitekey)-1]

	resp, err := puzzleSuite(ctx, truncatedSitekey, testPropertyDomain)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected status BadRequest for invalid sitekey length, got %d", resp.StatusCode)
	}
}

func TestOptionsPuzzleInvalidSitekeyTooShort(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	validSitekey := db.UUIDToSiteKey(*randomUUID())
	truncatedSitekey := validSitekey[:len(validSitekey)-1]

	resp, err := puzzleSuiteEx(ctx, http.MethodOptions, truncatedSitekey, testPropertyDomain)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected status BadRequest for too-short sitekey, got %d", resp.StatusCode)
	}
}

func TestOptionsPuzzleInvalidSitekeyTooLong(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	validSitekey := db.UUIDToSiteKey(*randomUUID())
	extendedSitekey := validSitekey + "a"

	resp, err := puzzleSuiteEx(ctx, http.MethodOptions, extendedSitekey, testPropertyDomain)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected status BadRequest for too-long sitekey, got %d", resp.StatusCode)
	}
}

func TestGetPuzzleEmptyOriginWithReferer(t *testing.T) {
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

	sitekey := db.UUIDToSiteKey(property.ExternalID)

	req, w, srv := buildPuzzleRequest(t, sitekey)
	req.Header.Set(common.HeaderReferer, common_test.PrependProtocol(property.Domain))

	srv.ServeHTTP(w, req)

	resp := w.Result()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected status OK when Referer is set, got %d", resp.StatusCode)
	}
}

func TestGetPuzzleBothOriginAndRefererEmpty(t *testing.T) {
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

	sitekey := db.UUIDToSiteKey(property.ExternalID)

	req, w, srv := buildPuzzleRequest(t, sitekey)

	srv.ServeHTTP(w, req)

	resp := w.Result()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("Expected status BadRequest when both Origin and Referer are empty, got %d", resp.StatusCode)
	}
}

func TestGetPuzzleDisabledProperty(t *testing.T) {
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

	sitekey := db.UUIDToSiteKey(property.ExternalID)

	// First verify the property works
	resp, err := puzzleSuite(ctx, sitekey, property.Domain)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected status OK before disabling, got %d", resp.StatusCode)
	}

	// Now disable the property
	if err := db_tests.DisableProperty(ctx, store, property.ID); err != nil {
		t.Fatal(err)
	}

	// Clear cache and reload the property from DB so it has Enabled: false
	cache.Delete(ctx, db.PropertyBySitekeyCacheKey(sitekey))
	_, err = store.Impl().RetrievePropertyBySitekey(ctx, sitekey)
	if err != db.ErrDisabled {
		t.Fatalf("Expected ErrDisabled after reloading disabled property, got %v", err)
	}

	// Now the puzzle request should be forbidden
	resp, err = puzzleSuite(ctx, sitekey, property.Domain)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("Expected status Forbidden for disabled property, got %d", resp.StatusCode)
	}
}

func TestRecaptchaVerifyHandlerInvalidFormData(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	srv := http.NewServeMux()
	server.Setup("", true /*verbose*/, common.NoopMiddleware).Register(srv)

	tests := []struct {
		name        string
		body        string
		contentType string
		wantStatus  int
	}{
		{
			name:        "InvalidFormEncoding",
			body:        string([]byte{0xff, 0xfe}), // Invalid UTF-8 - no valid secret field
			contentType: common.ContentTypeURLEncoded,
			wantStatus:  http.StatusBadRequest, // Empty secret due to invalid form data
		},
		{
			name:        "FormTooLarge",
			body:        "response=" + strings.Repeat("a", maxSolutionsBodySize), // 9 + 262144 = 262153 bytes, exceeds 262144 limit
			contentType: common.ContentTypeURLEncoded,
			wantStatus:  http.StatusBadRequest, // Secret is empty due to body limit being hit during form parsing
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/"+common.SiteVerifyEndpoint, strings.NewReader(tt.body))
			req.Header.Set(common.HeaderContentType, tt.contentType)
			req.Header.Set(cfg.Get(common.RateLimitHeaderKey).Value(), common_test.GenerateRandomIPv4())

			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)

			if w.Code != tt.wantStatus {
				t.Errorf("Expected status %d, got %d", tt.wantStatus, w.Code)
			}
		})
	}
}

func TestPCVerifyHandlerInvalidFormData(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()

	user, _, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}

	apikey, _, err := store.Impl().CreateAPIKey(ctx, user, db_tests.CreateNewPuzzleAPIKeyParams(t.Name()+"-apikey", time.Now(), 1*time.Hour, 10.0))
	if err != nil {
		t.Fatal(err)
	}
	secret := db.UUIDToSecret(apikey.ExternalID)

	srv := http.NewServeMux()
	server.Setup("", true /*verbose*/, common.NoopMiddleware).Register(srv)

	tests := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{
			name:       "EmptyBody",
			body:       "",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "BodyTooLarge",
			body:       strings.Repeat("a", maxSolutionsBodySize+1), // Over MaxBytesHandler limit
			wantStatus: http.StatusBadRequest,                       // ReadAll fails, returns bad request
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/"+common.VerifyEndpoint, strings.NewReader(tt.body))
			req.Header.Set(common.HeaderAPIKey, secret)
			req.Header.Set(cfg.Get(common.RateLimitHeaderKey).Value(), common_test.GenerateRandomIPv4())

			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)

			if w.Code != tt.wantStatus {
				t.Errorf("Expected status %d, got %d", tt.wantStatus, w.Code)
			}
		})
	}
}

func TestGetPuzzleWithNoticeHeader(t *testing.T) {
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

	// Temporarily set the notice provider to return a test message
	prev := server.NoticeProvider
	server.NoticeProvider = &db_tests.StubNoticeProvider{Value: "test notice message"}
	defer func() { server.NoticeProvider = prev }()

	resp, err := puzzleSuite(ctx, db.UUIDToSiteKey(property.ExternalID), property.Domain)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Unexpected status code %d", resp.StatusCode)
	}

	if noticeHeader := resp.Header.Get(common.HeaderWidgetNotice); len(noticeHeader) > 0 {
		t.Errorf("Expected empty notice header without property flag, got %q", noticeHeader)
	}

	property.ShowNotice = true

	resp, err = puzzleSuite(ctx, db.UUIDToSiteKey(property.ExternalID), property.Domain)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Unexpected status code %d", resp.StatusCode)
	}

	if noticeHeader := resp.Header.Get(common.HeaderWidgetNotice); noticeHeader != "test notice message" {
		t.Errorf("Expected notice header %q, got %q", "test notice message", noticeHeader)
	}
}

// newSystemRulesServer creates a Server with an Auth middleware whose
// RulesCompiler is backed by a real user-agent parser, matching the
// production enterprise configuration. initSystemRules is then called
// so that s.SystemRules reflects the result of the startup code path.
func newSystemRulesServer(t *testing.T) *Server {
	t.Helper()
	parser := useragent.NewParser()
	srv := &Server{
		Auth: NewAuthMiddleware(nil, nil, billing.NewPlanService(nil), monitoring.NewStub(), rules.NewRulesCompiler(parser)),
	}
	srv.initSystemRules(t.Context())
	return srv
}

func TestInitSystemRulesPopulates(t *testing.T) {
	srv := newSystemRulesServer(t)

	if srv.SystemRules == nil {
		t.Fatal("SystemRules is nil after initSystemRules")
	}
	if srv.SystemRules.Empty() {
		t.Fatal("SystemRules is empty after initSystemRules")
	}
}

func TestInitSystemRulesAutomationDetection(t *testing.T) {
	srv := newSystemRulesServer(t)

	property := difficulty.NewStubProperty(1, true, 1, 1, int16(common.DifficultyLevelMedium), dbgen.DifficultyGrowthMedium)
	for _, tc := range []struct {
		name       string
		clientHint string
		secCHUA    string
		wantLevel  int16
	}{
		{
			name:       "WidgetHint",
			clientHint: "automation",
			wantLevel:  int16(common.DifficultyLevelMedium + 3*common.DifficultyDelta/2),
		},
		{
			name:      "HeadlessBrand",
			secCHUA:   `"Chromium";v="120", "HeadlessChrome";v="120"`,
			wantLevel: int16(common.DifficultyLevelMedium + 3*common.DifficultyDelta/2),
		},
		{
			name:       "BothSignals",
			clientHint: "automation",
			secCHUA:    `"Chromium";v="120", "HeadlessChrome";v="120"`,
			wantLevel:  int16(min(common.MaxDifficultyLevel, common.DifficultyLevelMedium+3*common.DifficultyDelta)),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/puzzle", nil)
			req.Header.Set("User-Agent", normalUserAgent)
			if tc.clientHint != "" {
				req.Header.Set(common.HeaderClientHints, tc.clientHint)
			}
			if tc.secCHUA != "" {
				req.Header.Set("Sec-CH-UA", tc.secCHUA)
			}
			applied, _ := srv.SystemRules.Apply(rules.NewRequestInfo(req, ""), property)
			if applied.Level() != tc.wantLevel {
				t.Fatalf("applied level = %d, want %d", applied.Level(), tc.wantLevel)
			}
			if applied.RuleID() != 0 {
				t.Fatalf("applied rule ID = %d, want 0 (excluded from statistics)", applied.RuleID())
			}
		})
	}
}

func TestInitSystemRulesNoMatchWithoutHints(t *testing.T) {
	srv := newSystemRulesServer(t)

	property := difficulty.NewStubProperty(1, true, 1, 1, int16(common.DifficultyLevelMedium), dbgen.DifficultyGrowthMedium)
	req := httptest.NewRequest(http.MethodGet, "/puzzle", nil)
	req.Header.Set("User-Agent", normalUserAgent)
	ri := rules.NewRequestInfo(req, "")

	applied, _ := srv.SystemRules.Apply(ri, property)
	if applied.Level() != property.Level() {
		t.Fatalf("applied level = %d, want unchanged %d", applied.Level(), property.Level())
	}
}

func TestInitSystemRulesUnknownHintDoesNotMatch(t *testing.T) {
	srv := newSystemRulesServer(t)

	property := difficulty.NewStubProperty(1, true, 1, 1, int16(common.DifficultyLevelMedium), dbgen.DifficultyGrowthMedium)
	req := httptest.NewRequest(http.MethodGet, "/puzzle", nil)
	req.Header.Set("User-Agent", normalUserAgent)
	req.Header.Set(common.HeaderClientHints, "unknown")
	ri := rules.NewRequestInfo(req, "")

	applied, _ := srv.SystemRules.Apply(ri, property)
	if applied.Level() != property.Level() {
		t.Fatalf("applied level = %d, want unchanged %d", applied.Level(), property.Level())
	}
}
