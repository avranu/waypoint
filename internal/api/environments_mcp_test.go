package api

import (
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core"
)

func TestEnvironmentMCPTools(t *testing.T) {
	x := newEnvAPI(t)
	out := callMCPTool(t, x.ci.base, x.ci.token, "record_deployment", map[string]any{"project": x.key, "environment": "staging", "commit": "3fa9c1e5b7d2", "branch": "main", "status": "succeeded"})
	if out == "" {
		t.Fatalf("record_deployment returned empty reply")
	}
	var env core.EnvironmentDetail
	if code := x.viewer.json("GET", "/api/v1/projects/"+x.key+"/environments/staging", nil, &env); code != 200 || env.Kind != "staging" || env.Status != "unknown" || env.Branch != "main" || !strings.HasPrefix(env.Commit, "3fa9c1e") || len(env.Deployments) != 1 || env.Deployments[0].Status != "succeeded" || !strings.HasPrefix(env.Deployments[0].Commit, "3fa9c1e") {
		t.Fatalf("staging environment after record_deployment: code=%d env=%+v deployments=%+v", code, env.Environment, env.Deployments)
	}
	out = callMCPTool(t, x.viewer.base, x.viewer.token, "list_environments", map[string]any{"project": x.key})
	if !strings.Contains(out, x.key+"/staging") || !strings.Contains(out, "main") || !strings.Contains(out, "3fa9c1e") {
		t.Errorf("list: %s", out)
	}
}
