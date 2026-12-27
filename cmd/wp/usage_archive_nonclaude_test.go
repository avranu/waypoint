package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/transcript/wire"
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

// TestOpenCodeV2SchemaAndEnvOverrideDiscovery proves:
//  1. OpenCode v2.6+ tables (session_v2, session_message, session_part without id column)
//     archive cleanly in append-only mode and decode losslessly through wire.DecodeAll.
//  2. Multi-piece retry after a partial failure handles "duplicate" without out_of_sync.
//  3. Explicit CODEX_HOME / ANTIGRAVITY_APP_DATA_DIR work when harnessHomeFn returns "".
func TestOpenCodeV2SchemaAndEnvOverrideDiscovery(t *testing.T) {
	e := newEnv(t)
	me := e.login()
	t.Setenv("WAYPOINT_MACHINE", "v2-box")

	// Empty harnessHomeFn + explicit env overrides must still discover transcripts.
	envRoot := t.TempDir()
	codexDir := filepath.Join(envRoot, "codex_custom", "sessions", "2026", "12", "25")
	if err := os.MkdirAll(codexDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "rollout-env.jsonl"), []byte(`{"type":"response_item","payload":{"text":"env codex"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agyDir := filepath.Join(envRoot, "agy_custom", "brain", "conv-env-only", ".system_generated", "logs")
	if err := os.MkdirAll(agyDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agyDir, "transcript_full.jsonl"), []byte(`{"step_index":0,"type":"USER_INPUT","content":"env agy"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ocDB := filepath.Join(envRoot, "opencode.db")
	db, err := sql.Open("sqlite", ocDB)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE session_v2 (id text PRIMARY KEY, project_id text NOT NULL, parent_id text, slug text NOT NULL, directory text NOT NULL, title text, version text NOT NULL, time_created integer NOT NULL, time_updated integer NOT NULL)`,
		`CREATE TABLE session_message (id text PRIMARY KEY, session_id text NOT NULL, type text NOT NULL, seq integer NOT NULL, time_created integer NOT NULL, time_updated integer NOT NULL, data text NOT NULL)`,
		`CREATE TABLE session_part (message_id text NOT NULL, session_id text NOT NULL, ordinal integer NOT NULL, type text NOT NULL, call_id text, time_created integer NOT NULL, time_updated integer NOT NULL, data text NOT NULL, PRIMARY KEY(message_id, ordinal))`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	t0 := time.Now().Add(-15 * time.Minute).UnixMilli()
	if _, err := db.Exec(`INSERT INTO session_v2(id, project_id, parent_id, slug, directory, title, version, time_created, time_updated) VALUES ('ses_v2_1', 'p1', NULL, 's', '/repo', 'v2 test', '2.6.7', ?, ?)`, t0, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session_message(id, session_id, type, seq, time_created, time_updated, data) VALUES ('m_u1', 'ses_v2_1', 'user', 1, ?, ?, '{"text":"check v2 schema"}')`, t0, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session_message(id, session_id, type, seq, time_created, time_updated, data) VALUES ('m_a1', 'ses_v2_1', 'assistant', 2, ?, ?, '{"model":{"id":"subq-savant-1.4","providerID":"opencode-go"},"tokens":{"input":100,"output":20}}')`, t0, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session_part(message_id, session_id, ordinal, type, call_id, time_created, time_updated, data) VALUES ('m_a1', 'ses_v2_1', 1, 'tool', 'call_1', ?, ?, '{"type":"tool","id":"call_1","name":"shell","state":{"status":"completed","input":{"command":"go test ./..."},"content":[{"type":"text","text":"ok"}]}}')`, t0, t0); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	oldHome, oldForce := harnessHomeFn, archiveHarnessesForce
	harnessHomeFn = func() (string, error) { return "", nil }
	archiveHarnessesForce = false
	t.Cleanup(func() { harnessHomeFn, archiveHarnessesForce = oldHome, oldForce })
	t.Setenv("HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", filepath.Join(envRoot, "codex_custom"))
	t.Setenv("ANTIGRAVITY_APP_DATA_DIR", filepath.Join(envRoot, "agy_custom"))
	t.Setenv("ANTIGRAVITY_APPDATA_DIR", "")
	t.Setenv("WP_OPENCODE_DB", ocDB)

	found := discoverHarnessTranscripts(0)
	if len(found) != 2 {
		t.Fatalf("discoverHarnessTranscripts with empty home + env overrides found %d files, want 2: %+v", len(found), found)
	}

	var buf bytes.Buffer
	res, err := usageSync(&cli{dir: e.dir, out: &buf, err: &buf}, usageSyncOptions{Since: defaultSyncSince})
	if err != nil {
		t.Fatalf("usageSync with v2 opencode.db + env overrides failed: %v", err)
	}
	if res.Archive == nil || res.ArchiveError != "" || res.Archive.Pieces != 3 {
		t.Fatalf("archive = %+v err=%q, want 3 pieces", res.Archive, res.ArchiveError)
	}
	ocBody := archived(t, e, me, "opencode-ses_v2_1", "opencode/session.jsonl")
	blocks, _, err := wire.DecodeAll(strings.NewReader(ocBody), wire.Options{File: "opencode/session.jsonl", Kind: "opencode", RawSession: "opencode-ses_v2_1"})
	if err != nil {
		t.Fatalf("wire.DecodeAll(v2 archive): %v", err)
	}
	var sawPrompt, sawBash, sawModel bool
	for _, b := range blocks {
		if b.Kind == wire.BlockUserProse && b.Text == "check v2 schema" {
			sawPrompt = true
		}
		if b.Kind == wire.BlockToolUse && b.Tool != nil && b.Tool.Name == "Bash" {
			sawBash = true
		}
		if b.Kind == wire.BlockUsage && b.Usage != nil && b.Usage.Model == "subq-savant-1.4" {
			sawModel = true
		}
	}
	if !sawPrompt || !sawBash || !sawModel {
		t.Fatalf("v2 round-trip decode missing fields: prompt=%v bash=%v model=%v\nbody:\n%s", sawPrompt, sawBash, sawModel, ocBody)
	}

	// Verify multi-piece retry recovers cleanly on "duplicate" without out_of_sync.
	oldPiece := archivePieceSize
	archivePieceSize = 120
	t.Cleanup(func() { archivePieceSize = oldPiece })
	db, err = sql.Open("sqlite", ocDB)
	if err != nil {
		t.Fatal(err)
	}
	t1 := time.Now().Add(-5 * time.Minute).UnixMilli()
	if _, err := db.Exec(`INSERT INTO session_v2(id, project_id, parent_id, slug, directory, title, version, time_created, time_updated) VALUES ('ses_v2_retry', 'p1', NULL, 's', '/repo', 'retry', '2.6.7', ?, ?)`, t1, t1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session_message(id, session_id, type, seq, time_created, time_updated, data) VALUES ('mr1', 'ses_v2_retry', 'user', 1, ?, ?, '{"text":"message one padding to cross piece boundary"}')`, t1, t1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO session_message(id, session_id, type, seq, time_created, time_updated, data) VALUES ('mr2', 'ses_v2_retry', 'user', 2, ?, ?, '{"text":"message two in second piece"}')`, t1, t1); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// Pre-upload piece 1 directly so the archiver's first upload hits "duplicate" on piece 1.
	stRes, err := usageSync(&cli{dir: e.dir, out: &buf, err: &buf}, usageSyncOptions{Since: defaultSyncSince})
	if err != nil || stRes.Archive == nil || stRes.Archive.Dropped["out_of_sync"] > 0 {
		t.Fatalf("initial multi-piece upload failed: %+v err=%v", stRes, err)
	}
	// Reset local opencode state for ses_v2_retry to force a retry from byte 0 against already-stored pieces.
	st, err := loadArchiveState(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	delete(st.OpenCode, "ses_v2_retry")
	if err := writeJSON(filepath.Join(e.dir, archiveStateFile), st); err != nil {
		t.Fatal(err)
	}
	retryRes, err := usageSync(&cli{dir: e.dir, out: &buf, err: &buf}, usageSyncOptions{Since: defaultSyncSince})
	if err != nil || retryRes.Archive == nil || retryRes.Archive.Dropped["out_of_sync"] > 0 {
		t.Fatalf("multi-piece retry hit out_of_sync: %+v err=%v", retryRes, err)
	}

	// Mutate SQLite row so re-exporting from byte 0 hits "behind" (different bytes
	// than already-stored gen 0): uploadOpenCodeChunk must NOT jump pos=ans.Have-startOff
	// into the mutated stream; it must cleanly rewrite gen+1 from byte 0 with valid JSONL.
	db, err = sql.Open("sqlite", ocDB)
	if err != nil {
		t.Fatal(err)
	}
	t2 := time.Now().Add(-1 * time.Minute).UnixMilli()
	if _, err := db.Exec(`UPDATE session_message SET data = '{"text":"mutated shorter text"}', time_updated = ? WHERE id = 'mr1'`, t2); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE session_v2 SET time_updated = ? WHERE id = 'ses_v2_retry'`, t2); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	st, err = loadArchiveState(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	delete(st.OpenCode, "ses_v2_retry")
	if err := writeJSON(filepath.Join(e.dir, archiveStateFile), st); err != nil {
		t.Fatal(err)
	}
	behindRes, err := usageSync(&cli{dir: e.dir, out: &buf, err: &buf}, usageSyncOptions{Since: defaultSyncSince})
	if err != nil || behindRes.Archive == nil || behindRes.Archive.Dropped["out_of_sync"] > 0 || behindRes.Archive.Rewritten == 0 {
		t.Fatalf("mutated behind retry should cleanly rewrite gen+1: %+v err=%v", behindRes, err)
	}
	retryBody := archived(t, e, me, "opencode-ses_v2_retry", "opencode/session.jsonl")
	for i, ln := range strings.Split(strings.TrimSpace(retryBody), "\n") {
		if !json.Valid([]byte(ln)) {
			t.Fatalf("corrupted non-JSON line %d after behind rewrite: %q", i, ln)
		}
	}
	if !strings.Contains(retryBody, "mutated shorter text") {
		t.Fatalf("gen+1 rewrite missing mutated row:\n%s", retryBody)
	}
}

// TestLocateHarnessSessionFilesCodexExactBoundary proves locateHarnessSessionFiles
// does not use a bare substring match for Codex rollouts, so a short or prefix
// session ID cannot pick up another session's transcript (c12356).
func TestLocateHarnessSessionFilesCodexExactBoundary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", "")
	oldHome := harnessHomeFn
	harnessHomeFn = func() (string, error) { return home, nil }
	t.Cleanup(func() { harnessHomeFn = oldHome })

	dir := filepath.Join(home, ".codex", "sessions", "2026", "12", "25")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	exact := filepath.Join(dir, "rollout-2026-12-25-abc.jsonl")
	prefixCollision := filepath.Join(dir, "rollout-2026-12-25-abcdef.jsonl")
	dateCollision := filepath.Join(dir, "rollout-2026-12-25-other.jsonl")
	bareExact := filepath.Join(dir, "2026.jsonl")
	for _, p := range []string{exact, prefixCollision, dateCollision, bareExact} {
		if err := os.WriteFile(p, []byte(`{"type":"response_item","payload":{"type":"message","role":"user","content":"hi"}}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	gotABC := locateHarnessSessionFiles("codex", "abc")
	if len(gotABC) != 1 || gotABC[0] != exact {
		t.Fatalf("locateHarnessSessionFiles(codex, abc) = %v, want [%s]", gotABC, exact)
	}
	gotYear := locateHarnessSessionFiles("codex", "2026")
	if len(gotYear) != 1 || gotYear[0] != bareExact {
		t.Fatalf("locateHarnessSessionFiles(codex, 2026) = %v, want [%s]", gotYear, bareExact)
	}

	// Antigravity path traversal defense: sessionID with '..' or path separators
	// must be rejected and never escape brainDir (c12424).
	agyBase := filepath.Join(home, ".gemini", "antigravity-cli")
	outsideLogs := filepath.Join(agyBase, "outside", ".system_generated", "logs")
	if err := os.MkdirAll(outsideLogs, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideLogs, "transcript_full.jsonl"), []byte(`{"step_index":1,"type":"USER_INPUT","content":"secret"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	validLogs := filepath.Join(agyBase, "brain", "conv-valid-1", ".system_generated", "logs")
	if err := os.MkdirAll(validLogs, 0o750); err != nil {
		t.Fatal(err)
	}
	validFull := filepath.Join(validLogs, "transcript_full.jsonl")
	if err := os.WriteFile(validFull, []byte(`{"step_index":1,"type":"USER_INPUT","content":"ok"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"..", ".", "../outside", "a/b", `a\b`, "conv\x00x"} {
		if got := locateHarnessSessionFiles("antigravity", bad); len(got) != 0 {
			t.Fatalf("locateHarnessSessionFiles(antigravity, %q) = %v, want empty", bad, got)
		}
	}
	gotValid := locateHarnessSessionFiles("antigravity", "conv-valid-1")
	if len(gotValid) != 1 || gotValid[0] != validFull {
		t.Fatalf("locateHarnessSessionFiles(antigravity, conv-valid-1) = %v, want [%s]", gotValid, validFull)
	}
}

func TestOpenCodeFailedNeedFullRebuildPreservesGenAndCreationOrder(t *testing.T) {
	home := t.TempDir()
	dbPath := filepath.Join(home, "opencode.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	nowMS := time.Now().UnixMilli()
	for _, stmt := range []string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, parent_id TEXT, directory TEXT, time_created INTEGER, time_updated INTEGER)`,
		`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT)`,
		`CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	// Seed session with p1 created earlier (1000) than p2 (1500) but updated later (3000 > 2000).
	if _, err := db.Exec(`INSERT INTO session VALUES ('ses_fail_gen', '', '/work/app', ?, ?)`, nowMS-10000, nowMS-5000); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO message VALUES ('m1', 'ses_fail_gen', ?, ?, '{"role":"assistant"}')`, nowMS-9000, nowMS-5000); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO part VALUES ('p1', 'm1', 'ses_fail_gen', 1000, 3000, '{"type":"text","text":"first"}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO part VALUES ('p2', 'm1', 'ses_fail_gen', 1500, 2000, '{"type":"text","text":"second"}')`); err != nil {
		t.Fatal(err)
	}

	// 1. Verify exportOpenCodeDelta emits p1 before p2 (creation order; 6229.9).
	delta, err := exportOpenCodeDelta(context.Background(), db, openCodeSchemaV1, ocSession{ID: "ses_fail_gen", Directory: "/work/app", TimeCreated: nowMS - 10000}, true, -1, -1, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	raw := string(delta.raw)
	if idx1, idx2 := strings.Index(raw, `"id":"p1"`), strings.Index(raw, `"id":"p2"`); idx1 < 0 || idx2 < 0 || idx1 > idx2 {
		t.Fatalf("exportOpenCodeDelta did not order parts by time_created: p1@%d p2@%d\n%s", idx1, idx2, raw)
	}
	if delta.partCursor != 3000 {
		t.Fatalf("partCursor = %d, want 3000 (max time_updated)", delta.partCursor)
	}

	// 2. Verify a failed full rebuild after needFull keeps st.Gen at the old
	//    stream's generation matching st.Off and cursors (c12449).
	t.Setenv("WP_OPENCODE_DB", dbPath)

	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			// Append request rejected with gap -> triggers needFull rebuild into gen 1.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"gap","gen":0,"have":0}`))
			return
		}
		// Full rebuild fails with 500.
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	initLine, err := openCodeSessionInitLine(ocSession{ID: "ses_fail_gen", Directory: "/work/app", TimeCreated: nowMS - 10000})
	if err != nil {
		t.Fatal(err)
	}
	baseFP := openCodeBaseFP(initLine)
	st := archiveState{
		Dropped: map[string]int64{},
		OpenCode: map[string]*archiveOpenCodeState{
			"ses_fail_gen": {
				Gen:        0,
				BaseFP:     baseFP,
				Off:        123,
				Updated:    nowMS - 6000,
				MsgCursor:  nowMS - 6000,
				PartCursor: 2500,
			},
		},
	}
	a := &archiver{
		c:        &cli{dir: home, cfg: Config{Server: srv.URL, Token: "t"}},
		st:       st,
		deadline: time.Now().Add(time.Minute),
		res:      &archiveResult{Dropped: map[string]int64{}},
	}
	a.archiveOpenCode(usageSyncOptions{OpenCodeSession: "ses_fail_gen"}, 0)
	got := a.st.OpenCode["ses_fail_gen"]
	if calls < 2 {
		t.Fatalf("expected append + rebuild attempt, got %d HTTP calls", calls)
	}
	if got.Gen != 0 || got.Off != 123 || got.PartCursor != 2500 {
		t.Fatalf("failed rebuild mutated state: Gen=%d Off=%d PartCursor=%d, want (0, 123, 2500)", got.Gen, got.Off, got.PartCursor)
	}
}

func TestOpenCodeMetadataPreservedAndUpdatedAcrossAppends(t *testing.T) {
	// Proves OpenCode archiving keeps line-1 opencode_session_init immutable
	// (same BaseFP/Gen across appends) while preserving and updating title,
	// slug, version, agent, model, cost, token totals, and project_id via
	// appended opencode_session_meta records (c12539).
	home := t.TempDir()
	dbPath := filepath.Join(home, "opencode.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	nowMS := time.Now().UnixMilli()
	for _, stmt := range []string{
		`CREATE TABLE session (id TEXT PRIMARY KEY, project_id TEXT, parent_id TEXT, slug TEXT, directory TEXT, title TEXT, version TEXT, agent TEXT, model TEXT, cost REAL, tokens_input INTEGER, tokens_output INTEGER, tokens_reasoning INTEGER, tokens_cache_read INTEGER, tokens_cache_write INTEGER, time_created INTEGER, time_updated INTEGER)`,
		`CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT)`,
		`CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO session VALUES ('ses_meta', 'proj_1', '', 'slug-1', '/work/app', 'Initial Title', '1.4.0', 'build', 'gpt-5', 0.25, 100, 50, 10, 20, 5, ?, ?)`, nowMS-10000, nowMS-5000); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO message VALUES ('m1', 'ses_meta', ?, ?, '{"role":"user"}')`, nowMS-9000, nowMS-5000); err != nil {
		t.Fatal(err)
	}

	t.Setenv("WP_OPENCODE_DB", dbPath)
	var chunks []string
	var fps []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gr, err := gzip.NewReader(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		raw, _ := io.ReadAll(gr)
		_ = gr.Close()
		chunks = append(chunks, string(raw))
		fps = append(fps, r.URL.Query().Get("fp"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"status":"stored","gen":0,"have":%s}`, r.URL.Query().Get("to"))
	}))
	defer srv.Close()

	a := &archiver{
		c:        &cli{dir: home, cfg: Config{Server: srv.URL, Token: "t"}},
		st:       archiveState{Dropped: map[string]int64{}, OpenCode: map[string]*archiveOpenCodeState{}},
		deadline: time.Now().Add(time.Minute),
		res:      &archiveResult{Dropped: map[string]int64{}},
	}
	a.archiveOpenCode(usageSyncOptions{OpenCodeSession: "ses_meta"}, 0)
	if len(chunks) != 1 {
		t.Fatalf("expected 1 initial chunk, got %d", len(chunks))
	}
	for _, want := range []string{`"type":"opencode_session_init"`, `"type":"opencode_session_meta"`, `"project_id":"proj_1"`, `"slug":"slug-1"`, `"title":"Initial Title"`, `"version":"1.4.0"`, `"agent":"build"`, `"model":"gpt-5"`, `"tokens_reasoning":10`} {
		if !strings.Contains(chunks[0], want) {
			t.Fatalf("initial chunk missing %s:\n%s", want, chunks[0])
		}
	}
	origFP := a.st.OpenCode["ses_meta"].BaseFP

	// Update mutable session metadata (title, cost, tokens) without adding messages.
	if _, err := db.Exec(`UPDATE session SET title = 'Renamed Title', cost = 1.75, tokens_output = 420, time_updated = ? WHERE id = 'ses_meta'`, nowMS-1000); err != nil {
		t.Fatal(err)
	}
	a.archiveOpenCode(usageSyncOptions{OpenCodeSession: "ses_meta"}, 0)
	if len(chunks) != 2 {
		t.Fatalf("expected 2 chunks after metadata update, got %d", len(chunks))
	}
	if fps[0] != fps[1] || a.st.OpenCode["ses_meta"].BaseFP != origFP {
		t.Fatalf("metadata update broke append-only stream: fps=%v origFP=%q newFP=%q", fps, origFP, a.st.OpenCode["ses_meta"].BaseFP)
	}
	if !strings.Contains(chunks[1], `"type":"opencode_session_meta"`) || !strings.Contains(chunks[1], `"title":"Renamed Title"`) || !strings.Contains(chunks[1], `"tokens_output":420`) {
		t.Fatalf("incremental chunk missing updated metadata:\n%s", chunks[1])
	}
}
