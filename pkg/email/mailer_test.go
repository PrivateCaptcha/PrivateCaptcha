package email

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/common"
	"github.com/PrivateCaptcha/PrivateCaptcha/pkg/config"
)

func testMailSender(endpoint string) *simpleMailer {
	return NewMailSenderEx(
		config.NewStaticValue(common.SmtpEndpointKey, endpoint),
		config.NewStaticValue(common.SmtpUsernameKey, "user"),
		config.NewStaticValue(common.SmtpPasswordKey, "pass"),
		config.NewStaticValue(common.EmailFromKey, "from@example.com"),
	)
}

func testMessage() *Message {
	return &Message{
		EmailTo:  "to@example.com",
		NameTo:   "Recipient",
		Subject:  "Test",
		TextBody: "Hello",
	}
}

func TestSendEmailAlreadyCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sender := testMailSender("smtp://127.0.0.1:25")
	if err := sender.SendEmail(ctx, testMessage()); !errors.Is(err, context.Canceled) {
		t.Fatalf("SendEmail returned %v, want context.Canceled", err)
	}
}

func startEmail(t *testing.T, ctx context.Context, scheme string, roots *x509.CertPool, timeout time.Duration) (func() net.Conn, <-chan error) {
	t.Helper()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{
		IP: net.IPv4(127, 0, 0, 1),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	deadline := time.Now().Add(3 * time.Second)
	if err := listener.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}

	sender := testMailSender(scheme + "://" + listener.Addr().String())
	sender.rootCAs = roots
	sender.timeout = timeout
	done := make(chan error, 1)
	go func() {
		done <- sender.SendEmail(ctx, testMessage())
	}()
	accept := func() net.Conn {
		t.Helper()
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		if err := conn.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		return conn
	}
	return accept, done
}

func TestSendEmailDeadlineDuringGreeting(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	accept, done := startEmail(t, ctx, "smtp", nil, smtpTimeout)
	peer := textproto.NewConn(accept())

	if _, err := peer.ReadLine(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected client to disconnect at deadline, got %v", err)
	}
	if err := <-done; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("SendEmail returned %v, want context.DeadlineExceeded", err)
	}
}

func TestSendEmailSocketTimeout(t *testing.T) {
	for _, name := range []string{"NoDeadline", "LongDeadline"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			if name == "LongDeadline" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, time.Minute)
				defer cancel()
			}
			accept, done := startEmail(t, ctx, "smtp", nil, 250*time.Millisecond)
			peer := textproto.NewConn(accept())
			if _, err := peer.ReadLine(); !errors.Is(err, io.EOF) {
				t.Fatalf("expected disconnect on SMTP timeout, got %v", err)
			}
			var timeout net.Error
			if err := <-done; !errors.As(err, &timeout) || !timeout.Timeout() || ctx.Err() != nil {
				t.Fatalf("wanted independent socket timeout, got %v with context error %v", err, ctx.Err())
			}
		})
	}
}

func smtpExchange(t *testing.T, peer *textproto.Conn, reply, want string) {
	t.Helper()
	if err := peer.PrintfLine("%s", reply); err != nil {
		t.Fatal(err)
	}
	if got, err := peer.ReadLine(); err != nil || got != want {
		t.Fatalf("got %q, %v; want %q", got, err, want)
	}
}

func TestSendEmailRequiresSTARTTLS(t *testing.T) {
	accept, done := startEmail(t, t.Context(), "smtp", nil, smtpTimeout)
	peer := textproto.NewConn(accept())
	smtpExchange(t, peer, "220 localhost", "EHLO localhost")
	if err := peer.PrintfLine("250-localhost\r\n250 AUTH LOGIN"); err != nil {
		t.Fatal(err)
	}
	if line, err := peer.ReadLine(); !errors.Is(err, io.EOF) {
		t.Fatalf("expected disconnect before plaintext authentication, got %q, %v", line, err)
	}
	if err := <-done; !errors.Is(err, errSTARTTLSRequired) {
		t.Fatalf("expected missing STARTTLS error, got %v", err)
	}
}

