package portal

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/config"
	db_tests "github.com/PrivateCaptcha/PrivateCaptcha/pkg/db/tests"
	emailpkg "github.com/PrivateCaptcha/PrivateCaptcha/pkg/email"
)

type captureSender struct {
	message  *emailpkg.Message
	deadline time.Time
}

func (s *captureSender) SendEmail(ctx context.Context, message *emailpkg.Message) error {
	s.message = message
	s.deadline, _ = ctx.Deadline()
	return nil
}

type deadlineResponseWriter struct {
	http.ResponseWriter
	deadline time.Time
}

func (w *deadlineResponseWriter) SetWriteDeadline(deadline time.Time) error {
	w.deadline = deadline
	return nil
}

func TestPublicEmailDeadlines(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	user, _, err := db_tests.CreateNewAccountForTest(t.Context(), store, t.Name(), testPlan)
	if err != nil {
		t.Fatal(err)
	}
	sender := &captureSender{}
	previous := server.Mailer
	server.Mailer = NewPortalMailer("https://cdn.example", "https://portal.example", sender, cfg, nil)
	t.Cleanup(func() { server.Mailer = previous })

	routes := http.NewServeMux()
	server.Setup(portalDomain(), common.NoopMiddleware).Register(routes)
	srv := http.NewServeMux()
	srv.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		sender.deadline = time.Time{}
		recorder := &deadlineResponseWriter{ResponseWriter: w}
		start := time.Now()
		routes.ServeHTTP(recorder, r)
		end := time.Now()
		if sender.deadline.IsZero() {
			t.Errorf("%s: no request deadline reached the mailer", r.URL.Path)
		} else if sender.deadline.Before(start.Add(12*time.Second)) || sender.deadline.After(end.Add(12*time.Second)) {
			t.Errorf("%s: expected a 12s request deadline at the mailer, got %v", r.URL.Path, sender.deadline.Sub(start))
		}
		if recorder.deadline.IsZero() {
			t.Errorf("%s: no write deadline set", r.URL.Path)
		} else if recorder.deadline.Before(start.Add(15*time.Second)) || recorder.deadline.After(end.Add(15*time.Second)) {
			t.Errorf("%s: expected a 15s write deadline, got %v", r.URL.Path, recorder.deadline.Sub(start))
		}
	})

	resp := loginSuite(srv, user.Email, server.XSRF.Token(""))
	resp.Body.Close()
	cookies := resp.Cookies()
	idx := slices.IndexFunc(cookies, func(c *http.Cookie) bool { return c.Name == server.Sessions.CookieName })
	if idx < 0 {
		t.Fatal("login did not issue a session cookie")
	}
	resp = resend2faSuite(srv, user.Email, server.XSRF.Token(user.Email), cookies[idx])
	resp.Body.Close()
	resp = registerSuite(srv, "New User", t.Name()+"signup@privatecaptcha.com", server.XSRF.Token(""))
	resp.Body.Close()
}

type mailConfig struct{}

func (mailConfig) Get(key common.ConfigKey) common.ConfigItem {
	return config.NewStaticValue(key, "")
}

func (mailConfig) Update(context.Context) {}

