package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	common_test "github.com/PrivateCaptcha/PrivateCaptcha/pkg/common/tests"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/config"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
	dbgen "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/generated"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/tests"
	db_test "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/tests"
	db_tests "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/tests"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/puzzle"
)

func TestNormalizeApiPropertyInput(t *testing.T) {
	tests := []struct {
		name     string
		input    apiCreatePropertyInput
		expected apiCreatePropertyInput
	}{
		{
			name: "normalizes all fields with invalid/out-of-range values",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "  Test Property  ",
					Level:           new(999),
					Growth:          new("invalid"),
					ValiditySeconds: new(-100),
					MaxReplayCount:  new(2_000_000),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test Property",
					Level:           new(int(common.MaxDifficultyLevel)),
					Growth:          new("medium"),
					ValiditySeconds: new(int((6 * time.Hour).Seconds())),
					MaxReplayCount:  new(1_000_000),
				},
			},
		},
		{
			name: "clamps to minimum values",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(0),
					Growth:          new("medium"),
					ValiditySeconds: new(0),
					MaxReplayCount:  new(0),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall - common.DifficultyDelta)),
					Growth:          new("medium"),
					ValiditySeconds: new(int((6 * time.Hour).Seconds())),
					MaxReplayCount:  new(1),
				},
			},
		},
		{
			name: "preserves valid values",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test Property",
					Level:           new(int(common.DifficultyLevelSmall - common.DifficultyDelta + 1)),
					Growth:          new("fast"),
					ValiditySeconds: new(3600),
					MaxReplayCount:  new(100),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test Property",
					Level:           new(int(common.DifficultyLevelSmall - common.DifficultyDelta + 1)),
					Growth:          new("fast"),
					ValiditySeconds: new(3600),
					MaxReplayCount:  new(100),
				},
			},
		},
		{
			name: "caps validity at one day",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test Property",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(int((48 * time.Hour).Seconds())),
					MaxReplayCount:  new(100),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test Property",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(int(puzzle.MaxValidityPeriod.Seconds())),
					MaxReplayCount:  new(100),
				},
			},
		},
		{
			name: "caps validity before duration conversion",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test Property",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(math.MaxInt),
					MaxReplayCount:  new(100),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test Property",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(int(puzzle.MaxValidityPeriod.Seconds())),
					MaxReplayCount:  new(100),
				},
			},
		},
		{
			name: "accepts all valid growth values",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall - common.DifficultyDelta + 1)),
					Growth:          new("constant"),
					ValiditySeconds: new(3600),
					MaxReplayCount:  new(100),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall - common.DifficultyDelta + 1)),
					Growth:          new("constant"),
					ValiditySeconds: new(3600),
					MaxReplayCount:  new(100),
				},
			},
		},
		{
			name: "snaps sub-bucket input to nearest lower bucket",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(60),
					MaxReplayCount:  new(5),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(300),
					MaxReplayCount:  new(5),
				},
			},
		},
		{
			name: "snaps in-range non-canonical input to nearest bucket",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(1200),
					MaxReplayCount:  new(1),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(600),
					MaxReplayCount:  new(1),
				},
			},
		},
		{
			name: "validity tie rounds down to lower bucket",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(2700),
					MaxReplayCount:  new(1),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(1800),
					MaxReplayCount:  new(1),
				},
			},
		},
		{
			name: "validity snaps to nearest upper bucket",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(3000),
					MaxReplayCount:  new(1),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(3600),
					MaxReplayCount:  new(1),
				},
			},
		},
		{
			name: "snaps 40m down to 30m bucket",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(2400),
					MaxReplayCount:  new(1),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(1800),
					MaxReplayCount:  new(1),
				},
			},
		},
		{
			name: "preserves exact bucket value 6h",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(21600),
					MaxReplayCount:  new(1),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(21600),
					MaxReplayCount:  new(1),
				},
			},
		},
		{
			name: "snaps 7h down to 6h instead of silently dropping to 1h",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(25200),
					MaxReplayCount:  new(1),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(21600),
					MaxReplayCount:  new(1),
				},
			},
		},
		{
			name: "snaps 2h down to 1h",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(7200),
					MaxReplayCount:  new(1),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(3600),
					MaxReplayCount:  new(1),
				},
			},
		},
		{
			name: "minimum positive input snaps to 5m bucket",
			input: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(1),
					MaxReplayCount:  new(1),
				},
			},
			expected: apiCreatePropertyInput{
				Domain: "example.com",
				apiPropertySettings: apiPropertySettings{
					Name:            "Test",
					Level:           new(int(common.DifficultyLevelSmall)),
					Growth:          new("medium"),
					ValiditySeconds: new(300),
					MaxReplayCount:  new(1),
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := &apiCreatePropertyInput{}
			*input = tt.input
			input.Normalize()

			if input.Name != tt.expected.Name {
				t.Errorf("Name: got %q, want %q", input.Name, tt.expected.Name)
			}
			if got, want := ptrIntOr(input.Level, -1), ptrIntOr(tt.expected.Level, -1); got != want {
				t.Errorf("Level: got %d, want %d", got, want)
			}
			if got, want := ptrStringOr(input.Growth, ""), ptrStringOr(tt.expected.Growth, ""); got != want {
				t.Errorf("Growth: got %q, want %q", got, want)
			}
			if got, want := ptrIntOr(input.MaxReplayCount, -1), ptrIntOr(tt.expected.MaxReplayCount, -1); got != want {
				t.Errorf("MaxReplayCount: got %d, want %d", got, want)
			}
			if got, want := ptrIntOr(input.ValiditySeconds, -1), ptrIntOr(tt.expected.ValiditySeconds, -1); got != want {
				t.Errorf("ValiditySeconds: got %d, want %d", got, want)
			}
		})
	}
}

func TestNormalizeEdgeTokenLifetime(t *testing.T) {
	for _, tt := range []struct {
		name, input string
		want        *int
	}{
		{"omitted", `{"name":"test"}`, nil},
		{"null", `{"name":"test","edge_token_validity_seconds":null}`, nil},
		{"disabled", `{"name":"test","edge_token_validity_seconds":0}`, new(0)},
		{"enabled", `{"name":"test","edge_token_validity_seconds":3600}`, new(3600)},
		{"minimum", `{"name":"test","edge_token_validity_seconds":1}`, new(300)},
		{"nearest lower", `{"name":"test","edge_token_validity_seconds":2400}`, new(1800)},
		{"tie rounds down", `{"name":"test","edge_token_validity_seconds":2700}`, new(1800)},
		{"nearest upper", `{"name":"test","edge_token_validity_seconds":3000}`, new(3600)},
		{"negative", `{"name":"test","edge_token_validity_seconds":-1}`, new(0)},
		{"capped at one day", `{"name":"test","edge_token_validity_seconds":99999999}`, new(86400)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var input apiPropertySettings
			if err := json.Unmarshal([]byte(tt.input), &input); err != nil {
				t.Fatal(err)
			}
			input.Normalize()
			if (input.EdgeTokenValiditySeconds == nil) != (tt.want == nil) {
				t.Fatalf("edge token validity presence = %v, want %v", input.EdgeTokenValiditySeconds != nil, tt.want != nil)
			}
			if tt.want != nil && *input.EdgeTokenValiditySeconds != *tt.want {
				t.Fatalf("edge token validity = %d, want %d", *input.EdgeTokenValiditySeconds, *tt.want)
			}
		})
	}
}

func TestPropertyAPIDoesNotExposeWidgetStartMode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		property any
	}{
		{"create", &apiCreatePropertyInput{}},
		{"update", &apiUpdatePropertyInput{}},
		{"output", &apiPropertyOutput{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := json.Unmarshal([]byte(`{"name":"test","edge_widget_start_mode":"load"}`), tc.property); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(tc.property)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			if _, found := fields["edge_widget_start_mode"]; found {
				t.Fatalf("property API exposes widget start mode: %s", data)
			}
		})
	}
}

func TestEdgeTokenSettingRequiresSigner(t *testing.T) {
	s := &Server{IDHasher: common.NewIDHasher(config.NewStaticValue(common.IDHasherSaltKey, "test"))}
	create := &apiCreatePropertyInput{Domain: "example.com", apiPropertySettings: apiPropertySettings{Name: "Test", EdgeTokenValiditySeconds: new(3600)}}
	if code := s.doCreateProperty(t.Context(), slog.Default(), create, &dbgen.User{}, &dbgen.Organization{}, false, false); code.Success() {
		t.Fatal("create accepted edge lifetime without signing key")
	}
	update := &apiUpdatePropertyInput{ID: s.IDHasher.Encrypt(1), apiPropertySettings: apiPropertySettings{Name: "Test", EdgeTokenValiditySeconds: new(3600)}}
	if code := s.doUpdateProperty(t.Context(), slog.Default(), update, &dbgen.User{}, &dbgen.Organization{}); code.Success() {
		t.Fatal("update accepted edge lifetime without signing key")
	}
}

func TestDoCreatePropertyRejectsParsedEmptyDomain(t *testing.T) {
	// The worker's per-property creator must reject parsed-empty domains when
	// FeatureEmptyDomains is disabled, even if the raw input is non-empty (e.g.
	// "/" or "http://:8080"). This returns at the feature-flag gate, so it does
	// not require a database or edge-token signer and runs under -short.
	s := &Server{FeatureFlags: stubFeatureFlags(false)}
	cases := []struct {
		name   string
		domain string
	}{
		{"EmptyString", ""},
		{"Slash", "/"},
		{"HostOnlyPort", "http://:8080"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			property := &apiCreatePropertyInput{Domain: tc.domain, apiPropertySettings: apiPropertySettings{Name: "Test"}}
			code := s.doCreateProperty(t.Context(), slog.Default(), property, &dbgen.User{}, &dbgen.Organization{}, false, false)
			if code != common.StatusPropertyDomainEmptyError {
				t.Fatalf("doCreateProperty(Domain=%q) = %s, want %s", tc.domain, code, common.StatusPropertyDomainEmptyError)
			}
		})
	}
}

func TestUpdatePropertyEdgeLifetimeRequiresDomain(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	noDomain, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, ""), org)
	if err != nil {
		t.Fatal(err)
	}
	withDomain, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "edge.example.com"), org)
	if err != nil {
		t.Fatal(err)
	}
	localhost, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "localhost"), org)
	if err != nil {
		t.Fatal(err)
	}
	private, public := newTestEdgeKeyPair(t)
	signer := NewEdgeTokenSigner(
		"",
		newEdgeTestConfig(config.NewStaticValue(common.EdgeTokenSigningPrivateKeyKey, private), config.NewStaticValue(common.EdgeTokenSigningPublicKeyKey, public)),
	)
	if err := signer.Update(ctx); err != nil {
		t.Fatal(err)
	}
	previous := server.EdgeTokens
	server.EdgeTokens = signer
	t.Cleanup(func() { server.EdgeTokens = previous })
	for _, tt := range []struct {
		name     string
		property *dbgen.Property
		ttl      time.Duration
		code     common.StatusCode
		uncached bool
	}{
		{"cached no domain with edge enabled", noDomain, time.Hour, common.StatusPropertyEdgeDomainError, false},
		{"uncached no domain with edge enabled", noDomain, time.Hour, common.StatusOrgPermissionsError, true},
		{"cached localhost with edge enabled", localhost, time.Hour, common.StatusPropertyEdgeDomainError, false},
		{"cached domain with edge enabled", withDomain, time.Hour, common.StatusOK, false},
		{"uncached domain with edge enabled", withDomain, time.Hour, common.StatusOK, true},
		{"no domain with edge disabled", noDomain, 0, common.StatusOK, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.uncached {
				store.Cache.Delete(ctx, db.PropertyByIDCacheKey(tt.property.ID))
			} else if err := store.Cache.Set(ctx, db.PropertyByIDCacheKey(tt.property.ID), tt.property); err != nil {
				t.Fatal(err)
			}
			input := &apiUpdatePropertyInput{
				ID: server.IDHasher.Encrypt(int(tt.property.ID)),
				apiPropertySettings: apiPropertySettings{
					Name: tt.property.Name, EdgeTokenValiditySeconds: new(int(tt.ttl.Seconds())),
				},
			}
			code := server.doUpdateProperty(ctx, slog.Default(), input, user, nil)
			if code != tt.code {
				t.Fatalf("update for domain %q and lifetime %v: status %v, want %v", tt.property.Domain, tt.ttl, code, tt.code)
			}
			stored, err := store.Impl().RetrieveOrgProperty(ctx, org, tt.property.ID)
			if err != nil {
				t.Fatal(err)
			}
			wantTTL := time.Duration(0)
			if tt.code.Success() {
				wantTTL = tt.ttl
			}
			if stored.EdgeTokenValidityInterval != wantTTL {
				t.Fatalf("stored edge lifetime = %v, want %v", stored.EdgeTokenValidityInterval, wantTTL)
			}
		})
	}
}

func TestUpdatePropertyEdgeLifetimePresence(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	property, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "edge-presence.example.com"), org)
	if err != nil {
		t.Fatal(err)
	}
	previous := server.EdgeTokens
	t.Cleanup(func() { server.EdgeTokens = previous })
	signer := newTestEdgeSigner(t)
	for _, scoped := range []bool{false, true} {
		for _, tc := range []struct {
			name, field   string
			initial, want time.Duration
			needsSigner   bool
		}{
			{name: "omitted", initial: time.Hour, want: time.Hour},
			{name: "null", field: `,"edge_token_validity_seconds":null`, initial: time.Hour, want: time.Hour},
			{name: "disabled", field: `,"edge_token_validity_seconds":0`, initial: time.Hour},
			{name: "enabled", field: `,"edge_token_validity_seconds":3600`, want: time.Hour, needsSigner: true},
			{name: "changed", field: `,"edge_token_validity_seconds":1800`, initial: time.Hour, want: 30 * time.Minute, needsSigner: true},
		} {
			t.Run(fmt.Sprintf("%s scoped %v", tc.name, scoped), func(t *testing.T) {
				params := db.NewUpdatePropertyParams(property)
				params.EdgeTokenValidityInterval = tc.initial
				if _, _, err := store.Impl().UpdateProperty(ctx, org, user, params); err != nil {
					t.Fatal(err)
				}
				server.EdgeTokens = nil
				if tc.needsSigner {
					server.EdgeTokens = signer
				}
				body := fmt.Sprintf(`[{"id":%q,"name":"Updated edge property"%s}]`, server.IDHasher.Encrypt(int(property.ID)), tc.field)
				req := httptest.NewRequest(http.MethodPut, "/"+common.PropertiesEndpoint, bytes.NewBufferString(body))
				req.Header.Set(common.HeaderContentType, common.ContentTypeJSON)
				inputs, status, err := server.readUpdatePropertiesRequest(ctx, req, user.ID, nil)
				if err != nil || !status.Success() {
					t.Fatalf("read update request: status=%v, err=%v", status, err)
				}
				task := &asyncTaskUpdateProperties{Properties: inputs}
				if scoped {
					task.AllowedOrgID = org.ID
				}
				data, err := json.Marshal(task)
				if err != nil {
					t.Fatal(err)
				}
				var savedTask asyncTaskUpdateProperties
				if err := json.Unmarshal(data, &savedTask); err != nil {
					t.Fatal(err)
				}
				results, err := server.doUpdateProperties(ctx, slog.Default(), user, &savedTask)
				if err != nil || len(results) != 1 || !results[0].Code.Success() {
					t.Fatalf("update results=%+v, err=%v", results, err)
				}
				stored, err := store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
				if err != nil || stored.EdgeTokenValidityInterval != tc.want || stored.Name != "Updated edge property" {
					t.Fatalf("stored property=%+v, want lifetime %v, err=%v", stored, tc.want, err)
				}
			})
		}
	}
}

