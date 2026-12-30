package egress

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func TestParseCheckReportURLs(t *testing.T) {
	got, err := ParseCheckReportURLs("http://10.2.0.246:15380/reports/, https://CHECKS.example.com:443/reports, http://10.2.0.246:15380/reports")
	if err != nil {
		t.Fatalf("ParseCheckReportURLs valid: %v", err)
	}
	want := "http://10.2.0.246:15380/reports,https://checks.example.com/reports"
	if strings.Join(got, ",") != want {
		t.Errorf("got %v, want %s", got, want)
	}

	if got, err := ParseCheckReportURLs("  "); err != nil || len(got) != 0 {
		t.Errorf("empty: got %v %v", got, err)
	}

	for _, bad := range []string{
		"ftp://10.2.0.246/reports",
		"file:///etc/passwd",
		"http://user:pass@10.2.0.246:15380/reports",
		"http://10.2.0.246:15380/reports?token=1",
		"http://10.2.0.246:15380/reports#frag",
		"http://10.2.0.246:15380/reports/../secret",
		"http://10.2.0.246:15380/reports/%2e%2e/secret",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"http://metadata.google.internal/computeMetadata/",
		"http://0x7f000001/reports",
		"http://2130706433/reports",
		"http://0.0.0.0:15380/reports",
		"http://[::1%25eth0]:15380/reports",
	} {
		if _, err := ParseCheckReportURLs(bad); err == nil {
			t.Errorf("ParseCheckReportURLs(%q) succeeded, want error", bad)
		}
	}
}

func TestCheckReportFetcherMatchAndSecurity(t *testing.T) {
	f, err := NewCheckReportFetcher([]string{
		"http://10.2.0.246:15380/reports/",
		"https://checks.example.com",
	}, Policy{})
	if err != nil {
		t.Fatal(err)
	}

	allowed := []string{
		"http://10.2.0.246:15380/reports/Homelab/egress/abc123.md",
		"http://10.2.0.246:15380/reports",
		"https://checks.example.com/reports/a/b/c.md",
		"https://CHECKS.EXAMPLE.COM:443/reports/a/b/c.md",
	}
	for _, u := range allowed {
		if !f.Match(u) {
			t.Errorf("Match(%q) = false, want true", u)
		}
	}

	rejected := []string{
		"",
		"/reports/owner/repo/sha.md",
		"https://10.2.0.246:15380/reports/a/b/c.md",               // scheme mismatch
		"http://10.2.0.246:15381/reports/a/b/c.md",                // port mismatch
		"http://10.2.0.246:15380/reports-evil/a/b/c.md",           // path prefix boundary
		"http://10.2.0.246:15380/journal",                         // outside /reports
		"http://10.2.0.246:15380/reports/../health",               // traversal
		"http://10.2.0.246:15380/reports/%2e%2e/health",           // encoded traversal
		"http://10.2.0.246:15380/reports/a%2f..%2fhealth",         // encoded slash
		"http://10.2.0.246:15380/reports/a\\..\\health",           // backslash
		"http://user@10.2.0.246:15380/reports/a/b/c.md",           // userinfo
		"http://10.2.0.246.evil.com:15380/reports/a/b/c.md",       // host suffix spoof
		"http://checks.example.com/reports/a/b/c.md",              // https downgrade
		"http://169.254.169.254/latest/meta-data/",                // metadata IP
		"http://127.0.0.1:8080/healthz",                           // loopback untrusted
		"file:///etc/passwd",                                      // non-http scheme
		"http://10.2.0.246:15380/reports/a.md\r\nX-Injected: yes", // control char
	}
	for _, u := range rejected {
		if f.Match(u) {
			t.Errorf("Match(%q) = true, want false", u)
		}
	}
}

