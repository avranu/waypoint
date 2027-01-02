package email

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/email/emailtest"
	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/kernel/kerneltest"
)

func TestEmailSettings(t *testing.T) {
	e := kerneltest.New(t)
	svc := New(NewMailer(e.K))
	admin := e.User("robin", true)
	es, err := svc.GetEmailSettings(e.Ctx, admin)
	if err != nil || es.Configured || es.Port != 587 || es.Security != StartTLS {
		t.Fatalf("default: %+v %v", es, err)
	}
	if _, err := svc.GetEmailSettings(e.Ctx, e.User("sam", false)); err == nil {
		t.Error("a non-admin read the settings")
	}
	if _, err := svc.SetEmailSettings(e.Ctx, &kernel.Actor{User: admin.User, Agent: "anthropic/claude-code"}, SettingsInput{Host: "smtp.example.com", From: "a@example.com"}); err == nil {
		t.Error("an agent set up email")
	}
	if _, err := svc.SetEmailSettings(e.Ctx, &kernel.Actor{User: admin.User, AgentEnv: "claude"}, SettingsInput{Host: "smtp.example.com", From: "a@example.com"}); err == nil {
		t.Error("a person token inside an agent shell set up email")
	}
	for _, bad := range []SettingsInput{
		{Host: "smtp.example.com:587", From: "a@example.com"},
		{Host: "smtp.example.com", From: "not an address"},
		{Host: "smtp.example.com"},
		{Host: "smtp.example.com", From: "a@example.com", Security: "ssl"},
		{Host: "smtp.example.com", From: "a@example.com", Port: 70000},
		{Host: "smtp.example.com", From: "a@example.com", Password: "x\r\nRCPT TO:<b@example.com>"},
	} {
		if _, err := svc.SetEmailSettings(e.Ctx, admin, bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	es, err = svc.SetEmailSettings(e.Ctx, admin, SettingsInput{Host: "smtp.example.com", Security: "tls", Username: "wp", Password: "s3cret", From: "Waypoint <wp@example.com>"})
	if err != nil || !es.Configured || es.Port != 465 || !es.HasPassword || es.Password != "" || es.From != "Waypoint <wp@example.com>" {
		t.Fatalf("set: %+v %v", es, err)
	}
	if es, _ = svc.SetEmailSettings(e.Ctx, admin, SettingsInput{Host: "smtp.example.com", Port: 2525, Username: "wp", From: "wp@example.com"}); !es.HasPassword || es.Port != 2525 {
		t.Errorf("kept password: %+v", es)
	}
	if es, _ = svc.SetEmailSettings(e.Ctx, admin, SettingsInput{Host: "smtp.example.com", From: "wp@example.com", ClearPassword: true}); es.HasPassword {
		t.Errorf("cleared password: %+v", es)
	}
	if !svc.m.Configured(e.Ctx) {
		t.Error("not configured")
	}
	var audited int
	if err := e.K.DB.R.QueryRow(`SELECT COUNT(*) FROM audit_log WHERE action = 'settings.email' AND user_id = ?`, admin.User.ID).Scan(&audited); err != nil || audited != 3 {
		t.Errorf("audit rows after three sets = %d, %v", audited, err)
	}
	if es, _ = svc.SetEmailSettings(e.Ctx, admin, SettingsInput{}); es.Configured || svc.m.Configured(e.Ctx) {
		t.Errorf("turned off: %+v", es)
	}
}

func TestSendTestEmail(t *testing.T) {
	e := kerneltest.New(t)
	svc := New(NewMailer(e.K))
	admin := e.User("robin", true)
	if err := svc.SendTestEmail(e.Ctx, admin, ""); err == nil {
		t.Error("a test without settings")
	}
	srv := emailtest.NewSMTP(t)
	if _, err := svc.SetEmailSettings(e.Ctx, admin, SettingsInput{Host: "127.0.0.1", Port: srv.Port(), Security: None, From: "wp@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.SendTestEmail(e.Ctx, admin, ""); err != nil {
		t.Fatal(err)
	}
	if got := srv.Received(); len(got) != 1 || got[0].To[0] != "robin@example.com" {
		t.Errorf("test email: %+v", got)
	}
	if err := svc.SendTestEmail(e.Ctx, e.User("sam", false), ""); err == nil {
		t.Error("a non-admin sent a test")
	}
}

func TestEmailMessageHeaders(t *testing.T) {
	m, err := emailMessage("wp@example.com", "a@example.com", "Line\r\nBcc: x@example.com", "hi", "https://wp.test/issue/A-1", time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	s := string(m)
	if strings.Contains(s, "\r\nBcc:") || !strings.Contains(s, "Subject: Line Bcc: x@example.com\r\n") || !strings.Contains(s, "https://wp.test/issue/A-1") {
		t.Errorf("message:\n%s", s)
	}
	if _, err := emailMessage("wp@example.com", "a@example.com\r\nBcc: x@example.com", "s", "b", "", time.Now()); err == nil {
		t.Error("a recipient with a line break")
	}
}

func TestSendTestEmailToAGivenRecipientAndAsAnAdminAgent(t *testing.T) {
	e := kerneltest.New(t)
	svc := New(NewMailer(e.K))
	admin := e.User("robin", true)
	srv := emailtest.NewSMTP(t)
	if _, err := svc.SetEmailSettings(e.Ctx, admin, SettingsInput{Host: "127.0.0.1", Port: srv.Port(), Security: None, From: "wp@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := svc.SendTestEmail(e.Ctx, admin, " other@example.com "); err != nil {
		t.Fatal(err)
	}
	if got := srv.Received(); len(got) != 1 || got[0].To[0] != "other@example.com" {
		t.Errorf("explicit recipient: %+v", got)
	}
	// Only changing settings needs a person: an admin's agent may send a test.
	agent := &kernel.Actor{User: admin.User, Agent: "anthropic/claude-code"}
	if err := svc.SendTestEmail(e.Ctx, agent, ""); err != nil {
		t.Errorf("an admin agent's test: %v", err)
	}
	if got := srv.Received(); len(got) != 2 || got[1].To[0] != "robin@example.com" {
		t.Errorf("agent's test email: %+v", got)
	}
}

func TestConfiguredIsFalseWhenTheReadFails(t *testing.T) {
	e := kerneltest.New(t)
	m := NewMailer(e.K)
	if err := e.K.DB.Close(); err != nil {
		t.Fatal(err)
	}
	if m.Configured(e.Ctx) {
		t.Error("configured with the database closed")
	}
}

func TestParseRecipients(t *testing.T) {
	if got, err := ParseRecipients("   "); err != nil || got != nil {
		t.Errorf("empty: %v, %v; want nil, nil", got, err)
	}
	got, err := ParseRecipients("Alice <alice@example.com>, bob@example.com, \"Carol, Jr.\" <carol@example.com>")
	if err != nil {
		t.Fatalf("valid list: %v", err)
	}
	want := []string{"alice@example.com", "bob@example.com", "carol@example.com"}
	if !slices.Equal(got, want) {
		t.Errorf("ParseRecipients = %v, want %v", got, want)
	}
	for _, bad := range []string{"not-an-address", "a@example.com, bad", "<>"} {
		if _, err := ParseRecipients(bad); !kernel.IsInvalid(err) {
			t.Errorf("ParseRecipients(%q) = %v, want invalid", bad, err)
		}
	}
}

// selfSignedCert generates an ephemeral self-signed TLS cert for 127.0.0.1.
func selfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// customSMTP starts a minimal fake SMTP server whose command replies can be
// customized per test case.
func customSMTP(t *testing.T, handler func(conn net.Conn)) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				handler(conn)
			}(c)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestMailerSendTLSErrorAndProtocolPaths(t *testing.T) {
	e := kerneltest.New(t)
	m := NewMailer(e.K)

	t.Run("invalid sender and recipient", func(t *testing.T) {
		if err := m.Send(e.Ctx, &Settings{Host: "127.0.0.1", Port: 25, Security: None, From: "not an address"}, "to@example.com", "s", "b", ""); !kernel.IsInvalid(err) {
			t.Errorf("invalid From: %v, want invalid", err)
		}
		if err := m.Send(e.Ctx, &Settings{Host: "127.0.0.1", Port: 25, Security: None, From: "wp@example.com"}, "bad\r\n@example.com", "s", "b", ""); !kernel.IsInvalid(err) {
			t.Errorf("header injection To: %v, want invalid", err)
		}
		srv := emailtest.NewSMTP(t)
		if err := m.Send(e.Ctx, &Settings{Host: "127.0.0.1", Port: srv.Port(), Security: None, From: "wp@example.com"}, "not an address", "s", "b", ""); !kernel.IsInvalid(err) {
			t.Errorf("invalid To: %v, want invalid", err)
		}
	})

	t.Run("dial failure and canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(e.Ctx)
		cancel()
		err := m.Send(ctx, &Settings{Host: "127.0.0.1", Port: 1, Security: None, From: "wp@example.com"}, "to@example.com", "s", "b", "")
		if err == nil || !strings.Contains(err.Error(), "smtp:") {
			t.Errorf("canceled dial: %v, want smtp error", err)
		}
	})

	t.Run("implicit TLS verifies certificate and rejects plain server", func(t *testing.T) {
		cert := selfSignedCert(t)
		ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(conn net.Conn) {
					defer func() { _ = conn.Close() }()
					_, _ = conn.Write([]byte("220 tls-fake\r\n"))
				}(c)
			}
		}()
		tlsPort := ln.Addr().(*net.TCPAddr).Port
		err = m.Send(e.Ctx, &Settings{Host: "127.0.0.1", Port: tlsPort, Security: TLS, From: "wp@example.com"}, "to@example.com", "s", "b", "")
		if err == nil || !strings.Contains(err.Error(), "smtp:") {
			t.Errorf("self-signed implicit TLS: %v, want smtp TLS verification error", err)
		}

		// Plain TCP server with Security: TLS must fail TLS handshake.
		plainSrv := emailtest.NewSMTP(t)
		err = m.Send(e.Ctx, &Settings{Host: "127.0.0.1", Port: plainSrv.Port(), Security: TLS, From: "wp@example.com"}, "to@example.com", "s", "b", "")
		if err == nil || !strings.Contains(err.Error(), "smtp:") {
			t.Errorf("plain server with TLS: %v, want smtp error", err)
		}
	})

	t.Run("starttls unsupported and untrusted cert", func(t *testing.T) {
		// emailtest.NewSMTP does not advertise STARTTLS.
		plainSrv := emailtest.NewSMTP(t)
		err := m.Send(e.Ctx, &Settings{Host: "127.0.0.1", Port: plainSrv.Port(), Security: StartTLS, From: "wp@example.com"}, "to@example.com", "s", "b", "")
		if err == nil || !strings.Contains(err.Error(), "smtp starttls:") {
			t.Errorf("unsupported starttls: %v, want smtp starttls error", err)
		}

		// Server advertises STARTTLS and completes handshake with an untrusted self-signed cert.
		cert := selfSignedCert(t)
		port := customSMTP(t, func(conn net.Conn) {
			r := bufio.NewReader(conn)
			_, _ = conn.Write([]byte("220 fake\r\n"))
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				cmd := strings.ToUpper(strings.TrimSpace(line))
				switch {
				case strings.HasPrefix(cmd, "EHLO"):
					_, _ = conn.Write([]byte("250-fake\r\n250 STARTTLS\r\n"))
				case cmd == "STARTTLS":
					_, _ = conn.Write([]byte("220 ready\r\n"))
					tc := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
					_ = tc.Handshake()
					return
				default:
					_, _ = conn.Write([]byte("250 ok\r\n"))
				}
			}
		})
		err = m.Send(e.Ctx, &Settings{Host: "127.0.0.1", Port: port, Security: StartTLS, From: "wp@example.com"}, "to@example.com", "s", "b", "")
		if err == nil || !strings.Contains(err.Error(), "smtp starttls:") {
			t.Errorf("untrusted starttls cert: %v, want smtp starttls error", err)
		}
	})

	t.Run("auth, rcpt, and data errors", func(t *testing.T) {
		// Auth refused (note: smtp.PlainAuth requires TLS or localhost; 127.0.0.1 is localhost).
		authPort := customSMTP(t, func(conn net.Conn) {
			r := bufio.NewReader(conn)
			_, _ = conn.Write([]byte("220 fake\r\n"))
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				cmd := strings.ToUpper(strings.TrimSpace(line))
				switch {
				case strings.HasPrefix(cmd, "EHLO"):
					_, _ = conn.Write([]byte("250-fake\r\n250 AUTH PLAIN\r\n"))
				case strings.HasPrefix(cmd, "AUTH"):
					_, _ = conn.Write([]byte("535 5.7.8 authentication failed\r\n"))
					return
				default:
					_, _ = conn.Write([]byte("250 ok\r\n"))
				}
			}
		})
		err := m.Send(e.Ctx, &Settings{Host: "127.0.0.1", Port: authPort, Security: None, Username: "wp", Password: "bad", From: "wp@example.com"}, "to@example.com", "s", "b", "")
		if err == nil || !strings.Contains(err.Error(), "smtp login:") {
			t.Errorf("auth failure: %v, want smtp login error", err)
		}

		// RCPT refused.
		rcptPort := customSMTP(t, func(conn net.Conn) {
			r := bufio.NewReader(conn)
			_, _ = conn.Write([]byte("220 fake\r\n"))
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				cmd := strings.ToUpper(strings.TrimSpace(line))
				switch {
				case strings.HasPrefix(cmd, "EHLO"):
					_, _ = conn.Write([]byte("250 fake\r\n"))
				case strings.HasPrefix(cmd, "RCPT TO:"):
					_, _ = conn.Write([]byte("550 5.1.1 user unknown\r\n"))
					return
				default:
					_, _ = conn.Write([]byte("250 ok\r\n"))
				}
			}
		})
		err = m.Send(e.Ctx, &Settings{Host: "127.0.0.1", Port: rcptPort, Security: None, From: "wp@example.com"}, "ghost@example.com", "s", "b", "")
		if err == nil || !strings.Contains(err.Error(), "refused") {
			t.Errorf("rcpt refusal: %v, want refused error", err)
		}

		// DATA refused.
		dataPort := customSMTP(t, func(conn net.Conn) {
			r := bufio.NewReader(conn)
			_, _ = conn.Write([]byte("220 fake\r\n"))
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				cmd := strings.ToUpper(strings.TrimSpace(line))
				switch {
				case strings.HasPrefix(cmd, "EHLO"):
					_, _ = conn.Write([]byte("250 fake\r\n"))
				case cmd == "DATA":
					_, _ = conn.Write([]byte("554 5.5.0 transaction failed\r\n"))
					return
				default:
					_, _ = conn.Write([]byte("250 ok\r\n"))
				}
			}
		})
		err = m.Send(e.Ctx, &Settings{Host: "127.0.0.1", Port: dataPort, Security: None, From: "wp@example.com"}, "to@example.com", "s", "b", "")
		if err == nil || !strings.Contains(err.Error(), "smtp:") {
			t.Errorf("data refusal: %v, want smtp error", err)
		}
	})
}
