package toolaccess

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/db"
)

func level(l Level) *Level { return &l }

func TestDefaultsFollowTheTask(t *testing.T) {
	p := Resolve(Settings{})
	for _, c := range []struct {
		model, effort string
		ssh           bool
	}{
		{"claude-opus-5-6", "high", true}, {"claude-opus-5-6", "xhigh", true}, {"claude-opus-5-6", "medium", false}, {"claude-opus-5-6", "", false},
		{"claude-opus-4-8-high", "", true}, {"opus", "max", true}, {"us.anthropic.claude-opus-5-6-v1:0", "high", true},
		{"gemini-4-neon-high", "", true}, {"gemini-4-neon-medium", "", true}, {"gemini-4-neon-low", "", false}, {"Gemini 4 Neon", "medium", true},
		{"gemini-4-pro-high", "", false}, {"deepseek-v4.1", "max", false}, {"openrouter/deepseek/deepseek-r2", "max", false},
		{"claude-sonnet-5-6", "max", false}, {"some-new-model", "max", false}, {"", "max", false},
	} {
		if d := p.Tool(SSH).Decide(c.model, c.effort); d.Allowed != c.ssh {
			t.Errorf("ssh for %q at %q: %+v", c.model, c.effort, d)
		}
	}
	for _, tool := range p.Tools {
		if tool.ID != SSH && tool.Limited() {
			t.Errorf("%s is limited before anyone chose so", tool.ID)
		}
	}
}

func TestTheMostSpecificModelWins(t *testing.T) {
	tool := ToolPolicy{Levels: map[string]Level{Other: Never, "claude": Any, "opus": "high", "opus 5": "medium", "opus 5 6": "low", "gemini": "max", "flash": Any}}
	for model, want := range map[string]string{
		"claude-opus-5-6": "opus 5 6", "claude-opus-5-5": "opus 5", "claude-opus-4-5": "opus", "claude-haiku-5-5": "claude",
		"gemini-4-flash": "flash", "gemini-4-pro": "gemini", "gpt-6": Other,
	} {
		if d := tool.Decide(model, "high"); d.Key != want {
			t.Errorf("%s matched %q, want %q", model, d.Key, want)
		}
	}
	line := ToolPolicy{Levels: map[string]Level{Other: Never, ModelKey("Claude 5"): Any}}
	for model, want := range map[string]bool{"claude-opus-5-6": true, "claude-sonnet-5-6": true, "claude-opus-4-5": false, "claude-3-5-sonnet": false, "gpt-5": false} {
		if d := line.Decide(model, ""); d.Allowed != want {
			t.Errorf("Claude 5 for %s: %+v", model, d)
		}
	}
	for in, want := range map[string]string{"Gemini Neon": "neon", "claude-opus-5-6": "opus 5 6", "Opus 5.6": "opus 5 6", "claude": "claude", "other": Other, "  ": ""} {
		if got := ModelKey(in); got != want {
			t.Errorf("ModelKey(%q) = %q, want %q", in, got, want)
		}
	}
	if got := ModelLabel("opus 5 6"); got != "Opus 5.6" {
		t.Errorf("label %q", got)
	}
}

