package email

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/db"
)

func TestTruncate(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		n        int
		expected string
	}{
		{"shorter than n", "hi", 10, "hi"},
		{"equal to n", "hello", 5, "hello"},
		{"longer than n", "hello world", 8, "hello..."},
		{"n lte 3 short string fits", "ab", 3, "ab"},
		{"n lte 3 long string", "abcdef", 3, "..."},
		{"empty string", "", 5, ""},
		{"n zero empty string", "", 0, ""},
		{"unicode runes not split", "\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9", 6, "\u00e9\u00e9\u00e9..."},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := truncate(tc.input, tc.n)
			if got != tc.expected {
				t.Errorf("truncate(%q, %d) = %q, want %q", tc.input, tc.n, got, tc.expected)
			}
		})
	}
}

func TestUsageReportTemplateFormStatsSection(t *testing.T) {
	ctx := t.Context()
	data := struct {
		UsageReportContext
		PortalURL   string
		CurrentYear int
		CDNURL      string
	}{
		UsageReportContext: UsageReportContext{
			Period:                 "weekly",
			PeriodDate:             time.Now().Format("02 Jan 2006"),
			TotalRequests:          100,
			TotalVerifies:          50,
			RequestsChange:         10,
			VerifiesChange:         5,
			VerificationRate:       50,
			VerificationRateChange: 2,
			DashboardPath:          "settings?tab=usage",
		},
		PortalURL:   "https://portal.privatecaptcha.com",
		CurrentYear: time.Now().Year(),
		CDNURL:      "https://cdn.privatecaptcha.com",
	}

	t.Run("HiddenWhenZero", func(t *testing.T) {
		html, err := UsageReportTemplate.RenderHTML(ctx, data)
		if err != nil {
			t.Fatal(err)
		}
		text, err := UsageReportTemplate.RenderText(ctx, data)
		if err != nil {
			t.Fatal(err)
		}

		if strings.Contains(html, "Total Submissions") {
			t.Fatal("did not expect form stats section in html when form totals are zero")
		}
		if strings.Contains(text, "Total Submissions") {
			t.Fatal("did not expect form stats section in text when form totals are zero")
		}
		if strings.Contains(html, "<strong>Tip:</strong>") || strings.Contains(text, "Tip:") {
			t.Fatal("did not expect an empty tip in usage report")
		}
	})

	t.Run("ShownWhenPresent", func(t *testing.T) {
		data.TotalFormSubmissions = 20
		data.PrevFormSubmissions = 10
		data.TotalFormErrors = 4
		data.PrevFormErrors = 2
		data.FormSubmissionsChange = 100
		data.FormErrorsChange = 100
		data.FormErrorRate = 20
		data.FormErrorRateChange = 0

		html, err := UsageReportTemplate.RenderHTML(ctx, data)
		if err != nil {
			t.Fatal(err)
		}
		text, err := UsageReportTemplate.RenderText(ctx, data)
		if err != nil {
			t.Fatal(err)
		}

		if !strings.Contains(html, "Total Submissions") {
			t.Fatal("expected form stats section in html when form totals are present")
		}
		if !strings.Contains(text, "Total Submissions") {
			t.Fatal("expected form stats section in text when form totals are present")
		}
	})
}

func TestUsageReportTemplateTopFormsAfterProperties(t *testing.T) {
	ctx := t.Context()
	data := struct {
		UsageReportContext
		PortalURL   string
		CurrentYear int
		CDNURL      string
	}{
		UsageReportContext: UsageReportContext{
			Period:                 "weekly",
			PeriodDate:             time.Now().Format("02 Jan 2006"),
			TotalRequests:          200,
			TotalVerifies:          120,
			RequestsChange:         10,
			VerifiesChange:         5,
			VerificationRate:       60,
			VerificationRateChange: 2,
			DashboardPath:          "settings?tab=usage",
			TopProperties: []*PropertyStat{
				{Name: "Main Site", Domain: "example.com", Count: 150, Percent: 75, Change: 10},
			},
			TotalFormSubmissions: 20,
			TotalFormErrors:      4,
			TopForms: []*FormStat{
				{Name: "Contact", URL: "https://hooks.example.com/contact", Count: 20, Percent: 100, Change: 10},
			},
		},
		PortalURL:   "https://portal.privatecaptcha.com",
		CurrentYear: time.Now().Year(),
		CDNURL:      "https://cdn.privatecaptcha.com",
	}

	html, err := UsageReportTemplate.RenderHTML(ctx, data)
	if err != nil {
		t.Fatal(err)
	}

	propertiesIndex := strings.Index(html, "Top 1 properties by requests:")
	formsIndex := strings.Index(html, "Top 1 forms by submissions:")
	if propertiesIndex == -1 {
		t.Fatal("expected top properties section in html")
	}
	if formsIndex == -1 {
		t.Fatal("expected top forms section in html")
	}
	if formsIndex <= propertiesIndex {
		t.Fatal("expected top forms section after top properties section")
	}
}