func offerSTARTTLS(t *testing.T, conn net.Conn) {
	t.Helper()
	peer := textproto.NewConn(conn)
	smtpExchange(t, peer, "220 localhost", "EHLO localhost")
	smtpExchange(t, peer, "250-localhost\r\n250 STARTTLS", "STARTTLS")
	if err := peer.PrintfLine("220 Ready for TLS"); err != nil {
		t.Fatal(err)
	}
}

func TestSendEmailCancelDuringTLS(t *testing.T) {
	for _, scheme := range []string{"smtp", "smtps"} {
		t.Run(scheme, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			accept, done := startEmail(t, ctx, scheme, nil, smtpTimeout)
			conn := accept()
			if scheme == "smtp" {
				offerSTARTTLS(t, conn)
			}
			peer := textproto.NewConn(conn)
			if b, err := peer.R.ReadByte(); err != nil || b != 0x16 {
				t.Fatalf("expected TLS handshake, got %x, %v", b, err)
			}
			cancel()
			if _, err := io.Copy(io.Discard, peer.R); err != nil {
				t.Fatalf("expected client to disconnect during handshake, got %v", err)
			}
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("SendEmail returned %v, want context.Canceled", err)
			}
		})
	}
}

func testTLS(t *testing.T) (*tls.Config, *x509.CertPool) {
	t.Helper()
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	return &tls.Config{
		Certificates: server.TLS.Certificates,
	}, roots
}

func TestSendEmailRejectsUntrustedTLS(t *testing.T) {
	cfg, _ := testTLS(t)
	for _, scheme := range []string{"smtp", "smtps"} {
		t.Run(scheme, func(t *testing.T) {
			accept, done := startEmail(t, t.Context(), scheme, x509.NewCertPool(), smtpTimeout)
			conn := accept()
			if scheme == "smtp" {
				offerSTARTTLS(t, conn)
			}
			if err := tls.Server(conn, cfg).Handshake(); err == nil {
				t.Fatal("client accepted an untrusted certificate")
			}
			var certErr x509.UnknownAuthorityError
			if err := <-done; !errors.As(err, &certErr) {
				t.Fatalf("expected certificate verification failure, got %v", err)
			}
		})
	}
}

func startSecureEmail(t *testing.T, ctx context.Context, scheme string) (func() *textproto.Conn, <-chan error) {
	t.Helper()
	cfg, roots := testTLS(t)
	accept, done := startEmail(t, ctx, scheme, roots, smtpTimeout)
	return func() *textproto.Conn {
		t.Helper()
		conn := accept()
		if scheme == "smtp" {
			offerSTARTTLS(t, conn)
		}
		peer := textproto.NewConn(tls.Server(conn, cfg))
		if scheme == "smtps" {
			smtpExchange(t, peer, "220 localhost", "EHLO localhost")
		} else if line, err := peer.ReadLine(); err != nil || line != "EHLO localhost" {
			t.Fatalf("expected EHLO after STARTTLS, got %q, %v", line, err)
		}
		return peer
	}, done
}

func TestSendEmailRequiresAuth(t *testing.T) {
	for name, reply := range map[string]string{
		"Missing":     "250 localhost",
		"Unsupported": "250-localhost\r\n250 AUTH EXTERNAL",
	} {
		t.Run(name, func(t *testing.T) {
			accept, done := startSecureEmail(t, t.Context(), "smtps")
			peer := accept()
			if err := peer.PrintfLine("%s", reply); err != nil {
				t.Fatal(err)
			}
			if line, err := peer.ReadLine(); !errors.Is(err, io.EOF) {
				t.Fatalf("expected disconnect without supported AUTH, got %q, %v", line, err)
			}
			if err := <-done; !errors.Is(err, errAuthRequired) {
				t.Fatalf("expected missing AUTH error, got %v", err)
			}
		})
	}
}

