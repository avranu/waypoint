package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGuardStatsReport(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	lines := strings.Join([]string{
		`{"time":"2026-11-26T10:00:00Z","mode":"deny","rule":"install","reason":"installing software","matched":"npx tsc"}`,
		`{"time":"2026-11-26T11:00:00Z","mode":"deny","rule":"install","reason":"installing software","matched":"npx tsc"}`,
		`{"time":"2026-11-25T09:00:00Z","mode":"deny","rule":"repo","reason":"writing outside repo","matched":"/tmp/foo"}`,
		`{"time":"2026-10-01T09:00:00Z","mode":"deny","rule":"download","reason":"old entry","matched":"curl example.com"}`,
		`not json at all`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "guard.log"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	rep, err := readGuardStats(dir, 7, 5, now)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total != 3 || rep.Malformed != 1 {
		t.Fatalf("7d total=%d malformed=%d, want 3 and 1", rep.Total, rep.Malformed)
	}
	if len(rep.ByRule) != 2 || rep.ByRule[0].Key != "install" || rep.ByRule[0].Count != 2 {
		t.Fatalf("by_rule = %+v", rep.ByRule)
	}
	text := guardStatsText(rep)
	for _, want := range []string{"last 7 days", "3 entries (deny 3)", "install", "installing software", "npx tsc"} {
		if !strings.Contains(text, want) {
			t.Errorf("text missing %q:\n%s", want, text)
		}
	}

	allRep, err := readGuardStats(dir, 0, 5, now)
	if err != nil {
		t.Fatal(err)
	}
	if allRep.Total != 4 {
		t.Fatalf("all entries total=%d, want 4", allRep.Total)
	}
}

func TestAnalyzeMemoryMDAndHelperBreakdown(t *testing.T) {
	text := "# Memory\n\n| Col A | Col B |\n| ----- | ----- |\n| ----- | ----- |\n| ----- | ----- |\n| ----- | ----- |\n~~~\n- duplicate inside tilde fence should be ignored completely\n- duplicate inside tilde fence should be ignored completely\n~~~\n- Never run full tests locally on this machine\n- Never run full tests locally on this machine\n- Never run full tests locally on this machine\n- Never run full tests locally on this machine\n"
	lines, dupes := analyzeMemoryMD(text)
	if lines != 15 || dupes != 3 {
		t.Fatalf("analyzeMemoryMD = (%d, %d), want (15, 3)", lines, dupes)
	}
	// Verify claudeMemoryPath uses projectDirName (replaces underscores and spaces).
	if p := claudeMemoryPath("/home/user/my_repo dir"); !strings.Contains(p, "-home-user-my-repo-dir") {
		t.Fatalf("claudeMemoryPath = %q, want projectDirName slug", p)
	}

	out := helperStatsText([]helperStat{{
		Check:               "assumptions",
		Runs:                10,
		Done:                10,
		Answered:            4,
		UnansweredFailed:    4,
		UnansweredCancelled: 1,
		Raised:              5,
		Confirmed:           3,
		CostUSD:             1.25,
	}})
	for _, want := range []string{"6 done runs went with a reviewer that didn't answer", "4 reviewer/provider failed", "1 cancelled", "1 retry/other"} {
		if !strings.Contains(out, want) {
			t.Errorf("helperStatsText missing %q:\n%s", want, out)
		}
	}
	retryOnly := helperStatsText([]helperStat{{Check: "assumptions", Runs: 2, Done: 2, Answered: 1}})
	if !strings.Contains(retryOnly, "(1 retry/other)") {
		t.Errorf("pure retry/other breakdown hidden:\n%s", retryOnly)
	}
}

func TestNoDuplicateCommandNamesOrAliases(t *testing.T) {
	linkCommands()
	// Pre-existing shadowed aliases in out-of-scope commands (ls's "search"
	// shadowed by searchCmd; env read's "get" shadowed by env show). Primary
	// command names are never allowlisted and no new alias collisions may land.
	preExistingShadowedAliases := map[string]bool{
		"top-level:search": true,
		"wp env:get":       true,
	}
	var checkList func(scope string, list []*command)
	checkList = func(scope string, list []*command) {
		seenNames := map[string]*command{}
		seenAll := map[string]*command{}
		for _, cmd := range list {
			if cmd.name == "" {
				t.Errorf("%s: command has empty name", scope)
				continue
			}
			if prev, dup := seenNames[cmd.name]; dup {
				t.Errorf("%s: duplicate command name %q (%q and %q)", scope, cmd.name, prev.path(), cmd.path())
			} else {
				seenNames[cmd.name] = cmd
			}
			names := append([]string{cmd.name}, cmd.aliases...)
			local := map[string]bool{}
			for _, n := range names {
				if local[n] {
					t.Errorf("%s: command %q repeats name/alias %q", scope, cmd.path(), n)
				}
				local[n] = true
				if prev, dup := seenAll[n]; dup {
					if !preExistingShadowedAliases[scope+":"+n] {
						t.Errorf("%s: name/alias %q collides between %q and %q", scope, n, prev.path(), cmd.path())
					}
				} else {
					seenAll[n] = cmd
				}
			}
			if len(cmd.subs) > 0 {
				checkList("wp "+cmd.path(), cmd.subs)
			}
		}
	}
	checkList("top-level", commands)

	topOwners := map[string]*command{}
	for _, cmd := range commands {
		topOwners[cmd.name] = cmd
		for _, a := range cmd.aliases {
			if _, exists := topOwners[a]; !exists {
				topOwners[a] = cmd
			}
		}
	}
	for alias, target := range aliases {
		resolved := findCommand(target)
		if resolved == nil {
			t.Errorf("top-level alias %q points to unknown command %q", alias, target)
			continue
		}
		if owner, dup := topOwners[alias]; dup && owner != resolved {
			t.Errorf("top-level alias %q -> %q collides with command %q", alias, resolved.path(), owner.path())
		}
	}
}

func TestRunGuardStatsCommand(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WAYPOINT_CONFIG_DIR", dir)
	t.Setenv("WAYPOINT_SERVER", "")
	t.Setenv("WAYPOINT_TOKEN", "")
	t.Setenv("WP_NO_UPDATE", "1")

	lines := strings.Join([]string{
		`{"time":"2026-11-26T10:00:00Z","mode":"deny","rule":"protected","reason":"editing a protected file","matched":"AGENTS.md"}`,
		`{"time":"2026-11-26T11:00:00Z","mode":"deny","rule":"install","reason":"installing software","matched":"npx tsc"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "guard.log"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := run([]string{"guard", "stats", "--days", "0", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("wp guard stats --json failed (exit %d): stdout=%q stderr=%q", code, out.String(), errb.String())
	}
	var rep guardStatsReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal guard stats json: %v\n%s", err, out.String())
	}
	if rep.Total != 2 {
		t.Fatalf("total = %d, want 2", rep.Total)
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"guard", "stats", "--days", "0"}, &out, &errb); code != 0 {
		t.Fatalf("wp guard stats failed (exit %d): stdout=%q stderr=%q", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "2 entries (deny 2)") || !strings.Contains(out.String(), "AGENTS.md") {
		t.Fatalf("unexpected wp guard stats text:\n%s", out.String())
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"help", "guard"}, &out, &errb); code != 0 {
		t.Fatalf("wp help guard failed (exit %d): %s", code, errb.String())
	}
	for _, want := range []string{"wp guard set", "wp guard lift", "wp guard stats"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("wp help guard missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"help"}, &out, &errb); code != 0 {
		t.Fatalf("wp help failed (exit %d): %s", code, errb.String())
	}
	if got := strings.Count(out.String(), "\n  guard "); got != 1 {
		t.Errorf("wp help lists guard %d times, want 1:\n%s", got, out.String())
	}
	helpText := out.String()
	tasksIdx := strings.Index(helpText, "\nTasks:\n")
	guardIdx := strings.Index(helpText, "\n  guard ")
	setupIdx := strings.Index(helpText, "\nSetup:\n")
	if tasksIdx < 0 || setupIdx < 0 || guardIdx < tasksIdx || guardIdx > setupIdx {
		t.Errorf("expected wp guard under Tasks: (before Setup:), got tasks=%d guard=%d setup=%d", tasksIdx, guardIdx, setupIdx)
	}
}

// Lines an older wp wrote with a secret in clear: doctor reports them, and
// neither doctor nor guard stats prints the secret.
func TestGuardLogOldSecretsReportedNotPrinted(t *testing.T) {
	t.Setenv("WAYPOINT_TOKEN", "")
	dir := t.TempDir()
	now := time.Now().UTC().Format(time.RFC3339)
	lines := `{"time":"` + now + `","rule":"env-change","mode":"deny","reason":"token=OLD_SECRET_1","matched":"curl -u a:OLD_SECRET_2 h","what":"x"}` + "\n"
	old := `{"time":"2020-01-01T00:00:00Z","rule":"sudo","mode":"deny","reason":"r","matched":"m","what":"echo password=\"OLD_SECRET_3\""}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "guard.log"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "guard.log.1"), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	var got []string
	(&cli{dir: dir}).checkGuardLog(func(_, name, format string, args ...any) {
		got = append(got, name+": "+fmt.Sprintf(format, args...))
	})
	out := strings.Join(got, "\n")
	if !strings.Contains(out, "guard log secrets: 2 entries") || strings.Contains(out, "OLD_SECRET") {
		t.Errorf("doctor output:\n%s", out)
	}
	rep, err := readGuardStats(dir, 7, 10, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if text := guardStatsText(rep); rep.Total != 1 || strings.Contains(text, "OLD_SECRET") {
		t.Errorf("guard stats (total %d):\n%s", rep.Total, text)
	}
}

func TestGuardStatsRedactsConfiguredTokenAndDoctorChecksMalformedLines(t *testing.T) {
	const customTok = "opaque_custom_token_without_prefix_98765"
	dir := t.TempDir()
	t.Setenv("WAYPOINT_CONFIG_DIR", dir)
	t.Setenv("WAYPOINT_SERVER", "")
	t.Setenv("WAYPOINT_TOKEN", customTok)
	t.Setenv("WP_NO_UPDATE", "1")

	now := time.Now().UTC().Format(time.RFC3339)
	logLines := strings.Join([]string{
		`{"time":"` + now + `","rule":"sudo","mode":"deny","reason":"bad ` + customTok + `","matched":"sudo echo ` + customTok + `","what":"x"}`,
		`password=MALFORMED_SECRET_1`,
		`not json at all`,
	}, "\n") + "\n"
	rotLines := "corrupt " + customTok + "\n"
	if err := os.WriteFile(filepath.Join(dir, "guard.log"), []byte(logLines), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "guard.log.1"), []byte(rotLines), 0o600); err != nil {
		t.Fatal(err)
	}

	// wp guard stats (text and --json) must scrub the configured token.
	for _, args := range [][]string{
		{"guard", "stats", "--days", "0"},
		{"guard", "stats", "--days", "0", "--json"},
	} {
		var out, errb bytes.Buffer
		if code := run(args, &out, &errb); code != 0 {
			t.Fatalf("wp %v failed (exit %d): stdout=%q stderr=%q", args, code, out.String(), errb.String())
		}
		if strings.Contains(out.String(), customTok) {
			t.Errorf("wp %v leaked configured token:\n%s", args, out.String())
		}
		if !strings.Contains(out.String(), "***") {
			t.Errorf("wp %v missing redacted placeholder:\n%s", args, out.String())
		}
	}

	// Doctor must count the valid entry with customTok plus both malformed
	// secret lines, and skip the benign malformed line ("not json at all").
	var got []string
	(&cli{dir: dir}).checkGuardLog(func(_, name, format string, args ...any) {
		got = append(got, name+": "+fmt.Sprintf(format, args...))
	})
	out := strings.Join(got, "\n")
	if !strings.Contains(out, "guard log secrets: 3 entries") {
		t.Errorf("doctor output did not count 3 secret lines (1 valid + 2 malformed):\n%s", out)
	}
	if strings.Contains(out, customTok) || strings.Contains(out, "MALFORMED_SECRET_1") {
		t.Errorf("doctor output leaked secret:\n%s", out)
	}
}

func TestDoctorGuardLogIgnoresBenignLegacyPayloadsAndScrubsRuleMode(t *testing.T) {
	t.Setenv("WAYPOINT_TOKEN", "")
	dir := t.TempDir()
	now := time.Now().UTC().Format(time.RFC3339)
	lines := strings.Join([]string{
		// Benign pre-v2 entries that must NOT trigger a credential-rotation warning (#11955).
		`{"time":"` + now + `","mode":"deny","rule":"repo","reason":"writing outside repo","matched":"write notes.md","what":"cat <<'EOF' > notes.md\nhello world\nEOF"}`,
		`{"time":"` + now + `","mode":"deny","rule":"download","reason":"fetching","matched":"curl https://example.com","what":"curl -d '{\"name\":\"bob\",\"count\":3}' https://example.com/api"}`,
		`{"time":"` + now + `","mode":"deny","rule":"download","reason":"fetching","matched":"curl https://example.com","what":"curl -F file=@notes.md https://example.com/upload"}`,
		`{"time":"` + now + `","mode":"deny","rule":"root","reason":"running as root","matched":"sudo echo","what":"sudo echo password=\"\""}`,
		`{"time":"` + now + `","mode":"deny","rule":"download","reason":"fetching","matched":"curl","what":"curl -d 'key=value&max_tokens=100&author_name=Bob&private=false' https://example.com/api"}`,
		`{"time":"` + now + `","mode":"deny","rule":"download","reason":"fetching","matched":"curl","what":"curl -H 'Authorization: Bearer' https://example.com"}`,
		`{"time":"` + now + `","mode":"deny","rule":"download","reason":"fetching","matched":"curl","what":"echo cookies: chocolate=1 invite: bob@example.com"}`,
		// Fresh v2 entry: skipped by legacy detector.
		`{"v":2,"time":"` + now + `","mode":"deny","rule":"download","reason":"fetching","matched":"curl https://example.com","what":"curl -H *** https://example.com"}`,
		// Real legacy secret entries (3 expected).
		`{"time":"` + now + `","mode":"deny","rule":"download","reason":"fetching","matched":"curl","what":"curl -H \"Authorization: Bearer real_secret_tok_999\" https://example.com"}`,
		`{"time":"` + now + `","mode":"deny","rule":"download","reason":"fetching","matched":"curl","what":"curl -d '{\"password\": \"JSON_LEGACY_SECRET_1\"}' https://example.com"}`,
		// Corrupt/legacy row with a token embedded in rule and mode fields.
		`{"time":"` + now + `","mode":"token=MODE_SECRET_1","rule":"token=RULE_SECRET_2","reason":"r","matched":"m","what":"x"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "guard.log"), []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	n, err := unredactedGuardLines(dir)
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Fatalf("unredactedGuardLines = %d, want 3 (only real legacy secret rows, not benign heredoc/curl-d/curl-F/empty-quote/benign-keys/v2)", n)
	}

	rep, err := readGuardStats(dir, 7, 20, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	text := guardStatsText(rep)
	for _, secret := range []string{"real_secret_tok_999", "JSON_LEGACY_SECRET_1", "MODE_SECRET_1", "RULE_SECRET_2"} {
		if strings.Contains(text, secret) {
			t.Errorf("wp guard stats text leaked %q:\n%s", secret, text)
		}
	}
}
