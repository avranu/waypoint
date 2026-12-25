package main

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// TestNonClaudeHostSyncAndSubagentTagging proves that a host with no Claude
// Code directory (claudeDir == "" / no ~/.claude) still runs usageSync,
// archives Codex/Antigravity/OpenCode transcripts, and structurally tags
// Antigravity and OpenCode subagents.
func TestNonClaudeHostSyncAndSubagentTagging(t *testing.T) {
	e := newEnv(t)
	me := e.login()
	t.Setenv("WAYPOINT_MACHINE", "noclaude-box")

	// Empty HOME and CLAUDE_CONFIG_DIR so claudeDir("") returns ""!
	home := t.TempDir()
	t.Setenv("HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "")
	t.Setenv("ANTIGRAVITY_APPDATA_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("WP_OPENCODE_DB", "")

	oldHome, oldForce := harnessHomeFn, archiveHarnessesForce
	harnessHomeFn = func() (string, error) { return home, nil }
	archiveHarnessesForce = false
	t.Cleanup(func() { harnessHomeFn, archiveHarnessesForce = oldHome, oldForce })

	if got := claudeDir(""); got != "" {
		t.Fatalf("expected claudeDir('') == '', got %q", got)
	}

	// 1. Antigravity subagent with parent_conversation_id in conversation_summaries.db
	agyRoot := filepath.Join(home, ".gemini", "antigravity-cli")
	agySubLogs := filepath.Join(agyRoot, "brain", "conv-sub-1", ".system_generated", "logs")
	if err := os.MkdirAll(agySubLogs, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agySubLogs, "transcript_full.jsonl"), []byte(`{"step_index":0,"type":"USER_INPUT","content":"subagent task"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	csdb, err := sql.Open("sqlite", filepath.Join(agyRoot, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := csdb.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT, workspace_uris TEXT, parent_conversation_id TEXT, agent_name TEXT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := csdb.Exec(`INSERT INTO conversation_summaries VALUES ('conv-sub-1', 'sub', '[]', 'conv-parent-1', 'research')`); err != nil {
		t.Fatal(err)
	}
	_ = csdb.Close()

	// 2. Codex transcript
	codexDir := filepath.Join(home, ".codex", "sessions", "2026", "12", "25")
	if err := os.MkdirAll(codexDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "rollout-2026-12-25-019d792c-3d21-7a91-b3c1-445566778899.jsonl"),
		[]byte(`{"type":"response_item","payload":{"type":"message","role":"user","content":"hello from codex"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. OpenCode child session (parent_id != '')
	ocDir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(ocDir, 0o750); err != nil {
		t.Fatal(err)
	}
	ocDB := filepath.Join(ocDir, "opencode.db")
	db, err := sql.Open("sqlite", ocDB)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE session (id text PRIMARY KEY, project_id text NOT NULL, parent_id text, slug text NOT NULL, directory text NOT NULL, title text NOT NULL, version text NOT NULL, agent text, model text, cost real DEFAULT 0 NOT NULL, tokens_input integer DEFAULT 0 NOT NULL, tokens_output integer DEFAULT 0 NOT NULL, tokens_reasoning integer DEFAULT 0 NOT NULL, tokens_cache_read integer DEFAULT 0 NOT NULL, tokens_cache_write integer DEFAULT 0 NOT NULL, time_created integer NOT NULL, time_updated integer NOT NULL)`,
		`CREATE TABLE message (id text PRIMARY KEY, session_id text NOT NULL, time_created integer NOT NULL, time_updated integer NOT NULL, data text NOT NULL)`,
		`CREATE TABLE part (id text PRIMARY KEY, message_id text NOT NULL, session_id text NOT NULL, time_created integer NOT NULL, time_updated integer NOT NULL, data text NOT NULL)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	t0 := time.Now().Add(-15 * time.Minute).UnixMilli()
	if _, err := db.Exec(`INSERT INTO session(id, project_id, parent_id, slug, directory, title, version, time_created, time_updated) VALUES ('ses_child', 'p1', 'ses_parent', 's', '/repo', 'sub', '1.0', ?, ?)`, t0, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO message(id, session_id, time_created, time_updated, data) VALUES ('m1', 'ses_child', ?, ?, '{"role":"user"}')`, t0, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO part(id, message_id, session_id, time_created, time_updated, data) VALUES ('p1', 'm1', 'ses_child', ?, ?, '{"type":"text","text":"subagent prompt"}')`, t0, t0); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// Run usageSync with Dir="" (as runner syncUsage does on a non-Claude host).
	var buf bytes.Buffer
	res, err := usageSync(&cli{dir: e.dir, out: &buf, err: &buf}, usageSyncOptions{Since: defaultSyncSince, Inventory: true})
	if err != nil {
		t.Fatalf("usageSync on non-Claude host failed: %v", err)
	}
	if res.Archive == nil || res.ArchiveError != "" || res.Archive.Pieces != 3 {
		t.Fatalf("archive = %+v err=%q, want 3 pieces", res.Archive, res.ArchiveError)
	}

	// Verify structural subagent kinds via TranscriptFiles.
	agyFiles, err := e.svc.TranscriptFiles(context.Background(), me, core.TranscriptQuery{Session: "agy-conv-sub-1"})
	if err != nil || len(agyFiles) != 1 || agyFiles[0].Kind != "antigravity_subagent" {
		t.Fatalf("antigravity subagent files = %+v, err=%v; want kind=antigravity_subagent", agyFiles, err)
	}
	ocFiles, err := e.svc.TranscriptFiles(context.Background(), me, core.TranscriptQuery{Session: "opencode-ses_child"})
	if err != nil || len(ocFiles) != 1 || ocFiles[0].Kind != "opencode_subagent" {
		t.Fatalf("opencode subagent files = %+v, err=%v; want kind=opencode_subagent", ocFiles, err)
	}
	if got := archived(t, e, me, "codex-rollout-2026-12-25-019d792c-3d21-7a91-b3c1-445566778899", "codex/main.jsonl"); !strings.Contains(got, "hello from codex") {
		t.Fatalf("codex archive missing: %s", got)
	}
}

// TestKeepTranscriptsNonClaudeDrivers proves keepTranscripts locates and uploads
// Antigravity, Codex, and OpenCode transcripts by driver session ID without
// requiring a Claude project directory or leaking into Claude's session_ids.
func TestKeepTranscriptsNonClaudeDrivers(t *testing.T) {
	e := newEnv(t)
	me := e.login()
	t.Setenv("WAYPOINT_MACHINE", "runner-box")

	home := t.TempDir()
	t.Setenv("HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", "")
	t.Setenv("ANTIGRAVITY_APPDATA_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("WP_OPENCODE_DB", "")

	oldHome := harnessHomeFn
	harnessHomeFn = func() (string, error) { return home, nil }
	t.Cleanup(func() { harnessHomeFn = oldHome })

	// Seed Antigravity + Codex + OpenCode transcripts for specific driver session IDs.
	agyLogs := filepath.Join(home, ".gemini", "antigravity-cli", "brain", "agy-job-42", ".system_generated", "logs")
	if err := os.MkdirAll(agyLogs, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyLogs, "transcript_full.jsonl"), []byte(`{"step_index":0,"type":"USER_INPUT","content":"agy job"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	codexUUID := "019d792c-3d21-7a91-b3c1-aaaaaaaaaaaa"
	codexDir := filepath.Join(home, ".codex", "sessions", "2026", "12", "25")
	if err := os.MkdirAll(codexDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "rollout-2026-12-25-"+codexUUID+".jsonl"),
		[]byte(`{"type":"response_item","payload":{"type":"message","role":"user","content":"codex job"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ocDir := filepath.Join(home, ".local", "share", "opencode")
	if err := os.MkdirAll(ocDir, 0o750); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(ocDir, "opencode.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE session (id text PRIMARY KEY, project_id text NOT NULL, parent_id text, slug text NOT NULL, directory text NOT NULL, title text NOT NULL, version text NOT NULL, agent text, model text, cost real DEFAULT 0 NOT NULL, tokens_input integer DEFAULT 0 NOT NULL, tokens_output integer DEFAULT 0 NOT NULL, tokens_reasoning integer DEFAULT 0 NOT NULL, tokens_cache_read integer DEFAULT 0 NOT NULL, tokens_cache_write integer DEFAULT 0 NOT NULL, time_created integer NOT NULL, time_updated integer NOT NULL)`,
		`CREATE TABLE message (id text PRIMARY KEY, session_id text NOT NULL, time_created integer NOT NULL, time_updated integer NOT NULL, data text NOT NULL)`,
		`CREATE TABLE part (id text PRIMARY KEY, message_id text NOT NULL, session_id text NOT NULL, time_created integer NOT NULL, time_updated integer NOT NULL, data text NOT NULL)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	nowMS := time.Now().UnixMilli()
	if _, err := db.Exec(`INSERT INTO session(id, project_id, slug, directory, title, version, time_created, time_updated) VALUES ('oc-job-7', 'p1', 's', '/repo', 'job', '1.0', ?, ?)`, nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO message(id, session_id, time_created, time_updated, data) VALUES ('m1', 'oc-job-7', ?, ?, '{"role":"user"}')`, nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO part(id, message_id, session_id, time_created, time_updated, data) VALUES ('p1', 'm1', 'oc-job-7', ?, ?, '{"type":"text","text":"opencode job"}')`, nowMS, nowMS); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	var out bytes.Buffer
	p := newTestProc(t)
	p.c = &cli{dir: e.dir, out: &out, err: &out}

	for _, tc := range []struct {
		cli, sid, wantSess, wantFile, wantBody string
	}{
		{"antigravity", "agy-job-42", "agy-agy-job-42", "antigravity/transcript_full.jsonl", "agy job"},
		{"codex", codexUUID, "codex-rollout-2026-12-25-" + codexUUID, "codex/main.jsonl", "codex job"},
		{"opencode", "oc-job-7", "opencode-oc-job-7", "opencode/session.jsonl", "opencode job"},
	} {
		o := p.keepTranscripts(context.Background(), keepRun(time.Minute), agentJob{CLI: tc.cli}, filepath.Join(t.TempDir(), "job1-1"), time.Now(), &cliDriver{sessionID: tc.sid}, outcome{State: "done"})
		res, _ := o.Result.(map[string]any)
		if res["session_id"] != tc.sid {
			t.Fatalf("%s: session_id = %v, want %q", tc.cli, res["session_id"], tc.sid)
		}
		if slices.Contains(anyStringSlice(res["session_ids"]), tc.sid) {
			t.Fatalf("%s: non-Claude session_id leaked into Claude session_ids: %v", tc.cli, res["session_ids"])
		}
		if got := archived(t, e, me, tc.wantSess, tc.wantFile); !strings.Contains(got, tc.wantBody) {
			t.Fatalf("%s: archived transcript = %q, want %q", tc.cli, got, tc.wantBody)
		}
	}
}
