package core

import (
	"encoding/json"
	"errors"
	"testing"
)

// A job that pushes a held patch (AgentJob.Patch) is Waypoint's own, queued
// for a held change that was checked or approved (WP-ADR138): no other source
// may queue one, whoever asks, or the patch would push protected-file changes
// to a branch without the check (WP-1373 finding 1100.2).
func TestRunnerJobPatchOnlyFromHeldSource(t *testing.T) {
	be := newBabysitEnvOn(t, "forgejo")
	be.runnerOnline()
	raw, _ := json.Marshal(AgentJob{Repo: "https://example.test/me/app.git", Base: "x", Branch: "x", Push: true, Patch: "diff --git a/a b/a\n"})
	owner := be.admin.User.ID
	for _, src := range runnerJobSources {
		if src == babysitHeldSource {
			continue
		}
		for name, actor := range map[string]*Actor{"Waypoint": SystemActor(), "a person": be.admin} {
			if _, err := be.s.EnqueueRunnerJob(be.ctx, actor, RunnerJobInput{Kind: JobAgent, OwnerID: owner, Input: raw, Source: src}); !errors.Is(err, ErrForbidden) {
				t.Errorf("%s with source %q queued a patch job: %v", name, src, err)
			}
		}
	}
	if _, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{Kind: JobAgent, OwnerID: owner, Input: raw}); !errors.Is(err, ErrForbidden) {
		t.Errorf("Waypoint with no source queued a patch job: %v", err)
	}
	if _, err := be.s.EnqueueRunnerJob(be.ctx, be.admin, RunnerJobInput{Kind: JobAgent, Input: raw, Source: babysitHeldSource}); !errors.Is(err, ErrForbidden) {
		t.Errorf("a person queued a patch job with the held source: %v", err)
	}
	j, err := be.s.EnqueueRunnerJob(be.ctx, SystemActor(), RunnerJobInput{Kind: JobAgent, OwnerID: owner, Input: raw, Source: babysitHeldSource, SourceID: 1, Timeout: 60})
	if err != nil || j == nil {
		t.Fatalf("Waypoint's own patch job: %v", err)
	}
}