func TestAPIPropertyEdgeTokenSettings(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	for _, operation := range []string{"Create", "Update"} {
		for _, scoped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/Scoped%v", operation, scoped), func(t *testing.T) {
				ctx := t.Context()
				user, org, key, err := setupAPISuiteEx(ctx, t.Name(), dbgen.ApiKeyScopePortal, false, scoped)
				if err != nil {
					t.Fatal(err)
				}
				property, _, err := store.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "edge-feature.example.com"), org)
				if err != nil {
					t.Fatal(err)
				}
				previousSigner := server.EdgeTokens
				server.EdgeTokens = newTestEdgeSigner(t)
				t.Cleanup(func() {
					server.EdgeTokens = previousSigner
				})
				settings := apiPropertySettings{
					Name:                     "Edge property",
					EdgeTokenValiditySeconds: new(3600),
				}
				var input any
				method, endpoint := http.MethodPut, "/"+common.PropertiesEndpoint
				if operation == "Create" {
					method = http.MethodPost
					endpoint = fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint)
					input = []*apiCreatePropertyInput{{
						Domain:              property.Domain,
						apiPropertySettings: settings,
					}}
				} else {
					input = []*apiUpdatePropertyInput{{
						ID:                  server.IDHasher.Encrypt(int(property.ID)),
						apiPropertySettings: settings,
					}}
				}
				output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, input, method, endpoint, key)
				if err != nil || !meta.Code.Success() {
					t.Fatalf("submit request: status=%v, err=%v", meta.Code, err)
				}
				result := waitForAsyncTaskCompletionWithResult(ctx, t, output.ID, key)
				if result == nil {
					t.Fatal("edge settings task did not finish")
				}
				data, err := json.Marshal(result.Result)
				if err != nil {
					t.Fatal(err)
				}
				var results []*operationResult
				if err := json.Unmarshal(data, &results); err != nil {
					t.Fatal(err)
				}
				if len(results) != 1 || results[0].Code != common.StatusOK {
					t.Fatalf("edge settings results = %+v", results)
				}
				properties, _, err := store.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org, 0, db.MaxOrgPropertiesPageSize)
				if err != nil {
					t.Fatal(err)
				}
				wantCount := 1
				if operation == "Create" {
					wantCount = 2
				}
				if len(properties) != wantCount {
					t.Fatalf("property count = %d, want %d", len(properties), wantCount)
				}
				stored := properties[len(properties)-1]
				if stored.Name != settings.Name || stored.EdgeTokenValidityInterval != time.Hour {
					t.Fatalf("stored edge settings = %+v", stored)
				}
			})
		}
	}
}

func TestPropertyEdgeLifetimeUpdateBounds(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}
	ctx := t.Context()
	user, org, err := db_test.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	property, _, err := store.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "edge-bounds.example.com"), org)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []time.Duration{-time.Second, 25 * time.Hour} {
		_, _, err := store.Impl().UpdateProperty(ctx, org, user, &dbgen.UpdatePropertyParams{
			ID: property.ID, Name: property.Name, Level: property.Level, Growth: property.Growth,
			ValidityInterval: property.ValidityInterval, EdgeTokenValidityInterval: invalid,
			AllowSubdomains: property.AllowSubdomains, AllowLocalhost: property.AllowLocalhost,
			MaxReplayCount: property.MaxReplayCount,
		})
		if err == nil {
			t.Fatalf("SQL accepted invalid edge lifetime %v", invalid)
		}
	}
	stored, err := store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
	if err != nil || stored.EdgeTokenValidityInterval != 0 {
		t.Fatalf("invalid update changed edge lifetime: property=%+v, err=%v", stored, err)
	}
}

func TestNormalizeApiUpdatePropertyInput(t *testing.T) {
	input := apiUpdatePropertyInput{
		ID: "test-id",
		apiPropertySettings: apiPropertySettings{
			Name:            "  Test Property  ",
			Level:           new(999),
			Growth:          new("invalid"),
			ValiditySeconds: new(-100),
			MaxReplayCount:  new(2_000_000),
		},
	}

	expected := apiUpdatePropertyInput{
		ID: "test-id",
		apiPropertySettings: apiPropertySettings{
			Name:            "Test Property",
			Level:           new(int(common.MaxDifficultyLevel)),
			Growth:          new("medium"),
			ValiditySeconds: new(int((6 * time.Hour).Seconds())),
			MaxReplayCount:  new(1_000_000),
		},
	}

	input.Normalize()

	if input.ID != expected.ID {
		t.Errorf("ID: got %q, want %q", input.ID, expected.ID)
	}
	if input.Name != expected.Name {
		t.Errorf("Name: got %q, want %q", input.Name, expected.Name)
	}
	if got, want := ptrIntOr(input.Level, -1), ptrIntOr(expected.Level, -1); got != want {
		t.Errorf("Level: got %d, want %d", got, want)
	}
	if got, want := ptrStringOr(input.Growth, ""), ptrStringOr(expected.Growth, ""); got != want {
		t.Errorf("Growth: got %q, want %q", got, want)
	}
	if got, want := ptrIntOr(input.MaxReplayCount, -1), ptrIntOr(expected.MaxReplayCount, -1); got != want {
		t.Errorf("MaxReplayCount: got %d, want %d", got, want)
	}
	if got, want := ptrIntOr(input.ValiditySeconds, -1), ptrIntOr(expected.ValiditySeconds, -1); got != want {
		t.Errorf("ValiditySeconds: got %d, want %d", got, want)
	}
}

func TestNormalizePreservesOmittedSettings(t *testing.T) {
	// Normalize must NOT coerce omitted (nil) fields to defaults. This is the
	// crux of the partial-update reset bug: omitted fields must stay nil so the
	// update path can preserve their stored values. Only supplied (non-nil)
	// values are normalized.
	input := apiPropertySettings{Name: "Test"}
	input.Normalize()

	if input.Level != nil {
		t.Errorf("Level: expected nil, got %d", *input.Level)
	}
	if input.Growth != nil {
		t.Errorf("Growth: expected nil, got %q", *input.Growth)
	}
	if input.ValiditySeconds != nil {
		t.Errorf("ValiditySeconds: expected nil, got %d", *input.ValiditySeconds)
	}
	if input.MaxReplayCount != nil {
		t.Errorf("MaxReplayCount: expected nil, got %d", *input.MaxReplayCount)
	}
	if input.AllowSubdomains != nil {
		t.Errorf("AllowSubdomains: expected nil, got %v", *input.AllowSubdomains)
	}
	if input.AllowLocalhost != nil {
		t.Errorf("AllowLocalhost: expected nil, got %v", *input.AllowLocalhost)
	}
	if input.EdgeTokenValiditySeconds != nil {
		t.Errorf("EdgeTokenValiditySeconds: expected nil, got %d", *input.EdgeTokenValiditySeconds)
	}
}

func TestApplyCreateDefaults(t *testing.T) {
	t.Run("fills omitted fields with create defaults", func(t *testing.T) {
		input := apiPropertySettings{Name: "Test"}
		input.Normalize()
		input.applyCreateDefaults()

		if input.Level == nil || *input.Level != int(common.DifficultyLevelSmall-common.DifficultyDelta) {
			t.Fatalf("Level: got %v, want %d", input.Level, int(common.DifficultyLevelSmall-common.DifficultyDelta))
		}
		if input.Growth == nil || *input.Growth != string(dbgen.DifficultyGrowthMedium) {
			t.Fatalf("Growth: got %v, want %q", input.Growth, string(dbgen.DifficultyGrowthMedium))
		}
		if input.ValiditySeconds == nil || *input.ValiditySeconds != int((6*time.Hour).Seconds()) {
			t.Fatalf("ValiditySeconds: got %v, want %d", input.ValiditySeconds, int((6 * time.Hour).Seconds()))
		}
		if input.MaxReplayCount == nil || *input.MaxReplayCount != 1 {
			t.Fatalf("MaxReplayCount: got %v, want 1", input.MaxReplayCount)
		}
		if input.AllowSubdomains == nil || *input.AllowSubdomains {
			t.Fatalf("AllowSubdomains: got %v, want false", input.AllowSubdomains)
		}
		if input.AllowLocalhost == nil || *input.AllowLocalhost {
			t.Fatalf("AllowLocalhost: got %v, want false", input.AllowLocalhost)
		}
	})

	t.Run("does not overwrite supplied fields", func(t *testing.T) {
		input := apiPropertySettings{
			Name:            "Test",
			Level:           new(int(common.DifficultyLevelHigh)),
			Growth:          new("fast"),
			ValiditySeconds: new(int(puzzle.ValidityDurations[3].Seconds())),
			MaxReplayCount:  new(500),
			AllowSubdomains: new(true),
			AllowLocalhost:  new(true),
		}
		input.Normalize()
		input.applyCreateDefaults()

		if input.Level == nil || *input.Level != int(common.DifficultyLevelHigh) {
			t.Fatalf("Level: got %v, want %d", input.Level, int(common.DifficultyLevelHigh))
		}
		if input.Growth == nil || *input.Growth != "fast" {
			t.Fatalf("Growth: got %v, want %q", input.Growth, "fast")
		}
		if input.ValiditySeconds == nil || *input.ValiditySeconds != int(puzzle.ValidityDurations[3].Seconds()) {
			t.Fatalf("ValiditySeconds: got %v, want %d", input.ValiditySeconds, int(puzzle.ValidityDurations[3].Seconds()))
		}
		if input.MaxReplayCount == nil || *input.MaxReplayCount != 500 {
			t.Fatalf("MaxReplayCount: got %v, want 500", input.MaxReplayCount)
		}
		if input.AllowSubdomains == nil || !*input.AllowSubdomains {
			t.Fatalf("AllowSubdomains: got %v, want true", input.AllowSubdomains)
		}
		if input.AllowLocalhost == nil || !*input.AllowLocalhost {
			t.Fatalf("AllowLocalhost: got %v, want true", input.AllowLocalhost)
		}
	})
}

func TestUpdatePropertyInputPresence(t *testing.T) {
	// The pointer fields must distinguish "omitted" (nil) from explicit zero/
	// false/empty so the update path preserves omitted settings instead of
	// resetting them. Presence must survive JSON decode because the bulk
	// update API marshals/unmarshals the input through an async task.
	tests := []struct {
		name                    string
		body                    string
		level, validity, replay *int
		growth                  *string
		subdomains, localhost   *bool
	}{
		{
			name: "all omitted",
			body: `{"id":"x","name":"n"}`,
		},
		{
			name:       "explicit zeros and false",
			body:       `{"id":"x","name":"n","level":0,"growth":"","validity_seconds":0,"max_replay_count":0,"allow_subdomains":false,"allow_localhost":false}`,
			level:      new(0),
			growth:     new(""),
			validity:   new(0),
			replay:     new(0),
			subdomains: new(false),
			localhost:  new(false),
		},
		{
			name:       "non-trivial values",
			body:       `{"id":"x","name":"n","level":184,"growth":"fast","validity_seconds":3600,"max_replay_count":500,"allow_subdomains":true,"allow_localhost":true}`,
			level:      new(184),
			growth:     new("fast"),
			validity:   new(3600),
			replay:     new(500),
			subdomains: new(true),
			localhost:  new(true),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var input apiUpdatePropertyInput
			if err := json.Unmarshal([]byte(tt.body), &input); err != nil {
				t.Fatal(err)
			}
			checkInt := func(got, want *int, label string) {
				if (got == nil) != (want == nil) {
					t.Fatalf("%s: presence got=%v want=%v", label, got != nil, want != nil)
				}
				if got != nil && *got != *want {
					t.Fatalf("%s: got %d want %d", label, *got, *want)
				}
			}
			checkInt(input.Level, tt.level, "Level")
			checkInt(input.ValiditySeconds, tt.validity, "ValiditySeconds")
			checkInt(input.MaxReplayCount, tt.replay, "MaxReplayCount")
			if (input.Growth == nil) != (tt.growth == nil) {
				t.Fatalf("Growth: presence got=%v want=%v", input.Growth != nil, tt.growth != nil)
			}
			if input.Growth != nil && *input.Growth != *tt.growth {
				t.Fatalf("Growth: got %q want %q", *input.Growth, *tt.growth)
			}
			if (input.AllowSubdomains == nil) != (tt.subdomains == nil) {
				t.Fatalf("AllowSubdomains: presence got=%v want=%v", input.AllowSubdomains != nil, tt.subdomains != nil)
			}
			if input.AllowSubdomains != nil && *input.AllowSubdomains != *tt.subdomains {
				t.Fatalf("AllowSubdomains: got %v want %v", *input.AllowSubdomains, *tt.subdomains)
			}
			if (input.AllowLocalhost == nil) != (tt.localhost == nil) {
				t.Fatalf("AllowLocalhost: presence got=%v want=%v", input.AllowLocalhost != nil, tt.localhost != nil)
			}
			if input.AllowLocalhost != nil && *input.AllowLocalhost != *tt.localhost {
				t.Fatalf("AllowLocalhost: got %v want %v", *input.AllowLocalhost, *tt.localhost)
			}
		})
	}
}

