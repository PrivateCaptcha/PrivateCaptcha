package maintenance

import (
	"encoding/json"
	"html"
	"math"
	"regexp"
	"strings"
	"testing"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/email"
)

func TestUsageReportChangeDisplay(t *testing.T) {
	job := &UserEmailNotificationsJob{}
	reportTemplate := email.UsageReportTemplate
	tpl, err := job.retrieveTemplate(t.Context(), indexTemplates(t.Context(), []*common.EmailTemplate{reportTemplate}), reportTemplate.Hash())
	if err != nil {
		t.Fatal(err)
	}

	htmlChange := regexp.MustCompile(`color:(#[0-9a-f]{6})[^">]*"><span [^>]+>([+-]?[0-9]+\.[0-9]%)</span></td>`)
	textChange := regexp.MustCompile(`([+-]?[0-9]+\.[0-9]%)\)`)
	for _, tc := range []struct {
		name       string
		change     float64
		want       string
		color      string
		errorColor string
	}{
		{
			name:       "tiny decrease",
			change:     -0.04,
			want:       "0.0%",
			color:      "#888888",
			errorColor: "#888888",
		},
		{
			name:       "tiny increase",
			change:     0.04,
			want:       "0.0%",
			color:      "#888888",
			errorColor: "#888888",
		},
		{
			name:       "zero",
			change:     0,
			want:       "0.0%",
			color:      "#888888",
			errorColor: "#888888",
		},
		{
			name:       "negative zero",
			change:     math.Copysign(0, -1),
			want:       "0.0%",
			color:      "#888888",
			errorColor: "#888888",
		},
		{
			name:       "visible decrease",
			change:     -0.05,
			want:       "-0.1%",
			color:      "#c33030",
			errorColor: "#437540",
		},
		{
			name:       "visible increase",
			change:     0.05,
			want:       "+0.1%",
			color:      "#437540",
			errorColor: "#c33030",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Use the JSON-decoded payload shape that the email job renders.
			payload, err := json.Marshal(email.UsageReportContext{
				Period:                 "weekly",
				RequestsChange:         tc.change,
				VerifiesChange:         tc.change,
				VerificationRateChange: tc.change,
				TotalFormSubmissions:   1,
				FormSubmissionsChange:  tc.change,
				FormErrorsChange:       tc.change,
				FormErrorRateChange:    tc.change,
				TopProperties:          []*email.PropertyStat{{Change: tc.change}},
				TopForms:               []*email.FormStat{{Change: tc.change}},
			})
			if err != nil {
				t.Fatal(err)
			}
			var data map[string]any
			if err := json.Unmarshal(payload, &data); err != nil {
				t.Fatal(err)
			}
			data["PortalURL"] = "https://portal.example"
			data["CDNURL"] = "https://cdn.example"
			data["CurrentYear"] = 2026

			var htmlBody, textBody strings.Builder
			if err := tpl.htmlTemplate.Execute(&htmlBody, data); err != nil {
				t.Fatal(err)
			}
			if err := tpl.textTemplate.Execute(&textBody, data); err != nil {
				t.Fatal(err)
			}

			wantColors := []string{tc.color, tc.color, tc.color, tc.color, tc.errorColor, tc.errorColor, tc.color, tc.color}
			if matches := htmlChange.FindAllStringSubmatch(html.UnescapeString(htmlBody.String()), -1); len(matches) != len(wantColors) {
				t.Errorf("HTML report has %d colored changes, want %d", len(matches), len(wantColors))
			} else {
				for i, m := range matches {
					if m[1] != wantColors[i] || m[2] != tc.want {
						t.Errorf("HTML change %d = %s in %s, want %s in %s", i+1, m[2], m[1], tc.want, wantColors[i])
					}
				}
			}
			if matches := textChange.FindAllStringSubmatch(textBody.String(), -1); len(matches) != len(wantColors) {
				t.Errorf("text report has %d changes, want %d", len(matches), len(wantColors))
			} else {
				for i, m := range matches {
					if m[1] != tc.want {
						t.Errorf("text change %d = %s, want %s", i+1, m[1], tc.want)
					}
				}
			}
		})
	}
}
