package api

import (
	"fmt"
	"testing"
	"time"
)

func TestRateLimiterSaturationFailsClosedAndIsolatesUnknownUsers(t *testing.T) {
	// Non-evicting limiter (real accounts, loginAddrLimiter) fails closed at cap.
	l := newRateLimiter(3, time.Minute)
	for i := 0; i < maxLimiterKeys; i++ {
		if !l.hit(fmt.Sprintf("login-user:id:%d", i+1)) {
			t.Fatalf("failed inserting real key %d", i)
		}
	}
	if !l.blocked("login-user:id:999999") {
		t.Fatal("saturated non-evicting rateLimiter failed open instead of failing closed")
	}

	// Evicting limiter (unknown usernames) stays bounded without locking out
	// brand-new unknown usernames (avoiding a 429-vs-400 account enumeration oracle).
	u := newEvictingRateLimiter(3, time.Minute)
	for i := 0; i < maxLimiterKeys; i++ {
		if !u.hit(fmt.Sprintf("login-user:name:unknown-%d", i)) {
			t.Fatalf("failed inserting unknown key %d", i)
		}
	}
	if u.blocked("login-user:name:brand-new") {
		t.Fatal("unknown-user limiter blocked a new unknown username (would create enumeration oracle)")
	}
	if !u.hit("login-user:name:brand-new") {
		t.Fatal("unknown-user limiter refused to record hit after eviction")
	}
	if len(u.hits) > maxLimiterKeys {
		t.Fatalf("unknown-user limiter exceeded cap: %d > %d", len(u.hits), maxLimiterKeys)
	}

	// Cross-endpoint isolation: flooding s.limiter (link:/device:) must not
	// affect s.loginAddrBlocked.
	srv := &Server{
		limiter:                newRateLimiter(10, time.Minute),
		loginAddrLimiter:       newRateLimiter(10, time.Minute),
		userLimiter:            newRateLimiter(300, 10*time.Minute),
		userAddrLimiter:        newRateLimiter(30, 10*time.Minute),
		unknownUserLimiter:     newEvictingRateLimiter(300, 10*time.Minute),
		unknownUserAddrLimiter: newEvictingRateLimiter(30, 10*time.Minute),
	}
	for i := 0; i < maxLimiterKeys; i++ {
		srv.limiter.hit(fmt.Sprintf("link:192.0.2.%d:%d", i%256, i))
	}
	if srv.loginAddrBlocked("203.0.113.5") {
		t.Fatal("flooding link limiter caused loginAddrBlocked to fail closed for legitimate IP")
	}
}
