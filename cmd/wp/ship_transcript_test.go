package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFlushShipTranscriptUploadsActiveSessionFile(t *testing.T) {
	var transcriptPosts atomic.Int32
	var gotSession, gotFile, gotKind string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/usage/transcript":
			transcriptPosts.Add(1)
			gotSession = r.URL.Query().Get("session")
			gotFile = r.URL.Query().Get("file")
			gotKind = r.URL.Query().Get("kind")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"stored","have":128,"gen":0}`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/usage"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accepted":1}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	claudeRoot := t.TempDir()
	projDir := filepath.Join(claudeRoot, "projects", "demo")
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	sessFile := filepath.Join(projDir, "ship-sess-1.jsonl")
	line := `{"type":"assistant","timestamp":"2026-12-09T08:00:00Z","message":{"content":[{"type":"tool_use","id":"t1","name":"Edit","input":{"file_path":"internal/core/foo.go"}}]}}` + "\n"
	if err := os.WriteFile(sessFile, []byte(line), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	t.Setenv("CLAUDE_CONFIG_DIR", claudeRoot)
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok-test")
	t.Setenv("WAYPOINT_AGENT", "anthropic/claude-opus-5-5")
	t.Setenv("WAYPOINT_SESSION", "ship-sess-1")
	t.Setenv("WAYPOINT_TRANSCRIPT", sessFile)
	t.Setenv("WAYPOINT_RUNNER_JOB", "")

	c, err := newCLI(&strings.Builder{}, &strings.Builder{})
	if err != nil {
		t.Fatalf("newCLI: %v", err)
	}

	c.flushShipTranscript()
	if got := transcriptPosts.Load(); got == 0 {
		t.Fatalf("expected flushShipTranscript to upload active session transcript, got 0 posts")
	}
	if gotSession != "ship-sess-1" || gotFile != "main" || gotKind != "main" {
		t.Fatalf("claude upload identity = (session=%q, file=%q, kind=%q), want (ship-sess-1, main, main)", gotSession, gotFile, gotKind)
	}

	// Runner jobs must skip flushing (their scoped token is refused by /usage/transcript).
	before := transcriptPosts.Load()
	t.Setenv("WAYPOINT_RUNNER_JOB", "42")
	c.flushShipTranscript()
	if transcriptPosts.Load() != before {
		t.Fatalf("runner job must not call transcript upload during flushShipTranscript")
	}
}

func TestFlushShipTranscriptUploadsCodexOnlyFilesUnderHarnessIdentity(t *testing.T) {
	var gotSession, gotFile, gotKind string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/usage/transcript":
			gotSession = r.URL.Query().Get("session")
			gotFile = r.URL.Query().Get("file")
			gotKind = r.URL.Query().Get("kind")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"stored","have":128,"gen":0}`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/usage"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accepted":1}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	codexHome := t.TempDir()
	sessDir := filepath.Join(codexHome, "sessions", "2026", "12", "09")
	if err := os.MkdirAll(sessDir, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	sessFile := filepath.Join(sessDir, "rollout-2026-12-09T08-00-00-01950000-0000-7000-8000-000000000001.jsonl")
	line := `{"timestamp":"2026-12-09T08:00:00Z","type":"response_item","payload":{"type":"function_call","call_id":"c1","name":"shell_command","arguments":"{\"command\":\"go test ./...\"}"}}` + "\n"
	if err := os.WriteFile(sessFile, []byte(line), 0o600); err != nil {
		t.Fatalf("write codex transcript: %v", err)
	}

	t.Setenv("CODEX_HOME", codexHome)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok-test")
	t.Setenv("WAYPOINT_AGENT", "openai/gpt-5.4")
	t.Setenv("WAYPOINT_SESSION", "01950000-0000-7000-8000-000000000001")
	t.Setenv("WAYPOINT_TRANSCRIPT", sessFile)
	t.Setenv("WAYPOINT_RUNNER_JOB", "")

	c, err := newCLI(&strings.Builder{}, &strings.Builder{})
	if err != nil {
		t.Fatalf("newCLI: %v", err)
	}

	c.flushShipTranscript()
	if !strings.HasPrefix(gotSession, "codex-") || !strings.HasSuffix(gotSession, "01950000-0000-7000-8000-000000000001") {
		t.Fatalf("codex OnlyFiles session = %q, want codex-...-01950000-0000-7000-8000-000000000001", gotSession)
	}
	if gotFile != "codex/main.jsonl" || gotKind != "codex" {
		t.Fatalf("codex OnlyFiles (file, kind) = (%q, %q), want (codex/main.jsonl, codex)", gotFile, gotKind)
	}
}

