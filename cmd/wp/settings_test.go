package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/project"
)

// Every JSON field on project.Settings must have a matching entry in
// projectSettingDefs (and vice versa) so `wp settings` never drifts behind.
func TestProjectSettingDefsCoverAllProjectSettingsFields(t *testing.T) {
	want := map[string]bool{}
	rt := reflect.TypeOf(project.Settings{})
	for i := 0; i < rt.NumField(); i++ {
		tag := rt.Field(i).Tag.Get("json")
		name, _, _ := strings.Cut(tag, ",")
		if name == "" || name == "-" {
			continue
		}
		want[name] = true
	}

	got := map[string]bool{}
	seenKey := map[string]bool{}
	for _, d := range projectSettingDefs {
		if seenKey[d.key] {
			t.Errorf("duplicate CLI setting key %q", d.key)
		}
		seenKey[d.key] = true
		if got[d.jsonKey] {
			t.Errorf("duplicate JSON setting key %q", d.jsonKey)
		}
		got[d.jsonKey] = true
		if !want[d.jsonKey] {
			t.Errorf("projectSettingDefs has unknown jsonKey %q not on project.Settings", d.jsonKey)
		}
		if d.description == "" {
			t.Errorf("setting %q has empty description", d.key)
		}
		if strings.HasPrefix(d.key, "no_") {
			t.Errorf("canonical CLI setting key %q should be positive, not no_*", d.key)
		}
	}
	for name := range want {
		if !got[name] {
			t.Errorf("project.Settings field %q is missing from projectSettingDefs", name)
		}
	}

	// cliStallPolicyKeys must match every JSON field on project.StallPolicy so
	// full-object detection in stalled_jobs.parse never drifts.
	wantStall := map[string]bool{}
	stType := reflect.TypeOf(project.StallPolicy{})
	for i := 0; i < stType.NumField(); i++ {
		name, _, _ := strings.Cut(stType.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			wantStall[name] = true
		}
	}
	gotStall := map[string]bool{}
	for _, k := range cliStallPolicyKeys {
		gotStall[k] = true
		if !wantStall[k] {
			t.Errorf("cliStallPolicyKeys has unknown key %q not on project.StallPolicy", k)
		}
	}
	for k := range wantStall {
		if !gotStall[k] {
			t.Errorf("project.StallPolicy field %q is missing from cliStallPolicyKeys", k)
		}
	}
}

