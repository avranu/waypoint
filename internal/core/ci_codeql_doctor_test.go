package core

import (
	"slices"
	"strings"
	"testing"
)

// WP-2058: wp ci doctor surfaces online Waypoint runners whose configured
// WP_CODEQL_IMAGE is missing from local Docker (or Docker is unusable), while
// staying quiet for healthy or offline runners.
func TestCIDoctorSurfacesRunnerMissingCodeqlImage(t *testing.T) {
	e := newEnv(t)
	alice := e.user("alice", false)

	// Admin's runner with missing WP_CODEQL_IMAGE.
	bad, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name:        "legba-runner",
		AllowedDirs: []string{"/srv/work"},
		Features:    []string{FeatureCodeqlMissingImage},
	})
	if err != nil {
		t.Fatalf("RegisterRunner(bad): %v", err)
	}
	// Healthy CodeQL runner must not trigger a finding.
	if _, err := e.s.RegisterRunner(e.ctx, e.admin, RunnerRegistration{
		Name:        "healthy-runner",
		AllowedDirs: []string{"/srv/work"},
		Features:    []string{FeatureCodeql},
	}); err != nil {
		t.Fatalf("RegisterRunner(healthy): %v", err)
	}
	// Alice's runner with missing image (admin sees it, alice sees only hers).
	if _, err := e.s.RegisterRunner(e.ctx, alice, RunnerRegistration{
		Name:        "alice-box",
		AllowedDirs: []string{"/home/alice/work"},
		Features:    []string{FeatureCodeqlMissingImage},
	}); err != nil {
		t.Fatalf("RegisterRunner(alice): %v", err)
	}

	d, err := e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatalf("CIDoctor(admin): %v", err)
	}
	var keys []string
	for _, f := range d.Findings {
		if f.Kind == "runner_codeql_image" {
			keys = append(keys, f.Key)
			if f.Level != "warn" || !strings.Contains(f.Next, "wp codeql doctor") {
				t.Errorf("unexpected finding: %+v", f)
			}
		}
	}
	slices.Sort(keys)
	if strings.Join(keys, ",") != "runner_codeql_image:alice-box,runner_codeql_image:legba-runner" {
		t.Fatalf("admin findings keys = %v, want alice-box and legba-runner", keys)
	}

	// Non-admin only sees their own runner.
	da, err := e.s.CIDoctor(e.ctx, alice)
	if err != nil {
		t.Fatalf("CIDoctor(alice): %v", err)
	}
	keys = nil
	for _, f := range da.Findings {
		if f.Kind == "runner_codeql_image" {
			keys = append(keys, f.Key)
		}
	}
	if strings.Join(keys, ",") != "runner_codeql_image:alice-box" {
		t.Fatalf("alice findings keys = %v, want only alice-box", keys)
	}

	// Once the runner goes offline, no active warning is emitted for it.
	if _, err := e.s.db.W.ExecContext(e.ctx, `UPDATE runners SET online = 0, last_seen_at = 0 WHERE id = ?`, bad.ID); err != nil {
		t.Fatal(err)
	}
	d, err = e.s.CIDoctor(e.ctx, e.admin)
	if err != nil {
		t.Fatalf("CIDoctor after offline: %v", err)
	}
	for _, f := range d.Findings {
		if f.Key == "runner_codeql_image:legba-runner" {
			t.Errorf("offline runner still reported: %+v", f)
		}
	}
}
