package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/hostmanifest"
)

func sampleDoctorDocument(hostname string) *hostmanifest.Document {
	lvl := "x86-64-v3"
	shm := uint64(1 << 30)
	return &hostmanifest.Document{
		SchemaVersion: hostmanifest.SchemaVersion,
		Tool:          hostmanifest.SourceDoctor,
		Version:       "0.1.0",
		CollectedAt:   1798761600,
		Redacted:      false,
		HostManifest: hostmanifest.Manifest{
			Hostname: hostname,
			Role:     "staging",
			Tier:     "staging",
			OS: hostmanifest.OSInfo{
				Name:           "Ubuntu",
				Version:        "24.04.2 LTS",
				ID:             "ubuntu",
				Kernel:         "6.8.0-51-generic",
				Virtualization: "kvm",
			},
			Hardware: hostmanifest.HardwareInfo{
				Arch:              "x86_64",
				CPUModel:          "Intel Xeon Gold 6148",
				CPUCores:          8,
				X86_64Level:       &lvl,
				MemTotalBytes:     40 << 30,
				MemAvailableBytes: 24 << 30,
			},
			Mounts: []hostmanifest.MountCapability{
				{
					Path:           "/mnt/Vodun",
					FSType:         "xfs",
					TotalBytes:     300 << 30,
					AvailBytes:     180 << 30,
					UsedPercent:    40.0,
					FastStorage:    true,
					ReflinkCapable: true,
				},
				{
					Path:        "/",
					FSType:      "ext4",
					TotalBytes:  144 << 30,
					AvailBytes:  52 << 30,
					UsedPercent: 63.9,
				},
			},
			CacheDirs: []hostmanifest.CacheDirInfo{
				{Name: "uv", Path: "/home/agent/.cache/uv", Exists: true},
				{Name: "pnpm", Path: "/home/agent/.cache/pnpm", ResolvedPath: "/mnt/Vodun/.pnpm-store", Exists: true},
				{Name: "missing", Path: "/home/agent/.cache/none", Exists: false},
			},
			Tools: map[string]hostmanifest.ToolCapability{
				"rg":  {Available: true, Path: "/usr/bin/rg", OnNonIntSSHPath: true},
				"bun": {Available: true, Path: "/home/agent/.bun/bin/bun", OnNonIntSSHPath: false},
			},
			Services: hostmanifest.ServiceCapabilities{
				DockerSocket: true,
				TmuxServer:   true,
				SystemdUser:  true,
				Detected:     []string{"dockerd", "t3", "waypoint"},
			},
			Browser: hostmanifest.BrowserCapability{
				Healthy:        true,
				DevShmBytes:    &shm,
				PortalOverride: true,
				Binaries:       []hostmanifest.BrowserBinary{{Name: "chromium", Path: "/usr/bin/chromium"}},
			},
			Conventions: hostmanifest.HostConventions{
				BackgroundDevServer: hostmanifest.DefaultBackgroundDevServer,
				TargetCPUBaseline:   hostmanifest.DefaultTargetCPUBaseline,
			},
			EnvVarNames: []string{"OPENAI_API_KEY", "SECRET_TOKEN=leaked-value"},
		},
	}
}