func TestApiUpdatePropertiesPartialPreservesOmitted(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "partial.example.com"), org)
	if err != nil {
		t.Fatal(err)
	}

	// Seed distinctly non-default values via raw SQL so the setup itself is
	// unaffected by API normalization or the bug under test. These are the same
	// fields the bug report shows being reset to defaults on a partial update.
	const (
		initialName         = "Omission Baseline"
		initialLevel  int16 = 200
		initialGrowth       = "fast"
		initialReplay int32 = 500
	)
	initialValidity := 12 * time.Hour
	initialEdge := time.Hour
	if _, err := store.Pool.Exec(
		ctx,
		`UPDATE backend.properties SET name=$2, level=$3, growth=$4::backend.difficulty_growth, validity_interval=$5::interval, allow_subdomains=TRUE, allow_localhost=TRUE, max_replay_count=$6, edge_token_validity_interval=$7::interval WHERE id=$1`,
		property.ID,
		initialName,
		initialLevel,
		initialGrowth,
		"12 hours",
		initialReplay,
		"1 hour",
	); err != nil {
		t.Fatal(err)
	}
	store.Cache.Delete(ctx, db.PropertyByIDCacheKey(property.ID))

	// Partial update: only id and a new name are supplied. Every other setting
	// is omitted and must keep its stored value rather than reset to a default.
	updates := []*apiUpdatePropertyInput{
		{
			ID:                  server.IDHasher.Encrypt(int(property.ID)),
			apiPropertySettings: apiPropertySettings{Name: "Partial Update Repro"},
		},
	}

	output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, updates, http.MethodPut, "/"+common.PropertiesEndpoint, apiKey)
	if err != nil {
		t.Fatal(err)
	}
	if !meta.Code.Success() {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}
	if !waitForAsyncTaskCompletionDirect(ctx, t, output.ID) {
		t.Fatal("Async task did not complete within timeout")
	}

	stored, err := store.Impl().RetrieveOrgProperty(ctx, org, property.ID)
	if err != nil {
		t.Fatal(err)
	}

	if stored.Name != "Partial Update Repro" {
		t.Errorf("Name: got %q, want %q (rename should apply)", stored.Name, "Partial Update Repro")
	}
	if stored.Level.Int16 != initialLevel {
		t.Errorf("level: got %d, want %d (RESET due to omission)", stored.Level.Int16, initialLevel)
	}
	if string(stored.Growth) != initialGrowth {
		t.Errorf("growth: got %q, want %q (RESET due to omission)", stored.Growth, initialGrowth)
	}
	if stored.ValidityInterval != initialValidity {
		t.Errorf("validity_interval: got %v, want %v (RESET due to omission)", stored.ValidityInterval, initialValidity)
	}
	if !stored.AllowSubdomains {
		t.Errorf("allow_subdomains: got %v, want true (RESET due to omission)", stored.AllowSubdomains)
	}
	if !stored.AllowLocalhost {
		t.Errorf("allow_localhost: got %v, want true (RESET due to omission)", stored.AllowLocalhost)
	}
	if stored.MaxReplayCount != initialReplay {
		t.Errorf("max_replay_count: got %d, want %d (RESET due to omission)", stored.MaxReplayCount, initialReplay)
	}
	if stored.EdgeTokenValidityInterval != initialEdge {
		t.Errorf("edge_token_validity_interval: got %v, want %v (RESET due to omission)", stored.EdgeTokenValidityInterval, initialEdge)
	}
}

func TestApiPostProperties(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	_, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	const count = 10
	inputs := make([]*apiCreatePropertyInput, 0, count)
	for i := 0; i < count; i++ {
		inputs = append(inputs, &apiCreatePropertyInput{
			apiPropertySettings: apiPropertySettings{
				Name: fmt.Sprintf("%s %s %d", t.Name(), "Property", i),
			},
			Domain: fmt.Sprintf("batch%d.example.com", i),
		})
	}
	inputs[0].Challenge = string(dbgen.ChallengeTypeArgon2ID)

	output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, inputs,
		http.MethodPost,
		fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Code.Success() {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}

	finished := false
	for i := 0; i < 20; i++ {
		time.Sleep(500 * time.Millisecond)

		result, meta, err := requestResponseAPISuite[*apiAsyncTaskResultOutput](ctx, nil, http.MethodGet, "/"+common.AsyncTaskEndpoint+"/"+output.ID, apiKey)
		if err != nil {
			t.Fatal(err)
		}

		if !meta.Code.Success() {
			t.Fatalf("Unexpected status code: %v", meta.Description)
		}

		if result.Finished {
			finished = true
			slog.DebugContext(ctx, "Async task is finished", "attempt", i)
			break
		}
	}

	if !finished {
		t.Fatal("Async task did not complete within timeout")
	}

	properties, _, err := server.BusinessDB.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org, 0, db.MaxOrgPropertiesPageSize)
	if err != nil {
		t.Fatal(err)
	}

	if len(properties) != len(inputs) {
		t.Fatalf("Unexpected number of properties: %v", len(properties))
	}

	for i := 0; i < len(inputs); i++ {
		if properties[i].Name != inputs[i].Name {
			t.Errorf("Property name does not match at %v", i)
		}

		if properties[i].Domain != inputs[i].Domain {
			t.Errorf("Property domain does not match at %v", i)
		}
		if i == 0 && properties[i].Challenge != dbgen.ChallengeTypeArgon2ID {
			t.Errorf("Property challenge = %q, want %q", properties[i].Challenge, dbgen.ChallengeTypeArgon2ID)
		}
	}
}

func TestApiTrialPropertyDomains(t *testing.T) {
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
	user, org, _, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}
	const domain = "api-trial.example.com"
	seed := func(domain string, allowSubdomains bool) *dbgen.Property {
		t.Helper()
		params := db_tests.CreateNewPropertyParams(owner.ID, domain)
		params.AllowSubdomains = allowSubdomains
		p, _, err := store.Impl().CreateNewProperty(ctx, params, original)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	seed(domain, false)
	seed("b\u00fccher.example", true)
	seed("app."+domain, true)
	dottedI := seed("\u0130.example", true)
	if dottedI.Domain != "\u0130.example" || dottedI.DomainASCII != db.Text("xn--i-9bb.example") || !isOriginAllowed("xn--i-9bb.example", dottedI) {
		t.Fatalf("unexpected dotted I domains: %q, %v", dottedI.Domain, dottedI.DomainASCII)
	}

	results, err := server.doCreateProperties(ctx, slog.Default(), user, &asyncTaskCreateProperties{
		OrgID: org.ID,
		Properties: []*apiCreatePropertyInput{
			{
				apiPropertySettings: apiPropertySettings{Name: "Duplicate"},
				Domain:              "https://API-TRIAL.example.com./",
			},
			{
				apiPropertySettings: apiPropertySettings{Name: "Punycode spelling"},
				Domain:              "xn--bcher-kva.example",
			},
			{
				apiPropertySettings: apiPropertySettings{Name: "Subdomain"},
				Domain:              "sub." + domain,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []common.StatusCode{common.StatusPropertyDomainTakenError, common.StatusPropertyDomainTakenError, common.StatusOK}
	if len(results) != len(want) {
		t.Fatalf("got %d batch results, want %d", len(results), len(want))
	}
	for i, code := range want {
		if results[i].Code != code {
			t.Errorf("result %d: got %v, want %v", i, results[i].Code, code)
		}
	}
	if count, err := store.Impl().RetrieveOrgPropertiesCount(ctx, org.ID); err != nil || count != 1 {
		t.Fatalf("expected only the subdomain to be created, count=%d, err=%v", count, err)
	}

	check := func(name, domain string, trial bool, want common.StatusCode) {
		t.Helper()
		input := &apiCreatePropertyInput{
			apiPropertySettings: apiPropertySettings{Name: name},
			Domain:              domain,
		}
		if code := server.doCreateProperty(ctx, slog.Default(), input, user, org, false, trial); code != want {
			t.Fatalf("%s: got %v, want %v", name, code, want)
		}
	}
	check("Protected parent", "dev.app."+domain, true, common.StatusPropertyDomainTakenError)
	check("Empty label", "dev..app."+domain, true, common.StatusPropertyDomainNameInvalidError)
	check("Repeated root", "reserved.example..", false, common.StatusPropertyDomainNameInvalidError)
	check("Dotted I", "\u0130.example", true, common.StatusPropertyDomainTakenError)
	check("Decomposed I", "i\u0307.example", true, common.StatusPropertyDomainTakenError)
	check("Punycode I", "xn--i-9bb.example", true, common.StatusPropertyDomainTakenError)
	check("Plain I", "i.example", true, common.StatusOK)
	check("Protected IDN", "one.two.xn--bcher-kva.example", true, common.StatusPropertyDomainTakenError)
	check("Nontrial", domain, false, common.StatusOK)
	check("Trial copy cannot grant access", domain, true, common.StatusPropertyDomainTakenError)
	check("Reserved root", "reserved.example", false, common.StatusPropertyDomainTakenError)
	check("Reserved subdomain", "other.assets.example", true, common.StatusPropertyDomainTakenError)
	property := seed("deleted."+domain, false)
	if _, err := store.Impl().SoftDeleteProperty(ctx, property, original, owner); err != nil {
		t.Fatal(err)
	}
	check("Deleted", property.Domain, true, common.StatusOK)
	if status := store.Impl().ValidatePropertyDomain(ctx, domain, owner.ID, original.ID, true); !status.Success() {
		t.Fatalf("same owner: %v", status)
	}
	invite, _, err := store.Impl().InviteEmailToOrg(ctx, owner, original, strings.ToUpper(user.Email))
	if err != nil {
		t.Fatal(err)
	}
	check("Email invitation", "dev.app."+domain, true, common.StatusOK)
	if _, err := store.Impl().LinkOrgInviteToUser(ctx, invite.ID, user); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Impl().JoinOrg(ctx, original.ID, user); err != nil {
		t.Fatal(err)
	}
	check("Joined", seed("member."+domain, false).Domain, true, common.StatusOK)

	otherPlan := db_tests.CreateNewSubscriptionParams(testPlan)
	otherPlan.Source = dbgen.SubscriptionSourceExternal
	otherPlan.Status = "active"
	other, otherOrg, err := db_tests.CreateNewAccountForTestEx(ctx, store, t.Name()+"Other", otherPlan)
	if err != nil {
		t.Fatal(err)
	}
	exact := db_tests.CreateNewPropertyParams(other.ID, "other.app."+domain)
	if _, _, err := store.Impl().CreateNewProperty(ctx, exact, otherOrg); err != nil {
		t.Fatal(err)
	}
	check("Unrelated exact owner", exact.Domain, true, common.StatusPropertyDomainTakenError)
}

func TestUnprotectedPropertyDomains(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, err := db_tests.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"internal", "trialing", "canceled"} {
		sub := db_tests.CreateNewSubscriptionParams(testPlan)
		if status != "internal" {
			sub.Source = dbgen.SubscriptionSourceExternal
			sub.Status = status
		}
		owner, original, err := db_tests.CreateNewAccountForTestEx(ctx, store, t.Name()+status, sub)
		if err != nil {
			t.Fatal(err)
		}
		domain := status + ".unprotected.example"
		seed := db_tests.CreateNewPropertyParams(owner.ID, domain)
		seed.AllowSubdomains = true
		if _, _, err := store.Impl().CreateNewProperty(ctx, seed, original); err != nil {
			t.Fatal(err)
		}
		for _, host := range []string{domain, "app." + domain} {
			if status := store.Impl().ValidatePropertyDomain(ctx, host, user.ID, org.ID, true); !status.Success() {
				t.Errorf("unexpected restriction on %s: %v", host, status)
			}
		}
	}
}

func TestReservedPropertyDomains(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	login, err := store.Impl().RetrievePropertyBySitekey(ctx, db.PortalLoginSitekey)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := store.Impl().RetrieveUser(ctx, login.OrgOwnerID.Int32)
	if err != nil {
		t.Fatal(err)
	}
	internal, _, err := store.Impl().RetrieveUserOrganization(ctx, admin, login.OrgID.Int32)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := store.Impl().CreateNewOrganization(ctx, t.Name(), admin.ID)
	if err != nil {
		t.Fatal(err)
	}
	const domain = "new.reserved.example"
	if status := store.Impl().ValidatePropertyDomain(ctx, domain, admin.ID, other.ID, false); status != common.StatusPropertyDomainTakenError {
		t.Fatalf("expected a reserved domain error outside the portal organization, got %v", status)
	}
	if status := store.Impl().ValidatePropertyDomain(ctx, domain, admin.ID, internal.ID, true); !status.Success() {
		t.Fatalf("portal organization: %v", status)
	}
}

func TestApiPostPropertiesEmptyDomain(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	// Each of these raw inputs parses to an empty domain and must be governed
	// by the same FeatureEmptyDomains gate as an explicit empty string, so the
	// gate cannot be bypassed by an input that merely looks non-empty.
	cases := []struct {
		name   string
		domain string
	}{
		{"EmptyString", ""},
		{"Slash", "/"},
		{"HostOnlyPort", "http://:8080"},
	}
	for _, tc := range cases {
		t.Run("FeatureEnabled"+tc.name, func(t *testing.T) {
			apiPostPropertiesEmptyDomainSuite(t, true, tc.domain)
		})
		t.Run("FeatureDisabled"+tc.name, func(t *testing.T) {
			apiPostPropertiesEmptyDomainSuite(t, false, tc.domain)
		})
	}
}

func apiPostPropertiesEmptyDomainSuite(t *testing.T, enabled bool, rawDomain string) {
	t.Helper()
	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	previousFlags := server.FeatureFlags
	t.Cleanup(func() { server.FeatureFlags = previousFlags })
	server.FeatureFlags = stubFeatureFlags(enabled)

	inputs := []*apiCreatePropertyInput{{
		apiPropertySettings: apiPropertySettings{
			Name:            "Empty domain property",
			AllowSubdomains: new(true),
			AllowLocalhost:  new(true),
		},
		Domain: rawDomain,
	}}

	output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, inputs,
		http.MethodPost,
		fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if !enabled {
		if meta.Code != common.StatusPropertyDomainEmptyError {
			t.Fatalf("status = %s, want empty domain error", meta.Code)
		}

		input, err := json.Marshal(&asyncTaskCreateProperties{
			Properties: inputs,
			OrgID:      org.ID,
		})
		if err != nil {
			t.Fatal(err)
		}
		data, err := server.handleCreateProperties(ctx, &dbgen.AsyncTask{
			UserID: db.Int(user.ID),
			Input:  input,
		})
		if err != nil {
			t.Fatal(err)
		}
		var results []*operationResult
		if err := json.Unmarshal(data, &results); err != nil {
			t.Fatal(err)
		}
		if len(results) != 1 {
			t.Fatalf("result count = %d, want 1", len(results))
		}
		if results[0].Code != common.StatusPropertyDomainEmptyError {
			t.Fatalf("async task status = %s, want empty domain error", results[0].Code)
		}

		properties, _, err := server.BusinessDB.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org, 0, db.MaxOrgPropertiesPageSize)
		if err != nil {
			t.Fatal(err)
		}
		if len(properties) != 0 {
			t.Fatalf("rejected empty domain created %d properties", len(properties))
		}
		return
	}

	if !meta.Code.Success() {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}

	finished := false
	for i := 0; i < 20; i++ {
		time.Sleep(500 * time.Millisecond)

		result, meta, err := requestResponseAPISuite[*apiAsyncTaskResultOutput](ctx, nil, http.MethodGet, "/"+common.AsyncTaskEndpoint+"/"+output.ID, apiKey)
		if err != nil {
			t.Fatal(err)
		}

		if !meta.Code.Success() {
			t.Fatalf("Unexpected status code: %v", meta.Description)
		}

		if result.Finished {
			finished = true
			break
		}
	}

	if !finished {
		t.Fatal("Async task did not complete within timeout")
	}

	properties, _, err := server.BusinessDB.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org, 0, db.MaxOrgPropertiesPageSize)
	if err != nil {
		t.Fatal(err)
	}

	if len(properties) != 1 {
		t.Fatalf("Unexpected number of properties: %v", len(properties))
	}

	property := properties[0]
	if property.Domain != "" {
		t.Fatalf("expected empty domain, got %q", property.Domain)
	}
	if !property.AllowSubdomains {
		t.Fatal("expected allow_subdomains to be preserved")
	}
	if !property.AllowLocalhost {
		t.Fatal("expected allow_localhost to be preserved")
	}
}

func TestNewAsyncTaskRequesterIP(t *testing.T) {
	ip := netip.MustParseAddr("203.0.113.25")
	ctx := context.WithValue(t.Context(), common.RateLimitKeyContextKey, ip)

	requesterIP := newAsyncTaskRequesterIP(ctx)
	if requesterIP.RequesterIP != ip.String() {
		t.Fatalf("unexpected requester IP: %q", requesterIP.RequesterIP)
	}
}

func TestNewAsyncTaskRequesterIPMissingValue(t *testing.T) {
	requesterIP := newAsyncTaskRequesterIP(t.Context())
	if requesterIP != (asyncTaskRequesterIP{}) {
		t.Fatalf("expected empty requester IP, got %+v", requesterIP)
	}
}

func TestNewAsyncTaskRequesterIPInvalidValue(t *testing.T) {
	ctx := context.WithValue(t.Context(), common.RateLimitKeyContextKey, netip.Addr{})

	requesterIP := newAsyncTaskRequesterIP(ctx)
	if requesterIP != (asyncTaskRequesterIP{}) {
		t.Fatalf("expected empty requester IP, got %+v", requesterIP)
	}
}

func TestFillAsyncTaskRequesterIP(t *testing.T) {
	ctx := fillAsyncTaskRequesterIP(t.Context(), "203.0.113.25")

	ip, ok := ctx.Value(common.RateLimitKeyContextKey).(netip.Addr)
	if !ok {
		t.Fatal("requester IP was not stored in context")
	}
	if ip.String() != "203.0.113.25" {
		t.Fatalf("unexpected requester IP in context: %s", ip)
	}
}

func TestFillAsyncTaskRequesterIPEmptyValue(t *testing.T) {
	ctx := t.Context()
	if fillAsyncTaskRequesterIP(ctx, "") != ctx {
		t.Fatal("expected empty requester IP to keep original context")
	}
}

func TestFillAsyncTaskRequesterIPInvalidValue(t *testing.T) {
	ctx := fillAsyncTaskRequesterIP(t.Context(), "not-an-ip")

	if value := ctx.Value(common.RateLimitKeyContextKey); value != nil {
		t.Fatalf("expected no requester IP in context, got %v", value)
	}
}

func TestApiPostPropertiesNoSubscription(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, err := db_test.CreateNewAccountForTestEx(ctx, store, t.Name(), nil /*subscription*/)
	if err != nil {
		t.Fatal(err)
	}

	keyParams := tests.CreateNewPuzzleAPIKeyParams(t.Name()+"-apikey", time.Now(), 1*time.Hour, 10.0 /*rps*/)
	keyParams.Scope = dbgen.ApiKeyScopePortal
	apiKey, _, err := store.Impl().CreateAPIKey(ctx, user, keyParams)
	if err != nil {
		t.Fatal(err)
	}

	const count = 2
	inputs := make([]*apiCreatePropertyInput, 0, count)
	for i := 0; i < count; i++ {
		inputs = append(inputs, &apiCreatePropertyInput{
			apiPropertySettings: apiPropertySettings{
				Name: fmt.Sprintf("%s %s %d", t.Name(), "Property", i),
			},
			Domain: fmt.Sprintf("example%d.com", i),
		})
	}

	apiKeyStr := db.UUIDToSecret(apiKey.ExternalID)

	_, meta, err := requestResponseAPISuite[json.RawMessage](ctx, inputs,
		http.MethodPost,
		fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint),
		apiKeyStr)
	if err != nil {
		t.Fatal(err)
	}

	if meta.Code != common.StatusSubscriptionPropertyLimitError {
		t.Fatalf("Unexpected status code: %v", meta.Code.String())
	}
}