func TestTwoFactorEmailValidatesLocation(t *testing.T) {
	tests := []struct {
		name          string
		location      string
		wantHTML      string
		wantText      string
		forbiddenText string
	}{
		{name: "uppercase country code", location: "US", wantHTML: ">US</td>", wantText: "Location: US"},
		{name: "lowercase country code", location: "de", wantHTML: ">DE</td>", wantText: "Location: DE"},
		{name: "arbitrary text", location: "approve at attacker.example", forbiddenText: "attacker.example"},
		{name: "oversized value", location: strings.Repeat("A", 8192), forbiddenText: strings.Repeat("A", 100)},
		{name: "non-letter code", location: "1A", forbiddenText: "Location:"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := &captureSender{}
			mailer := NewPortalMailer("https://cdn.example", "https://portal.example", sender, mailConfig{}, nil)

			if err := mailer.SendTwoFactor(t.Context(), "user@example.com", "0A1B2Z", "", tt.location, false); err != nil {
				t.Fatal(err)
			}

			if (tt.wantHTML != "") && !strings.Contains(sender.message.HTMLBody, tt.wantHTML) {
				t.Errorf("HTML email body does not contain %q", tt.wantHTML)
			}
			if (tt.wantText != "") && !strings.Contains(sender.message.TextBody, tt.wantText) {
				t.Errorf("text email body does not contain %q", tt.wantText)
			}

			for _, body := range []string{sender.message.HTMLBody, sender.message.TextBody} {
				if (tt.forbiddenText != "") && strings.Contains(body, tt.forbiddenText) {
					t.Errorf("email body contains rejected location %q", tt.forbiddenText)
				}
			}
			for _, content := range []string{sender.message.Subject, sender.message.HTMLBody, sender.message.TextBody} {
				if !strings.Contains(content, "0A1B2Z") {
					t.Error("email did not preserve the alphanumeric verification code")
				}
			}
		})
	}
}

func TestVerifyEmailBracketedNonIP(t *testing.T) {
	v := &PortalEmailVerifier{}
	for _, e := range []string{
		"user@[some.host.com]", "user@[1.2.3]", "user@[a.b]",
		"user@[1.2.3.4.5]", "user@[IPv6:not.a.ip]",
	} {
		if err := v.VerifyEmail(context.Background(), e); err == nil {
			t.Errorf("VerifyEmail(%q) = nil, want error", e)
		}
	}
	for _, e := range []string{"user@example.com"} {
		if err := v.VerifyEmail(context.Background(), e); err != nil {
			t.Errorf("VerifyEmail(%q) = %v, want nil", e, err)
		}
	}
}

type lockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedLogBuffer) snapshot() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestTwoFactorFailureDoesNotLogCode(t *testing.T) {
	var logs lockedLogBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	const code = "0A1B2Z"
	mailer := NewPortalMailer("https://cdn.example", "https://portal.example", &failingSender{}, mailConfig{}, nil)
	if err := mailer.SendTwoFactor(t.Context(), "user@example.com", code, "", "", false); !errors.Is(err, errFromFailingSender) {
		t.Fatalf("expected sender error, got %v", err)
	}
	captured := logs.snapshot()
	if !strings.Contains(captured, errFromFailingSender.Error()) {
		t.Error("missing delivery error in logs")
	}
	if strings.Contains(captured, code) {
		t.Error("delivery failure exposed the verification code in logs")
	}
}

func TestTwoFactorAdminCaseMismatchReturnsError(t *testing.T) {
	cfg := config.NewBaseConfig(mailConfig{})
	cfg.Add(config.NewStaticValue(common.AdminEmailKey, "Admin@example.com"))

	mailer := NewPortalMailer("https://cdn.example", "https://portal.example", &failingSender{}, cfg, nil)

	if err := mailer.SendTwoFactor(t.Context(), "admin@example.com", "0A1B2Z", "", "", false); err != nil {
		t.Fatalf("SendTwoFactor returned %v; expected nil (admin email should match case-insensitively, swallowing the send failure)", err)
	}
}

func TestTwoFactorSpammerCaseMismatchReturnsError(t *testing.T) {
	cfg := config.NewBaseConfig(mailConfig{})
	cfg.Add(config.NewStaticValue(common.AdminEmailKey, "admin@example.com"))

	mailer := NewPortalMailer("https://cdn.example", "https://portal.example", &failingSender{}, cfg, nil)

	if err := mailer.SendTwoFactor(t.Context(), "Spammer@privatecaptcha.local", "0A1B2Z", "", "", false); err != nil {
		t.Fatalf("SendTwoFactor returned %v; expected nil (spammer email should match case-insensitively, swallowing the send failure)", err)
	}
}