func TestHostManifestHookCacheLifecycle(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WP_HOST_MANIFEST", "")

	now := time.Date(2026, 12, 31, 22, 0, 0, 0, time.UTC)
	oldNow := hostManifestNow
	oldCollect := hostManifestCollectFn
	oldStart, oldExe := backgroundStart, selfExe
	t.Cleanup(func() {
		hostManifestNow = oldNow
		hostManifestCollectFn = oldCollect
		backgroundStart, selfExe = oldStart, oldExe
	})
	hostManifestNow = func() time.Time { return now }
	selfExe = func() (string, error) { return "/usr/local/bin/wp", nil }

	var bgStarts [][]string
	backgroundStart = func(exe string, args ...string) bool {
		bgStarts = append(bgStarts, args)
		return true
	}

	host := currentHostManifestHostname()
	if host == "" {
		host = "testbox"
	}

	var collectCalls []bool
	hostManifestCollectFn = func(ctx context.Context, opts hostmanifest.CollectOpts) (*hostmanifest.Document, string, error) {
		collectCalls = append(collectCalls, opts.SkipDoctor)
		doc := sampleDoctorDocument(host)
		if opts.SkipDoctor {
			doc.Tool = hostmanifest.SourceFallback
			return doc, hostmanifest.SourceFallback, nil
		}
		return doc, hostmanifest.SourceDoctor, nil
	}

	var out bytes.Buffer
	c, err := newCLI(&out, &out)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Cold cache: uses non-blocking fallback (SkipDoctor=true) and spawns background refresh.
	got := c.hostManifestForHook()
	if !strings.Contains(got, host) || !strings.Contains(got, hostmanifest.DefaultBackgroundDevServer) {
		t.Fatalf("cold hook manifest missing essentials:\n%s", got)
	}
	if strings.Contains(got, "OPENAI_API_KEY") || strings.Contains(got, "leaked-value") {
		t.Fatalf("hook manifest leaked env var info:\n%s", got)
	}
	if len(collectCalls) != 1 || !collectCalls[0] {
		t.Fatalf("expected 1 SkipDoctor=true fallback call, got %v", collectCalls)
	}
	if len(bgStarts) != 1 || !slices.Equal(bgStarts[0], []string{"host-manifest", "--refresh", "--quiet"}) {
		t.Fatalf("expected 1 background refresh, got %v", bgStarts)
	}

	// 2. Refresh cache synchronously via `wp host-manifest --refresh --quiet`.
	if err := hostManifestRun(c, []string{"--refresh", "--quiet"}); err != nil {
		t.Fatal(err)
	}
	if len(collectCalls) != 2 || collectCalls[1] {
		t.Fatalf("expected synchronous doctor probe on --refresh, got %v", collectCalls)
	}

	// 3. Fresh cache (<15m): zero collect calls, zero background spawns.
	now = now.Add(5 * time.Minute)
	cached := c.hostManifestForHook()
	if !strings.Contains(cached, "sysadmin-doctor") || !strings.Contains(cached, "/mnt/Vodun") {
		t.Fatalf("fresh cached manifest unexpected:\n%s", cached)
	}
	if len(collectCalls) != 2 || len(bgStarts) != 1 {
		t.Fatalf("fresh cache hit should not probe or spawn: collects=%v bg=%v", collectCalls, bgStarts)
	}

	// 4. Stale cache (15m..24h): returns cached immediately and triggers ONE throttled background refresh.
	now = now.Add(20 * time.Minute)
	stale1 := c.hostManifestForHook()
	stale2 := c.hostManifestForHook()
	if stale1 != cached || stale2 != cached {
		t.Fatalf("stale-while-revalidate should serve cached immediately")
	}
	if len(collectCalls) != 2 {
		t.Fatalf("stale hook should not block on synchronous probe: %v", collectCalls)
	}
	if len(bgStarts) != 2 {
		t.Fatalf("expected exactly 1 throttled background refresh during cooldown, got %d (%v)", len(bgStarts), bgStarts)
	}

	// 5. After cooldown expires (2m+), another stale hit triggers refresh again.
	now = now.Add(3 * time.Minute)
	_ = c.hostManifestForHook()
	if len(bgStarts) != 3 {
		t.Fatalf("expected refresh after cooldown, got %d", len(bgStarts))
	}

	// 6. Hostname mismatch invalidates cached entry (e.g. cloned VM or shared home dir).
	badEntry := c.readHostManifestCache()
	if badEntry == nil {
		t.Fatal("expected readable cache before mismatch test")
	}
	badEntry.Document.HostManifest.Hostname = "other-host-clone"
	c.writeHostManifestCache(badEntry)
	if c.readHostManifestCache() != nil {
		t.Fatal("cache with different hostname must be ignored")
	}

	// 7. WP_HOST_MANIFEST=0 disables delivery completely.
	t.Setenv("WP_HOST_MANIFEST", "0")
	if got := c.hostManifestForHook(); got != "" {
		t.Fatalf("expected empty manifest when WP_HOST_MANIFEST=0, got %q", got)
	}
}

func TestHostManifestCLICommandAndJSON(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WP_HOST_MANIFEST", "")

	oldCollect := hostManifestCollectFn
	t.Cleanup(func() { hostManifestCollectFn = oldCollect })
	host := currentHostManifestHostname()
	if host == "" {
		host = "chiron"
	}
	hostManifestCollectFn = func(ctx context.Context, opts hostmanifest.CollectOpts) (*hostmanifest.Document, string, error) {
		return sampleDoctorDocument(host), hostmanifest.SourceDoctor, nil
	}

	var out bytes.Buffer
	c, err := newCLI(&out, &out)
	if err != nil {
		t.Fatal(err)
	}
	if err := hostManifestRun(c, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Host capabilities (auto-generated via sysadmin-doctor):") ||
		!strings.Contains(out.String(), hostmanifest.DefaultBackgroundDevServer) {
		t.Fatalf("plain output unexpected:\n%s", out.String())
	}

	out.Reset()
	if err := hostManifestRun(c, []string{"--json"}); err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		SchemaVersion uint32                `json:"schema_version"`
		Source        string                `json:"source"`
		Rendered      string                `json:"rendered"`
		HostManifest  hostmanifest.Manifest `json:"host_manifest"`
	}
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("json output invalid: %v\n%s", err, out.String())
	}
	if parsed.SchemaVersion != 1 || parsed.Source != hostmanifest.SourceDoctor || parsed.HostManifest.Hostname != host {
		t.Fatalf("unexpected json payload: %+v", parsed)
	}
	if slices.Contains(parsed.HostManifest.EnvVarNames, "SECRET_TOKEN=leaked-value") {
		t.Fatalf("json output did not sanitize env_var_names: %v", parsed.HostManifest.EnvVarNames)
	}
}