func TestApply(t *testing.T) {
	var s Settings
	must := func(in Change) {
		t.Helper()
		if err := apply(&s, in); err != nil {
			t.Fatal(err)
		}
	}
	refuse := func(in Change, want string) {
		t.Helper()
		if err := apply(&s, in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: %v, want %q", in, err, want)
		}
	}
	must(Change{Tool: "ssh", Model: "Haiku", Level: level(Any)})
	if p := Resolve(s); !p.Tool(SSH).Decide("claude-haiku-5-5", "").Allowed || p.Tool(SSH).Decide("claude-sonnet-5-6", "max").Allowed {
		t.Error("only haiku should have changed")
	}
	must(Change{Tool: "ssh", Model: "haiku"})
	if len(s.Levels) != 0 {
		t.Errorf("a reset model is still stored: %+v", s)
	}
	must(Change{Tool: "AWS storage", Add: []string{"/usr/bin/aws  s3", "mcp__aws__*"}})
	must(Change{Tool: "aws-storage", Model: "other", Level: level(Never)})
	p := Resolve(s)
	if len(p.ByCommand("aws", []string{"--profile", "x", "s3", "ls"})) != 1 || len(p.ByCommand("aws", []string{"ec2"})) != 0 || len(p.ByName("mcp__aws__put")) != 2 {
		t.Errorf("custom tool matching: %+v", p.Tool("aws-storage"))
	}
	// c12457 / 6884.6: custom command words must match as the leading subcommand
	// sequence, not an unrelated later option value or argument.
	if len(p.ByCommand("aws", []string{"ec2", "describe-instances", "--query", "s3"})) != 0 {
		t.Errorf("unrelated ec2 --query s3 matched aws s3")
	}
	if len(p.ByCommand("aws", []string{"--profile", "x", "ec2", "describe-instances", "--query", "s3"})) != 0 {
		t.Errorf("unrelated --profile x ec2 --query s3 matched aws s3")
	}
	if len(p.ByCommand("aws", []string{"--profile=x", "s3", "cp"})) != 1 || len(p.ByCommand("aws", []string{"--debug", "s3", "ls"})) != 1 {
		t.Errorf("leading flag forms failed to match aws s3")
	}
	must(Change{Tool: "GCloud SSH", Add: []string{"gcloud compute ssh"}})
	must(Change{Tool: "gcloud-ssh", Model: "other", Level: level(Never)})
	p = Resolve(s)
	if len(p.ByCommand("gcloud", []string{"--project", "p", "compute", "ssh", "web1"})) != 1 {
		t.Errorf("gcloud --project p compute ssh did not match")
	}
	if len(p.ByCommand("gcloud", []string{"compute", "instances", "list", "--filter", "ssh"})) != 0 {
		t.Errorf("gcloud compute instances list --filter ssh falsely matched gcloud compute ssh")
	}
	must(Change{Tool: "GCloud SSH", Remove: true})
	must(Change{Tool: "Foo max", Add: []string{"Terraform", "NotebookEdit", "Read"}})
	p = Resolve(s)
	if len(p.ByCommand("terraform", []string{"apply"})) != 1 || len(p.ByCommand("read", nil)) != 0 || len(p.ByName("NotebookEdit")) != 1 || len(p.ByName("Read")) != 1 {
		t.Errorf("custom matching: %+v", p.Tool("foo-max"))
	}
	must(Change{Tool: "Foo max", Remove: true})
	refuse(Change{Tool: "ssh", Remove: true}, "own tools")
	refuse(Change{Tool: "SSH", Add: []string{"x"}}, "choose another name")
	refuse(Change{Tool: "nope", Model: "opus", Level: level(Any)}, "no tool")
	refuse(Change{Tool: "ssh", Model: "opus", Level: level("huge")}, "a level is one of")
	refuse(Change{Tool: "ssh", Level: level(Any)}, "name a model")
	refuse(Change{Tool: "web", Autopilot: new(bool)}, "only for ssh")
	refuse(Change{Tool: "x", Add: []string{"rm | sh"}}, "plain command")
	must(Change{Tool: "AWS storage", Remove: true})
	if len(s.Custom) != 0 || len(s.Levels) != 0 {
		t.Errorf("left behind: %+v", s)
	}
}

func TestApplyBoundsAndReplace(t *testing.T) {
	var s Settings
	// Text length bounds (maxText = 80).
	long := strings.Repeat("a", maxText+1)
	if err := apply(&s, Change{Tool: long, Add: []string{"terraform"}}); err == nil {
		t.Error("expected error for tool label > maxText")
	}
	if err := apply(&s, Change{Tool: "Custom", Add: []string{long}}); err == nil {
		t.Error("expected error for match > maxText")
	}
	if err := apply(&s, Change{Tool: "ssh", Model: long, Level: level(Any)}); err == nil {
		t.Error("expected error for model > maxText")
	}

	// Match count bound (maxMatches = 30).
	tooManyMatches := make([]string, maxMatches+1)
	for i := range tooManyMatches {
		tooManyMatches[i] = fmt.Sprintf("cmd%d", i)
	}
	if err := apply(&s, Change{Tool: "Many", Add: tooManyMatches}); err == nil {
		t.Error("expected error for matches > maxMatches")
	}

	// Model count bound (maxModels = 60).
	for i := range maxModels {
		if err := apply(&s, Change{Tool: "ssh", Model: fmt.Sprintf("model%d", i), Level: level(Any)}); err != nil {
			t.Fatalf("model %d: %v", i, err)
		}
	}
	if err := apply(&s, Change{Tool: "ssh", Model: "model-overflow", Level: level(Any)}); err == nil {
		t.Error("expected error for models > maxModels")
	}

	// Custom tool count bound (maxCustom = 30) and in-place replace branch.
	for i := range maxCustom {
		if err := apply(&s, Change{Tool: fmt.Sprintf("Tool %d", i), Add: []string{fmt.Sprintf("bin%d", i)}}); err != nil {
			t.Fatalf("custom %d: %v", i, err)
		}
	}
	if err := apply(&s, Change{Tool: "Tool overflow", Add: []string{"bin-overflow"}}); err == nil {
		t.Error("expected error for custom tools > maxCustom")
	}
	// Replacing an existing custom tool at the cap updates it in place.
	if err := apply(&s, Change{Tool: "Tool 0", Add: []string{"bin0-new", "mcp__new__*"}}); err != nil {
		t.Fatalf("replace existing custom tool at cap: %v", err)
	}
	if len(s.Custom) != maxCustom {
		t.Fatalf("len(Custom) = %d, want %d", len(s.Custom), maxCustom)
	}
	if got := s.Custom[0].Covers; got != "bin0-new, mcp__new__*" {
		t.Errorf("replaced Covers = %q, want %q", got, "bin0-new, mcp__new__*")
	}

	// Serialized resolved policy at max bounds stays small for per-call hook reads.
	raw, err := json.Marshal(Resolve(s))
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > 128<<10 {
		t.Errorf("max-bounds policy JSON unexpectedly large: %d bytes", len(raw))
	}
}