func TestCheckReportFetcherFetchEnforcement(t *testing.T) {
	var redirectTargetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetHits.Add(1)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("secret internal body"))
	}))
	defer target.Close()

	var sawAuth atomic.Bool
	var sawCookie atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			sawAuth.Store(true)
		}
		if r.Header.Get("Cookie") != "" {
			sawCookie.Store(true)
		}
		switch r.URL.Path {
		case "/reports/ok/repo/sha.md":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte("# CodeQL on ok/repo#1 at sha\n\n## 1 new, 1 blocking\n"))
		case "/reports/md/repo/sha.md":
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			_, _ = w.Write([]byte("# Markdown report\n"))
		case "/reports/redir/repo/sha.md":
			http.Redirect(w, r, target.URL+"/secret", http.StatusFound)
		case "/reports/html/repo/sha.md":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html><body>login</body></html>"))
		case "/reports/bin/repo/sha.md":
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("abc\x00def"))
		case "/reports/huge/repo/sha.md":
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = w.Write([]byte(strings.Repeat("a", MaxCheckReportBytes+4096)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	f, err := NewCheckReportFetcher([]string{srv.URL + "/reports/"}, Policy{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	// Valid plain-text report.
	body, err := f.Fetch(ctx, srv.URL+"/reports/ok/repo/sha.md")
	if err != nil || !strings.Contains(body, "## 1 new, 1 blocking") {
		t.Fatalf("Fetch ok: %q %v", body, err)
	}
	if sawAuth.Load() || sawCookie.Load() {
		t.Errorf("leaked auth (%v) or cookie (%v)", sawAuth.Load(), sawCookie.Load())
	}

	// Valid text/markdown report.
	if body, err := f.Fetch(ctx, srv.URL+"/reports/md/repo/sha.md"); err != nil || !strings.Contains(body, "# Markdown report") {
		t.Fatalf("Fetch md: %q %v", body, err)
	}

	// Redirect is refused and target is never contacted.
	if _, err := f.Fetch(ctx, srv.URL+"/reports/redir/repo/sha.md"); !errors.Is(err, ErrReportRedirect) {
		t.Errorf("redirect err = %v, want ErrReportRedirect", err)
	}
	if redirectTargetHits.Load() != 0 {
		t.Errorf("redirect target was hit %d times", redirectTargetHits.Load())
	}

	// HTML and NUL-byte bodies are rejected.
	if _, err := f.Fetch(ctx, srv.URL+"/reports/html/repo/sha.md"); !errors.Is(err, ErrReportContentType) {
		t.Errorf("html err = %v, want ErrReportContentType", err)
	}
	if _, err := f.Fetch(ctx, srv.URL+"/reports/bin/repo/sha.md"); !errors.Is(err, ErrReportContentType) {
		t.Errorf("binary err = %v, want ErrReportContentType", err)
	}

	// 404 returns HTTPStatusError.
	var he *HTTPStatusError
	if _, err := f.Fetch(ctx, srv.URL+"/reports/missing/repo/sha.md"); !errors.As(err, &he) || he.Code != 404 {
		t.Errorf("404 err = %v, want HTTP 404", err)
	}

	// Huge body is bounded cleanly.
	huge, err := f.Fetch(ctx, srv.URL+"/reports/huge/repo/sha.md")
	if err != nil {
		t.Fatalf("huge err = %v", err)
	}
	if len(huge) > MaxCheckReportBytes+64 || !strings.Contains(huge, "(report truncated at 1 MiB)") {
		t.Errorf("huge len = %d, tail = %q", len(huge), huge[max(0, len(huge)-60):])
	}

	// Untrusted host is rejected without dialing.
	if _, err := f.Fetch(ctx, target.URL+"/reports/ok/repo/sha.md"); !errors.Is(err, ErrReportUntrusted) {
		t.Errorf("untrusted err = %v, want ErrReportUntrusted", err)
	}
	if redirectTargetHits.Load() != 0 {
		t.Errorf("untrusted target was hit %d times", redirectTargetHits.Load())
	}
}

func TestReportAddrAllowedBlocksMetadataAndDNSRebinding(t *testing.T) {
	for _, ip := range []string{
		"169.254.169.254",
		"169.254.170.2",
		"100.100.100.200",
		"192.0.0.192",
		"fd00:ec2::254",
		"0.0.0.0",
		"fe80::1",
		"64:ff9b::a9fe:a9fe",
		"2002:a9fe:a9fe::1",
	} {
		if reportAddrAllowed(netip.MustParseAddr(ip), true, false) {
			t.Errorf("metadata/blocked IP %s was allowed", ip)
		}
	}
	if reportAddrAllowed(netip.MustParseAddr("127.0.0.1"), false, false) {
		t.Error("loopback allowed when allowLoopback=false")
	}
	if !reportAddrAllowed(netip.MustParseAddr("127.0.0.1"), true, false) {
		t.Error("loopback refused when allowLoopback=true")
	}
	if reportAddrAllowed(netip.MustParseAddr("10.2.0.246"), false, true) {
		t.Error("private IP allowed when blockPrivate=true")
	}
	if !reportAddrAllowed(netip.MustParseAddr("10.2.0.246"), false, false) {
		t.Error("private IP refused when blockPrivate=false")
	}
}
