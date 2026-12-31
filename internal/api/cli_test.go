package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIInstallScriptsAndWindowsEndpoints(t *testing.T) {
	cliDir := t.TempDir()
	for _, name := range []string{"wp-windows-amd64.exe", "wp-windows-arm64.exe", "SHA256SUMS"} {
		if err := os.WriteFile(filepath.Join(cliDir, name), []byte("stub-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var srv *Server
	ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.Handler().ServeHTTP(w, r)
	}))
	ts.Start()
	t.Cleanup(ts.Close)
	srv = New(nil, Config{BaseURL: ts.URL, CLIDir: cliDir, Version: "test"}, nil)

	get := func(path, ua string) (int, http.Header, string) {
		t.Helper()
		req, err := http.NewRequest("GET", ts.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header, string(b)
	}

	// Explicit .ps1 endpoints always return PowerShell regardless of User-Agent.
	for _, tc := range []struct {
		path      string
		wantSetup string
	}{
		{"/cli.ps1", "$setup = $false"},
		{"/setup.ps1", "$setup = $true"},
	} {
		code, hdr, body := get(tc.path, "curl/8.7.1")
		if code != http.StatusOK {
			t.Fatalf("%s: status %d", tc.path, code)
		}
		if !strings.HasPrefix(hdr.Get("Content-Type"), "text/plain") {
			t.Errorf("%s: content-type = %q", tc.path, hdr.Get("Content-Type"))
		}
		for _, want := range []string{
			"$base = '" + ts.URL + "'",
			tc.wantSetup,
			"wp-windows-$arch.exe",
			"ARM64",
			"SHA256SUMS",
			"Get-FileHash -Algorithm SHA256",
			"$dest.old",
			"[Environment]::SetEnvironmentVariable('Path'",
			"& $dest config server $base",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s: missing %q", tc.path, want)
			}
		}
	}

	// /cli and /setup serve POSIX sh to curl (pointing Windows users to setup.ps1)
	// and PowerShell to PowerShell User-Agents with Vary: User-Agent.
	code, hdr, shBody := get("/setup", "curl/8.7.1")
	if code != http.StatusOK || !strings.HasPrefix(shBody, "#!/bin/sh") || !strings.Contains(shBody, "setup=1") {
		t.Fatalf("/setup (curl): status %d, body start %q", code, shBody[:min(len(shBody), 80)])
	}
	if !strings.Contains(shBody, "irm $base/setup.ps1 | iex") {
		t.Errorf("/setup (curl): missing PowerShell hint in unsupported OS message")
	}
	if !strings.Contains(hdr.Get("Vary"), "User-Agent") {
		t.Errorf("/setup: Vary = %q, want User-Agent", hdr.Get("Vary"))
	}

	for _, tc := range []struct {
		path, ua, wantSetup string
	}{
		{"/setup", "Mozilla/5.0 (Windows NT; Windows NT 10.0; en-US) WindowsPowerShell/5.1.22621", "$setup = $true"},
		{"/cli", "Mozilla/5.0 (Windows NT 10.0; Microsoft Windows 10.0.22631; en-US) PowerShell/7.4.5", "$setup = $false"},
	} {
		code, hdr, body := get(tc.path, tc.ua)
		if code != http.StatusOK || !strings.Contains(body, tc.wantSetup) || strings.HasPrefix(body, "#!/bin/sh") {
			t.Fatalf("%s (%s): status %d, got unexpected script", tc.path, tc.ua, code)
		}
		if !strings.Contains(hdr.Get("Vary"), "User-Agent") {
			t.Errorf("%s: Vary = %q, want User-Agent", tc.path, hdr.Get("Vary"))
		}
	}

	// Both Windows amd64 and arm64 binaries are served by /cli/{file}.
	for _, asset := range []string{"wp-windows-amd64.exe", "wp-windows-arm64.exe"} {
		code, _, body := get("/cli/"+asset, "")
		if code != http.StatusOK || body != "stub-"+asset {
			t.Errorf("/cli/%s: status %d body %q", asset, code, body)
		}
	}
}