func TestApiPostPropertiesOtherOrg(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	_, _, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	const count = 2
	inputs := make([]*apiCreatePropertyInput, 0, count)
	for i := 0; i < count; i++ {
		inputs = append(inputs, &apiCreatePropertyInput{
			apiPropertySettings: apiPropertySettings{
				Name: fmt.Sprintf("%s %s %d", t.Name(), "Property", i),
			},
			Domain: fmt.Sprintf("example%d.com", i),
		})
	}

	_, org, err := db_test.CreateNewAccountForTest(ctx, store, t.Name()+"_another", testPlan)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := apiRequestSuite(ctx, inputs,
		http.MethodPost,
		fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Unexpected status code: %v", resp.StatusCode)
	}
}

func TestApiDeleteProperties(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org1, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	// Create another org for the same user
	org2, _, err := server.BusinessDB.Impl().CreateNewOrganization(ctx, t.Name()+"_org2", user.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Create properties
	// P1 in Org1
	p1, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "p1.com"), org1)
	if err != nil {
		t.Fatal(err)
	}
	// P2 in Org2
	p2, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "p2.com"), org2)
	if err != nil {
		t.Fatal(err)
	}
	// P3 in Org1 (should not be deleted)
	p3, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "p3.com"), org1)
	if err != nil {
		t.Fatal(err)
	}

	// Prepare request
	idsToDelete := []string{
		server.IDHasher.Encrypt(int(p1.ID)),
		server.IDHasher.Encrypt(int(p2.ID)),
	}

	output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, idsToDelete,
		http.MethodDelete,
		"/"+common.PropertiesEndpoint,
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Code.Success() {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}

	finished := false
	for i := 0; i < 20; i++ {
		time.Sleep(500 * time.Millisecond)

		result, meta, err := requestResponseAPISuite[*apiAsyncTaskResultOutput](ctx, nil, http.MethodGet, "/"+common.AsyncTaskEndpoint+"/"+output.ID, apiKey)
		if err != nil {
			t.Fatal(err)
		}

		if !meta.Code.Success() {
			t.Fatalf("Unexpected status code: %v", meta.Description)
		}

		if result.Finished {
			finished = true
			slog.DebugContext(ctx, "Async task is finished", "attempt", i)
			break
		}
	}

	if !finished {
		t.Fatal("Async task did not complete within timeout")
	}

	// Verify P1 deleted
	props1, _, err := server.BusinessDB.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org1, 0, db.MaxOrgPropertiesPageSize)
	if err != nil {
		t.Fatal(err)
	}
	// Should contain P3 but not P1
	foundP1 := false
	foundP3 := false
	for _, p := range props1 {
		if p.ID == p1.ID {
			foundP1 = true
		}
		if p.ID == p3.ID {
			foundP3 = true
		}
	}
	if foundP1 {
		t.Error("Property P1 should be deleted")
	}
	if !foundP3 {
		t.Error("Property P3 should exist")
	}

	// Verify P2 deleted
	props2, _, err := server.BusinessDB.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org2, 0, db.MaxOrgPropertiesPageSize)
	if err != nil {
		t.Fatal(err)
	}
	foundP2 := false
	for _, p := range props2 {
		if p.ID == p2.ID {
			foundP2 = true
		}
	}
	if foundP2 {
		t.Error("Property P2 should be deleted")
	}
}

func verifyPropertyUpdate(t *testing.T, property *dbgen.Property, expected *apiUpdatePropertyInput) {
	t.Helper()

	if property.Name != expected.Name {
		t.Errorf("Name: got %q, want %q", property.Name, expected.Name)
	}
	if expected.Level != nil && int(property.Level.Int16) != *expected.Level {
		t.Errorf("Level: got %d, want %d", property.Level.Int16, *expected.Level)
	}
	if expected.Growth != nil && string(property.Growth) != *expected.Growth {
		t.Errorf("Growth: got %q, want %q", property.Growth, *expected.Growth)
	}
	if expected.ValiditySeconds != nil && int(property.ValidityInterval.Seconds()) != *expected.ValiditySeconds {
		t.Errorf("ValiditySeconds: got %d, want %d", int(property.ValidityInterval.Seconds()), *expected.ValiditySeconds)
	}
	if expected.EdgeTokenValiditySeconds != nil && int(property.EdgeTokenValidityInterval.Seconds()) != *expected.EdgeTokenValiditySeconds {
		t.Errorf("EdgeTokenValiditySeconds: got %v, want %d", property.EdgeTokenValidityInterval.Seconds(), *expected.EdgeTokenValiditySeconds)
	}
	if expected.AllowSubdomains != nil && property.AllowSubdomains != *expected.AllowSubdomains {
		t.Errorf("AllowSubdomains: got %v, want %v", property.AllowSubdomains, *expected.AllowSubdomains)
	}
	if expected.AllowLocalhost != nil && property.AllowLocalhost != *expected.AllowLocalhost {
		t.Errorf("AllowLocalhost: got %v, want %v", property.AllowLocalhost, *expected.AllowLocalhost)
	}
	if expected.MaxReplayCount != nil && int(property.MaxReplayCount) != *expected.MaxReplayCount {
		t.Errorf("MaxReplayCount: got %d, want %d", property.MaxReplayCount, *expected.MaxReplayCount)
	}
}