func TestSendEmailAuthRejected(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	accept, done := startSecureEmail(t, ctx, "smtp")
	peer := accept()
	smtpExchange(t, peer, "250-localhost\r\n250 AUTH PLAIN", "AUTH PLAIN AHVzZXIAcGFzcw==")
	smtpExchange(t, peer, "535 Authentication failed", "*")
	// The client has received the rejection and is aborting AUTH.
	cancel()
	var status *textproto.Error
	if err := <-done; !errors.As(err, &status) || status.Code != 535 {
		t.Fatalf("expected SMTP 535, got %v", err)
	}
}

func TestSendEmailDelivery(t *testing.T) {
	for _, name := range []string{
		"Accepted", "ReconnectAtMail", "CRAM", "Rejected", "DisconnectAfterData",
		"CanceledBeforeAcceptance", "CanceledAfterAcceptance",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			scheme := "smtp"
			if name == "CRAM" {
				scheme = "smtps"
			}
			accept, done := startSecureEmail(t, ctx, scheme)
			peer := accept()
			switch name {
			case "ReconnectAtMail":
				smtpExchange(t, peer, "250-localhost\r\n250 AUTH PLAIN", "AUTH PLAIN AHVzZXIAcGFzcw==")
				smtpExchange(t, peer, "235 OK", "MAIL FROM:<from@example.com>")
				peer.Close()
				peer = accept()
				smtpExchange(t, peer, "250-localhost\r\n250 AUTH LOGIN", "AUTH LOGIN")
				smtpExchange(t, peer, "334 VXNlcm5hbWU6", "dXNlcg==")
				smtpExchange(t, peer, "334 UGFzc3dvcmQ6", "cGFzcw==")
			case "CRAM":
				smtpExchange(t, peer, "250-localhost\r\n250 AUTH CRAM-MD5 PLAIN", "AUTH CRAM-MD5")
				smtpExchange(t, peer, "334 Y2hhbGxlbmdl", "dXNlciAyNzBhZjljNzIzNGI3YzAzYjBkNTQ5MDM2MGQ4Y2FkOA==")
			default:
				smtpExchange(t, peer, "250-localhost\r\n250 AUTH PLAIN", "AUTH PLAIN AHVzZXIAcGFzcw==")
			}
			smtpExchange(t, peer, "235 OK", "MAIL FROM:<from@example.com>")
			smtpExchange(t, peer, "250 OK", "RCPT TO:<to@example.com>")
			smtpExchange(t, peer, "250 OK", "DATA")
			if err := peer.PrintfLine("354 Send message"); err != nil {
				t.Fatal(err)
			}
			body, err := peer.ReadDotBytes()
			if err != nil || !strings.Contains(string(body), "Hello") {
				t.Fatalf("unexpected message: %q, %v", body, err)
			}

			switch name {
			case "DisconnectAfterData":
				if err := peer.Close(); err != nil {
					t.Fatal(err)
				}
				if err := <-done; !errors.Is(err, io.EOF) {
					t.Fatalf("expected EOF without retry after DATA, got %v", err)
				}
				return
			case "Rejected":
				if err := peer.PrintfLine("550 Rejected"); err != nil {
					t.Fatal(err)
				}
				var status *textproto.Error
				if err := <-done; !errors.As(err, &status) || status.Code != 550 {
					t.Fatalf("expected SMTP 550, got %v", err)
				}
				return
			case "CanceledBeforeAcceptance":
				cancel()
				if _, err := peer.ReadLine(); !errors.Is(err, io.EOF) {
					t.Fatalf("expected client to disconnect on cancel, got %v", err)
				}
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("SendEmail returned %v, want context.Canceled", err)
				}
				return
			}
			smtpExchange(t, peer, "250 Accepted", "QUIT")
			if name == "CanceledAfterAcceptance" {
				cancel()
				if _, err := peer.ReadLine(); !errors.Is(err, io.EOF) {
					t.Fatalf("expected client to disconnect during QUIT, got %v", err)
				}
			} else if err := peer.PrintfLine("221 Bye"); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}
