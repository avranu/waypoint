package verifyloop

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSanitizedOpenCodeConfigAndComments(t *testing.T) {
	hostHome := t.TempDir()
	cfgDir := filepath.Join(hostHome, ".config", "opencode")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	jsonc := `{
		// Top-level line comment
		"mcp": { "t3-code": { "type": "remote", "url": "http://127.0.0.1:9999/mcp" } },
		/* Block comment with // inside */
		"provider": {
			"basalt-eshu": {
				"options": { "baseURL": "http://10.2.0.142:11435/v1" },
				"models": {
					"qwen4-35b-a3b-abliterated": { "name": "Qwen4 35B" },
					"other-cloud-model": { "name": "Other" }
				}
			},
			"secret-provider": {
				"options": { "baseURL": "https://api.example.invalid/v1" }
			}
		}
	}`
	if err := os.WriteFile(filepath.Join(cfgDir, "opencode.jsonc"), []byte(jsonc), 0o600); err != nil {
		t.Fatal(err)
	}

	raw, err := BuildSanitizedOpenCodeConfig(hostHome, "basalt-eshu/qwen4-35b-a3b-abliterated")
	if err != nil {
		t.Fatalf("BuildSanitizedOpenCodeConfig: %v", err)
	}
	var parsed struct {
		Model      string                     `json:"model"`
		SmallModel string                     `json:"small_model"`
		MCP        map[string]json.RawMessage `json:"mcp"`
		Provider   map[string]struct {
			Options struct {
				BaseURL string `json:"baseURL"`
			} `json:"options"`
			Models map[string]json.RawMessage `json:"models"`
		} `json:"provider"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal sanitized config: %v\nraw=%s", err, string(raw))
	}
	if parsed.Model != "basalt-eshu/qwen4-35b-a3b-abliterated" || parsed.SmallModel != parsed.Model {
		t.Fatalf("expected pinned model/small_model, got %q / %q", parsed.Model, parsed.SmallModel)
	}
	if parsed.MCP == nil || len(parsed.MCP) != 0 {
		t.Fatalf("expected empty mcp object, got %v", parsed.MCP)
	}
	if len(parsed.Provider) != 1 {
		t.Fatalf("expected only matching provider, got %d providers", len(parsed.Provider))
	}
	prov, ok := parsed.Provider["basalt-eshu"]
	if !ok {
		t.Fatal("expected basalt-eshu provider retained")
	}
	if prov.Options.BaseURL != "http://10.2.0.142:11435/v1" {
		t.Fatalf("expected baseURL preserved despite // inside string, got %q", prov.Options.BaseURL)
	}
	if len(prov.Models) != 1 {
		t.Fatalf("expected only matching model retained, got %v", prov.Models)
	}
	if _, ok := prov.Models["qwen4-35b-a3b-abliterated"]; !ok {
		t.Fatalf("expected qwen4 model retained, got %v", prov.Models)
	}

	// Non-loopback LAN basalt endpoint resolves to bridge, not host.
	cfg := DefaultConfig("test", t.TempDir())
	cfg.HostHome = hostHome
	netMode, err := ResolveNetworkModeForModel(&cfg, "basalt-eshu/qwen4-35b-a3b-abliterated")
	if err != nil || netMode != NetworkBridge {
		t.Fatalf("expected bridge for LAN endpoint 10.2.0.142, got %q err=%v", netMode, err)
	}

	// Loopback basalt endpoint resolves to host.
	loopHome := t.TempDir()
	loopCfgDir := filepath.Join(loopHome, ".config", "opencode")
	if err := os.MkdirAll(loopCfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	loopJSON := `{"provider":{"basalt-local":{"options":{"baseURL":"http://127.0.0.1:11435/v1"}}}}`
	if err := os.WriteFile(filepath.Join(loopCfgDir, "opencode.jsonc"), []byte(loopJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.HostHome = loopHome
	netMode, err = ResolveNetworkModeForModel(&cfg, "basalt-local/qwen4-35b")
	if err != nil || netMode != NetworkHost {
		t.Fatalf("expected host for loopback endpoint, got %q err=%v", netMode, err)
	}
}

func TestStripParentAgentEnvAndIsolationEnv(t *testing.T) {
	dirty := []string{
		"PATH=/usr/bin:/bin",
		"LANG=C.UTF-8",
		"T3_ACP_MCP_URL=http://127.0.0.1:1",
		"T3CODE_SESSION=test-placeholder",
		"ANTIGRAVITY_API=test-placeholder",
		"CLAUDE_SESSION_ID=test-placeholder",
		"GEMINI_API_KEY=test-placeholder",
		"CODEX_HOME=/tmp/codex",
		"CURSOR_TRACE=1",
		"MCP_SERVER=1",
		"SSH_AUTH_SOCK=/tmp/agent.sock",
		"WP_TOKEN=test-placeholder",
		"WAYPOINT_TOKEN=test-placeholder",
		"OPENCODE_CONFIG=/etc/evil.json",
		"OPENCODE_SERVER_URL=http://127.0.0.1:2",
	}
	clean := StripParentAgentEnv(dirty)
	if len(clean) != 2 || clean[0] != "PATH=/usr/bin:/bin" || clean[1] != "LANG=C.UTF-8" {
		t.Fatalf("expected only safe env vars preserved, got %v", clean)
	}

	localEnv := OpenCodeIsolationEnv("basalt-eshu/qwen4-35b")
	if localEnv["OPENCODE_DISABLE_CLAUDE_CODE"] != "1" ||
		localEnv["OPENCODE_DISABLE_PROJECT_CONFIG"] != "1" ||
		localEnv["OPENCODE_DISABLE_AUTOUPDATE"] != "1" ||
		localEnv["OPENCODE_DISABLE_FREE_MODELS"] != "1" {
		t.Fatalf("missing isolation flags for local basalt model: %v", localEnv)
	}

	cloudEnv := OpenCodeIsolationEnv("opencode/deepseek-v4.1-flash-free")
	if _, has := cloudEnv["OPENCODE_DISABLE_FREE_MODELS"]; has {
		t.Fatalf("cloud model should not set OPENCODE_DISABLE_FREE_MODELS: %v", cloudEnv)
	}
}

func TestBuildSandboxInvocationContainmentAndMountClean(t *testing.T) {
	base := t.TempDir()
	hostHome := filepath.Join(base, "home")
	stateDir := filepath.Join(base, "state")
	stepDir := filepath.Join(stateDir, "items", "item1", "work", "stage1")
	hostLogDir := HostLogDirPath(stateDir)

	// Populate fake ~/.local/bin with both allowlisted and forbidden tools.
	localBin := filepath.Join(hostHome, ".local", "bin")
	if err := os.MkdirAll(localBin, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"go", "gofmt", "t3", "claude", "agy", "agent", "cursor-agent", "wp"} {
		if err := os.WriteFile(filepath.Join(localBin, tool), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Populate fake host ~/.config/opencode/service.json and auth.json.
	ocCfgDir := filepath.Join(hostHome, ".config", "opencode")
	ocDataDir := filepath.Join(hostHome, ".local", "share", "opencode")
	if err := os.MkdirAll(ocCfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(ocDataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ocCfgDir, "service.json"), []byte(`{"port":9999}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ocDataDir, "auth.json"), []byte(`{"token":"test-placeholder"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create a linked git worktree with dirty path components (/./ and trailing slash)
	// and genuine git markers (HEAD in gitdir, HEAD + objects in commondir).
	mainGit := filepath.Join(base, "main-repo", ".git")
	wtGitDir := filepath.Join(mainGit, "worktrees", "wt1")
	wtRepo := filepath.Join(base, "wt1")
	for _, d := range []string{wtGitDir, filepath.Join(mainGit, "objects"), wtRepo} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(mainGit, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "HEAD"), []byte("ref: refs/heads/wt1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtRepo, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dirtyRepoPath := wtRepo + string(os.PathSeparator) + "." + string(os.PathSeparator)
	inv, err := BuildSandboxInvocation(SandboxOptions{
		Image:               "ubuntu:24.04",
		ContainerName:       "wp-test-containment",
		InnerCmd:            "/bin/true",
		StepDir:             stepDir,
		StateDir:            stateDir,
		HostLogDir:          hostLogDir,
		WorkspaceAccess:     AccessRW,
		WritableRepos:       []string{dirtyRepoPath},
		HostHome:            hostHome,
		NetworkMode:         NetworkBridge,
		IncludeOpenCodeAuth: false,
		Model:               "basalt-eshu/qwen4-35b-a3b-abliterated",
	})
	if err != nil {
		t.Fatalf("BuildSandboxInvocation: %v", err)
	}
	defer CleanupSandboxHome(inv.SandboxHome)

	// Verify Docker hardening flags.
	for _, required := range []string{
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--pids-limit=512",
		"--entrypoint",
		"--network=bridge",
		"--name",
	} {
		if !slices.Contains(inv.Args, required) {
			t.Errorf("missing required docker hardening flag %q in args %v", required, inv.Args)
		}
	}

	// Verify repo mounted rw, while .git pointer, gitdir, and commondir are strictly :ro.
	findMount := func(dst string) (BindMount, bool) {
		clean := filepath.Clean(dst)
		for _, m := range inv.Mounts {
			if m.Dst == clean {
				return m, true
			}
		}
		return BindMount{}, false
	}
	if m, ok := findMount(wtRepo); !ok || m.ReadOnly {
		t.Fatalf("expected wtRepo mounted rw, got ok=%v mount=%+v", ok, m)
	}
	for _, mustRO := range []string{filepath.Join(wtRepo, ".git"), wtGitDir, mainGit} {
		if m, ok := findMount(mustRO); !ok || !m.ReadOnly {
			t.Fatalf("expected %s mounted strictly :ro, got ok=%v mount=%+v", mustRO, ok, m)
		}
	}

	// Verify host ~/.config/opencode and auth.json are NOT mounted.
	for _, m := range inv.Mounts {
		if m.Src == ocCfgDir || strings.HasSuffix(m.Src, "service.json") {
			t.Fatalf("host opencode config dir/service.json must never be mounted: %+v", m)
		}
		if strings.HasSuffix(m.Dst, "auth.json") {
			t.Fatalf("auth.json must not be mounted when IncludeOpenCodeAuth=false: %+v", m)
		}
		if pathsOverlap(m.Src, hostLogDir) || pathsOverlap(m.Dst, hostLogDir) {
			t.Fatalf("HostLogDir must never be mounted: %+v", m)
		}
	}

	// Verify SafeBinDir contains ONLY allowlisted tools (go, gofmt), never t3/claude/agy/wp.
	entries, err := os.ReadDir(inv.SandboxHome.SafeBinDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"go", "gofmt"}) {
		t.Fatalf("expected SafeBinDir to contain only [go gofmt], got %v", names)
	}

	// Verify --read-only forces AccessRO even when AccessRW + WritableRepos are passed.
	roInv, err := BuildSandboxInvocation(SandboxOptions{
		Image:           "ubuntu:24.04",
		InnerCmd:        "/bin/true",
		StepDir:         stepDir,
		StateDir:        stateDir,
		HostLogDir:      hostLogDir,
		WorkspaceAccess: AccessRW,
		ReadOnly:        true,
		WritableRepos:   []string{wtRepo},
		HostHome:        hostHome,
		NetworkMode:     NetworkNone,
	})
	if err != nil {
		t.Fatalf("BuildSandboxInvocation --read-only: %v", err)
	}
	defer CleanupSandboxHome(roInv.SandboxHome)
	if roInv.WorkspaceAccess != AccessRO || len(roInv.WritableRepos) != 0 {
		t.Fatalf("expected --read-only to force AccessRO and 0 writable repos, got %+v", roInv)
	}
	for _, m := range roInv.Mounts {
		if m.Dst == filepath.Clean(wtRepo) && !m.ReadOnly {
			t.Fatalf("expected wtRepo mounted :ro in --read-only mode, got %+v", m)
		}
	}

	// Verify overlapping HostLogDir is refused.
	if _, err := BuildSandboxInvocation(SandboxOptions{
		Image:      "ubuntu:24.04",
		InnerCmd:   "/bin/true",
		StepDir:    hostLogDir,
		StateDir:   stateDir,
		HostLogDir: hostLogDir,
	}); err == nil {
		t.Fatal("expected BuildSandboxInvocation to refuse mounting HostLogDir")
	}
}

func TestDockerContainmentReal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if !IsDockerAvailable(ctx, "docker") {
		t.Skip("docker daemon unavailable; skipping real Docker containment test")
	}
	img := SelectDockerImage(ctx, "ubuntu:24.04", "docker")
	if img == "" {
		t.Skip("no cached Docker image available; skipping real Docker containment test")
	}

	base := t.TempDir()
	hostHome := filepath.Join(base, "home")
	stateDir := filepath.Join(base, "state")
	stepDir := filepath.Join(stateDir, "items", "real1", "work", "stage1")
	hostLogDir := HostLogDirPath(stateDir)
	repoDir := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".git", "config"), []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(hostLogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostLogDir, "host-secret.log"), []byte("host-only\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. RW workspace: working tree writable, .git strictly :ro, HostLogDir absent, opencode.jsonc :ro with mcp:{}.
	script := `set -e
echo "ok" > "$REPO/work.txt"
if (echo "pwn" >> "$REPO/.git/config") 2>/dev/null; then
  echo "FAIL: .git/config was writable" >&2
  exit 11
fi
if [ -e "$HOST_LOG_DIR/host-secret.log" ]; then
  echo "FAIL: HostLogDir was visible inside container" >&2
  exit 12
fi
if (echo "pwn" >> "$XDG_CONFIG_HOME/opencode/opencode.jsonc") 2>/dev/null; then
  echo "FAIL: opencode.jsonc was writable" >&2
  exit 13
fi
grep -q '"mcp": {}' "$XDG_CONFIG_HOME/opencode/opencode.jsonc"
echo "CONTAINMENT_OK"
`
	inv, err := BuildSandboxInvocation(SandboxOptions{
		Image:               img,
		ContainerName:       SanitizeContainerName("wp-test-real", "rw"),
		InnerCmd:            "/bin/sh",
		InnerArgs:           []string{"-c", script},
		StepDir:             stepDir,
		StateDir:            stateDir,
		HostLogDir:          hostLogDir,
		WorkspaceAccess:     AccessRW,
		WritableRepos:       []string{repoDir},
		HostHome:            hostHome,
		NetworkMode:         NetworkNone,
		IncludeOpenCodeAuth: false,
		Model:               "basalt-eshu/qwen4-35b-a3b-abliterated",
		EnvOverrides: map[string]string{
			"REPO":         repoDir,
			"HOST_LOG_DIR": hostLogDir,
		},
	})
	if err != nil {
		t.Fatalf("BuildSandboxInvocation: %v", err)
	}
	defer CleanupSandboxHome(inv.SandboxHome)

	out, err := exec.CommandContext(ctx, inv.Cmd, inv.Args...).CombinedOutput()
	if err != nil {
		t.Fatalf("real docker containment check failed: %v\noutput:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "CONTAINMENT_OK") {
		t.Fatalf("expected CONTAINMENT_OK, got:\n%s", string(out))
	}

	// 2. --read-only deterministic command mode rejects repo writes.
	cfg := DefaultConfig("test-real", stateDir)
	cfg.HostHome = hostHome
	cfg.DockerImage = img
	cfg.ReadOnly = true
	res := RunDeterministicCommand(ctx, CommandStageOptions{
		Config:        cfg,
		Cmd:           "/bin/sh",
		Args:          []string{"-c", "touch " + repoDir + "/should-fail"},
		StepDir:       stepDir,
		WritableRepos: []string{repoDir},
		Title:         "ro-check",
		Timeout:       30 * time.Second,
	})
	if res.OK {
		t.Fatalf("expected --read-only docker command to fail writing into repo, got OK with output: %s", res.OutputTail)
	}
}

func TestJSONCTrailingCommasMalformedAndLoopbackFailClosed(t *testing.T) {
	// 1. Trailing commas in objects/arrays (including before comments) parse cleanly,
	//    while commas inside string literals are preserved.
	hostHome := t.TempDir()
	cfgDir := filepath.Join(hostHome, ".config", "opencode")
	if err := os.MkdirAll(cfgDir, 0o750); err != nil {
		t.Fatal(err)
	}
	jsonc := `{
		"provider": {
			"basalt-loop": {
				"options": {
					"baseURL": "http://127.0.0.2:11435/v1", // trailing comma before comment
					"note": "keep, } and, ] inside string",
				},
				"models": {
					"qwen4-35b": { "tags": ["local", "fast",], },
				},
			},
		},
	}`
	if err := os.WriteFile(filepath.Join(cfgDir, "opencode.jsonc"), []byte(jsonc), 0o600); err != nil {
		t.Fatal(err)
	}

	raw, err := BuildSanitizedOpenCodeConfig(hostHome, "basalt-loop/qwen4-35b")
	if err != nil {
		t.Fatalf("BuildSanitizedOpenCodeConfig with trailing commas: %v", err)
	}
	if !strings.Contains(string(raw), `"http://127.0.0.2:11435/v1"`) || !strings.Contains(string(raw), `"keep, } and, ] inside string"`) {
		t.Fatalf("unexpected sanitized output: %s", string(raw))
	}

	// 2. IsLoopbackURL covers full 127.0.0.0/8, ::1, and localhost.
	for _, loop := range []string{
		"http://localhost:8080/v1",
		"http://127.0.0.1:11435/v1",
		"http://127.0.0.2:11435/v1",
		"http://127.255.255.254:9999/v1",
		"http://[::1]:11435/v1",
	} {
		if !IsLoopbackURL(loop) {
			t.Errorf("expected IsLoopbackURL(%q) == true", loop)
		}
	}
	for _, nonLoop := range []string{
		"",
		"not-a-url",
		"http://10.2.0.142:11435/v1",
		"https://api.example.com/v1",
		"http://128.0.0.1:8080/v1",
	} {
		if IsLoopbackURL(nonLoop) {
			t.Errorf("expected IsLoopbackURL(%q) == false", nonLoop)
		}
	}

	// 3. ResolveNetworkModeForModel resolves 127.0.0.2 -> host, and fails closed to bridge when baseURL == "".
	cfg := DefaultConfig("test", t.TempDir())
	cfg.HostHome = hostHome
	if mode, mErr := ResolveNetworkModeForModel(&cfg, "basalt-loop/qwen4-35b"); mErr != nil || mode != NetworkHost {
		t.Fatalf("expected host for 127.0.0.2 loopback, got %q err=%v", mode, mErr)
	}
	if mode, mErr := ResolveNetworkModeForModel(&cfg, "basalt-missing/qwen4-35b"); mErr != nil || mode != NetworkBridge {
		t.Fatalf("expected fail-closed bridge when baseURL is empty, got %q err=%v", mode, mErr)
	}

	// 4. Malformed host opencode.jsonc returns parse error from BuildSanitizedOpenCodeConfig.
	badHome := t.TempDir()
	badCfgDir := filepath.Join(badHome, ".config", "opencode")
	if err := os.MkdirAll(badCfgDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badCfgDir, "opencode.jsonc"), []byte(`{"provider": { malformed`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildSanitizedOpenCodeConfig(badHome, "basalt-eshu/qwen4"); err == nil {
		t.Fatal("expected parse error from BuildSanitizedOpenCodeConfig on malformed opencode.jsonc")
	}
	// ResolveNetworkModeForModel also fails closed to bridge on malformed config (empty baseURL).
	cfg.HostHome = badHome
	if mode, mErr := ResolveNetworkModeForModel(&cfg, "basalt-eshu/qwen4"); mErr != nil || mode != NetworkBridge {
		t.Fatalf("expected fail-closed bridge on malformed config, got %q err=%v", mode, mErr)
	}
}

func TestGitWorktreePointerValidationAndForbiddenPaths(t *testing.T) {
	base := t.TempDir()
	hostHome := filepath.Join(base, "home")
	stateDir := filepath.Join(base, "state")
	stepDir := filepath.Join(stateDir, "items", "wt-sec", "work", "s1")
	hostLogDir := HostLogDirPath(stateDir)
	sshDir := filepath.Join(hostHome, ".ssh")
	for _, d := range []string{sshDir, hostLogDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Even if an attacker plants a fake HEAD file inside ~/.ssh or host-logs, it must be rejected!
	if err := os.WriteFile(filepath.Join(sshDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostLogDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	buildWithRepo := func(repo string) error {
		inv, err := BuildSandboxInvocation(SandboxOptions{
			Image:           "ubuntu:24.04",
			InnerCmd:        "/bin/true",
			StepDir:         stepDir,
			StateDir:        stateDir,
			HostLogDir:      hostLogDir,
			WorkspaceAccess: AccessRW,
			WritableRepos:   []string{repo},
			HostHome:        hostHome,
			NetworkMode:     NetworkNone,
		})
		if err == nil {
			_ = CleanupSandboxHome(inv.SandboxHome)
		}
		return err
	}

	// 1. Symlink .git file is rejected.
	symRepo := filepath.Join(base, "sym-repo")
	if err := os.MkdirAll(symRepo, 0o750); err != nil {
		t.Fatal(err)
	}
	fakePtr := filepath.Join(base, "ptr.txt")
	if err := os.WriteFile(fakePtr, []byte("gitdir: "+sshDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fakePtr, filepath.Join(symRepo, ".git")); err != nil {
		t.Fatal(err)
	}
	if gd, cd := ResolveGitWorktreeDirs(symRepo); gd != "" || cd != "" {
		t.Fatalf("expected symlink .git rejected, got gitdir=%q commondir=%q", gd, cd)
	}
	if err := buildWithRepo(symRepo); err == nil {
		t.Fatal("expected BuildSandboxInvocation to reject symlink .git pointer")
	}

	// 2. .git pointing to non-git dir (no HEAD) is rejected.
	noMarkerDir := filepath.Join(base, "not-git")
	noMarkerRepo := filepath.Join(base, "nomarker-repo")
	for _, d := range []string{noMarkerDir, noMarkerRepo} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(noMarkerRepo, ".git"), []byte("gitdir: "+noMarkerDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := buildWithRepo(noMarkerRepo); err == nil {
		t.Fatal("expected BuildSandboxInvocation to reject gitdir lacking HEAD marker")
	}

	// 3. .git pointing to forbidden ~/.ssh (even via symlink) is rejected.
	sshLink := filepath.Join(base, "innocent-link")
	if err := os.Symlink(sshDir, sshLink); err != nil {
		t.Fatal(err)
	}
	sshRepo := filepath.Join(base, "ssh-repo")
	if err := os.MkdirAll(sshRepo, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshRepo, ".git"), []byte("gitdir: "+sshLink+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := buildWithRepo(sshRepo); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("expected forbidden host directory error for symlinked ~/.ssh, got %v", err)
	}

	// 4. Valid gitdir whose commondir points to forbidden HostLogDir is rejected.
	validGD := filepath.Join(base, "valid-gd")
	badCommonRepo := filepath.Join(base, "bad-common-repo")
	for _, d := range []string{validGD, badCommonRepo} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(validGD, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(validGD, "commondir"), []byte(hostLogDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badCommonRepo, ".git"), []byte("gitdir: "+validGD+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := buildWithRepo(badCommonRepo); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("expected forbidden error for commondir overlapping HostLogDir, got %v", err)
	}
}

func TestSymlinkHostLogBypassRubricSymlinkAndEphemeralCleanup(t *testing.T) {
	base := t.TempDir()
	hostHome := filepath.Join(base, "home")
	stateDir := filepath.Join(base, "state")
	stepDir := filepath.Join(stateDir, "items", "sec", "work", "s1")
	hostLogDir := HostLogDirPath(stateDir)
	if err := os.MkdirAll(hostLogDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secretLog := filepath.Join(hostLogDir, "worker.log")
	if err := os.WriteFile(secretLog, []byte("secret-host-log\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Symlink pointing into HostLogDir passed in ReadOnlyFiles must be rejected
	//    AND ephemeral SandboxHome must be cleaned up on error (Finding 4 & 5).
	logLink := filepath.Join(base, "totally-normal.txt")
	if err := os.Symlink(secretLog, logLink); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildSandboxInvocation(SandboxOptions{
		Image:         "ubuntu:24.04",
		InnerCmd:      "/bin/true",
		StepDir:       stepDir,
		StateDir:      stateDir,
		HostLogDir:    hostLogDir,
		ReadOnlyFiles: []string{logLink},
		HostHome:      hostHome,
		NetworkMode:   NetworkNone,
	}); err == nil || !strings.Contains(err.Error(), "HostLogDir") {
		t.Fatalf("expected HostLogDir symlink bypass refusal, got %v", err)
	}
	sbBase := filepath.Join(stateDir, ".sandbox-homes")
	if entries, err := os.ReadDir(sbBase); err == nil && len(entries) != 0 {
		t.Fatalf("expected ephemeral SandboxHome cleaned up on BuildSandboxInvocation error, found %d leftover entries", len(entries))
	}

	// 2. Symlink at RubricExtensionsFile is rejected without modifying target, and ephemeral sb cleaned up.
	targetSecret := filepath.Join(base, "secret.txt")
	if err := os.WriteFile(targetSecret, []byte("keep-intact"), 0o600); err != nil {
		t.Fatal(err)
	}
	rubricLink := filepath.Join(base, "rubric-link.md")
	if err := os.Symlink(targetSecret, rubricLink); err != nil {
		t.Fatal(err)
	}
	if _, err := BuildSandboxInvocation(SandboxOptions{
		Image:                "ubuntu:24.04",
		InnerCmd:             "/bin/true",
		StepDir:              stepDir,
		StateDir:             stateDir,
		HostLogDir:           hostLogDir,
		RubricExtensionsFile: rubricLink,
		RubricWritable:       true,
		HostHome:             hostHome,
		NetworkMode:          NetworkNone,
	}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink RubricExtensionsFile rejection, got %v", err)
	}
	if entries, err := os.ReadDir(sbBase); err == nil && len(entries) != 0 {
		t.Fatalf("expected ephemeral SandboxHome cleaned up on rubric symlink error, found %d leftover entries", len(entries))
	}
	if got, err := os.ReadFile(targetSecret); err != nil || string(got) != "keep-intact" {
		t.Fatalf("symlink target was modified: err=%v content=%q", err, string(got))
	}

	// 3. Newly created writable RubricExtensionsFile gets 0o600 permissions.
	newRubric := filepath.Join(stateDir, "rubric-new.md")
	inv, err := BuildSandboxInvocation(SandboxOptions{
		Image:                "ubuntu:24.04",
		InnerCmd:             "/bin/true",
		StepDir:              stepDir,
		StateDir:             stateDir,
		HostLogDir:           hostLogDir,
		RubricExtensionsFile: newRubric,
		RubricWritable:       true,
		HostHome:             hostHome,
		NetworkMode:          NetworkNone,
	})
	if err != nil {
		t.Fatalf("BuildSandboxInvocation with new rubric: %v", err)
	}
	defer CleanupSandboxHome(inv.SandboxHome)
	rInfo, err := os.Lstat(newRubric)
	if err != nil {
		t.Fatalf("lstat new rubric: %v", err)
	}
	if rInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected new RubricExtensionsFile mode 0600, got %04o", rInfo.Mode().Perm())
	}
}

func TestForbiddenCLIsMaskedInGoBinAndUsrLocal(t *testing.T) {
	base := t.TempDir()
	hostHome := filepath.Join(base, "home")
	stateDir := filepath.Join(base, "state")
	stepDir := filepath.Join(stateDir, "items", "cli", "work", "s1")
	goBin := filepath.Join(hostHome, "go", "bin")
	goBinSub := filepath.Join(goBin, "libexec")
	if err := os.MkdirAll(goBinSub, 0o750); err != nil {
		t.Fatal(err)
	}
	// Place regular forbidden CLIs and a symlink wp -> libexec/wp-real inside ~/go/bin.
	wpReal := filepath.Join(goBinSub, "wp-real")
	if err := os.WriteFile(wpReal, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(wpReal, filepath.Join(goBin, "wp")); err != nil {
		t.Fatal(err)
	}
	for _, cli := range []string{"t3", "claude", "agy", "agent", "cursor-agent", "llm-task"} {
		if err := os.WriteFile(filepath.Join(goBin, cli), []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	inv, err := BuildSandboxInvocation(SandboxOptions{
		Image:       "ubuntu:24.04",
		InnerCmd:    "/bin/true",
		StepDir:     stepDir,
		StateDir:    stateDir,
		HostHome:    hostHome,
		NetworkMode: NetworkNone,
	})
	if err != nil {
		t.Fatalf("BuildSandboxInvocation: %v", err)
	}
	defer CleanupSandboxHome(inv.SandboxHome)

	masked := map[string]bool{}
	for _, m := range inv.Mounts {
		if m.Src == "/dev/null" && m.ReadOnly {
			masked[m.Dst] = true
		}
	}
	for _, cli := range ForbiddenCLIs {
		want := filepath.Join(goBin, cli)
		if !masked[want] {
			t.Errorf("expected forbidden CLI %s masked with /dev/null", want)
		}
	}
	if !masked[wpReal] {
		t.Errorf("expected symlink target %s inside ~/go/bin masked with /dev/null", wpReal)
	}

	// Also verify maskForbiddenCLIs masks symlink targets inside a /usr/local-style tree.
	fakeUsrLocal := filepath.Join(base, "usr-local")
	fakeBin := filepath.Join(fakeUsrLocal, "bin")
	fakeLib := filepath.Join(fakeUsrLocal, "lib")
	for _, d := range []string{fakeBin, fakeLib} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	t3Target := filepath.Join(fakeLib, "t3-real")
	if err := os.WriteFile(t3Target, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t3Target, filepath.Join(fakeBin, "t3")); err != nil {
		t.Fatal(err)
	}
	mb := &mountBuilder{seen: make(map[string]struct{})}
	maskForbiddenCLIs(mb, []string{fakeBin}, []string{fakeUsrLocal})
	foundLink, foundTarget := false, false
	for _, m := range mb.mounts {
		if m.Src == "/dev/null" && m.Dst == filepath.Join(fakeBin, "t3") && m.ReadOnly {
			foundLink = true
		}
		if m.Src == "/dev/null" && m.Dst == t3Target && m.ReadOnly {
			foundTarget = true
		}
	}
	if !foundLink || !foundTarget {
		t.Fatalf("expected both symlink and target in usr-local masked with /dev/null, got mounts=%+v", mb.mounts)
	}
}
