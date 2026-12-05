package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// A fix whose proof keeps failing is held, so the round reaches older fixes.
func TestProofRoundsPassOverFailingFixes(t *testing.T) {
	due := []proofDue{{escapeDue: escapeDue{PR: 3, Repo: "o/r", Number: 3}}, {escapeDue: escapeDue{PR: 2, Repo: "o/r", Number: 2}}, {escapeDue: escapeDue{PR: 1, Repo: "o/r", Number: 1}}}
	sent, failed, err := proveDue(context.Background(), nil, due[:1], "m", func(escapeDue) (string, error) { return "", errors.New("no such dir") }, func(string, ...any) {})
	if sent != 0 || !slices.Equal(failed, []int64{3}) || err == nil {
		t.Fatalf("sent %d, failed %v, err %v", sent, failed, err)
	}

	now := time.Now()
	held := map[int64]time.Time{3: now.Add(proveHold), 9: now.Add(-time.Minute)}
	var prs []int64
	for _, d := range pickProofs(due, held, now, proveRound) {
		prs = append(prs, d.PR)
	}
	if !slices.Equal(prs, []int64{2, 1}) {
		t.Fatalf("picked %v", prs)
	}
	if _, ok := held[9]; ok || len(held) != 1 {
		t.Fatalf("an expired hold stayed: %v", held)
	}
	prs = nil
	for _, d := range pickProofs(due, held, now.Add(proveHold), proveRound) {
		prs = append(prs, d.PR)
	}
	if !slices.Equal(prs, []int64{3, 2}) {
		t.Fatalf("after the hold: %v", prs)
	}
}

// WP-2191: wp escapes trace and wp escapes prove document -n N and must accept
// it as the short alias for --limit.
func TestEscapesTraceAndProveAcceptShortLimitFlag(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.Path+"?"+r.URL.RawQuery)
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)

	dir := gitRepo(t, "https://git.example/acme/app.git")
	t.Chdir(dir)

	runCmd := func(fn func(*cli, []string) error, args ...string) error {
		var out bytes.Buffer
		c, err := newCLI(&out, &out)
		if err != nil {
			t.Fatal(err)
		}
		c.cfg = Config{Server: srv.URL, Token: "wpt_x"}
		return fn(c, args)
	}

	if err := runCmd(cmdEscapesTrace, "-n", "7"); err != nil {
		t.Fatalf("escapes trace -n 7 failed: %v", err)
	}
	if err := runCmd(cmdEscapesProve, "-n", "3"); err != nil {
		t.Fatalf("escapes prove -n 3 failed: %v", err)
	}
	if len(seen) != 2 || seen[0] != "/api/v1/escapes/due?limit=7&repo=acme%2Fapp" || seen[1] != "/api/v1/escapes/proofs/due?limit=3&repo=acme%2Fapp" {
		t.Fatalf("requests = %v", seen)
	}
}
