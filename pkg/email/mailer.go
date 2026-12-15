package email

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net/mail"
	"net/url"
	"strconv"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/go-gomail/gomail"
)

type Message struct {
	HTMLBody  string
	TextBody  string
	Subject   string
	EmailTo   string
	NameTo    string
	EmailFrom string
	NameFrom  string
	ReplyTo   string
}

var (
	ErrInvalidMessage = errors.New("mail message is not valid")
	ErrNoEmailBody    = errors.New("no email body was generated")
	ErrUnconfigured   = errors.New("not configured")
)

func (m *Message) Valid() bool {
	return m != nil && m.EmailTo != "" && m.hasBody()
}

func (m *Message) hasBody() bool {
	return m.HTMLBody != "" || m.TextBody != ""
}

func (sm *simpleMailer) smtpConfig() (*smtpConfig, error) {
	endpoint := sm.endpoint.Value()
	username := sm.username.Value()
	password := sm.password.Value()
	if endpoint == "" || username == "" || password == "" {
		return nil, ErrUnconfigured
	}

	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, err
	}
	host := u.Hostname()
	if host == "" || (u.Scheme != "smtp" && u.Scheme != "smtps") {
		return nil, ErrUnconfigured
	}

	port := 25
	if explicitPort := u.Port(); explicitPort != "" {
		port, err = strconv.Atoi(explicitPort)
		if err != nil {
			return nil, err
		}
	} else if u.Scheme == "smtps" {
		port = 465
	}

	return &smtpConfig{
		host:        host,
		port:        port,
		username:    username,
		password:    password,
		implicitTLS: u.Scheme == "smtps" || port == 465,
		tlsConfig: &tls.Config{
			ServerName: host,
			RootCAs:    sm.rootCAs,
		},
		timeout: sm.timeout,
	}, nil
}

func NewMailSender(cfg common.ConfigStore) *simpleMailer {
	return NewMailSenderEx(
		cfg.Get(common.SmtpEndpointKey),
		cfg.Get(common.SmtpUsernameKey),
		cfg.Get(common.SmtpPasswordKey),
		cfg.Get(common.EmailFromKey),
	)
}

func NewMailSenderEx(endpoint, username, password, emailFrom common.ConfigItem) *simpleMailer {
	return &simpleMailer{
		endpoint:  endpoint,
		username:  username,
		password:  password,
		emailFrom: emailFrom,
		timeout:   smtpTimeout,
	}
}

type Sender interface {
	SendEmail(ctx context.Context, msg *Message) error
}

type simpleMailer struct {
	endpoint  common.ConfigItem
	username  common.ConfigItem
	password  common.ConfigItem
	emailFrom common.ConfigItem
	rootCAs   *x509.CertPool
	timeout   time.Duration
}

var _ Sender = (*simpleMailer)(nil)

func (sm *simpleMailer) SendEmail(ctx context.Context, msg *Message) error {
	if !msg.Valid() {
		return ErrInvalidMessage
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	cfg, err := sm.smtpConfig()
	if err != nil {
		return err
	}

	m := gomail.NewMessage()

	emailFrom := msg.EmailFrom
	if len(emailFrom) == 0 {
		emailFrom = sm.emailFrom.Value()
	}
	if len(emailFrom) == 0 {
		return ErrUnconfigured
	}
	m.SetAddressHeader("From", emailFrom, msg.NameFrom)
	m.SetAddressHeader("To", msg.EmailTo, msg.NameTo)
	// Derive the SMTP envelope from the same formatted addresses as gomail.
	from, err := mail.ParseAddress(m.GetHeader("From")[0])
	if err != nil {
		return err
	}
	to, err := mail.ParseAddress(m.GetHeader("To")[0])
	if err != nil {
		return err
	}

	if !msg.hasBody() {
		return ErrNoEmailBody
	}
	m.SetHeader("Subject", msg.Subject)
	if msg.ReplyTo != "" {
		m.SetHeader("Reply-To", msg.ReplyTo)
	}
	if msg.TextBody != "" {
		m.SetBody("text/plain", msg.TextBody)
	}
	if msg.HTMLBody != "" {
		m.AddAlternative("text/html", msg.HTMLBody)
	}

	if err := cfg.send(ctx, from.Address, to.Address, m); err != nil {
		slog.ErrorContext(ctx, "Failed to send an email", "email", msg.EmailTo, "host", cfg.host, "port", cfg.port,
			common.ErrAttr(err))
		return err
	}

	return nil
}