func TestStoreCorruptSettingsReturnsError(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	k := &kernel.Kernel{DB: d}
	st := NewStore(k)
	if _, err := d.W.ExecContext(ctx, `INSERT INTO users(id, username, email, created_at, updated_at) VALUES (1, 'alice', 'alice@example.com', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.W.ExecContext(ctx, `INSERT INTO tool_access_settings(user_id, settings, updated_at) VALUES (1, '{not-json', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Policy(ctx, 1); err == nil {
		t.Error("expected error for corrupt tool_access_settings JSON")
	}
}

func TestMakerWideOverridesAndInheritedView(t *testing.T) {
	// Setting "ssh claude never" supersedes Waypoint's default opus/fable entries.
	s := Settings{Levels: map[string]map[string]Level{SSH: {"claude": Never}}}
	p := Resolve(s)
	for _, model := range []string{"claude-opus-5-6", "claude-fable-5-6", "claude-sonnet-5-6", "claude-haiku-5-5"} {
		if d := p.Tool(SSH).Decide(model, "max"); d.Allowed || d.Key != "claude" {
			t.Errorf("ssh claude never for %s: %+v", model, d)
		}
	}
	if !p.Tool(SSH).Decide("gemini-4-neon-medium", "").Allowed {
		t.Error("ssh claude never unexpectedly blocked gemini-4-neon")
	}
	// Explicit family override alongside maker-wide setting still wins.
	s.Levels[SSH]["opus"] = "max"
	p = Resolve(s)
	if !p.Tool(SSH).Decide("claude-opus-5-6", "max").Allowed || p.Tool(SSH).Decide("claude-fable-5-6", "max").Allowed {
		t.Error("explicit opus:max with claude:never should allow opus max and deny fable")
	}
	// Setting "ssh gemini never" supersedes default neon:medium.
	sGem := Settings{Levels: map[string]map[string]Level{SSH: {"gemini": Never}}}
	if d := Resolve(sGem).Tool(SSH).Decide("gemini-4-neon-high", ""); d.Allowed || d.Key != "gemini" {
		t.Errorf("ssh gemini never for neon: %+v", d)
	}

	// Inherited rows in view() agree with hook Decide() for maker-level rules.
	sView := Settings{Levels: map[string]map[string]Level{
		Web: {"gemini": Never},
		SSH: {"claude": Any, "opus 5 6": Never},
	}}
	v := view(sView)
	findRow := func(toolID, modelKey string) Row {
		t.Helper()
		for _, tv := range v.Tools {
			if tv.ID != toolID {
				continue
			}
			for _, r := range tv.Rows {
				if r.Model == modelKey {
					return r
				}
			}
		}
		t.Fatalf("row %s/%s not found", toolID, modelKey)
		return Row{}
	}
	neonWeb := findRow(Web, "neon")
	if !neonWeb.Inherited || neonWeb.Level != Never || neonWeb.InheritedFrom != "Gemini (others)" {
		t.Errorf("web/neon row = %+v, want inherited Never from Gemini (others)", neonWeb)
	}
	sonnetSSH := findRow(SSH, "sonnet")
	if !sonnetSSH.Inherited || sonnetSSH.Level != Any || sonnetSSH.InheritedFrom != "Claude" {
		t.Errorf("ssh/sonnet row = %+v, want inherited Any from Claude", sonnetSSH)
	}
	opus56 := findRow(SSH, "opus 5 6")
	if !opus56.Custom || opus56.Inherited || opus56.Level != Never {
		t.Errorf("ssh/opus 5 6 row = %+v, want custom non-inherited Never", opus56)
	}

	// View.Policy() round-trips Resolve(s) exactly.
	if got, want := v.Policy(), Resolve(sView); !reflect.DeepEqual(got, want) {
		t.Errorf("View.Policy() mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}
