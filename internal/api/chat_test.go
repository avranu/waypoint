package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/db"
)

func TestParseChatURL(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"https://chat.waypoint.example.com", "https://chat.waypoint.example.com"},
		{"https://chat.waypoint.example.com/", "https://chat.waypoint.example.com"},
		{"https://CHAT.Waypoint.Example.Com:443/", "https://chat.waypoint.example.com"},
		{"https://chat.waypoint.example.com:8443", "https://chat.waypoint.example.com:8443"},
		{"https://10.0.0.5:3773", "https://10.0.0.5:3773"},
		{"http://localhost:3773", "http://localhost:3773"},
		{"http://LOCALHOST:80/", "http://localhost"},
		{"http://127.0.0.1:3773", "http://127.0.0.1:3773"},
		{"  https://chat.waypoint.example.com  ", "https://chat.waypoint.example.com"},
	}
	for _, tc := range valid {
		got, err := ParseChatURL(tc.in)
		if err != nil {
			t.Errorf("ParseChatURL(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("ParseChatURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"javascript:alert(1)",
		"data:text/html,<h1>hi</h1>",
		"ftp://chat.example.com",
		"//chat.example.com",
		"chat.example.com",
		"https:chat.example.com",
		"http://chat.waypoint.example.com",
		"http://localhost.evil.com:3773",
		"http://127.0.0.2:3773",
		"http://0.0.0.0:3773",
		"http://[::1]:3773",
		"https://[2001:db8::1]:8443",
		"http://[::ffff:127.0.0.1]:3773",
		"https://user:pass@chat.waypoint.example.com",
		"https://user@chat.waypoint.example.com",
		"https://chat.waypoint.example.com/pair",
		"https://chat.waypoint.example.com//",
		"https://chat.waypoint.example.com?foo=bar",
		"https://chat.waypoint.example.com?",
		"https://chat.waypoint.example.com#frag",
		"https://chat.waypoint.example.com:",
		"https://chat.waypoint.example.com:0",
		"https://chat.waypoint.example.com:99999",
		"https://chat.waypoint.example.com:abc",
		"https://bad host.example.com",
		"https://chat.waypoint.example.com.\n",
		"https://.example.com",
		"https://example.com.",
		"https://192.168.1.300",
		"https://192.168.1.300:3773",
		"https://10.0.0.1.5",
		"https://12345",
		"https://192.168.1.0x10",
		"https://chat.0x10",
	}
	for _, in := range invalid {
		got, err := ParseChatURL(in)
		if err == nil {
			t.Errorf("ParseChatURL(%q) = %q, want error", in, got)
		}
	}
}

func TestSameSite(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"https://waypoint.example.com", "https://chat.waypoint.example.com", true},
		{"https://WAYPOINT.EXAMPLE.COM", "https://chat.waypoint.example.com:8443", true},
		{"https://waypoint.example.com", "https://waypoint.example.com", true},
		{"https://app.example.co.uk", "https://chat.example.co.uk", true},
		{"https://a.co.uk", "https://b.co.uk", false},
		{"https://a.github.io", "https://b.github.io", false},
		{"https://wp.a.github.io", "https://chat.a.github.io", true},
		{"https://waypoint.example.com", "https://chat.other.example", false},
		{"http://waypoint.example.com", "https://chat.waypoint.example.com", false},
		{"http://localhost:8080", "http://localhost:3773", true},
		{"http://127.0.0.1:8080", "http://127.0.0.1:3773", true},
		{"http://[::1]:8080", "http://[::1]:3773", true},
		{"http://localhost:8080", "http://127.0.0.1:3773", false},
		{"http://127.0.0.1:8080", "http://[::1]:3773", false},
		{"http://localhost:8080", "https://localhost:3773", false},
		{"https://10.0.0.1:8080", "https://10.0.0.1:3773", true},
		{"https://10.0.0.1:8080", "https://10.0.0.2:3773", false},
		{"", "https://chat.waypoint.example.com", false},
	}
	for _, tc := range cases {
		if got := sameSite(tc.a, tc.b); got != tc.want {
			t.Errorf("sameSite(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func newChatTestServer(t *testing.T, cfg Config) (*Server, string) {
	t.Helper()
	ctx := context.Background()
	d, err := db.OpenFresh(ctx, filepath.Join(t.TempDir(), "chat.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	svc := core.New(d, core.Config{BaseURL: cfg.BaseURL}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(svc.Wait)
	u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{
		Username: "alice",
		Email:    "alice@example.com",
		Password: "correct horse battery",
	})
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := svc.CreateToken(ctx, &core.Actor{User: u}, core.TokenSpec{Name: "chat-test"})
	if err != nil {
		t.Fatal(err)
	}
	return New(svc, cfg, slog.New(slog.NewTextHandler(io.Discard, nil))), tok
}

func TestChatConfigEndpoint(t *testing.T) {
	t.Run("requires authentication", func(t *testing.T) {
		srv, _ := newChatTestServer(t, Config{
			BaseURL: "https://waypoint.example.com",
			ChatURL: "https://chat.waypoint.example.com",
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/chat/config", nil)
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
		}
	})

	t.Run("disabled when unset", func(t *testing.T) {
		srv, tok := newChatTestServer(t, Config{
			BaseURL: "https://waypoint.example.com",
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/chat/config", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
			t.Errorf("X-Frame-Options = %q, want DENY", got)
		}
		var out chatConfigResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Enabled || out.URL != "" || out.SameSite {
			t.Errorf("got %+v, want disabled", out)
		}
	})

	t.Run("enabled same-site and cross-site", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			baseURL  string
			reqURL   string
			chatURL  string
			wantURL  string
			sameSite bool
		}{
			{"same-site subdomain", "https://waypoint.example.com", "https://waypoint.example.com/api/v1/chat/config", "https://chat.waypoint.example.com/", "https://chat.waypoint.example.com", true},
			{"same-site subdomain with http proxy preserving Host", "https://waypoint.example.com", "http://waypoint.example.com/api/v1/chat/config", "https://chat.waypoint.example.com", "https://chat.waypoint.example.com", true},
			{"same-site localhost", "http://localhost:8080", "http://localhost:8080/api/v1/chat/config", "http://localhost:3773", "http://localhost:3773", true},
			{"cross-site domain", "https://waypoint.example.com", "https://waypoint.example.com/api/v1/chat/config", "https://chat.other.example", "https://chat.other.example", false},
			{"cross-site loopback mismatch even when BaseURL matches chat", "http://localhost:8080", "http://127.0.0.1:8080/api/v1/chat/config", "http://localhost:3773", "http://localhost:3773", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				srv, tok := newChatTestServer(t, Config{BaseURL: tc.baseURL, ChatURL: tc.chatURL})
				rec := httptest.NewRecorder()
				req := httptest.NewRequest(http.MethodGet, tc.reqURL, nil)
				req.Header.Set("Authorization", "Bearer "+tok)
				srv.Handler().ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200", rec.Code)
				}
				var out chatConfigResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
					t.Fatal(err)
				}
				if !out.Enabled || out.URL != tc.wantURL || out.SameSite != tc.sameSite {
					t.Errorf("got %+v, want enabled=true url=%q same_site=%v", out, tc.wantURL, tc.sameSite)
				}
			})
		}
	})

	t.Run("uses request host and trusted X-Forwarded-Proto even with default BaseURL", func(t *testing.T) {
		srv, tok := newChatTestServer(t, Config{
			BaseURL:        "http://localhost:8080",
			ChatURL:        "https://chat.waypoint.example.com",
			TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
		})

		// From trusted proxy with X-Forwarded-Proto: https -> same_site true.
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://waypoint.example.com/api/v1/chat/config", nil)
		req.RemoteAddr = "127.0.0.1:12345"
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("Authorization", "Bearer "+tok)
		srv.Handler().ServeHTTP(rec, req)
		var out chatConfigResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if !out.Enabled || !out.SameSite {
			t.Errorf("trusted https proxy: got %+v, want enabled=true same_site=true", out)
		}

		// From untrusted peer forging X-Forwarded-Proto: https -> scheme stays http -> same_site false.
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, "http://waypoint.example.com/api/v1/chat/config", nil)
		req.RemoteAddr = "203.0.113.10:12345"
		req.Header.Set("X-Forwarded-Proto", "https")
		req.Header.Set("Authorization", "Bearer "+tok)
		srv.Handler().ServeHTTP(rec, req)
		out = chatConfigResponse{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if !out.Enabled || out.SameSite {
			t.Errorf("untrusted proxy: got %+v, want enabled=true same_site=false", out)
		}
	})

	t.Run("invalid ChatURL passed to api.New is disabled", func(t *testing.T) {
		srv, tok := newChatTestServer(t, Config{
			BaseURL: "https://waypoint.example.com",
			ChatURL: "javascript:alert(1)",
		})
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/chat/config", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		srv.Handler().ServeHTTP(rec, req)
		var out chatConfigResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Enabled || out.URL != "" {
			t.Errorf("invalid ChatURL: got %+v, want disabled", out)
		}
	})

	t.Run("SPA Content-Security-Policy allows only configured ChatURL in frame-src", func(t *testing.T) {
		fakeUI := fstest.MapFS{"index.html": {Data: []byte("<!doctype html><html></html>")}}

		// Disabled: no frame-src directive added, frame-ancestors 'none' and X-Frame-Options: DENY kept.
		disabled, _ := newChatTestServer(t, Config{BaseURL: "https://waypoint.example.com"})
		disabled.static = &staticFiles{fs: fakeUI, files: map[string]*staticFile{}, hasUI: true}
		rec := httptest.NewRecorder()
		disabled.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/chat", nil))
		gotCSP := rec.Header().Get("Content-Security-Policy")
		if strings.Contains(gotCSP, "frame-src") {
			t.Errorf("disabled CSP should not contain frame-src: %q", gotCSP)
		}
		if !strings.Contains(gotCSP, "frame-ancestors 'none'") || rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("disabled framing headers wrong: CSP=%q XFO=%q", gotCSP, rec.Header().Get("X-Frame-Options"))
		}

		// Enabled: frame-src permits the normalized ChatURL origin while keeping frame-ancestors 'none' and XFO DENY.
		enabled, _ := newChatTestServer(t, Config{
			BaseURL: "https://waypoint.example.com",
			ChatURL: "https://chat.waypoint.example.com/",
		})
		enabled.static = &staticFiles{fs: fakeUI, files: map[string]*staticFile{}, hasUI: true}
		rec = httptest.NewRecorder()
		enabled.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/chat", nil))
		gotCSP = rec.Header().Get("Content-Security-Policy")
		wantDirective := "frame-src 'self' https://chat.waypoint.example.com"
		if !strings.Contains(gotCSP, wantDirective) {
			t.Errorf("enabled CSP = %q, want %q", gotCSP, wantDirective)
		}
		if !strings.Contains(gotCSP, "frame-ancestors 'none'") || rec.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("enabled framing headers wrong: CSP=%q XFO=%q", gotCSP, rec.Header().Get("X-Frame-Options"))
		}
	})
}
