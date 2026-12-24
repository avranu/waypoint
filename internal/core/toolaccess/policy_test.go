package toolaccess

import (
	"strings"
	"testing"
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