func TestUsageReportTemplateProtectionFailureCounts(t *testing.T) {
	ctx := t.Context()
	data := struct {
		UsageReportContext
		PortalURL   string
		CurrentYear int
		CDNURL      string
	}{
		UsageReportContext: UsageReportContext{
			Period:        "weekly",
			DashboardPath: "settings?tab=usage",
			SecurityEvents: []*SecurityEventStat{
				{Name: "Request-heavy", Verifies: 100},
				{Name: "Failure-heavy", Verifies: 250, FailedVerifies: 200},
			},
		},
		PortalURL:   "https://portal.privatecaptcha.com",
		CurrentYear: time.Now().Year(),
		CDNURL:      "https://cdn.privatecaptcha.com",
	}

	html, err := UsageReportTemplate.RenderHTML(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	text, err := UsageReportTemplate.RenderText(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"html": html, "text": text} {
		if !strings.Contains(body, "250 (200 failed)") {
			t.Errorf("%s report does not show failure-qualified verification counts", name)
		}
		if strings.Contains(body, "100 (100 failed)") {
			t.Errorf("%s report shows failed counts for request-qualified event", name)
		}
	}
}

func TestEmailTemplates(t *testing.T) {
	data := struct {
		OrgInvitationContext
		OrgMemberJoinedContext
		APIKeyExpirationContext
		TwoFactorEmailContext
		UsageReportContext
		FormDeactivationContext
		// heap of everything else
		PortalURL   string
		CurrentYear int
		CDNURL      string
		UserName    string
		UTM         string
	}{
		APIKeyExpirationContext: APIKeyExpirationContext{
			APIKeyContext: APIKeyContext{
				APIKeyName:         "My API Key",
				APIKeyPrefix:       db.APIKeyPrefix + "abcd",
				APIKeySettingsPath: "settings?tab=apikeys",
				UTM:                "utm_medium=email&utm_source=test",
			},
			ExpireDays: 7,
		},
		OrgInvitationContext: OrgInvitationContext{
			//UserName:         "John Doe",
			OrgName:          "My Organization",
			OrgOwnerName:     "Pat Smith",
			OrgOwnerEmail:    "john.doe@example.com",
			OrgURL:           "https://portal.privatecaptcha.com/org/5",
			RequiresRegister: false,
		},
		OrgMemberJoinedContext: OrgMemberJoinedContext{
			UserName:         "Pat Smith",
			MemberName:       "Alex Smith",
			MemberEmail:      "alex.smith@example.com",
			OrganizationName: "My Organization",
		},
		TwoFactorEmailContext: TwoFactorEmailContext{
			Code:        "123456",
			Date:        time.Now().Format("02 Jan 2006 15:04:05 MST"),
			Browser:     "Firefox",
			OS:          "Ubuntu",
			Location:    "EE",
			ShowDetails: true,
		},
		UsageReportContext: UsageReportContext{
			Period:                 "weekly",
			PeriodDate:             time.Now().Format("02 Jan 2006"),
			Tip:                    "Use scoped API keys to limit access",
			TipLink:                "https://docs.privatecaptcha.com/docs/integrations/openapi/",
			TotalRequests:          1234,
			TotalVerifies:          567,
			PrevRequests:           1100,
			PrevVerifies:           500,
			RequestsChange:         12.2,
			VerifiesChange:         13.4,
			VerificationRateChange: 1.0,
			DashboardPath:          "settings?tab=usage",
			VerificationRate:       45.9,
			TopProperties: []*PropertyStat{
				{Name: "Main Site", Domain: "example.com", Count: 800, Percent: 64.8, Change: 14.3},
				{Name: "Blog", Domain: "blog.example.com", Count: 434, Percent: 35.2, Change: 8.5, Alternate: true},
			},
			SecurityEvents: []*SecurityEventStat{
				{Name: "Checkout", Link: "https://portal.privatecaptcha.com/org/abc/property/def", Date: "2026-08-14", Requests: 50, Verifies: 250, FailedVerifies: 200},
			},
			TopForms: []*FormStat{
				{Name: "Contact", URL: "https://hooks.example.com/contact", Count: 80, Percent: 60.0, Change: 10.0},
				{Name: "Support", URL: "https://hooks.example.com/support", Count: 54, Percent: 40.0, Change: -5.0, Alternate: true},
			},
		},
		FormDeactivationContext: FormDeactivationContext{
			Forms: []*DeactivatedForm{
				{Name: "Contact", Link: "https://portal.privatecaptcha.com/org/abc/form/def"},
			},
		},
		UserName:    "John Doe",
		CDNURL:      "https://cdn.privatecaptcha.com",
		PortalURL:   "https://portal.privatecaptcha.com",
		CurrentYear: time.Now().Year(),
		UTM:         "utm_medium=email&utm_source=test",
	}

	for _, tpl := range templates {
		t.Run(fmt.Sprintf("emailTemplate_%v", tpl.Name()), func(t *testing.T) {
			ctx := t.Context()

			html, err := tpl.RenderHTML(ctx, data)
			if err != nil {
				t.Fatal(err)
			}

			text, err := tpl.RenderText(ctx, data)
			if err != nil {
				t.Fatal(err)
			}

			if tpl == UsageReportTemplate {
				dashboardHTMLIndex := strings.Index(html, "View detailed statistics in your")
				tipHTMLIndex := strings.Index(html, "<strong>Tip:</strong> Use scoped API keys to limit access")
				warmlyHTMLIndex := strings.Index(html, "Warmly,")
				if dashboardHTMLIndex == -1 || tipHTMLIndex <= dashboardHTMLIndex || warmlyHTMLIndex <= tipHTMLIndex ||
					!strings.Contains(html[tipHTMLIndex:warmlyHTMLIndex], `href="https://docs.privatecaptcha.com/docs/integrations/openapi/"`) {
					t.Error("usage report html does not include the tip and its link")
				}

				dashboardTextIndex := strings.Index(text, "View detailed statistics in your")
				tipTextIndex := strings.Index(text, "Tip: Use scoped API keys to limit access (https://docs.privatecaptcha.com/docs/integrations/openapi/)")
				warmlyTextIndex := strings.Index(text, "Warmly,")
				if dashboardTextIndex == -1 || tipTextIndex <= dashboardTextIndex || warmlyTextIndex <= tipTextIndex {
					t.Error("usage report text does not include the tip and its link")
				}
			}
		})
	}
}

func assertUTMNotPercentEncoded(t *testing.T, html, expectedSource string) {
	t.Helper()
	if strings.Contains(strings.ToLower(html), "%3d") {
		t.Errorf("rendered HTML percent-encodes '=' as %%3d; UTM parameters are mangled")
	}
	if strings.Contains(strings.ToLower(html), "%26") {
		t.Errorf("rendered HTML percent-encodes '&' as %%26; UTM parameters are mangled")
	}
	// template.URL causes html/template to HTML-escape '&' to '&amp;' in href,
	// which is correct HTML. 'utm_medium=email&' matches '&amp;utm_source=...' too.
	if !strings.Contains(html, "utm_medium=email&") {
		t.Errorf("rendered HTML does not contain 'utm_medium=email&'; expected distinct utm_medium and utm_source query parameters")
	}
	if !strings.Contains(html, "utm_source="+expectedSource) {
		t.Errorf("rendered HTML does not contain utm_source=%s", expectedSource)
	}
}

func TestEmailTemplatesUTMQueryParamsNotPercentEncoded(t *testing.T) {
	defaultSources := map[string]string{
		"welcome":           "welcome",
		"twofactor":         "2fa",
		"apikey-expiration": "apikey",
		"apikey-expired":    "apikey",
		"org-invitation":    "org",
		"usage-report":      "report",
		"form-deactivation": "form",
	}

	buildData := func(utm string) any {
		return struct {
			OrgInvitationContext
			OrgMemberJoinedContext
			APIKeyExpirationContext
			TwoFactorEmailContext
			UsageReportContext
			FormDeactivationContext
			PortalURL   string
			CurrentYear int
			CDNURL      string
			UserName    string
			UTM         string
		}{
			APIKeyExpirationContext: APIKeyExpirationContext{
				APIKeyContext: APIKeyContext{
					APIKeyName:         "My API Key",
					APIKeyPrefix:       db.APIKeyPrefix + "abcd",
					APIKeySettingsPath: "settings?tab=apikeys",
					UTM:                utm,
				},
				ExpireDays: 7,
			},
			OrgInvitationContext: OrgInvitationContext{
				OrgName:       "My Organization",
				OrgOwnerName:  "Pat Smith",
				OrgOwnerEmail: "john.doe@example.com",
				OrgURL:        "https://portal.privatecaptcha.com/org/5",
			},
			OrgMemberJoinedContext: OrgMemberJoinedContext{
				UserName:         "Pat Smith",
				MemberName:       "Alex Smith",
				MemberEmail:      "alex.smith@example.com",
				OrganizationName: "My Organization",
			},
			TwoFactorEmailContext: TwoFactorEmailContext{
				Code:        "123456",
				Date:        time.Now().Format("02 Jan 2006 15:04:05 MST"),
				Browser:     "Firefox",
				OS:          "Ubuntu",
				Location:    "EE",
				ShowDetails: true,
			},
			UsageReportContext: UsageReportContext{
				Period:           "weekly",
				PeriodDate:       time.Now().Format("02 Jan 2006"),
				TotalRequests:    100,
				TotalVerifies:    50,
				DashboardPath:    "settings?tab=usage",
				VerificationRate: 50,
			},
			FormDeactivationContext: FormDeactivationContext{
				Forms: []*DeactivatedForm{
					{Name: "Contact", Link: "https://portal.privatecaptcha.com/org/abc/form/def"},
				},
			},
			UserName:    "John Doe",
			CDNURL:      "https://cdn.privatecaptcha.com",
			PortalURL:   "https://portal.privatecaptcha.com",
			CurrentYear: time.Now().Year(),
			UTM:         utm,
		}
	}

	const providedUTM = "utm_medium=email&utm_source=test"

	for _, tpl := range templates {
		if tpl == OrgMemberJoinedTemplate {
			continue
		}

		t.Run(tpl.Name(), func(t *testing.T) {
			ctx := t.Context()

			t.Run("providedUTM", func(t *testing.T) {
				data := buildData(providedUTM)
				html, err := tpl.RenderHTML(ctx, data)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tpl.RenderText(ctx, data); err != nil {
					t.Fatal(err)
				}
				assertUTMNotPercentEncoded(t, html, "test")
			})

			t.Run("defaultUTM", func(t *testing.T) {
				expectedSource, ok := defaultSources[tpl.Name()]
				if !ok {
					t.Fatalf("no default UTM source defined for template %s", tpl.Name())
				}
				data := buildData("")
				html, err := tpl.RenderHTML(ctx, data)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tpl.RenderText(ctx, data); err != nil {
					t.Fatal(err)
				}
				assertUTMNotPercentEncoded(t, html, expectedSource)
			})
		})
	}
}

func TestUsageReportTemplateUTMWithCampaignNotPercentEncoded(t *testing.T) {
	ctx := t.Context()
	utmWithCampaign := "utm_medium=email&utm_source=report&utm_campaign=weekly_07_dec_2026"
	data := struct {
		UsageReportContext
		PortalURL   string
		CurrentYear int
		CDNURL      string
	}{
		UsageReportContext: UsageReportContext{
			Period:           "weekly",
			PeriodDate:       time.Now().Format("02 Jan 2006"),
			TotalRequests:    100,
			TotalVerifies:    50,
			DashboardPath:    "settings?tab=usage",
			VerificationRate: 50,
			UTM:              utmWithCampaign,
		},
		PortalURL:   "https://portal.privatecaptcha.com",
		CurrentYear: time.Now().Year(),
		CDNURL:      "https://cdn.privatecaptcha.com",
	}

	html, err := UsageReportTemplate.RenderHTML(ctx, data)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(strings.ToLower(html), "%3d") {
		t.Errorf("rendered HTML percent-encodes '=' as %%3d")
	}
	if strings.Contains(strings.ToLower(html), "%26") {
		t.Errorf("rendered HTML percent-encodes '&' as %%26")
	}
	if !strings.Contains(html, "utm_medium=email&") {
		t.Errorf("rendered HTML does not contain 'utm_medium=email&'")
	}
	if !strings.Contains(html, "utm_source=report") {
		t.Errorf("rendered HTML does not contain 'utm_source=report'")
	}
	if !strings.Contains(html, "utm_campaign=weekly_07_dec_2026") {
		t.Errorf("rendered HTML does not contain 'utm_campaign=weekly_07_dec_2026'")
	}
	// The report settings link uses '?tab=notifications&{{$utm}}' which appends UTM
	// after an existing query parameter. Verify the UTM params are correctly separated
	// from the static 'tab=notifications' param (literal '&' is preserved by html/template).
	if !strings.Contains(html, "tab=notifications&utm_medium=email") {
		t.Errorf("rendered HTML does not contain properly separated settings link UTM parameters")
	}
}