func TestHostManifestDeliveredAcrossAllHarnesses(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WP_HOST_MANIFEST", "")
	t.Setenv(runnerJobEnv, "")
	t.Setenv(runnerReadJobEnv, "")
	t.Setenv(runnerReadOnlyEnv, "")

	oldCollect := hostManifestCollectFn
	oldStart := backgroundStart
	t.Cleanup(func() {
		hostManifestCollectFn = oldCollect
		backgroundStart = oldStart
	})
	backgroundStart = func(string, ...string) bool { return false }

	host := currentHostManifestHostname()
	if host == "" {
		host = "chiron"
	}
	hostManifestCollectFn = func(ctx context.Context, opts hostmanifest.CollectOpts) (*hostmanifest.Document, string, error) {
		return sampleDoctorDocument(host), hostmanifest.SourceDoctor, nil
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"instructions":"SERVER-RULE: follow ADR146."}`))
	}))
	defer srv.Close()
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wpt_test")

	dir := t.TempDir()
	c, err := newCLI(&bytes.Buffer{}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	// Pre-warm cache so hook reads from disk.
	if c.refreshHostManifest() == nil {
		t.Fatal("failed to warm cache")
	}

	// Verify Claude Code startup, compact, and resume.
	claudeStartup := func(source string) string {
		in, _ := json.Marshal(map[string]string{
			"session_id":      "sess-claude-" + source,
			"hook_event_name": "SessionStart",
			"source":          source,
			"cwd":             dir,
		})
		var out bytes.Buffer
		hookClaudeEvent(c, bytes.NewReader(in), &out, false)
		return out.String()
	}
	for _, src := range []string{"startup", "compact"} {
		ctx := sessionStartContext(t, claudeStartup(src))
		if !strings.HasPrefix(ctx, "SERVER-RULE: follow ADR146.") {
			t.Errorf("claude %s: ADR146 instructions must remain first, got:\n%s", src, ctx)
		}
		if !strings.Contains(ctx, "Host capabilities (auto-generated via sysadmin-doctor):") ||
			!strings.Contains(ctx, hostmanifest.DefaultBackgroundDevServer) {
			t.Errorf("claude %s missing host manifest:\n%s", src, ctx)
		}
	}
	resumeCtx := sessionStartContext(t, claudeStartup("resume"))
	if strings.Contains(resumeCtx, "Host capabilities") {
		t.Errorf("claude resume must not duplicate host manifest:\n%s", resumeCtx)
	}

	// Verify non-Claude harnesses via unified hookRun: Antigravity (T3/wp-chat), Codex, Gemini CLI, OpenCode.
	cases := []struct {
		harness string
		payload string
	}{
		{
			harness: "antigravity",
			payload: `{"conversationId":"conv-agy-1","hookEventName":"SessionStart","cwd":"` + filepath.ToSlash(dir) + `"}`,
		},
		{
			harness: "codex",
			payload: `{"session_id":"sess-codex-1","hook_event_name":"SessionStart","source":"startup","cwd":"` + filepath.ToSlash(dir) + `"}`,
		},
		{
			harness: "gemini-cli",
			payload: `{"session_id":"sess-gemini-1","hook_event_name":"SessionStart","source":"startup","cwd":"` + filepath.ToSlash(dir) + `"}`,
		},
		{
			harness: "opencode",
			payload: `{"session_id":"sess-oc-1","hook_event_name":"SessionStart","source":"startup","cwd":"` + filepath.ToSlash(dir) + `"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.harness, func(t *testing.T) {
			adapter := harness.ByName(tc.harness)
			if adapter == nil {
				t.Fatalf("adapter %q not registered", tc.harness)
			}
			var out bytes.Buffer
			hookRun(c, adapter, harness.KindEvent, strings.NewReader(tc.payload), &out, false)
			got := extractHarnessHookContext(t, tc.harness, out.Bytes())
			if !strings.Contains(got, "SERVER-RULE: follow ADR146.") {
				t.Errorf("%s missing ADR146 instructions:\n%s", tc.harness, got)
			}
			if !strings.Contains(got, "Host capabilities") || !strings.Contains(got, hostmanifest.DefaultBackgroundDevServer) {
				t.Errorf("%s missing host manifest:\n%s", tc.harness, got)
			}
		})
	}
}

