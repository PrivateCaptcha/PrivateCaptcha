package email

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/smtp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
)

const smtpTimeout = 10 * time.Second

var (
	errSTARTTLSRequired = errors.New("SMTP server does not support STARTTLS")
	errAuthRequired     = errors.New("SMTP server does not offer a supported authentication mechanism")
	errInvalidLogin     = errors.New("invalid SMTP LOGIN challenge or server")
	errMailEOF          = fmt.Errorf("SMTP MAIL FROM: %w", io.EOF)
)

type smtpConfig struct {
	host        string
	port        int
	username    string
	password    string
	implicitTLS bool
	tlsConfig   *tls.Config
	timeout     time.Duration
}

func (cfg *smtpConfig) send(ctx context.Context, from, to string, msg io.WriterTo) error {
	deadline := time.Now().Add(cfg.timeout)
	err := cfg.sendOnce(ctx, deadline, from, to, msg)
	// Only retry before any message data could have been accepted, within the original time budget.
	if err == errMailEOF && ctx.Err() == nil {
		err = cfg.sendOnce(ctx, deadline, from, to, msg)
	}
	if errors.Is(err, net.ErrClosed) && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (cfg *smtpConfig) sendOnce(ctx context.Context, deadline time.Time, from, to string, msg io.WriterTo) error {
	dialer := net.Dialer{
		Deadline: deadline,
	}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(cfg.host, strconv.Itoa(cfg.port)))
	if err != nil {
		return err
	}
	defer conn.Close()

	// DialContext stops watching ctx once connected. Close the raw socket to interrupt TLS and SMTP I/O.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err := conn.SetDeadline(deadline); err != nil {
		return err
	}

	client, err := cfg.authenticate(conn)
	if err != nil {
		return err
	}
	if err := submitMessage(client, from, to, msg); err != nil {
		return err
	}

	// The server accepted DATA. Reporting a QUIT failure as a send failure could trigger duplicate delivery.
	if err := client.Quit(); err != nil {
		slog.DebugContext(ctx, "Failed to quit SMTP session", common.ErrAttr(err))
	}
	return nil
}

func submitMessage(client *smtp.Client, from, to string, msg io.WriterTo) error {
	if err := client.Mail(from); err != nil {
		if err == io.EOF {
			return errMailEOF
		}
		return err
	}
	if err := client.Rcpt(to); err != nil {
		return err
	}
	w, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := msg.WriteTo(w); err != nil {
		return err
	}
	return w.Close()
}

func (cfg *smtpConfig) authenticate(conn net.Conn) (*smtp.Client, error) {
	if cfg.implicitTLS {
		conn = tls.Client(conn, cfg.tlsConfig)
	}
	client, err := smtp.NewClient(conn, cfg.host)
	if err != nil {
		return nil, err
	}
	if err := client.Hello("localhost"); err != nil {
		return nil, err
	}
	if !cfg.implicitTLS {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return nil, errSTARTTLSRequired
		}
		if err := client.StartTLS(cfg.tlsConfig); err != nil {
			return nil, err
		}
	}

	_, mechanisms := client.Extension("AUTH")
	methods := strings.Fields(strings.ToUpper(mechanisms))
	var auth smtp.Auth
	switch {
	case slices.Contains(methods, "CRAM-MD5"):
		auth = smtp.CRAMMD5Auth(cfg.username, cfg.password)
	case slices.Contains(methods, "PLAIN"):
		auth = smtp.PlainAuth("", cfg.username, cfg.password, cfg.host)
	case slices.Contains(methods, "LOGIN"):
		auth = loginAuth{cfg: cfg}
	default:
		return nil, errAuthRequired
	}
	if err := client.Auth(auth); err != nil {
		return nil, err
	}
	return client, nil
}

// net/smtp does not provide gomail's LOGIN fallback.
type loginAuth struct {
	cfg *smtpConfig
}

func (a loginAuth) Start(server *smtp.ServerInfo) (string, []byte, error) {
	if !server.TLS || server.Name != a.cfg.host {
		return "", nil, errInvalidLogin
	}
	return "LOGIN", nil, nil
}

func (a loginAuth) Next(challenge []byte, more bool) ([]byte, error) {
	if !more {
		return nil, nil
	}
	switch string(challenge) {
	case "Username:":
		return []byte(a.cfg.username), nil
	case "Password:":
		return []byte(a.cfg.password), nil
	default:
		return nil, errInvalidLogin
	}
}
