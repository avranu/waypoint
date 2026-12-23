package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/db"
	"git.jmann.me/claude/waypoint/internal/testnet"
)

// Tests here don't reach the network (WP-1065).
func TestMain(m *testing.M) { os.Exit(testnet.Run(m)) }

// WAYPOINT_TRANSCRIPT_MAX_MB caps the transcript archive: unset or 0 is no
// cap, and a value that is not a count warns and means no cap rather than a
// cap nobody asked for (audit 1218.50).
func TestTranscriptMaxMB(t *testing.T) {
	for in, want := range map[string]int{"": 0, "0": 0, "2048": 2048, "-5": 0, "lots": 0} {
		t.Setenv("WAYPOINT_TRANSCRIPT_MAX_MB", in)
		if got := transcriptMaxMB(slog.New(slog.NewTextHandler(io.Discard, nil))); got != want {
			t.Errorf("%q: %d, want %d", in, got, want)
		}
	}
}

// The archive's directory: off and none keep none, unset sits next to the
// database, anything else is the path given (audit 1233.18).
func TestTranscriptDir(t *testing.T) {
	db := filepath.Join("data", "waypoint.db")
	for in, want := range map[string]string{
		"off":          "",
		"none":         "",
		"":             filepath.Join("data", "transcripts"),
		"/srv/archive": "/srv/archive",
	} {
		t.Setenv("WAYPOINT_TRANSCRIPT_DIR", in)
		if got := transcriptDir(db); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestRunBackupCLI(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "waypoint.db")
	if d, err := db.OpenFresh(context.Background(), dbPath); err != nil {
		t.Fatal(err)
	} else if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	backups := filepath.Join(dir, "backups")
	t.Setenv("WAYPOINT_DB", dbPath)
	if err := os.MkdirAll(backups, 0o750); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for i, name := range []string{"pre-deploy-v0.1.0.db", "pre-deploy-v0.1.1.db", "pre-deploy-v0.1.2.db", "pre-deploy-v0.1.3.db"} {
		p := filepath.Join(backups, name)
		if err := os.WriteFile(p, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := base.Add(time.Duration(i) * time.Hour)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(backups, "pre-deploy-v0.1.4.db")
	if err := runBackup(context.Background(), []string{
		"--check-space", "--headroom-mb", "1",
		"--prune-prefix", "pre-deploy-", "--keep", "3", "--unique",
		out,
	}); err != nil {
		t.Fatalf("runBackup: %v", err)
	}
	entries, err := os.ReadDir(backups)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	want := []string{"pre-deploy-v0.1.2.db", "pre-deploy-v0.1.3.db", "pre-deploy-v0.1.4.db"}
	if !slices.Equal(names, want) {
		t.Errorf("backups = %v, want %v", names, want)
	}
	if err := runBackup(context.Background(), []string{"--keep", "3", out}); err == nil {
		t.Error("expected --keep without --prune-prefix to fail")
	}
	// 2^43 MiB would wrap to a negative byte count and read as "automatic".
	err = runBackup(context.Background(), []string{"--headroom-mb", "8796093022208", filepath.Join(backups, "huge.db")})
	if err == nil || !strings.Contains(err.Error(), "--headroom-mb") {
		t.Errorf("huge --headroom-mb: err = %v, want it refused", err)
	}
}

func TestPreDeployBackupKeep(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for value, want := range map[string]int{"": 3, "10": 10, "1": 1, "0": 3, "-2": 3, "ten": 3} {
		t.Setenv("WAYPOINT_DEPLOY_BACKUP_KEEP", value)
		if got := preDeployBackupKeep(log); got != want {
			t.Errorf("preDeployBackupKeep(%q) = %d, want %d", value, got, want)
		}
	}
}

func TestChatURL(t *testing.T) {
	var logs strings.Builder
	log := slog.New(slog.NewTextHandler(&logs, nil))

	for in, want := range map[string]string{
		"":                                   "",
		"   ":                                "",
		"https://chat.waypoint.example.com":  "https://chat.waypoint.example.com",
		"https://chat.waypoint.example.com/": "https://chat.waypoint.example.com",
		"http://localhost:3773":              "http://localhost:3773",
		"http://127.0.0.1:3773":              "http://127.0.0.1:3773",
		"http://[::1]:3773":                  "",
		"http://chat.example.com":            "",
		"javascript:alert(1)":                "",
		"https://user:pass@chat.example.com": "",
		"https://chat.example.com/subpath":   "",
	} {
		logs.Reset()
		t.Setenv("WAYPOINT_CHAT_URL", in)
		got := chatURL(log)
		if got != want {
			t.Errorf("chatURL(%q) = %q, want %q", in, got, want)
		}
		if strings.TrimSpace(in) != "" && want == "" && !strings.Contains(logs.String(), "WAYPOINT_CHAT_URL") {
			t.Errorf("chatURL(%q): expected startup warning, got %q", in, logs.String())
		}
	}

	// Rejected URLs may contain embedded credentials or pasted pairing tokens;
	// startup warnings must never echo those secrets into logs (audit 2765.3).
	for _, tc := range []struct {
		in     string
		secret string
	}{
		{"https://user:hunter2@chat.example.com", "hunter2"},
		{"https://sekrettoken@chat.example.com", "sekrettoken"},
		{"https://chat.example.com/pair#token=pairsecret99", "pairsecret99"},
		{"https://user:badpass@bad host.example.com", "badpass"},
	} {
		logs.Reset()
		t.Setenv("WAYPOINT_CHAT_URL", tc.in)
		if got := chatURL(log); got != "" {
			t.Errorf("chatURL(%q) = %q, want empty", tc.in, got)
		}
		if strings.Contains(logs.String(), tc.secret) {
			t.Errorf("chatURL warning leaked secret %q in %q", tc.secret, logs.String())
		}
	}
}

// WAYPOINT_FABLE_ESCALATE_UNTIL reaches the server: it says at start when the
// temporary Fable escalation ends, says nothing when it is off, and warns of a
// value it can't read, which turns it off (WP-2405).
func TestFableEscalateUntilEnvWiring(t *testing.T) {
	checkEscalateUntilEnvWiring(t, "WAYPOINT_FABLE_ESCALATE_UNTIL", "fable")
}

// WAYPOINT_NEON_ESCALATE_UNTIL reaches the server independently of Fable: it
// says at start when the temporary pre-reset Neon escalation ends, says nothing
// when it is off, and warns of a value it can't read, which turns it off (WP-2500).
func TestNeonEscalateUntilEnvWiring(t *testing.T) {
	checkEscalateUntilEnvWiring(t, "WAYPOINT_NEON_ESCALATE_UNTIL", "neon")
}

func checkEscalateUntilEnvWiring(t *testing.T, envKey, modelWord string) {
	t.Helper()
	hasEscalationLog := func(out string) bool {
		for line := range strings.SplitSeq(out, "\n") {
			low := strings.ToLower(line)
			if strings.Contains(low, modelWord) && strings.Contains(low, "escalation") && strings.Contains(line, "level=INFO") {
				return true
			}
		}
		return false
	}
	hasWarnForKey := func(out, val string) int {
		n := 0
		for line := range strings.SplitSeq(out, "\n") {
			if strings.Contains(line, "level=WARN") && strings.Contains(line, envKey) && strings.Contains(line, "value="+val) {
				n++
			}
		}
		return n
	}
	for _, val := range []string{"2099-01-01T00:00:00Z", "off", "not-a-date"} {
		t.Run(val, func(t *testing.T) {
			t.Setenv("WAYPOINT_DB", filepath.Join(t.TempDir(), "waypoint.db"))
			t.Setenv(envKey, val)
			var logs strings.Builder
			_, d, err := open(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = d.Close() }()
			out := logs.String()
			switch val {
			case "2099-01-01T00:00:00Z":
				if !hasEscalationLog(out) || !strings.Contains(out, "until=2099-01-01T00:00:00.000Z") || strings.Contains(out, envKey) {
					t.Errorf("logged %q, want %s escalation info with until=2099-01-01T00:00:00.000Z and no %s warning", out, modelWord, envKey)
				}
			case "off":
				if hasEscalationLog(out) || strings.Contains(out, envKey) {
					t.Errorf("logged %q, want no %s escalation info or %s warning", out, modelWord, envKey)
				}
			case "not-a-date":
				if hasEscalationLog(out) || hasWarnForKey(out, val) != 1 {
					t.Errorf("logged %q, want exactly one WARN for %s=%s and no escalation info", out, envKey, val)
				}
			}
		})
	}
}
