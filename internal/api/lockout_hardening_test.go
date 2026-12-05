package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Regression tests for WP-2036 items 4 and 5:
// - Item 4: Login and reauth reserve lockout slots atomically before Argon2id
//   so concurrent bursts cannot bypass limits, and bound concurrent Argon2id
//   execution so parallel requests cannot spike RAM.
// - Item 5: WAYPOINT_TRUST_PROXY=1 trusts loopback only, so LAN/VPN clients
//   behind a proxy cannot forge X-Forwarded-For to bypass per-IP lockout or
//   impersonate a victim's SignedInFrom session IP.

func TestLoginConcurrentBurstRespectsPerIPLimit(t *testing.T) {
	ts := loginServer(t, nil)
	const n = 40
	start := make(chan struct{})
	var wg sync.WaitGroup
	var checked, limited atomic.Int32
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			switch code := loginFrom(t, ts, "198.51.100.7", "wrong password"); code {
			case http.StatusBadRequest:
				checked.Add(1)
			case http.StatusTooManyRequests:
				limited.Add(1)
			default:
				t.Errorf("unexpected status %d", code)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := checked.Load(); got != 10 {
		t.Fatalf("concurrent login burst checked %d attempts, want 10 (limited=%d)", got, limited.Load())
	}
	if got := limited.Load(); got != n-10 {
		t.Fatalf("concurrent login burst limited %d attempts, want %d", got, n-10)
	}
}

func TestLoginConcurrentBurstRespectsPerAccountLimit(t *testing.T) {
	ts := loginServer(t, func(s *Server) { s.userLimiter = newRateLimiter(5, 10*time.Minute) })
	const n = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	var checked, limited atomic.Int32
	for i := range n {
		wg.Add(1)
		ip := fmt.Sprintf("192.0.2.%d", i+1)
		go func() {
			defer wg.Done()
			<-start
			switch code := loginFrom(t, ts, ip, "wrong password"); code {
			case http.StatusBadRequest:
				checked.Add(1)
			case http.StatusTooManyRequests:
				limited.Add(1)
			default:
				t.Errorf("unexpected status %d", code)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := checked.Load(); got != 5 {
		t.Fatalf("concurrent rotating-IP burst checked %d attempts, want 5 (limited=%d)", got, limited.Load())
	}
}

func TestReauthConcurrentBurstRespectsLockout(t *testing.T) {
	ts := loginServer(t, nil)
	jar, _ := cookiejar.New(nil)
	browser := &client{
		t: t, base: ts.URL, web: true,
		http: &http.Client{Jar: jar, Transport: &fromAddr{"203.0.113.10"}},
	}
	if code, _ := browser.do("POST", "/api/v1/auth/login", map[string]any{"login": "robin", "password": "correct horse battery"}); code != http.StatusOK {
		t.Fatalf("initial sign-in: %d", code)
	}
	const n = 25
	start := make(chan struct{})
	var wg sync.WaitGroup
	var checked, limited atomic.Int32
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			body, _ := json.Marshal(map[string]any{"password": "wrong password"})
			req, _ := http.NewRequest("POST", ts.URL+"/api/v1/me/reauth", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Waypoint-Client", "web")
			resp, err := browser.http.Do(req)
			if err != nil {
				t.Errorf("reauth request failed: %v", err)
				return
			}
			_ = resp.Body.Close()
			switch resp.StatusCode {
			case http.StatusBadRequest:
				checked.Add(1)
			case http.StatusTooManyRequests:
				limited.Add(1)
			default:
				t.Errorf("unexpected reauth status %d", resp.StatusCode)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := checked.Load(); got != 10 {
		t.Fatalf("concurrent reauth burst checked %d attempts, want 10 (limited=%d)", got, limited.Load())
	}
	if got := limited.Load(); got != n-10 {
		t.Fatalf("concurrent reauth burst limited %d attempts, want %d", got, n-10)
	}
}

func TestLoginPasswordSlotCancellationRefundsLockout(t *testing.T) {
	var srv *Server
	ts := loginServer(t, func(s *Server) {
		srv = s
		// Hold all password check slots busy so the request blocks at
		// acquirePasswordSlot before reaching Argon2id.
		s.passwordSem = make(chan struct{}, 1)
		s.passwordSem <- struct{}{}
	})
	defer func() { <-srv.passwordSem }()

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	body, _ := json.Marshal(map[string]any{"login": "robin", "password": "wrong password"})
	req, _ := http.NewRequestWithContext(ctx, "POST", ts.URL+"/api/v1/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Waypoint-Client", "web")
	req.Header.Set("X-Forwarded-For", "198.51.100.77")
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("expected request to time out while password slot held, got %d", resp.StatusCode)
	}
	// Give the server handler a brief moment to run its deferred refund.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		srv.loginAddrLimiter.mu.Lock()
		n := len(srv.loginAddrLimiter.hits)
		srv.loginAddrLimiter.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("cancelled login waiting on password slot leaked a lockout reservation")
}

func TestLANClientBehindProxyCannotForgeXFFToBypassLockoutOrImpersonateSignedInIP(t *testing.T) {
	ts := loginServer(t, func(s *Server) { s.userLimiter = newRateLimiter(5, 10*time.Minute) })

	// Victim signs in legitimately from 203.0.113.9 behind the loopback proxy.
	if code := loginFrom(t, ts, "203.0.113.9", "correct horse battery"); code != http.StatusOK {
		t.Fatalf("victim sign-in: %d", code)
	}
	// Exhaust the account-wide budget from distinct public addresses.
	for i := range 5 {
		if code := loginFrom(t, ts, fmt.Sprintf("192.0.2.%d", i+1), "wrong password"); code != http.StatusBadRequest {
			t.Fatalf("public guess %d: %d", i, code)
		}
	}
	// Attacker on LAN/VPN connects through the loopback proxy with a forged
	// X-Forwarded-For naming the victim's SignedInFrom IP; the proxy appends
	// the attacker's real private IP on the right.
	for _, lanIP := range []string{"192.168.1.50", "10.8.0.5", "172.16.4.9", "fd00::5"} {
		if code := loginFrom(t, ts, "203.0.113.9, "+lanIP, "correct horse battery"); code != http.StatusTooManyRequests {
			t.Fatalf("LAN/VPN client %s impersonated SignedInFrom IP 203.0.113.9: got %d, want 429", lanIP, code)
		}
	}

	// Separately, a LAN client behind the loopback proxy cannot rotate forged
	// X-Forwarded-For addresses to dodge its own per-IP limit (10/min).
	ts2 := loginServer(t, nil)
	for i := range 10 {
		forged := fmt.Sprintf("198.51.100.%d, 192.168.1.50", i+1)
		if code := loginFrom(t, ts2, forged, "wrong password"); code != http.StatusBadRequest {
			t.Fatalf("guess %d from LAN client: %d", i, code)
		}
	}
	if code := loginFrom(t, ts2, "198.51.100.99, 192.168.1.50", "wrong password"); code != http.StatusTooManyRequests {
		t.Fatalf("LAN client bypassed per-IP lockout by forging XFF: got %d, want 429", code)
	}
}

func TestChangePasswordConcurrentBurstRespectsLockout(t *testing.T) {
	ts := loginServer(t, nil)
	jar, _ := cookiejar.New(nil)
	browser := &client{
		t: t, base: ts.URL, web: true,
		http: &http.Client{Jar: jar, Transport: &fromAddr{"203.0.113.11"}},
	}
	if code, _ := browser.do("POST", "/api/v1/auth/login", map[string]any{"login": "robin", "password": "correct horse battery"}); code != http.StatusOK {
		t.Fatalf("initial sign-in: %d", code)
	}
	const n = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	var checked, limited atomic.Int32
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			body, _ := json.Marshal(map[string]any{"current": "wrong password", "new": "new password 12345"})
			req, _ := http.NewRequest("POST", ts.URL+"/api/v1/me/password", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Waypoint-Client", "web")
			resp, err := browser.http.Do(req)
			if err != nil {
				t.Errorf("changePassword request failed: %v", err)
				return
			}
			_ = resp.Body.Close()
			switch resp.StatusCode {
			case http.StatusBadRequest:
				checked.Add(1)
			case http.StatusTooManyRequests:
				limited.Add(1)
			default:
				t.Errorf("unexpected changePassword status %d", resp.StatusCode)
			}
		}()
	}
	close(start)
	wg.Wait()
	if got := checked.Load(); got != 10 {
		t.Fatalf("concurrent changePassword burst checked %d attempts, want 10 (limited=%d)", got, limited.Load())
	}
	if got := limited.Load(); got != n-10 {
		t.Fatalf("concurrent changePassword burst limited %d attempts, want %d", got, n-10)
	}
}