func TestPropertyChallengeLifecycle(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	existingProperty, err := server.BusinessDB.Impl().RetrievePropertyBySitekey(ctx, db.PortalLoginSitekey)
	if err != nil {
		t.Fatal(err)
	}
	if existingProperty.Challenge != dbgen.ChallengeTypeBlake2b {
		t.Fatalf("existing property challenge = %q, want %q", existingProperty.Challenge, dbgen.ChallengeTypeBlake2b)
	}
	if existingProperty.EdgeTokenValidityInterval != 0 {
		t.Fatalf("existing property edge token TTL = %v, want 0", existingProperty.EdgeTokenValidityInterval)
	}

	user, org, err := db_test.CreateNewAccountForTest(ctx, store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "challenge-lifecycle.com"), org)
	if err != nil {
		t.Fatal(err)
	}
	if property.Challenge != dbgen.ChallengeTypeBlake2b {
		t.Fatalf("new property challenge = %q, want %q", property.Challenge, dbgen.ChallengeTypeBlake2b)
	}
	if property.EdgeTokenValidityInterval != 0 {
		t.Fatalf("new property edge token TTL = %v, want 0", property.EdgeTokenValidityInterval)
	}

	var selectedChallenge string
	if err := store.Pool.QueryRow(ctx,
		"UPDATE backend.properties SET challenge = $1 WHERE id = $2 RETURNING challenge",
		dbgen.ChallengeTypeArgon2ID, property.ID,
	).Scan(&selectedChallenge); err != nil {
		t.Fatal(err)
	}
	if dbgen.ChallengeType(selectedChallenge) != dbgen.ChallengeTypeArgon2ID {
		t.Fatalf("selected challenge = %q, want %q", selectedChallenge, dbgen.ChallengeTypeArgon2ID)
	}

	updatedProperty, _, err := server.BusinessDB.Impl().UpdateProperty(ctx, org, user, &dbgen.UpdatePropertyParams{
		ID:               property.ID,
		Name:             property.Name + " updated",
		Level:            property.Level,
		Growth:           property.Growth,
		ValidityInterval: property.ValidityInterval,
		AllowSubdomains:  property.AllowSubdomains,
		AllowLocalhost:   property.AllowLocalhost,
		MaxReplayCount:   property.MaxReplayCount,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updatedProperty.Challenge != dbgen.ChallengeTypeArgon2ID {
		t.Fatalf("updated property challenge = %q, want %q", updatedProperty.Challenge, dbgen.ChallengeTypeArgon2ID)
	}
}

func TestApiUpdateProperties(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	previousSigner := server.EdgeTokens
	server.EdgeTokens = newTestEdgeSigner(t)
	defer func() { server.EdgeTokens = previousSigner }()

	user, org1, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	// Create another org for the same user
	org2, _, err := server.BusinessDB.Impl().CreateNewOrganization(ctx, t.Name()+"_org2", user.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Create properties
	// P1 in Org1
	propertyParams := db_test.CreateNewPropertyParams(user.ID, "p1.com")
	propertyParams.EdgeTokenValidityInterval = time.Hour
	p1, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, propertyParams, org1)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Impl().UpdateEdgeSettings(ctx, org1, user, p1, dbgen.EdgeWidgetStartModeLoad); err != nil {
		t.Fatal(err)
	}
	// P2 in Org2
	p2, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "p2.com"), org2)
	if err != nil {
		t.Fatal(err)
	}

	// Prepare update request
	updates := []*apiUpdatePropertyInput{
		{
			ID: server.IDHasher.Encrypt(int(p1.ID)),
			apiPropertySettings: apiPropertySettings{
				Name:                     "Updated Property 1",
				Challenge:                string(dbgen.ChallengeTypeArgon2ID),
				Level:                    new(int(common.DifficultyLevelHigh)),
				Growth:                   new(string(dbgen.DifficultyGrowthMedium)),
				ValiditySeconds:          new(int(puzzle.ValidityDurations[6].Seconds())),
				EdgeTokenValiditySeconds: new(3600),
				AllowSubdomains:          new(true),
				AllowLocalhost:           new(false),
				MaxReplayCount:           new(500),
			},
		},
		{
			ID: server.IDHasher.Encrypt(int(p2.ID)),
			apiPropertySettings: apiPropertySettings{
				Name:            "Updated Property 2",
				Level:           new(int(common.DifficultyLevelSmall)),
				Growth:          new(string(dbgen.DifficultyGrowthFast)),
				ValiditySeconds: new(int(puzzle.ValidityDurations[1].Seconds())),
				AllowSubdomains: new(false),
				AllowLocalhost:  new(true),
				MaxReplayCount:  new(200),
			},
		},
	}

	output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, updates,
		http.MethodPut,
		"/"+common.PropertiesEndpoint,
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Code.Success() {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}

	finished := false
	for i := 0; i < 20; i++ {
		time.Sleep(500 * time.Millisecond)

		result, meta, err := requestResponseAPISuite[*apiAsyncTaskResultOutput](ctx, nil, http.MethodGet, "/"+common.AsyncTaskEndpoint+"/"+output.ID, apiKey)
		if err != nil {
			t.Fatal(err)
		}

		if !meta.Code.Success() {
			t.Fatalf("Unexpected status code: %v", meta.Description)
		}

		if result.Finished {
			finished = true
			slog.DebugContext(ctx, "Async task is finished", "attempt", i)
			break
		}
	}

	if !finished {
		t.Fatal("Async task did not complete within timeout")
	}

	// Verify P1 updated
	updatedP1, err := server.BusinessDB.Impl().RetrieveOrgProperty(ctx, org1, p1.ID)
	if err != nil {
		t.Fatal(err)
	}
	verifyPropertyUpdate(t, updatedP1, updates[0])
	propertyOutput, meta, err := requestResponseAPISuite[*apiPropertyOutput](
		ctx,
		nil,
		http.MethodGet,
		"/"+common.OrgEndpoint+"/"+server.IDHasher.Encrypt(int(org1.ID))+"/"+common.PropertyEndpoint+"/"+server.IDHasher.Encrypt(int(p1.ID)),
		apiKey,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !meta.Code.Success() || propertyOutput.EdgeTokenValiditySeconds != 3600 {
		t.Fatalf("GET property edge lifetime: %+v, %+v", propertyOutput, meta)
	}
	if updatedP1.Challenge != dbgen.ChallengeTypeArgon2ID {
		t.Fatalf("updated challenge = %q, want %q", updatedP1.Challenge, dbgen.ChallengeTypeArgon2ID)
	}
	settings, err := store.Impl().RetrieveEdgeSettingsBySitekey(ctx, db.UUIDToSiteKey(p1.ExternalID), false)
	if err != nil || settings.EdgeWidgetStartMode != dbgen.EdgeWidgetStartModeLoad {
		t.Fatalf("property API changed edge settings: settings=%+v, err=%v", settings, err)
	}

	// Verify P2 updated
	updatedP2, err := server.BusinessDB.Impl().RetrieveOrgProperty(ctx, org2, p2.ID)
	if err != nil {
		t.Fatal(err)
	}
	verifyPropertyUpdate(t, updatedP2, updates[1])
	if updatedP2.EdgeTokenValidityInterval != 0 {
		t.Fatalf("default edge token lifetime: %v", updatedP2.EdgeTokenValidityInterval)
	}
}

func TestApiGetProperties(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 3*db.MaxOrgPropertiesPageSize/2; i++ {
		if _, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, fmt.Sprintf("example%v.com", i)), org); err != nil {
			t.Fatalf("Failed to create new property: %v", err)
		}
	}

	// with api key 1 it should work
	endpoint := fmt.Sprintf("/%s/%v/%s?page=1&per_page=%d", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint, db.MaxOrgPropertiesPageSize/2-1)
	properties, meta, err := requestResponseAPISuite[[]*apiOrgPropertyOutput](ctx, nil, http.MethodGet, endpoint, apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Code.Success() {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}

	if actual := len(properties); actual != db.MaxOrgPropertiesPageSize/2-1 {
		t.Fatalf("Unexpected number of properties: %v", actual)
	}
}

func TestApiGetPropertiesSorted(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"Zulu", "Alpha", "Middle"} {
		params := db_tests.CreateNewPropertyParams(user.ID, name+".example.com")
		params.Name = name
		if _, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, params, org); err != nil {
			t.Fatal(err)
		}
	}

	endpoint := fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint)
	tests := []struct {
		name string
		sort string
		want []string
	}{
		{name: "DefaultDateAscending", want: []string{"Zulu", "Alpha", "Middle"}},
		{name: "DateDescending", sort: "date_desc", want: []string{"Middle", "Alpha", "Zulu"}},
		{name: "NameAscending", sort: "name_asc", want: []string{"Alpha", "Middle", "Zulu"}},
		{name: "NameDescending", sort: "name_desc", want: []string{"Zulu", "Middle", "Alpha"}},
		{name: "InvalidDefaultsToDateAscending", sort: "unexpected", want: []string{"Zulu", "Alpha", "Middle"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := endpoint
			if len(tt.sort) > 0 {
				path += "?" + common.ParamSort + "=" + tt.sort
			}

			properties, meta, err := requestResponseAPISuite[[]*apiOrgPropertyOutput](ctx, nil, http.MethodGet, path, apiKey)
			if err != nil {
				t.Fatal(err)
			}
			if !meta.Code.Success() {
				t.Fatalf("unexpected API response: %s", meta.Description)
			}
			if len(properties) != len(tt.want) {
				t.Fatalf("got %d properties, want %d", len(properties), len(tt.want))
			}
			for i, property := range properties {
				if property.Name != tt.want[i] {
					t.Errorf("property %d name = %q, want %q", i, property.Name, tt.want[i])
				}
			}
		})
	}

	nameAscendingResponse, err := apiRequestSuite(ctx, nil, http.MethodGet, endpoint+"?"+common.ParamSort+"=name_asc", apiKey)
	if err != nil {
		t.Fatal(err)
	}
	defer nameAscendingResponse.Body.Close()

	nameDescendingResponse, err := apiRequestSuite(ctx, nil, http.MethodGet, endpoint+"?"+common.ParamSort+"=name_desc", apiKey)
	if err != nil {
		t.Fatal(err)
	}
	defer nameDescendingResponse.Body.Close()

	if nameAscendingResponse.StatusCode != http.StatusOK || nameDescendingResponse.StatusCode != http.StatusOK {
		t.Fatalf("unexpected sorted response statuses: %d, %d", nameAscendingResponse.StatusCode, nameDescendingResponse.StatusCode)
	}
	if nameAscendingResponse.Header.Get(common.HeaderETag) == nameDescendingResponse.Header.Get(common.HeaderETag) {
		t.Fatal("expected sort-specific ETags")
	}
}

func TestApiGetPropertyInvalidOrgID(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatal(err)
	}

	propertyID := server.IDHasher.Encrypt(int(property.ID))
	_, meta, err := requestResponseAPISuite[APIResponse](ctx, nil,
		http.MethodGet,
		fmt.Sprintf("/%s/%s/%s/%s", common.OrgEndpoint, "qwerty123",
			common.PropertyEndpoint, propertyID),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if meta.Code != common.StatusOrgIDInvalidError {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}
}

func TestApiGetPropertyInvalidPropertyID(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	if _, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "example.com"), org); err != nil {
		t.Fatal(err)
	}

	propertyID := "qwerty123"
	_, meta, err := requestResponseAPISuite[APIResponse](ctx, nil,
		http.MethodGet,
		fmt.Sprintf("/%s/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)),
			common.PropertyEndpoint, propertyID),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if meta.Code != common.StatusPropertyIDInvalidError {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}
}

func TestApiGetProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	params := db_test.CreateNewPropertyParams(user.ID, "example.com")
	params.Challenge = dbgen.NullChallengeType{ChallengeType: dbgen.ChallengeTypeArgon2ID, Valid: true}
	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, params, org)
	if err != nil {
		t.Fatal(err)
	}

	propertyID := server.IDHasher.Encrypt(int(property.ID))
	output, meta, err := requestResponseAPISuite[*apiPropertyOutput](ctx, nil,
		http.MethodGet,
		fmt.Sprintf("/%s/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)),
			common.PropertyEndpoint, propertyID),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Code.Success() {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}

	if output.ID != propertyID {
		t.Errorf("Received property ID %v but %v expected", output.ID, property.ID)
	}

	if output.Name != property.Name {
		t.Errorf("Received property Name %v, but %v expected", output.Name, property.Name)
	}
	if output.Challenge != string(property.Challenge) {
		t.Errorf("Received property challenge %q, want %q", output.Challenge, property.Challenge)
	}

	if output.Sitekey != db.UUIDToSiteKey(property.ExternalID) {
		t.Errorf("Unexpected property sitekey: %v", output.Sitekey)
	}

	if output.Level != int(property.Level.Int16) {
		t.Errorf("Received property Level %v but %v expected", output.Level, property.Level.Int16)
	}

	if output.Growth != string(property.Growth) {
		t.Errorf("Received property Growth %v but %v expected", output.Growth, property.Growth)
	}

	if output.ValiditySeconds != int(property.ValidityInterval.Seconds()) {
		t.Errorf("Received property Validity Seconds %v but %v expected", output.ValiditySeconds, property.ValidityInterval.Seconds())
	}

	if output.AllowSubdomains != property.AllowSubdomains {
		t.Errorf("Received property Subdomains %v but %v expected", output.AllowSubdomains, property.AllowSubdomains)
	}

	if output.AllowLocalhost != property.AllowLocalhost {
		t.Errorf("Received property Localhost %v but %v expected", output.AllowLocalhost, property.AllowLocalhost)
	}

	if output.MaxReplayCount != int(property.MaxReplayCount) {
		t.Errorf("Received property MaxReplayCount %v but %v expected", output.MaxReplayCount, property.MaxReplayCount)
	}
}

func TestApiGetPropertyPermissions(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	owner, org, _, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(owner.ID, "example.com"), org)
	if err != nil {
		t.Fatal(err)
	}

	_, _, apiKey, err := setupAPISuite(ctx, t.Name()+"_user2")
	if err != nil {
		t.Fatal(err)
	}

	propertyID := server.IDHasher.Encrypt(int(property.ID))

	resp, err := apiRequestSuite(ctx, nil,
		http.MethodGet,
		fmt.Sprintf("/%s/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)),
			common.PropertyEndpoint, propertyID),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Unexpected status code: %v", resp.StatusCode)
	}
}

func TestApiGetPropertyAPIKeyOrgScope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, _, apiKey, err := setupAPISuiteEx(ctx, t.Name(), dbgen.ApiKeyScopePortal, false /*read-only*/, true /*org scope*/)
	if err != nil {
		t.Fatal(err)
	}

	org2, _, err := store.Impl().CreateNewOrganization(ctx, t.Name()+"-another-org", user.ID)
	if err != nil {
		t.Fatalf("Failed to create extra org: %v", err)
	}

	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "example.com"), org2)
	if err != nil {
		t.Fatal(err)
	}

	propertyID := server.IDHasher.Encrypt(int(property.ID))

	resp, err := apiRequestSuite(ctx, nil,
		http.MethodGet,
		fmt.Sprintf("/%s/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org2.ID)),
			common.PropertyEndpoint, propertyID),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Unexpected status code: %v", resp.StatusCode)
	}
}

func TestApiPostPropertiesInvalidKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	inputs := []*apiCreatePropertyInput{
		{
			apiPropertySettings: apiPropertySettings{
				Name: "Property",
			},
			Domain: "example.com",
		},
	}

	apiKey := db.UUIDToSecret(*randomUUID())

	// We need a valid path structure even if auth fails, usually.
	// The route is /org/{org}/properties.
	// We can use a dummy org ID.
	dummyOrgID := server.IDHasher.Encrypt(123)

	resp, err := apiRequestSuite(ctx, inputs,
		http.MethodPost,
		fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, dummyOrgID, common.PropertiesEndpoint),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Unexpected status code: %v", resp.StatusCode)
	}
}

func TestApiPostPropertiesReadOnlyKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	inputs := []*apiCreatePropertyInput{
		{
			apiPropertySettings: apiPropertySettings{
				Name: fmt.Sprintf("%s %s", t.Name(), "Property"),
			},
			Domain: "example.com",
		},
	}

	_, org, apiKey, err := setupAPISuiteEx(ctx, t.Name(), dbgen.ApiKeyScopePortal, true /*read-only*/, false /*scope org*/)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := apiRequestSuite(ctx, inputs,
		http.MethodPost,
		fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Unexpected status code: %v", resp.StatusCode)
	}
}

func TestApiDeletePropertiesInvalidKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	idsToDelete := []string{"some-id"}
	apiKey := db.UUIDToSecret(*randomUUID())

	resp, err := apiRequestSuite(ctx, idsToDelete,
		http.MethodDelete,
		"/"+common.PropertiesEndpoint,
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Unexpected status code: %v", resp.StatusCode)
	}
}

func TestApiDeletePropertiesReadOnlyKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, apiKey, err := setupAPISuiteEx(ctx, t.Name(), dbgen.ApiKeyScopePortal, true /*read-only*/, false /*scope org*/)
	if err != nil {
		t.Fatal(err)
	}

	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatal(err)
	}

	idsToDelete := []string{
		server.IDHasher.Encrypt(int(property.ID)),
	}

	resp, err := apiRequestSuite(ctx, idsToDelete,
		http.MethodDelete,
		"/"+common.PropertiesEndpoint,
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Unexpected status code: %v", resp.StatusCode)
	}
}

func TestApiUpdatePropertiesInvalidKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	updates := []*apiUpdatePropertyInput{
		{
			ID: "some-id",
			apiPropertySettings: apiPropertySettings{
				Name: "Updated Property",
			},
		},
	}
	apiKey := db.UUIDToSecret(*randomUUID())

	resp, err := apiRequestSuite(ctx, updates,
		http.MethodPut,
		"/"+common.PropertiesEndpoint,
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Unexpected status code: %v", resp.StatusCode)
	}
}

func TestApiUpdatePropertiesReadOnlyKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, apiKey, err := setupAPISuiteEx(ctx, t.Name(), dbgen.ApiKeyScopePortal, true /*read-only*/, false /*scope org*/)
	if err != nil {
		t.Fatal(err)
	}

	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatal(err)
	}

	updates := []*apiUpdatePropertyInput{
		{
			ID: server.IDHasher.Encrypt(int(property.ID)),
			apiPropertySettings: apiPropertySettings{
				Name:            "Updated Property 1",
				Level:           new(int(common.DifficultyLevelHigh)),
				Growth:          new(string(dbgen.DifficultyGrowthMedium)),
				ValiditySeconds: new(int(puzzle.ValidityDurations[6].Seconds())),
				AllowSubdomains: new(true),
				AllowLocalhost:  new(false),
				MaxReplayCount:  new(500),
			},
		},
	}

	resp, err := apiRequestSuite(ctx, updates,
		http.MethodPut,
		"/"+common.PropertiesEndpoint,
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Unexpected status code: %v", resp.StatusCode)
	}
}

func TestApiGetPropertiesInvalidKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	apiKey := db.UUIDToSecret(*randomUUID())
	dummyOrgID := server.IDHasher.Encrypt(123)

	endpoint := fmt.Sprintf("/%s/%v/%s", common.OrgEndpoint, dummyOrgID, common.PropertiesEndpoint)
	resp, err := apiRequestSuite(ctx, nil, http.MethodGet, endpoint, apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Unexpected status code: %v", resp.StatusCode)
	}
}

func TestApiGetPropertyInvalidKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())
	apiKey := db.UUIDToSecret(*randomUUID())
	dummyOrgID := server.IDHasher.Encrypt(123)
	dummyPropID := server.IDHasher.Encrypt(456)

	resp, err := apiRequestSuite(ctx, nil,
		http.MethodGet,
		fmt.Sprintf("/%s/%s/%s/%s", common.OrgEndpoint, dummyOrgID,
			common.PropertyEndpoint, dummyPropID),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Unexpected status code: %v", resp.StatusCode)
	}
}

func TestApiGetPropertiesAPIKeyOrgScope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := t.Context()
	user, _, apiKey, err := setupAPISuiteEx(ctx, t.Name(), dbgen.ApiKeyScopePortal, false /*read-only*/, true /*org scope*/)
	if err != nil {
		t.Fatal(err)
	}

	org2, _, err := store.Impl().CreateNewOrganization(ctx, t.Name()+"-another-org", user.ID)
	if err != nil {
		t.Fatalf("Failed to create extra org: %v", err)
	}

	endpoint := fmt.Sprintf("/%s/%v/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org2.ID)), common.PropertiesEndpoint)
	resp, err := apiRequestSuite(ctx, nil, http.MethodGet, endpoint, apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Unexpected status code: %v", resp.StatusCode)
	}
}

func TestApiPostPropertiesAPIKeyOrgScope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, _, apiKey, err := setupAPISuiteEx(ctx, t.Name(), dbgen.ApiKeyScopePortal, false /*read-only*/, true /*org scope*/)
	if err != nil {
		t.Fatal(err)
	}

	org2, _, err := store.Impl().CreateNewOrganization(ctx, t.Name()+"-another-org", user.ID)
	if err != nil {
		t.Fatalf("Failed to create extra org: %v", err)
	}

	inputs := []*apiCreatePropertyInput{
		{
			apiPropertySettings: apiPropertySettings{
				Name: "Property",
			},
			Domain: "example.com",
		},
	}

	resp, err := apiRequestSuite(ctx, inputs,
		http.MethodPost,
		fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org2.ID)), common.PropertiesEndpoint),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Unexpected status code: %v", resp.StatusCode)
	}
}

func TestApiDeletePropertiesAPIKeyOrgScope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, _, apiKey, err := setupAPISuiteEx(ctx, t.Name(), dbgen.ApiKeyScopePortal, false /*read-only*/, true /*org scope*/)
	if err != nil {
		t.Fatal(err)
	}

	org2, _, err := store.Impl().CreateNewOrganization(ctx, t.Name()+"-another-org", user.ID)
	if err != nil {
		t.Fatalf("Failed to create extra org: %v", err)
	}

	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "example.com"), org2)
	if err != nil {
		t.Fatal(err)
	}

	idsToDelete := []string{
		server.IDHasher.Encrypt(int(property.ID)),
	}

	output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, idsToDelete,
		http.MethodDelete,
		"/"+common.PropertiesEndpoint,
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Code.Success() {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}

	finished := false
	var results []*operationResult
	for i := 0; i < 20; i++ {
		time.Sleep(500 * time.Millisecond)

		var result *apiAsyncTaskResultOutput
		result, meta, err = requestResponseAPISuite[*apiAsyncTaskResultOutput](ctx, nil, http.MethodGet, "/"+common.AsyncTaskEndpoint+"/"+output.ID, apiKey)
		if err != nil {
			t.Fatal(err)
		}

		if !meta.Code.Success() {
			t.Fatalf("Unexpected status code: %v", meta.Description)
		}

		if result.Finished {
			finished = true
			b, _ := json.Marshal(result.Result)
			json.Unmarshal(b, &results)
			break
		}
	}

	if !finished {
		t.Fatal("Async task did not complete within timeout")
	}

	if len(results) != 1 {
		t.Fatalf("Expected 1 result, got %d", len(results))
	}

	if results[0].Code != common.StatusFailure {
		t.Errorf("Expected StatusFailure, got %v", results[0].Code)
	}
}

func TestApiUpdatePropertiesAPIKeyOrgScope(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, _, apiKey, err := setupAPISuiteEx(ctx, t.Name(), dbgen.ApiKeyScopePortal, false /*read-only*/, true /*org scope*/)
	if err != nil {
		t.Fatal(err)
	}

	org2, _, err := store.Impl().CreateNewOrganization(ctx, t.Name()+"-another-org", user.ID)
	if err != nil {
		t.Fatalf("Failed to create extra org: %v", err)
	}

	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "example.com"), org2)
	if err != nil {
		t.Fatal(err)
	}

	updates := []*apiUpdatePropertyInput{
		{
			ID: server.IDHasher.Encrypt(int(property.ID)),
			apiPropertySettings: apiPropertySettings{
				Name: "Updated Property",
			},
		},
	}

	output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, updates,
		http.MethodPut,
		"/"+common.PropertiesEndpoint,
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Code.Success() {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}

	finished := false
	var results []*operationResult
	for i := 0; i < 20; i++ {
		time.Sleep(500 * time.Millisecond)

		var result *apiAsyncTaskResultOutput
		result, meta, err = requestResponseAPISuite[*apiAsyncTaskResultOutput](ctx, nil, http.MethodGet, "/"+common.AsyncTaskEndpoint+"/"+output.ID, apiKey)
		if err != nil {
			t.Fatal(err)
		}

		if !meta.Code.Success() {
			t.Fatalf("Unexpected status code: %v", meta.Description)
		}

		if result.Finished {
			finished = true
			b, _ := json.Marshal(result.Result)
			json.Unmarshal(b, &results)
			break
		}
	}

	if !finished {
		t.Fatal("Async task did not complete within timeout")
	}

	if len(results) != 1 {
		t.Fatalf("Expected 1 result, got %d", len(results))
	}

	if results[0].Code != common.StatusOrgPermissionsError {
		t.Errorf("Expected StatusOrgPermissionsError, got %v", results[0].Code)
	}
}

func TestAPIPropertyInvalidRequests(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	_, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	orgID := server.IDHasher.Encrypt(int(org.ID))
	createEndpoint := fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, orgID, common.PropertiesEndpoint)

	tests := []struct {
		name        string
		method      string
		endpoint    string
		contentType string
		body        []byte
		wantStatus  int
	}{
		{
			name:        "Create Properties - Invalid Content Type",
			method:      http.MethodPost,
			endpoint:    createEndpoint,
			contentType: "text/plain",
			body:        []byte("[]"),
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "Create Properties - Malformed JSON",
			method:      http.MethodPost,
			endpoint:    createEndpoint,
			contentType: common.ContentTypeJSON,
			body:        []byte("[invalid-json"),
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "Update Properties - Invalid Content Type",
			method:      http.MethodPut,
			endpoint:    "/" + common.PropertiesEndpoint,
			contentType: "text/plain",
			body:        []byte("[]"),
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "Update Properties - Malformed JSON",
			method:      http.MethodPut,
			endpoint:    "/" + common.PropertiesEndpoint,
			contentType: common.ContentTypeJSON,
			body:        []byte("[invalid-json"),
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "Delete Properties - Invalid Content Type",
			method:      http.MethodDelete,
			endpoint:    "/" + common.PropertiesEndpoint,
			contentType: "text/plain",
			body:        []byte("[]"),
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "Delete Properties - Malformed JSON",
			method:      http.MethodDelete,
			endpoint:    "/" + common.PropertiesEndpoint,
			contentType: common.ContentTypeJSON,
			body:        []byte("[invalid-json"),
			wantStatus:  http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := http.NewServeMux()
			server.Setup("", true /*verbose*/, common.NoopMiddleware).Register(srv)

			req, err := http.NewRequestWithContext(ctx, tt.method, tt.endpoint, bytes.NewReader(tt.body))
			if err != nil {
				t.Fatal(err)
			}

			req.Header.Set(common.HeaderAPIKey, apiKey)
			if tt.contentType != "" {
				req.Header.Set(common.HeaderContentType, tt.contentType)
			}
			// Bypass rate limiter
			req.Header.Set(cfg.Get(common.RateLimitHeaderKey).Value(), common_test.GenerateRandomIPv4())

			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)

			if status := w.Result().StatusCode; status != tt.wantStatus {
				t.Errorf("expected status %d, got %d", tt.wantStatus, status)
			}
		})
	}
}

func TestApiPostPropertiesValidationErrors(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	_, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	endpoint := fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint)

	tests := []struct {
		name     string
		input    []*apiCreatePropertyInput
		wantCode common.StatusCode
	}{
		{
			name: "Localhost Domain",
			input: []*apiCreatePropertyInput{
				{apiPropertySettings: apiPropertySettings{Name: "Valid Name"}, Domain: "localhost"},
			},
			wantCode: common.StatusPropertyDomainLocalhostError,
		},
		{
			name: "IP Address Domain",
			input: []*apiCreatePropertyInput{
				{apiPropertySettings: apiPropertySettings{Name: "Valid Name"}, Domain: "192.168.1.1"},
			},
			wantCode: common.StatusPropertyDomainIPAddrError,
		},
		{
			name: "Empty Property Name",
			input: []*apiCreatePropertyInput{
				{apiPropertySettings: apiPropertySettings{Name: ""}, Domain: "example.com"},
			},
			wantCode: common.StatusPropertyNameEmptyError,
		},
		{
			name: "Duplicate Property Names",
			input: []*apiCreatePropertyInput{
				{apiPropertySettings: apiPropertySettings{Name: "Same Name"}, Domain: "example1.com"},
				{apiPropertySettings: apiPropertySettings{Name: "Same Name"}, Domain: "example2.com"},
			},
			wantCode: common.StatusPropertyNameDuplicateError,
		},
		{
			name: "Non-ASCII Invalid Symbols",
			input: []*apiCreatePropertyInput{
				{apiPropertySettings: apiPropertySettings{Name: "Test@Property"}, Domain: "nonascii.com"},
			},
			wantCode: common.StatusPropertyNameInvalidSymbolsError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, tt.input, http.MethodPost, endpoint, apiKey)
			if err != nil {
				t.Fatal(err)
			}

			if meta.Code != tt.wantCode {
				t.Errorf("expected code %v, got %v (%s)", tt.wantCode, meta.Code, meta.Description)
			}
		})
	}
}

func TestApiUpdatePropertiesValidationErrors(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	_, _, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		input    []*apiUpdatePropertyInput
		wantCode common.StatusCode
	}{
		{
			name: "Empty Property ID",
			input: []*apiUpdatePropertyInput{
				{ID: "", apiPropertySettings: apiPropertySettings{Name: "Valid Name"}},
			},
			wantCode: common.StatusPropertyIDEmptyError,
		},
		{
			name: "Duplicate Property IDs",
			input: []*apiUpdatePropertyInput{
				{ID: server.IDHasher.Encrypt(1), apiPropertySettings: apiPropertySettings{Name: "Name 1"}},
				{ID: server.IDHasher.Encrypt(1), apiPropertySettings: apiPropertySettings{Name: "Name 2"}},
			},
			wantCode: common.StatusPropertyIDDuplicateError,
		},
		{
			name: "Duplicate Property Names",
			input: []*apiUpdatePropertyInput{
				{ID: server.IDHasher.Encrypt(1), apiPropertySettings: apiPropertySettings{Name: "Same Name"}},
				{ID: server.IDHasher.Encrypt(2), apiPropertySettings: apiPropertySettings{Name: "Same Name"}},
			},
			wantCode: common.StatusPropertyNameDuplicateError,
		},
		{
			name: "Empty Property Name",
			input: []*apiUpdatePropertyInput{
				{ID: server.IDHasher.Encrypt(1), apiPropertySettings: apiPropertySettings{Name: ""}},
			},
			wantCode: common.StatusPropertyNameEmptyError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, tt.input, http.MethodPut, "/"+common.PropertiesEndpoint, apiKey)
			if err != nil {
				t.Fatal(err)
			}

			if meta.Code != tt.wantCode {
				t.Errorf("expected code %v, got %v (%s)", tt.wantCode, meta.Code, meta.Description)
			}
		})
	}
}