func extractHarnessHookContext(t *testing.T, harnessName string, raw []byte) string {
	t.Helper()
	switch harnessName {
	case "antigravity":
		var resp struct {
			InjectSteps []struct {
				SystemMessage struct {
					SystemMessage string `json:"systemMessage"`
				} `json:"systemMessage"`
			} `json:"injectSteps"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil || len(resp.InjectSteps) == 0 {
			t.Fatalf("antigravity output invalid: %v\n%s", err, string(raw))
		}
		return resp.InjectSteps[0].SystemMessage.SystemMessage
	case "opencode":
		var resp struct {
			AdditionalContext string `json:"additionalContext"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("opencode output invalid: %v\n%s", err, string(raw))
		}
		return resp.AdditionalContext
	default:
		var resp struct {
			HookSpecificOutput struct {
				AdditionalContext string `json:"additionalContext"`
			} `json:"hookSpecificOutput"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			t.Fatalf("%s output invalid: %v\n%s", harnessName, err, string(raw))
		}
		return resp.HookSpecificOutput.AdditionalContext
	}
}

func TestSessionStartContextBudgetWithHostManifest(t *testing.T) {
	hostBlock := "Host capabilities (auto-generated via sysadmin-doctor):\n- Host: chiron"
	ctx, cut := buildSessionStartContextWithHostTracked("RULE-1", hostBlock, "From the agent kit:\n- note")
	if cut {
		t.Fatalf("unexpected cut on small inputs")
	}
	idxRule := strings.Index(ctx, "RULE-1")
	idxHint := strings.Index(ctx, sessionHint)
	idxHost := strings.Index(ctx, hostBlock)
	idxKit := strings.Index(ctx, "From the agent kit:")
	if !(idxRule >= 0 && idxRule < idxHint && idxHint < idxHost && idxHost < idxKit) {
		t.Fatalf("unexpected section ordering: rule=%d hint=%d host=%d kit=%d", idxRule, idxHint, idxHost, idxKit)
	}

	// Oversized server text must preserve sessionHint and stay within maxSessionContext.
	big, bigCut := buildSessionStartContextWithHostTracked(strings.Repeat("x", maxSessionContext+200), hostBlock, "From the agent kit:\n- note")
	if !bigCut || len(big) > maxSessionContext || !strings.Contains(big, sessionHint) {
		t.Fatalf("oversized budget violation: len=%d cut=%v", len(big), bigCut)
	}
}

func TestKitReportIncludesSanitizedHostManifest(t *testing.T) {
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("WP_HOST_MANIFEST", "")

	oldCollect := hostManifestCollectFn
	oldInstalled, oldAgy, oldHarness := claudeInstalled, antigravityInstalled, harnessInstalledFn
	claudeInstalled = func() bool { return false }
	antigravityInstalled = func() bool { return false }
	harnessInstalledFn = func(harness.Adapter) bool { return false }
	t.Cleanup(func() {
		hostManifestCollectFn = oldCollect
		claudeInstalled, antigravityInstalled, harnessInstalledFn = oldInstalled, oldAgy, oldHarness
	})
	hostManifestCollectFn = func(ctx context.Context, opts hostmanifest.CollectOpts) (*hostmanifest.Document, string, error) {
		return sampleDoctorDocument("chiron"), hostmanifest.SourceDoctor, nil
	}

	var out bytes.Buffer
	c, err := newCLI(&out, &out)
	if err != nil {
		t.Fatal(err)
	}
	rep := c.machineReport()
	if rep.HostManifest == nil {
		t.Fatal("expected machineReport to attach HostManifest")
	}
	if rep.HostManifest.HostManifest.Hostname != "chiron" {
		t.Fatalf("unexpected hostname: %+v", rep.HostManifest)
	}
	if slices.Contains(rep.HostManifest.HostManifest.EnvVarNames, "SECRET_TOKEN=leaked-value") {
		t.Fatalf("machineReport leaked unsanitized env value: %v", rep.HostManifest.HostManifest.EnvVarNames)
	}
	if err := os.WriteFile(filepath.Join(c.dir, "marker"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
}