func TestCLISettingsProjectAndLocal(t *testing.T) {
	s := newSessionEnv(t)
	key := s.project.Key

	// 1. Listing shows all settings including omitempty defaults with descriptions.
	s.asHuman()
	out := s.wp("settings", "-p", key)
	for _, want := range []string{
		"Settings for " + key,
		"pr_overlap_reconcile",
		"agent_instructions",
		"shared_setup",
		"recurring_checks",
		"ci_runners",
		"agents_paused",
		"mode",
		"(default)",
		"Local CLI settings (wp settings cli):",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("wp settings output missing %q:\n%s", want, out)
		}
	}

	// JSON listing includes every setting even when at default.
	jsonOut := s.wp("settings", "-p", key, "--json")
	var listResp struct {
		Project  string         `json:"project"`
		Settings []settingItem  `json:"settings"`
		CLI      map[string]any `json:"cli"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &listResp); err != nil {
		t.Fatalf("unmarshal settings --json: %v\n%s", err, jsonOut)
	}
	if listResp.Project != key {
		t.Errorf("json project = %q, want %q", listResp.Project, key)
	}
	if len(listResp.Settings) != len(projectSettingDefs) {
		t.Errorf("json settings count = %d, want %d", len(listResp.Settings), len(projectSettingDefs))
	}
	// cliConfigPayload inside `wp settings --json` must mask the active token.
	if strings.Contains(jsonOut, s.humanTok) {
		t.Errorf("wp settings --json leaked raw token")
	}
	if tokStr, _ := listResp.CLI["token"].(string); !strings.HasSuffix(tokStr, "…") || listResp.CLI["token_set"] != true {
		t.Errorf("wp settings --json cli token = %v (token_set=%v), want masked with token_set=true", listResp.CLI["token"], listResp.CLI["token_set"])
	}

	// 2. Reading one setting works by canonical name, hyphenated alias, or raw no_* key.
	out = s.wp("settings", "get", "pr_overlap_reconcile", "-p", key)
	if !strings.Contains(out, "pr_overlap_reconcile = on (default)") {
		t.Errorf("get pr_overlap_reconcile: %s", out)
	}
	out = s.wp("settings", "pr-overlap-reconcile", "-p", key)
	if !strings.Contains(out, "pr_overlap_reconcile = on (default)") {
		t.Errorf("shorthand pr-overlap-reconcile: %s", out)
	}
	out = s.wp("settings", "get", "no_pr_overlap_reconcile", "-p", key)
	if !strings.Contains(out, "pr_overlap_reconcile = on") || !strings.Contains(out, "no_pr_overlap_reconcile=false") {
		t.Errorf("get no_pr_overlap_reconcile: %s", out)
	}

	// 3. Writing raw inverted no_* keys is refused so on/off never reads backwards.
	if errOut, code := s.run("settings", "set", "no_pr_overlap_reconcile", "true", "-p", key); code != 2 || !strings.Contains(errOut, "wp settings set pr_overlap_reconcile off") {
		t.Errorf("set no_pr_overlap_reconcile: code=%d out=%s", code, errOut)
	}

	// 4. Changing one setting leaves others alone, explains the effect, and audits it.
	s.wp("settings", "set", "sprint_days", "7", "-p", key)
	out = s.wp("settings", "set", "pr_overlap_reconcile", "off", "-p", key)
	if !strings.Contains(out, "PR overlap reconciliation is off for "+key) || !strings.Contains(out, "pre-push merge holds are released") {
		t.Errorf("set pr_overlap_reconcile off: %s", out)
	}
	// Verify both settings persisted and other defaults stayed intact.
	out = s.wp("settings", "get", "pr_overlap_reconcile", "-p", key, "--json")
	var oneResp struct {
		Project   string `json:"project"`
		Key       string `json:"key"`
		APIKey    string `json:"api_key"`
		Value     bool   `json:"value"`
		IsDefault bool   `json:"is_default"`
	}
	if err := json.Unmarshal([]byte(out), &oneResp); err != nil {
		t.Fatalf("unmarshal get --json: %v\n%s", err, out)
	}
	if oneResp.Value || oneResp.IsDefault || oneResp.APIKey != "no_pr_overlap_reconcile" {
		t.Errorf("get after off = %+v", oneResp)
	}
	if out = s.wp("settings", "get", "sprint_days", "-p", key); !strings.Contains(out, "sprint_days = 7") {
		t.Errorf("sprint_days should be preserved after changing pr_overlap_reconcile: %s", out)
	}

	// 5. Agents with project owner access can also toggle settings (WP-2798 #7848),
	// and the change is recorded in the audit log with agent attribution.
	s.asAgent()
	out = s.wp("settings", "set", "pr_overlap_reconcile", "on", "-p", key)
	if !strings.Contains(out, "PR overlap reconciliation is on for "+key) || !strings.Contains(out, "rechecked") {
		t.Errorf("agent set pr_overlap_reconcile on: %s", out)
	}
	out = s.wp("settings", "set", "agent_instructions", "off", "-p", key)
	if !strings.Contains(out, "Agent instructions are off for "+key) {
		t.Errorf("set agent_instructions off: %s", out)
	}
	// Legacy `wp instruction delivery on` continues to work.
	s.wp("instruction", "delivery", "on", "-p", key)
	if out = s.wp("settings", "get", "agent_instructions", "-p", key); !strings.Contains(out, "agent_instructions = on (default)") {
		t.Errorf("agent_instructions after legacy delivery on: %s", out)
	}

	// Verify clearable string setting (set + clear with no value).
	s.asHuman()
	s.wp("settings", "set", "dev_env_url", "https://{name}.dev.example.com", "-p", key)
	if out = s.wp("settings", "get", "dev_env_url", "-p", key); !strings.Contains(out, "https://{name}.dev.example.com") {
		t.Errorf("dev_env_url set: %s", out)
	}
	s.wp("settings", "set", "dev_env_url", "-p", key)
	if out = s.wp("settings", "get", "dev_env_url", "-p", key); !strings.Contains(out, "dev_env_url = - (default)") {
		t.Errorf("dev_env_url cleared: %s", out)
	}

	// Verify audit entries were recorded via the server's audit log.
	auditPage, err := s.svc.ListAudit(context.Background(), s.me, core.AuditQuery{
		Project:  key,
		Category: core.AuditSettings,
		Limit:    50,
	})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	var details []string
	var sawAgentAudit bool
	for _, r := range auditPage.Entries {
		if r.Action == "project.settings" {
			details = append(details, r.Detail)
			if r.Agent != "" && strings.Contains(r.Detail, "pr_overlap_reconcile: off -> on") {
				sawAgentAudit = true
			}
		}
	}
	if !sawAgentAudit {
		t.Errorf("expected agent-attributed audit entry for pr_overlap_reconcile: off -> on; entries: %+v", auditPage.Entries)
	}
	joined := strings.Join(details, "\n")
	for _, want := range []string{
		"sprint_days: 14 -> 7",
		"pr_overlap_reconcile: on -> off",
		"pr_overlap_reconcile: off -> on",
		"agent_instructions: on -> off",
		"agent_instructions: off -> on",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("audit log missing %q; got:\n%s", want, joined)
		}
	}

	// Verify status-name lookup and stalled_jobs partial JSON overlay inheriting
	// an admin global policy, trailing garbage rejection, and reset.
	if _, err := s.svc.SetStallPolicy(context.Background(), s.me, &core.StallPolicy{
		Off: true, MinAge: 45, Quiet: 25, SkipTimeout: 90, Early: 15, ColdWake: 120, Fixed: true,
	}); err != nil {
		t.Fatalf("SetStallPolicy: %v", err)
	}
	out = s.wp("settings", "set", "default_status_id", "Done", "-p", key)
	if !strings.Contains(out, "Done") {
		t.Errorf("set default_status_id by name: %s", out)
	}
	out = s.wp("settings", "set", "stalled_jobs", `{"min_age":20}`, "-p", key)
	if !strings.Contains(out, `"min_age":20`) || !strings.Contains(out, `"quiet":25`) || !strings.Contains(out, `"off":true`) {
		t.Errorf("partial stalled_jobs overlay should inherit admin quiet=25 & off=true: %s", out)
	}
	if errOut, code := s.run("settings", "set", "stalled_jobs", `{"min_age":20} trailing`, "-p", key); code != 2 || !strings.Contains(errOut, "no trailing") {
		t.Errorf("trailing JSON garbage should fail with exit 2: code=%d out=%s", code, errOut)
	}
	s.wp("settings", "set", "stalled_jobs", "default", "-p", key)
	if out = s.wp("settings", "get", "stalled_jobs", "-p", key); !strings.Contains(out, "(inherited) (default)") {
		t.Errorf("get stalled_jobs after reset: %s", out)
	}

	// Reject NaN/Inf for default_points as usage errors.
	if errOut, code := s.run("settings", "set", "default_points", "NaN", "-p", key); code != 2 || !strings.Contains(errOut, "default_points") {
		t.Errorf("NaN default_points: code=%d out=%s", code, errOut)
	}

	// Full value returned by `get` for long UTF-8 autopilot_prompt, while `ls` clips rune-safely.
	longPrompt := strings.Repeat("é", 50) + " {next}"
	s.wp("settings", "set", "autopilot_prompt", longPrompt, "-p", key)
	if out = s.wp("settings", "get", "autopilot_prompt", "-p", key); !strings.Contains(out, longPrompt) {
		t.Errorf("get autopilot_prompt should not truncate: %q", out)
	}
	lsOut := s.wp("settings", "ls", "-p", key)
	if !utf8.ValidString(lsOut) || !strings.Contains(lsOut, "…") {
		t.Errorf("settings ls should clip long UTF-8 rune-safely: valid=%v out=%q", utf8.ValidString(lsOut), lsOut)
	}
	s.wp("settings", "set", "autopilot_prompt", "-p", key)

	// Reject -p on local CLI keys for both get and set.
	if errOut, code := s.run("settings", "get", "server", "-p", key); code != 2 || !strings.Contains(errOut, "local CLI setting") {
		t.Errorf("get server -p should be refused: code=%d out=%s", code, errOut)
	}

	// Non-owner cannot change project settings via CLI and writes no audit entry.
	editorUser, err := s.svc.CreateUser(context.Background(), s.me, core.CreateUserInput{
		Username: "ed", Email: "ed@example.com", Password: "correct horse battery",
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := s.svc.SetMember(context.Background(), s.me, key, editorUser.Username, "editor"); err != nil {
		t.Fatalf("SetMember: %v", err)
	}
	edTok, _, err := s.svc.CreateAPIToken(context.Background(), &core.Actor{User: editorUser}, "ed", false, 0)
	if err != nil {
		t.Fatalf("CreateAPIToken: %v", err)
	}
	beforeEditorAudit := len(func() []*core.AuditRecord {
		p, _ := s.svc.ListAudit(context.Background(), s.me, core.AuditQuery{Project: key, Category: core.AuditSettings, Limit: 50})
		return p.Entries
	}())
	t.Setenv("WAYPOINT_TOKEN", edTok)
	if _, code := s.run("settings", "set", "pr_overlap_reconcile", "off", "-p", key); code == 0 {
		t.Error("editor succeeded in changing project settings via CLI")
	}
	afterEditorAudit, _ := s.svc.ListAudit(context.Background(), s.me, core.AuditQuery{Project: key, Category: core.AuditSettings, Limit: 50})
	if len(afterEditorAudit.Entries) != beforeEditorAudit {
		t.Errorf("rejected editor wrote an audit entry: before=%d after=%d", beforeEditorAudit, len(afterEditorAudit.Entries))
	}
	s.asHuman()

	// 6. Local CLI settings work through both `wp settings` and `wp settings cli` (and `wp config`),
	// masking tokens in JSON and reporting token_cleared when changing server.
	s.wp("settings", "set", "project", key)
	if out = s.wp("settings", "get", "project"); strings.TrimSpace(out) != key {
		t.Errorf("settings get project = %q, want %q", out, key)
	}
	if out = s.wp("settings", "cli", "get", "project"); strings.TrimSpace(out) != key {
		t.Errorf("settings cli get project = %q, want %q", out, key)
	}
	if out = s.wp("config", "get", "project"); strings.TrimSpace(out) != key {
		t.Errorf("config get project = %q, want %q", out, key)
	}
	secretTok := "wp_secret_1234567890_fulltoken"
	t.Setenv("WAYPOINT_TOKEN", "")
	setTokJSON := s.wp("settings", "set", "token", secretTok, "--json")
	if strings.Contains(setTokJSON, secretTok) || !strings.Contains(setTokJSON, "wp_secret_12…") || !strings.Contains(setTokJSON, `"token_set": true`) {
		t.Errorf("set token --json should mask token: %s", setTokJSON)
	}
	getTokJSON := s.wp("settings", "get", "token", "--json")
	if strings.Contains(getTokJSON, secretTok) || !strings.Contains(getTokJSON, "wp_secret_12…") || !strings.Contains(getTokJSON, `"token_set": true`) {
		t.Errorf("get token --json should mask token: %s", getTokJSON)
	}
	cliShowJSON := s.wp("settings", "cli", "--json")
	if strings.Contains(cliShowJSON, secretTok) || !strings.Contains(cliShowJSON, "wp_secret_12…") || !strings.Contains(cliShowJSON, `"token_set": true`) {
		t.Errorf("settings cli --json should mask token: %s", cliShowJSON)
	}
	cfgShowJSON := s.wp("config", "--json")
	if strings.Contains(cfgShowJSON, secretTok) || !strings.Contains(cfgShowJSON, "wp_secret_12…") || !strings.Contains(cfgShowJSON, `"token_set": true`) {
		t.Errorf("config --json should mask token: %s", cfgShowJSON)
	}
	srvChangeJSON := s.wp("config", "set", "server", "https://other.example.com", "--json")
	if !strings.Contains(srvChangeJSON, `"token_cleared": true`) {
		t.Errorf("config set server --json should report token_cleared=true: %s", srvChangeJSON)
	}
	clearedTokJSON := s.wp("settings", "get", "token", "--json")
	if !strings.Contains(clearedTokJSON, `"value": ""`) || !strings.Contains(clearedTokJSON, `"token_set": false`) {
		t.Errorf("unset token --json should report empty string and token_set=false: %s", clearedTokJSON)
	}
	// Clear local CLI project setting.
	s.wp("settings", "set", "project")
	if out = s.wp("settings", "cli", "--json"); !strings.Contains(out, `"project": ""`) {
		t.Errorf("settings cli --json after clear: %s", out)
	}
}

func TestCLISettingsReviewAndAuditFixes(t *testing.T) {
	s := newSessionEnv(t)
	key := s.project.Key

	// 1. Scoped token with issues.read + projects.manage (no agents.read) can set
	// stalled_jobs with both complete JSON and partial overlays (6743.1).
	scopedTok, _, err := s.svc.CreateToken(context.Background(), s.me, core.TokenSpec{
		Name:        "settings-only",
		Permissions: []core.Permission{core.PermIssuesRead, core.PermProjectsManage},
	})
	if err != nil {
		t.Fatalf("CreateToken scoped: %v", err)
	}
	t.Setenv("WAYPOINT_TOKEN", scopedTok)
	out := s.wp("settings", "set", "stalled_jobs", `{"off":false,"min_age":30,"quiet":15,"skip_timeout":60,"early":10,"cold_wake":60,"fixed":false}`, "-p", key)
	if !strings.Contains(out, `"min_age":30`) {
		t.Errorf("scoped full stalled_jobs set: %s", out)
	}
	out = s.wp("settings", "set", "stalled_jobs", `{"min_age":22}`, "-p", key)
	if !strings.Contains(out, `"min_age":22`) || !strings.Contains(out, `"quiet":15`) {
		t.Errorf("scoped partial stalled_jobs overlay: %s", out)
	}

	// 2. Full JSON skips GET /stalled-jobs completely, while API/500 failures
	// inside def.parse (default_status_id & partial stalled_jobs) exit with code 1
	// rather than being misclassified as usage errors (exit code 2) (6743.1, 6743.2).
	var gotStalledGET int
	fakeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/v1/projects":
			_, _ = w.Write([]byte(`[{"key":"ACME","name":"Acme","matched_by":"key"}]`))
		case r.Method == "GET" && r.URL.Path == "/api/v1/projects/ACME":
			http.Error(w, `{"error":"database unavailable"}`, http.StatusInternalServerError)
		case r.Method == "GET" && r.URL.Path == "/api/v1/projects/ACME/stalled-jobs":
			gotStalledGET++
			http.Error(w, `{"error":"stalled policy backend unavailable"}`, http.StatusInternalServerError)
		case r.Method == "PATCH" && r.URL.Path == "/api/v1/projects/ACME":
			_, _ = w.Write([]byte(`{"key":"ACME","name":"Acme","settings":{"stalled_jobs":{"off":false,"min_age":35,"quiet":15,"skip_timeout":60,"early":10,"cold_wake":60,"fixed":false}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fakeSrv.Close)

	t.Run("def.parse HTTP errors exit 1 and full stalled_jobs skips GET", func(t *testing.T) {
		t.Setenv("WAYPOINT_SERVER", fakeSrv.URL)
		t.Setenv("WAYPOINT_TOKEN", "wp_fake_tok")
		out, code := s.run("settings", "set", "stalled_jobs", `{"off":false,"min_age":35,"quiet":15,"skip_timeout":60,"early":10,"cold_wake":60,"fixed":false}`, "-p", "ACME")
		if code != 0 || !strings.Contains(out, `"min_age":35`) || gotStalledGET != 0 {
			t.Errorf("full stalled_jobs should skip GET /stalled-jobs: code=%d gets=%d out=%s", code, gotStalledGET, out)
		}
		if errOut, code := s.run("settings", "set", "default_status_id", "Done", "-p", "ACME"); code != 1 || strings.Contains(errOut, "usage:") {
			t.Errorf("default_status_id 500 inside def.parse: code=%d want 1, out=%s", code, errOut)
		}
		if errOut, code := s.run("settings", "set", "stalled_jobs", `{"min_age":20}`, "-p", "ACME"); code != 1 || strings.Contains(errOut, "usage:") || gotStalledGET != 1 {
			t.Errorf("partial stalled_jobs 500 inside def.parse: code=%d want 1, gets=%d, out=%s", code, gotStalledGET, errOut)
		}
	})

	// 3. `wp settings set project <lowercase>` reports the uppercased value written to config (6743.3).
	setProjJSON := s.wp("settings", "set", "project", strings.ToLower(key), "--json")
	var setProj struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal([]byte(setProjJSON), &setProj); err != nil {
		t.Fatalf("unmarshal set project --json: %v\n%s", err, setProjJSON)
	}
	if setProj.Value != key {
		t.Errorf("settings set project --json value = %q, want %q", setProj.Value, key)
	}
	setProjText := s.wp("config", "set", "project", strings.ToLower(key))
	if !strings.Contains(setProjText, "project = "+key) {
		t.Errorf("config set project text = %q, want %q", setProjText, "project = "+key)
	}

	// 4. `wp settings get agent` and `wp settings cli get agent` match `wp settings cli`
	// when the agent is detected from harness env with no explicit config (c12142).
	t.Setenv("WAYPOINT_AGENT", "")
	t.Setenv("CLAUDECODE", "1")
	s.wp("settings", "set", "agent") // clear any explicit config
	var agentGet, cliAgentGet struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal([]byte(s.wp("settings", "get", "agent", "--json")), &agentGet); err != nil {
		t.Fatalf("unmarshal settings get agent: %v", err)
	}
	if err := json.Unmarshal([]byte(s.wp("settings", "cli", "get", "agent", "--json")), &cliAgentGet); err != nil {
		t.Fatalf("unmarshal settings cli get agent: %v", err)
	}
	var cliAll struct {
		Agent string `json:"agent"`
	}
	if err := json.Unmarshal([]byte(s.wp("settings", "cli", "--json")), &cliAll); err != nil {
		t.Fatalf("unmarshal settings cli: %v", err)
	}
	if agentGet.Value != "anthropic/claude-code" || cliAgentGet.Value != cliAll.Agent || cliAll.Agent != "anthropic/claude-code" {
		t.Errorf("detected agent mismatch: get=%q cli-get=%q cli=%q", agentGet.Value, cliAgentGet.Value, cliAll.Agent)
	}
	t.Setenv("WAYPOINT_AGENT", "none")
	if out := strings.TrimSpace(s.wp("settings", "get", "agent")); out != "" {
		t.Errorf("WAYPOINT_AGENT=none settings get agent = %q, want empty", out)
	}
}