func TestApiGetPropertiesNoSubscription(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, err := db_test.CreateNewAccountForTestEx(ctx, store, t.Name(), nil)
	if err != nil {
		t.Fatal(err)
	}

	keyParams := tests.CreateNewPuzzleAPIKeyParams(t.Name()+"-apikey", time.Now(), 1*time.Hour, 10.0)
	keyParams.Scope = dbgen.ApiKeyScopePortal
	apikey, _, err := store.Impl().CreateAPIKey(ctx, user, keyParams)
	if err != nil {
		t.Fatal(err)
	}
	apiKeyStr := db.UUIDToSecret(apikey.ExternalID)

	endpoint := fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint)
	resp, err := apiRequestSuite(ctx, nil, http.MethodGet, endpoint, apiKeyStr)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("expected status %d, got %d", http.StatusPaymentRequired, resp.StatusCode)
	}
}

func TestApiGetPropertyNoSubscription(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, err := db_test.CreateNewAccountForTestEx(ctx, store, t.Name(), nil)
	if err != nil {
		t.Fatal(err)
	}

	keyParams := tests.CreateNewPuzzleAPIKeyParams(t.Name()+"-apikey", time.Now(), 1*time.Hour, 10.0)
	keyParams.Scope = dbgen.ApiKeyScopePortal
	apikey, _, err := store.Impl().CreateAPIKey(ctx, user, keyParams)
	if err != nil {
		t.Fatal(err)
	}
	apiKeyStr := db.UUIDToSecret(apikey.ExternalID)

	endpoint := fmt.Sprintf("/%s/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertyEndpoint, server.IDHasher.Encrypt(1))
	resp, err := apiRequestSuite(ctx, nil, http.MethodGet, endpoint, apiKeyStr)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusPaymentRequired {
		t.Fatalf("expected status %d, got %d", http.StatusPaymentRequired, resp.StatusCode)
	}
}

func TestApiGetPropertiesInvalidOrgID(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	_, _, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	endpoint := fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, "invalid-org-id!", common.PropertiesEndpoint)
	_, meta, err := requestResponseAPISuite[APIResponse](ctx, nil, http.MethodGet, endpoint, apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if meta.Code != common.StatusOrgIDInvalidError {
		t.Errorf("expected code %v, got %v (%s)", common.StatusOrgIDInvalidError, meta.Code, meta.Description)
	}
}

func TestApiDeletePropertiesNoSubscription(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, err := db_test.CreateNewAccountForTestEx(ctx, store, t.Name(), nil)
	if err != nil {
		t.Fatal(err)
	}
	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatal(err)
	}

	keyParams := tests.CreateNewPuzzleAPIKeyParams(t.Name()+"-apikey", time.Now(), 1*time.Hour, 10.0)
	keyParams.Scope = dbgen.ApiKeyScopePortal
	apikey, _, err := store.Impl().CreateAPIKey(ctx, user, keyParams)
	if err != nil {
		t.Fatal(err)
	}
	apiKeyStr := db.UUIDToSecret(apikey.ExternalID)

	input := []string{server.IDHasher.Encrypt(int(property.ID))}
	output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, input, http.MethodDelete, "/"+common.PropertiesEndpoint, apiKeyStr)
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Code.Success() {
		t.Fatalf("unexpected status code: %v", meta.Description)
	}
	if !waitForAsyncTaskCompletionDirect(ctx, t, output.ID) {
		t.Fatal("async task did not complete within timeout")
	}

	properties, _, err := server.BusinessDB.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org, 0, db.MaxOrgPropertiesPageSize)
	if err != nil {
		t.Fatal(err)
	}
	if len(properties) != 0 {
		t.Fatalf("expected property to be deleted, got %d properties", len(properties))
	}
}

func TestApiUpdatePropertiesNoSubscription(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, err := db_test.CreateNewAccountForTestEx(ctx, store, t.Name(), nil)
	if err != nil {
		t.Fatal(err)
	}
	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatal(err)
	}

	keyParams := tests.CreateNewPuzzleAPIKeyParams(t.Name()+"-apikey", time.Now(), 1*time.Hour, 10.0)
	keyParams.Scope = dbgen.ApiKeyScopePortal
	apikey, _, err := store.Impl().CreateAPIKey(ctx, user, keyParams)
	if err != nil {
		t.Fatal(err)
	}
	apiKeyStr := db.UUIDToSecret(apikey.ExternalID)

	input := []*apiUpdatePropertyInput{
		{ID: server.IDHasher.Encrypt(int(property.ID)), apiPropertySettings: apiPropertySettings{Name: "Updated Name"}},
	}
	output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, input, http.MethodPut, "/"+common.PropertiesEndpoint, apiKeyStr)
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Code.Success() {
		t.Fatalf("unexpected status code: %v", meta.Description)
	}
	if !waitForAsyncTaskCompletionDirect(ctx, t, output.ID) {
		t.Fatal("async task did not complete within timeout")
	}

	updated, err := server.BusinessDB.Impl().RetrieveOrgProperty(ctx, org, property.ID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Name != input[0].Name {
		t.Fatalf("expected property name %q, got %q", input[0].Name, updated.Name)
	}
}

func TestApiDeletePropertiesInvalidPropertyID(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	_, _, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	input := []string{"invalid-id-format!"}
	resp, err := apiRequestSuite(ctx, input, http.MethodDelete, "/"+common.PropertiesEndpoint, apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected status %d, got %d", http.StatusBadRequest, resp.StatusCode)
	}
}

// createPropertyInputs creates test property inputs for API property creation
func createPropertyInputs(prefix string, count int) []*apiCreatePropertyInput {
	inputs := make([]*apiCreatePropertyInput, 0, count)
	for i := 0; i < count; i++ {
		inputs = append(inputs, &apiCreatePropertyInput{
			apiPropertySettings: apiPropertySettings{
				Name: fmt.Sprintf("%s Property %d", prefix, i),
			},
			Domain: fmt.Sprintf("%s-%d.example.com", strings.ToLower(prefix), i),
		})
	}
	return inputs
}

// waitForAsyncTaskCompletion polls for async task completion
func waitForAsyncTaskCompletion(ctx context.Context, t *testing.T, taskID string, apiKeyStr string) bool {
	t.Helper()
	for i := 0; i < 20; i++ {
		time.Sleep(500 * time.Millisecond)

		result, meta, err := requestResponseAPISuite[*apiAsyncTaskResultOutput](ctx, nil, http.MethodGet, "/"+common.AsyncTaskEndpoint+"/"+taskID, apiKeyStr)
		if err != nil {
			t.Fatalf("Failed to poll async task: %v", err)
		}

		if !meta.Code.Success() {
			t.Fatalf("Unexpected status code: %v", meta.Description)
		}

		if result.Finished {
			slog.DebugContext(ctx, "Async task is finished", "attempt", i)
			return true
		}
	}
	return false
}

// waitForAsyncTaskCompletionWithResult waits for async task completion and returns the result
func waitForAsyncTaskCompletionWithResult(ctx context.Context, t *testing.T, taskID string, apiKeyStr string) *apiAsyncTaskResultOutput {
	t.Helper()
	for i := 0; i < 20; i++ {
		time.Sleep(500 * time.Millisecond)

		result, meta, err := requestResponseAPISuite[*apiAsyncTaskResultOutput](ctx, nil, http.MethodGet, "/"+common.AsyncTaskEndpoint+"/"+taskID, apiKeyStr)
		if err != nil {
			t.Fatalf("Failed to poll async task: %v", err)
		}

		if !meta.Code.Success() {
			t.Fatalf("Unexpected status code: %v", meta.Description)
		}

		if result.Finished {
			slog.DebugContext(ctx, "Async task is finished", "attempt", i)
			return result
		}
	}
	return nil
}

// waitForAsyncTaskCompletionDirect waits for async task completion by checking the database directly
// This is used when the user doesn't have a subscription and can't poll via API
func waitForAsyncTaskCompletionDirect(ctx context.Context, t *testing.T, taskID string) bool {
	t.Helper()
	uuid := db.UUIDFromString(taskID)
	for i := 0; i < 20; i++ {
		time.Sleep(500 * time.Millisecond)

		task, err := store.Impl().RetrieveAsyncTask(ctx, uuid, nil)
		if err != nil {
			t.Fatalf("Failed to retrieve async task: %v", err)
		}

		if task.ProcessedAt.Valid {
			slog.DebugContext(ctx, "Async task is finished", "attempt", i)
			return true
		}
	}
	return false
}

// runOrgMemberPropertyCreationTest is the common test logic for org member property creation
func runOrgMemberPropertyCreationTest(t *testing.T, memberSubscrParams *dbgen.CreateSubscriptionParams) {
	t.Helper()
	ctx := common.TraceContext(t.Context(), t.Name())

	owner, org, err := db_test.CreateNewAccountForTest(ctx, store, t.Name()+"_owner", testPlan)
	if err != nil {
		t.Fatal(err)
	}

	member, _, err := db_test.CreateNewAccountForTestEx(ctx, store, t.Name()+"_member", memberSubscrParams)
	if err != nil {
		t.Fatal(err)
	}

	keyParams := tests.CreateNewPuzzleAPIKeyParams(t.Name()+"-apikey", time.Now(), 1*time.Hour, 10.0)
	keyParams.Scope = dbgen.ApiKeyScopePortal
	apiKey, _, err := store.Impl().CreateAPIKey(ctx, member, keyParams)
	if err != nil {
		t.Fatal(err)
	}
	apiKeyStr := db.UUIDToSecret(apiKey.ExternalID)

	// Step 1: Verify that non-member cannot create properties in the org
	inputs := createPropertyInputs(t.Name(), 3)
	resp, err := apiRequestSuite(ctx, inputs,
		http.MethodPost,
		fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint),
		apiKeyStr)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Expected forbidden status for non-member, got: %v", resp.StatusCode)
	}

	// Step 2: Invite member to org
	if _, err := store.Impl().InviteUserToOrg(ctx, owner, org, member); err != nil {
		t.Fatalf("Failed to invite member to org: %v", err)
	}

	// Step 3: Verify that invited (but not joined) member cannot create properties
	resp, err = apiRequestSuite(ctx, inputs,
		http.MethodPost,
		fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint),
		apiKeyStr)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Expected forbidden status for invited but not joined member, got: %v", resp.StatusCode)
	}

	// Step 4: Member joins the org
	if _, err := store.Impl().JoinOrg(ctx, org.ID, member); err != nil {
		t.Fatalf("Failed for member to join org: %v", err)
	}

	// Step 5: Now member should be able to create properties
	output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, inputs,
		http.MethodPost,
		fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint),
		apiKeyStr)
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Code.Success() {
		t.Fatalf("Expected success after joining org, got: %v (%s)", meta.Code, meta.Description)
	}

	// Step 6: Wait for async task completion
	// If member has subscription, poll via API; otherwise, check DB directly
	if memberSubscrParams != nil {
		if !waitForAsyncTaskCompletion(ctx, t, output.ID, apiKeyStr) {
			t.Fatal("Async task did not complete within timeout")
		}
	} else {
		if !waitForAsyncTaskCompletionDirect(ctx, t, output.ID) {
			t.Fatal("Async task did not complete within timeout")
		}
	}

	// Step 7: Verify properties were created by the member
	properties, _, err := server.BusinessDB.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org, 0, db.MaxOrgPropertiesPageSize)
	if err != nil {
		t.Fatal(err)
	}

	if len(properties) != len(inputs) {
		t.Fatalf("Unexpected number of properties: %v, expected %v", len(properties), len(inputs))
	}

	for _, p := range properties {
		if p.CreatorID.Int32 != member.ID {
			t.Errorf("Property was not created by member: creatorID=%v, memberID=%v", p.CreatorID.Int32, member.ID)
		}
	}
}

func TestApiOrgMemberWithExpiredTrialCanCreateProperties(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	// Create subscription params with expired trial
	subscrParams := db_test.CreateNewSubscriptionParams(testPlan)
	subscrParams.TrialEndsAt = db.Timestampz(time.Now().UTC().AddDate(0, 0, -7)) // Trial ended 7 days ago

	runOrgMemberPropertyCreationTest(t, subscrParams)
}

func TestApiOrgMemberWithNilSubscriptionCanCreateProperties(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	runOrgMemberPropertyCreationTest(t, nil)
}

func TestApiPropertiesRequestBadRequestCases(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	_, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	orgID := server.IDHasher.Encrypt(int(org.ID))

	tests := []struct {
		name        string
		method      string
		endpoint    string
		body        []byte
		contentType string
		wantStatus  int
	}{
		{
			name:        "DeletePropertiesInvalidJSON",
			method:      http.MethodDelete,
			endpoint:    "/" + common.PropertiesEndpoint,
			body:        []byte("{invalid-json"),
			contentType: common.ContentTypeJSON,
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "DeletePropertiesEmptyList",
			method:      http.MethodDelete,
			endpoint:    "/" + common.PropertiesEndpoint,
			body:        []byte("[]"),
			contentType: common.ContentTypeJSON,
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "DeletePropertiesTooManyItems",
			method:      http.MethodDelete,
			endpoint:    "/" + common.PropertiesEndpoint,
			body:        buildManyPropertiesJSON(t, maxPropertiesBatchSize+1), // over the limit
			contentType: common.ContentTypeJSON,
			wantStatus:  http.StatusOK, // returns API error StatusPropertiesTooManyError, not HTTP error
		},
		{
			name:        "CreatePropertiesInvalidJSON",
			method:      http.MethodPost,
			endpoint:    fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, orgID, common.PropertiesEndpoint),
			body:        []byte("{invalid-json"),
			contentType: common.ContentTypeJSON,
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "CreatePropertiesEmptyList",
			method:      http.MethodPost,
			endpoint:    fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, orgID, common.PropertiesEndpoint),
			body:        []byte("[]"),
			contentType: common.ContentTypeJSON,
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "UpdatePropertiesInvalidJSON",
			method:      http.MethodPut,
			endpoint:    "/" + common.PropertiesEndpoint,
			body:        []byte("{invalid-json"),
			contentType: common.ContentTypeJSON,
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "UpdatePropertiesEmptyList",
			method:      http.MethodPut,
			endpoint:    "/" + common.PropertiesEndpoint,
			body:        []byte("[]"),
			contentType: common.ContentTypeJSON,
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "GetOrgPropertiesInvalidPage",
			method:      http.MethodGet,
			endpoint:    fmt.Sprintf("/%s/%s/%s?page=invalid", common.OrgEndpoint, orgID, common.PropertiesEndpoint),
			body:        nil,
			contentType: "",
			wantStatus:  http.StatusOK, // page defaults to 1 on invalid
		},
		{
			name:        "GetOrgPropertiesNegativePage",
			method:      http.MethodGet,
			endpoint:    fmt.Sprintf("/%s/%s/%s?page=-1", common.OrgEndpoint, orgID, common.PropertiesEndpoint),
			body:        nil,
			contentType: "",
			wantStatus:  http.StatusBadRequest, // negative page is rejected
		},
		{
			name:        "GetOrgPropertiesOffsetExceedsInt32",
			method:      http.MethodGet,
			endpoint:    fmt.Sprintf("/%s/%s/%s?page=%d&per_page=1", common.OrgEndpoint, orgID, common.PropertiesEndpoint, int64(math.MaxInt32)+1),
			body:        nil,
			contentType: "",
			wantStatus:  http.StatusBadRequest,
		},
		{
			name:        "GetOrgPropertiesOffsetMultiplicationOverflows",
			method:      http.MethodGet,
			endpoint:    fmt.Sprintf("/%s/%s/%s?page=%d&per_page=2", common.OrgEndpoint, orgID, common.PropertiesEndpoint, math.MaxInt),
			body:        nil,
			contentType: "",
			wantStatus:  http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := http.NewServeMux()
			server.Setup("", true /*verbose*/, common.NoopMiddleware).Register(srv)

			var reader io.Reader
			if tt.body != nil {
				reader = bytes.NewReader(tt.body)
			}

			req, err := http.NewRequestWithContext(ctx, tt.method, tt.endpoint, reader)
			if err != nil {
				t.Fatal(err)
			}

			req.Header.Set(common.HeaderAPIKey, apiKey)
			if tt.contentType != "" {
				req.Header.Set(common.HeaderContentType, tt.contentType)
			}
			req.Header.Set(cfg.Get(common.RateLimitHeaderKey).Value(), common_test.GenerateRandomIPv4())

			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)

			if w.Code != tt.wantStatus {
				t.Errorf("expected status %d, got %d", tt.wantStatus, w.Code)
			}
		})
	}
}