func TestFlushShipTranscriptUploadsAntigravityBySessionAndHandlesBusyRetryAndTimeout(t *testing.T) {
	var transcriptPosts atomic.Int32
	var gotSession, gotFile, gotKind string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/usage/transcript":
			transcriptPosts.Add(1)
			gotSession = r.URL.Query().Get("session")
			gotFile = r.URL.Query().Get("file")
			gotKind = r.URL.Query().Get("kind")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"stored","have":128,"gen":0}`))
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/usage"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accepted":1}`))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()

	// Set up an Antigravity transcript under $HOME/.gemini/antigravity/brain/<conv>/.system_generated/logs/transcript_full.jsonl
	// and verify activeShipTranscriptPath discovers it via antigravityTranscriptOfSession without WAYPOINT_TRANSCRIPT.
	fakeHome := t.TempDir()
	origHomeFn := harnessHomeFn
	harnessHomeFn = func() (string, error) { return fakeHome, nil }
	t.Cleanup(func() { harnessHomeFn = origHomeFn })

	convID := "conv-agy-1936"
	logsDir := filepath.Join(fakeHome, ".gemini", "antigravity", "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(logsDir, 0o700); err != nil {
		t.Fatalf("mkdir agy logs: %v", err)
	}
	agyFile := filepath.Join(logsDir, "transcript_full.jsonl")
	line := `{"type":"PLANNER_RESPONSE","step_index":1,"timestamp":"2026-12-09T08:00:00Z","thinking":"check fail without fix"}` + "\n"
	if err := os.WriteFile(agyFile, []byte(line), 0o600); err != nil {
		t.Fatalf("write agy transcript: %v", err)
	}

	cfgDir := t.TempDir()
	t.Setenv("HOME", fakeHome)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_CONFIG_DIR", cfgDir)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok-test")
	t.Setenv("WAYPOINT_AGENT", "google/antigravity")
	t.Setenv("WAYPOINT_SESSION", convID)
	t.Setenv("WAYPOINT_TRANSCRIPT", "")
	t.Setenv("WAYPOINT_RUNNER_JOB", "")

	// 1. Busy-then-succeed retry: hold usage-sync.lock briefly, release after 100ms.
	lockPath := filepath.Join(cfgDir, "usage-sync.lock")
	unlock1, ok := tryLock(lockPath, 15*time.Minute)
	if !ok {
		t.Fatalf("tryLock 1 failed")
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		unlock1()
	}()

	var errBuf strings.Builder
	c, err := newCLI(&strings.Builder{}, &errBuf)
	if err != nil {
		t.Fatalf("newCLI: %v", err)
	}
	c.flushShipTranscript()
	if transcriptPosts.Load() == 0 {
		t.Fatalf("expected busy retry to succeed after lock release; stderr=%q", errBuf.String())
	}
	if gotSession != "agy-"+convID || gotFile != "antigravity/transcript_full.jsonl" || gotKind != "antigravity" {
		t.Fatalf("antigravity upload identity = (%q, %q, %q), want (agy-%s, antigravity/transcript_full.jsonl, antigravity)", gotSession, gotFile, gotKind, convID)
	}

	// 2. Lock held past shipTranscriptFlushTimeout: exits promptly and emits stderr note.
	origTimeout := shipTranscriptFlushTimeout
	shipTranscriptFlushTimeout = 200 * time.Millisecond
	t.Cleanup(func() { shipTranscriptFlushTimeout = origTimeout })

	unlock2, ok := tryLock(lockPath, 15*time.Minute)
	if !ok {
		t.Fatalf("tryLock 2 failed")
	}
	defer unlock2()
	errBuf.Reset()
	start := time.Now()
	c.flushShipTranscript()
	if time.Since(start) > 2*time.Second {
		t.Fatalf("flushShipTranscript exceeded bounded timeout")
	}
	if !strings.Contains(errBuf.String(), "timed out waiting for archive lock") {
		t.Fatalf("expected stderr timeout note, got %q", errBuf.String())
	}
}