func buildManyPropertiesJSON(t *testing.T, count int) []byte {
	t.Helper()

	ids := make([]string, count)
	for i := 0; i < count; i++ {
		ids[i] = server.IDHasher.Encrypt(i + 1)
	}

	data, err := json.Marshal(ids)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestApiGetPropertyDisabled(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatal(err)
	}

	// First verify we can get the property
	propertyID := server.IDHasher.Encrypt(int(property.ID))
	_, meta, err := requestResponseAPISuite[*apiPropertyOutput](ctx, nil,
		http.MethodGet,
		fmt.Sprintf("/%s/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)),
			common.PropertyEndpoint, propertyID),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}
	if !meta.Code.Success() {
		t.Fatalf("Expected success before disabling, got: %v", meta.Description)
	}

	// Now disable the property
	if err := db_tests.DisableProperty(ctx, store, property.ID); err != nil {
		t.Fatal(err)
	}

	// Clear cache so the next request fetches fresh data from DB
	cache.Delete(ctx, db.PropertyByIDCacheKey(property.ID))

	// Try to get the disabled property
	_, meta, err = requestResponseAPISuite[*apiPropertyOutput](ctx, nil,
		http.MethodGet,
		fmt.Sprintf("/%s/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)),
			common.PropertyEndpoint, propertyID),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	// Should return an error code for invalid/disabled property
	if meta.Code != common.StatusPropertyIDInvalidError {
		t.Errorf("Expected StatusPropertyIDInvalidError for disabled property, got: %v", meta.Code)
	}
}

func TestApiGetPropertiesExcludesDisabled(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	// Create 3 properties
	p1, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example1.com"), org)
	if err != nil {
		t.Fatal(err)
	}
	p2, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example2.com"), org)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = server.BusinessDB.Impl().CreateNewProperty(ctx, db_tests.CreateNewPropertyParams(user.ID, "example3.com"), org)
	if err != nil {
		t.Fatal(err)
	}

	// Disable p1 and p2
	if err := db_tests.DisableProperty(ctx, store, p1.ID); err != nil {
		t.Fatal(err)
	}
	if err := db_tests.DisableProperty(ctx, store, p2.ID); err != nil {
		t.Fatal(err)
	}

	// Get properties - should only return 1 (the enabled one)
	endpoint := fmt.Sprintf("/%s/%v/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint)
	properties, meta, err := requestResponseAPISuite[[]*apiOrgPropertyOutput](ctx, nil, http.MethodGet, endpoint, apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Code.Success() {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}

	if len(properties) != 1 {
		t.Errorf("Expected 1 enabled property, got %d", len(properties))
	}
}

func TestApiUpdateDisabledProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatal(err)
	}

	// Disable the property
	if err := db_tests.DisableProperty(ctx, store, property.ID); err != nil {
		t.Fatal(err)
	}

	// Try to update the disabled property
	updates := []*apiUpdatePropertyInput{
		{
			ID: server.IDHasher.Encrypt(int(property.ID)),
			apiPropertySettings: apiPropertySettings{
				Name:            "Updated Name",
				Level:           new(int(common.DifficultyLevelHigh)),
				Growth:          new(string(dbgen.DifficultyGrowthMedium)),
				ValiditySeconds: new(int(puzzle.ValidityDurations[3].Seconds())),
				MaxReplayCount:  new(100),
			},
		},
	}

	output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, updates,
		http.MethodPut,
		"/"+common.PropertiesEndpoint,
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Code.Success() {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}

	// Wait for async task
	finished := false
	for i := 0; i < 20; i++ {
		time.Sleep(500 * time.Millisecond)

		result, meta, err := requestResponseAPISuite[*apiAsyncTaskResultOutput](ctx, nil, http.MethodGet, "/"+common.AsyncTaskEndpoint+"/"+output.ID, apiKey)
		if err != nil {
			t.Fatal(err)
		}

		if !meta.Code.Success() {
			t.Fatalf("Unexpected status code: %v", meta.Description)
		}

		if result.Finished {
			finished = true
			break
		}
	}

	if !finished {
		t.Fatal("Async task did not complete within timeout")
	}

	// Verify the property was NOT updated (still has original values)
	var updatedName string
	err = store.Pool.QueryRow(ctx, "SELECT name FROM backend.properties WHERE id = $1", property.ID).Scan(&updatedName)
	if err != nil {
		t.Fatal(err)
	}

	if updatedName == "Updated Name" {
		t.Error("Disabled property should not be updated")
	}
}

func TestApiDeleteDisabledProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	property, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user.ID, "example.com"), org)
	if err != nil {
		t.Fatal(err)
	}

	// Disable the property
	if err := db_tests.DisableProperty(ctx, store, property.ID); err != nil {
		t.Fatal(err)
	}

	// Try to delete the disabled property
	idsToDelete := []string{server.IDHasher.Encrypt(int(property.ID))}

	output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, idsToDelete,
		http.MethodDelete,
		"/"+common.PropertiesEndpoint,
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Code.Success() {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}

	// Wait for async task
	finished := false
	for i := 0; i < 20; i++ {
		time.Sleep(500 * time.Millisecond)

		result, meta, err := requestResponseAPISuite[*apiAsyncTaskResultOutput](ctx, nil, http.MethodGet, "/"+common.AsyncTaskEndpoint+"/"+output.ID, apiKey)
		if err != nil {
			t.Fatal(err)
		}

		if !meta.Code.Success() {
			t.Fatalf("Unexpected status code: %v", meta.Description)
		}

		if result.Finished {
			finished = true
			break
		}
	}

	if !finished {
		t.Fatal("Async task did not complete within timeout")
	}

	// Verify the property was NOT deleted (still exists without soft delete)
	var deletedAt *time.Time
	err = store.Pool.QueryRow(ctx, "SELECT deleted_at FROM backend.properties WHERE id = $1", property.ID).Scan(&deletedAt)
	if err != nil {
		t.Error("Disabled property should still exist, but got error:", err)
	}
	if deletedAt != nil {
		t.Error("Disabled property should not be soft-deleted")
	}
}

func TestApiDeletePropertiesAfterRemovedFromOrgWithExistingKey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	user1, org1, _, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	// Create user2
	user2, _, err := db_test.CreateNewAccountForTest(ctx, store, t.Name()+"_user2", testPlan)
	if err != nil {
		t.Fatal(err)
	}

	// Invite user2 to org1 and accept
	_, err = server.BusinessDB.Impl().InviteUserToOrg(ctx, user1, org1, user2)
	if err != nil {
		t.Fatal(err)
	}
	_, err = server.BusinessDB.Impl().JoinOrg(ctx, org1.ID, user2)
	if err != nil {
		t.Fatal(err)
	}

	// User2 creates an unscoped API key
	keyParams := db_test.CreateNewPuzzleAPIKeyParams("user2_key", time.Now(), 1*time.Hour, 10.0 /*rps*/)
	keyParams.Scope = dbgen.ApiKeyScopePortal
	keyParams.Readonly = false
	apiKey2, _, err := server.BusinessDB.Impl().CreateAPIKey(ctx, user2, keyParams)
	if err != nil {
		t.Fatal(err)
	}
	apiKeyStr := db.UUIDToSecret(apiKey2.ExternalID)

	// User2 creates a property
	p1, _, err := server.BusinessDB.Impl().CreateNewProperty(ctx, db_test.CreateNewPropertyParams(user2.ID, "user2prop.com"), org1)
	if err != nil {
		t.Fatal(err)
	}

	// User1 (owner) removes User2 from the org
	_, err = server.BusinessDB.Impl().RemoveUserFromOrg(ctx, user1, org1, user2.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Try to delete the property using User2's API key
	idsToDelete := []string{
		server.IDHasher.Encrypt(int(p1.ID)),
	}

	output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, idsToDelete,
		http.MethodDelete,
		"/"+common.PropertiesEndpoint,
		apiKeyStr)
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Code.Success() {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}

	finished := false
	for i := 0; i < 20; i++ {
		time.Sleep(500 * time.Millisecond)

		result, meta, err := requestResponseAPISuite[*apiAsyncTaskResultOutput](ctx, nil, http.MethodGet, "/"+common.AsyncTaskEndpoint+"/"+output.ID, apiKeyStr)
		if err != nil {
			t.Fatal(err)
		}

		if !meta.Code.Success() {
			t.Fatalf("Unexpected status code: %v", meta.Description)
		}

		if result.Finished {
			finished = true
			break
		}
	}

	if !finished {
		t.Fatal("Task did not finish")
	}

	taskResult, _, err := requestResponseAPISuite[*apiAsyncTaskResultOutput](ctx, nil, http.MethodGet, "/"+common.AsyncTaskEndpoint+"/"+output.ID, apiKeyStr)
	if err != nil {
		t.Fatal(err)
	}
	var opResults []*operationResult
	b, _ := json.Marshal(taskResult.Result)
	_ = json.Unmarshal(b, &opResults)
	if len(opResults) != 1 || opResults[0].Code != common.StatusPropertyPermissionsError {
		t.Fatalf("expected StatusPropertyPermissionsError, got %+v", opResults)
	}

	// Verify property was NOT deleted
	p1check, err := server.BusinessDB.Impl().RetrieveOrgProperty(ctx, org1, p1.ID)
	if err != nil {
		t.Fatal(err)
	}

	if p1check.DeletedAt.Valid {
		t.Fatalf("User was able to delete property after being removed from org")
	}
}

func TestApiUpdatePropertiesInvalidPropertyID(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	_, _, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	// Try to update with invalid ID format
	updateInput := []*apiUpdatePropertyInput{{ID: "invalid-id-format!"}}
	updateInput[0].Name = "Updated Name!"

	_, meta, err := requestResponseAPISuite[APIResponse](ctx, updateInput,
		http.MethodPut,
		"/"+common.PropertiesEndpoint,
		apiKey)
	if err != nil {
		t.Fatal(err)
	}

	if meta.Code != common.StatusPropertyIDInvalidError {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}
}

func TestApiPostPropertiesNormalizesDomainCase(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := common.TraceContext(t.Context(), t.Name())

	_, org, apiKey, err := setupAPISuite(ctx, t.Name())
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		input string
		want  string
	}{
		{"MixedCase", "ApiCase.example.com", "apicase.example.com"},
		{"AllCaps", "APICASE.EXAMPLE.COM", "apicase.example.com"},
		{"MixedCaseSubdomain", "sub.ApiCase.example.com", "sub.apicase.example.com"},
		{"SchemeMixedCase", "https://ApiCase.example.com", "apicase.example.com"},
	}

	inputs := make([]*apiCreatePropertyInput, 0, len(cases))
	for _, tc := range cases {
		inputs = append(inputs, &apiCreatePropertyInput{
			apiPropertySettings: apiPropertySettings{Name: t.Name() + " " + tc.name},
			Domain:              tc.input,
		})
	}

	output, meta, err := requestResponseAPISuite[*apiAsyncTaskOutput](ctx, inputs,
		http.MethodPost,
		fmt.Sprintf("/%s/%s/%s", common.OrgEndpoint, server.IDHasher.Encrypt(int(org.ID)), common.PropertiesEndpoint),
		apiKey)
	if err != nil {
		t.Fatal(err)
	}
	if !meta.Code.Success() {
		t.Fatalf("Unexpected status code: %v", meta.Description)
	}

	finished := false
	for i := 0; i < 20; i++ {
		time.Sleep(500 * time.Millisecond)
		result, meta, err := requestResponseAPISuite[*apiAsyncTaskResultOutput](ctx, nil, http.MethodGet, "/"+common.AsyncTaskEndpoint+"/"+output.ID, apiKey)
		if err != nil {
			t.Fatal(err)
		}
		if !meta.Code.Success() {
			t.Fatalf("Unexpected status code: %v", meta.Description)
		}
		if result.Finished {
			finished = true
			break
		}
	}
	if !finished {
		t.Fatal("Async task did not complete within timeout")
	}

	properties, _, err := server.BusinessDB.Impl().RetrieveOrgPropertiesByDateAscending(ctx, org, 0, db.MaxOrgPropertiesPageSize)
	if err != nil {
		t.Fatal(err)
	}
	if len(properties) != len(cases) {
		t.Fatalf("Unexpected number of properties: %v, want %d", len(properties), len(cases))
	}
	for i, tc := range cases {
		if properties[i].Domain != tc.want {
			t.Errorf("case %d (%s): stored domain = %q, want %q (raw input was %q)",
				i, tc.name, properties[i].Domain, tc.want, tc.input)
		}
	}
}
