package verifyloop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	SandboxModeDocker = "docker"
	SandboxModeHost   = "host"

	WorkspaceAccessNone = "none"
	WorkspaceAccessRO   = "ro"
	WorkspaceAccessRW   = "rw"
)

// SandboxNetworkModes lists all permitted Docker sandbox network modes.
var SandboxNetworkModes = []string{"none", "bridge", "host"}

// ExecFunc is a testable command execution seam returning combined/stdout output.
type ExecFunc func(ctx context.Context, name string, args ...string) ([]byte, error)

func defaultExec(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- caller passes validated docker/git/ps command
	return cmd.Output()
}

// ValidateNetworkMode validates and normalizes a Docker network mode.
func ValidateNetworkMode(networkMode string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(networkMode))
	if !slices.Contains(SandboxNetworkModes, m) {
		return "", fmt.Errorf("invalid networkMode %q; expected one of %s", networkMode, strings.Join(SandboxNetworkModes, "|"))
	}
	return m, nil
}

// ResolveNetworkModeForModel selects the Docker network mode for a model:
// explicit config.NetworkMode wins; local loopback basalt-* models use
// config.LocalModelNetworkMode (default "host"); all external/cloud models
// default to isolated "bridge".
func ResolveNetworkModeForModel(cfg Config, model string) (string, error) {
	if strings.TrimSpace(cfg.NetworkMode) != "" {
		return ValidateNetworkMode(cfg.NetworkMode)
	}
	if strings.HasPrefix(model, "basalt-") {
		local := cfg.LocalModelNetworkMode
		if local == "" {
			local = "host"
		}
		return ValidateNetworkMode(local)
	}
	return "bridge", nil
}

// SandboxHome holds ephemeral per-attempt HOME/XDG directories.
type SandboxHome struct {
	SBHome    string
	XDGConfig string
	XDGData   string
	XDGCache  string
	XDGState  string
	TmpDir    string
	AuthFile  string // sibling read-only file outside XDGData for Docker mode
}

// BuildSanitizedWaypointEnv builds isolated HOME/XDG variables and clears
// Waypoint credentials so sandboxed workers never touch operator tokens.
func BuildSanitizedWaypointEnv(sb *SandboxHome) map[string]string {
	return map[string]string{
		"HOME":                sb.SBHome,
		"XDG_CONFIG_HOME":     sb.XDGConfig,
		"XDG_DATA_HOME":       sb.XDGData,
		"XDG_CACHE_HOME":      sb.XDGCache,
		"XDG_STATE_HOME":      sb.XDGState,
		"WP_TOKEN":            "",
		"WAYPOINT_TOKEN":      "",
		"WAYPOINT_CONFIG_DIR": filepath.Join(sb.XDGConfig, "waypoint-disabled"),
	}
}

var gitdirLineRe = regexp.MustCompile(`^gitdir:\s*(.+)$`)

// GitWorktreeDirs holds the resolved gitdir and commondir for a linked worktree.
type GitWorktreeDirs struct {
	GitDir    string
	CommonDir string
}

// ResolveGitWorktreeDirs inspects <repoPath>/.git when it is a linked worktree
// pointer file and resolves its gitdir and commondir so Docker can mount them :ro.
func ResolveGitWorktreeDirs(repoPath string) GitWorktreeDirs {
	var out GitWorktreeDirs
	if repoPath == "" {
		return out
	}
	gitPath := filepath.Join(repoPath, ".git")
	st, err := os.Stat(gitPath)
	if err != nil || st.IsDir() {
		return out
	}
	raw, err := os.ReadFile(gitPath) // #nosec G304 -- reading .git pointer file inside known repo path
	if err != nil {
		return out
	}
	firstLine, _, _ := strings.Cut(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	m := gitdirLineRe.FindStringSubmatch(firstLine)
	if m == nil {
		return out
	}
	gitDir := strings.TrimSpace(m[1])
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(repoPath, gitDir)
	}
	gitDir = filepath.Clean(gitDir)
	if _, err := os.Stat(gitDir); err != nil { // #nosec G703 -- gitdir resolved from local .git pointer for :ro Docker mount
		return out
	}
	out.GitDir = gitDir

	commonFile := filepath.Join(gitDir, "commondir")
	if b, err := os.ReadFile(commonFile); err == nil { // #nosec G304,G703 -- reading commondir inside local gitdir
		commonRel, _, _ := strings.Cut(strings.TrimSpace(strings.ReplaceAll(string(b), "\r\n", "\n")), "\n")
		if commonRel != "" {
			commonDir := commonRel
			if !filepath.IsAbs(commonDir) {
				commonDir = filepath.Join(gitDir, commonDir)
			}
			commonDir = filepath.Clean(commonDir)
			if _, err := os.Stat(commonDir); err == nil { // #nosec G703 -- commondir resolved from local gitdir for :ro Docker mount
				out.CommonDir = commonDir
			}
		}
	}
	return out
}

// ListGitWorktreeDirs returns a deduplicated slice of existing worktree git dirs.
func ListGitWorktreeDirs(repoPath string) []string {
	d := ResolveGitWorktreeDirs(repoPath)
	var dirs []string
	if d.GitDir != "" {
		dirs = append(dirs, d.GitDir)
	}
	if d.CommonDir != "" && d.CommonDir != d.GitDir {
		dirs = append(dirs, d.CommonDir)
	}
	return dirs
}

// ValidateSandboxMode validates and normalizes sandboxMode ("docker" | "host").
func ValidateSandboxMode(mode string) (string, error) {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m != SandboxModeDocker && m != SandboxModeHost {
		return "", fmt.Errorf("invalid sandboxMode %q; expected one of %s|%s", mode, SandboxModeDocker, SandboxModeHost)
	}
	return m, nil
}

// IsDockerAvailable probes whether the Docker daemon responds within 5 seconds.
func IsDockerAvailable(dockerBin string) bool {
	if dockerBin == "" {
		dockerBin = "docker"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := defaultExec(ctx, dockerBin, "info", "--format", "{{.ServerVersion}}")
	return err == nil
}

// DefaultDockerImageCandidates orders pinned images ahead of floating tags.
var DefaultDockerImageCandidates = []string{
	"ubuntu:24.04",
	"node:24.20.0-trixie-slim",
	"golang:1.27-bookworm",
	"node:24-bookworm-slim",
	"node:24-slim",
	"debian:bookworm-slim",
}

// SelectDockerImage returns the first cached Docker image from preferredImage
// followed by DefaultDockerImageCandidates, or "" if none are locally cached.
func SelectDockerImage(preferredImage, dockerBin string, execFn ExecFunc) string {
	if dockerBin == "" {
		dockerBin = "docker"
	}
	if execFn == nil {
		execFn = defaultExec
	}
	candidates := make([]string, 0, len(DefaultDockerImageCandidates)+1)
	if preferredImage != "" {
		candidates = append(candidates, preferredImage)
	}
	candidates = append(candidates, DefaultDockerImageCandidates...)
	for _, img := range candidates {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := execFn(ctx, dockerBin, "image", "inspect", img)
		cancel()
		if err == nil {
			return img
		}
	}
	return ""
}

// SandboxHomeOptions controls how PrepareSandboxHome sets up ephemeral XDG dirs.
type SandboxHomeOptions struct {
	IncludeOpencodeAuth bool
	ForHostMode         bool
}

// copyDirFollowingSymlinks recursively copies src to dst, resolving symlinks
// safely with a visited-path cycle guard so stow/chezmoi-managed dotfiles work
// in host mode (fixes #13233).
func copyDirFollowingSymlinks(src, dst string, visited map[string]bool) error {
	realSrc, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	if visited[realSrc] {
		return nil
	}
	visited[realSrc] = true
	if err := os.MkdirAll(dst, 0o750); err != nil {
		return err
	}
	entries, err := os.ReadDir(realSrc)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		s := filepath.Join(realSrc, entry.Name())
		d := filepath.Join(dst, entry.Name())
		info, err := os.Stat(s) // follows symlinks
		if err != nil {
			continue
		}
		if info.IsDir() {
			_ = copyDirFollowingSymlinks(s, d, visited)
		} else if info.Mode().IsRegular() {
			_ = copyFileMode(s, d, 0o600)
		}
	}
	return nil
}

func copyFileMode(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src) // #nosec G304 -- copying opencode config/auth file from hostHome
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode) // #nosec G304 -- writing into ephemeral sandbox home
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chmod(dst, mode)
}

// PrepareSandboxHome creates an ephemeral per-attempt isolated HOME/XDG directory.
// Copies ONLY opencode's auth.json (never ~/.config/waypoint tokens or ~/.ssh).
func PrepareSandboxHome(baseDir, hostHome string, opts SandboxHomeOptions) (*SandboxHome, error) {
	if hostHome == "" {
		if h, err := os.UserHomeDir(); err == nil {
			hostHome = h
		}
	}
	if err := os.MkdirAll(baseDir, 0o750); err != nil {
		return nil, err
	}
	sbHome, err := os.MkdirTemp(baseDir, "sb-")
	if err != nil {
		return nil, err
	}
	xdgConfig := filepath.Join(sbHome, "xdg-config")
	xdgData := filepath.Join(sbHome, "xdg-data")
	xdgCache := filepath.Join(sbHome, "xdg-cache")
	xdgState := filepath.Join(sbHome, "xdg-state")
	tmpDir := filepath.Join(sbHome, "tmp")

	for _, d := range []string{
		sbHome,
		xdgConfig,
		filepath.Join(xdgConfig, "opencode"),
		filepath.Join(xdgData, "opencode"),
		xdgCache,
		xdgState,
		tmpDir,
	} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}

	// Pre-create user-owned mountpoint stub so Docker never creates a root:root stub.
	gitconfigStub := filepath.Join(sbHome, ".gitconfig")
	if _, err := os.Stat(gitconfigStub); err != nil {
		_ = os.WriteFile(gitconfigStub, nil, 0o600)
	}

	if opts.ForHostMode {
		hostOpencodeConfig := filepath.Join(hostHome, ".config", "opencode")
		if _, err := os.Stat(hostOpencodeConfig); err == nil {
			_ = copyDirFollowingSymlinks(hostOpencodeConfig, filepath.Join(xdgConfig, "opencode"), map[string]bool{})
		}
		if opts.IncludeOpencodeAuth {
			hostAuth := filepath.Join(hostHome, ".local", "share", "opencode", "auth.json")
			if _, err := os.Stat(hostAuth); err == nil {
				target := filepath.Join(xdgData, "opencode", "auth.json")
				_ = copyFileMode(hostAuth, target, 0o400)
			}
		}
		return &SandboxHome{
			SBHome:    sbHome,
			XDGConfig: xdgConfig,
			XDGData:   xdgData,
			XDGCache:  xdgCache,
			XDGState:  xdgState,
			TmpDir:    tmpDir,
		}, nil
	}

	// Docker mode: store auth.json in a sibling file outside rw xdgData and bind-mount :ro.
	authFile := ""
	if opts.IncludeOpencodeAuth {
		hostAuth := filepath.Join(hostHome, ".local", "share", "opencode", "auth.json")
		if _, err := os.Stat(hostAuth); err == nil {
			cand := filepath.Join(baseDir, filepath.Base(sbHome)+"-auth.json")
			if err := copyFileMode(hostAuth, cand, 0o400); err == nil {
				authFile = cand
				authStub := filepath.Join(xdgData, "opencode", "auth.json")
				if _, err := os.Stat(authStub); err != nil {
					_ = os.WriteFile(authStub, nil, 0o600)
				}
			}
		}
	}

	return &SandboxHome{
		SBHome:    sbHome,
		XDGConfig: xdgConfig,
		XDGData:   xdgData,
		XDGCache:  xdgCache,
		XDGState:  xdgState,
		TmpDir:    tmpDir,
		AuthFile:  authFile,
	}, nil
}

// CleanupSandboxHome removes the ephemeral sandbox directory and sibling auth copy.
func CleanupSandboxHome(sb *SandboxHome) {
	if sb == nil {
		return
	}
	if sb.SBHome != "" {
		_ = os.RemoveAll(sb.SBHome)
	}
	if sb.AuthFile != "" {
		_ = os.Remove(sb.AuthFile)
	}
}

var nonContainerSlugRe = regexp.MustCompile(`[^a-z0-9_.-]+`)

// SanitizeContainerName creates a valid, unique Docker container name.
func SanitizeContainerName(prefix, title string) string {
	slug := strings.ToLower(title)
	if slug == "" {
		slug = "worker"
	}
	slug = nonContainerSlugRe.ReplaceAllString(slug, "-")
	slug = strings.Trim(slug, "-")
	if len(slug) > 36 {
		slug = slug[:36]
	}
	if slug == "" {
		slug = "worker"
	}
	return fmt.Sprintf("%s-%s-%d-%s", prefix, slug, os.Getpid(), strconv.FormatInt(time.Now().UnixMilli(), 36))
}

// SandboxInvocationOptions configures BuildSandboxInvocation.
type SandboxInvocationOptions struct {
	Image                string
	ContainerName        string
	InnerCmd             string
	InnerArgs            []string
	StepDir              string
	StateDir             string
	WorkspaceAccess      string
	WritableRepos        []string
	ReadOnlyRepos        []string
	Repos                []string // legacy alias: rw iff WorkspaceAccess == "rw", else ro
	RubricExtensionsFile string
	RubricWritable       bool
	MemoryLimit          string
	CPULimit             string
	HostHome             string
	UID                  int
	GID                  int
	HasUIDGID            bool
	EnvOverrides         map[string]string
	DockerBin            string
	SandboxHome          *SandboxHome
	NetworkMode          string
	IncludeOpencodeAuth  *bool
	Workdir              string
}

// SandboxInvocation is the fully constructed hardened `docker run` invocation.
type SandboxInvocation struct {
	Cmd             string
	Args            []string
	ContainerName   string
	SandboxHome     *SandboxHome
	WorkspaceAccess string
	NetworkMode     string
	WritableRepos   []string
	ReadOnlyRepos   []string
	MountedRepos    []string
}

// BuildSandboxInvocation wraps an inner command in a hardened ephemeral Docker sandbox.
// Enforces .git strictly :ro on both plain clones and linked worktrees (Audit #7528.1/#7563.1),
// --entrypoint "" (so node:* images work when /usr/local is mounted), isolated XDG home,
// and role-scoped :ro/:rw repo mounts.
func BuildSandboxInvocation(opts SandboxInvocationOptions) (*SandboxInvocation, error) {
	if opts.Image == "" {
		return nil, errors.New("BuildSandboxInvocation requires a Docker image")
	}
	if opts.StepDir == "" {
		return nil, errors.New("BuildSandboxInvocation requires StepDir")
	}
	wsAccess := opts.WorkspaceAccess
	if wsAccess == "" {
		wsAccess = WorkspaceAccessRO
	}
	if wsAccess != WorkspaceAccessNone && wsAccess != WorkspaceAccessRO && wsAccess != WorkspaceAccessRW {
		return nil, fmt.Errorf("invalid workspaceAccess %q (expected none|ro|rw)", wsAccess)
	}
	netMode := opts.NetworkMode
	if netMode == "" {
		netMode = "bridge"
	}
	validatedNet, err := ValidateNetworkMode(netMode)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(opts.StepDir, 0o750); err != nil {
		return nil, err
	}

	hostHome := opts.HostHome
	if hostHome == "" {
		if h, err := os.UserHomeDir(); err == nil {
			hostHome = h
		}
	}
	includeAuth := true
	if opts.IncludeOpencodeAuth != nil {
		includeAuth = *opts.IncludeOpencodeAuth
	}
	sb := opts.SandboxHome
	if sb == nil {
		sbBase := filepath.Join(opts.StateDir, ".sandbox-homes")
		sb, err = PrepareSandboxHome(sbBase, hostHome, SandboxHomeOptions{IncludeOpencodeAuth: includeAuth})
		if err != nil {
			return nil, err
		}
	}

	uid, gid := os.Getuid(), os.Getgid()
	if uid < 0 {
		uid = 1000
	}
	if gid < 0 {
		gid = 1000
	}
	if opts.HasUIDGID {
		uid, gid = opts.UID, opts.GID
	}
	mem := opts.MemoryLimit
	if mem == "" {
		mem = "4g"
	}
	cpus := opts.CPULimit
	if cpus == "" {
		cpus = "2"
	}
	workdir := opts.Workdir
	if workdir == "" {
		workdir = opts.StepDir
	}
	dockerBin := opts.DockerBin
	if dockerBin == "" {
		dockerBin = "docker"
	}

	args := []string{
		"run",
		"--rm",
		"--init",
		"--entrypoint",
		"",
		"--name",
		opts.ContainerName,
		"--user",
		fmt.Sprintf("%d:%d", uid, gid),
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--pids-limit=512",
		"--memory",
		mem,
		"--cpus",
		cpus,
		"--network=" + validatedNet,
		"-w",
		workdir,
	}

	addedDst := map[string]bool{}
	addMount := func(src, dst string, readonly bool) {
		if src == "" {
			return
		}
		if _, err := os.Stat(src); err != nil { // #nosec G703 -- explicit bind mount source check
			return
		}
		if dst == "" {
			dst = src
		}
		if addedDst[dst] {
			return
		}
		addedDst[dst] = true
		spec := fmt.Sprintf("type=bind,src=%s,dst=%s", src, dst)
		if readonly {
			spec += ",readonly"
		}
		args = append(args, "--mount", spec)
	}

	// 1. Read-only host toolchains & TLS certs (NEVER ~/.config/waypoint or ~/.ssh).
	addMount(filepath.Join(hostHome, ".bun"), filepath.Join(hostHome, ".bun"), true)
	addMount(filepath.Join(hostHome, ".local", "bin"), filepath.Join(hostHome, ".local", "bin"), true)
	addMount("/usr/local", "/usr/local", true)
	addMount("/etc/ssl/certs", "/etc/ssl/certs", true)

	// 2. Isolated ephemeral writable sandbox HOME + XDG dirs with opencode config & .gitconfig overlaid :ro.
	addMount(sb.SBHome, sb.SBHome, false)
	addMount(filepath.Join(hostHome, ".gitconfig"), filepath.Join(sb.SBHome, ".gitconfig"), true)
	addMount(sb.XDGConfig, sb.XDGConfig, false)
	addMount(filepath.Join(hostHome, ".config", "opencode"), filepath.Join(sb.XDGConfig, "opencode"), true)
	addMount(sb.XDGData, sb.XDGData, false)
	if includeAuth && sb.AuthFile != "" {
		if _, err := os.Stat(sb.AuthFile); err == nil {
			addMount(sb.AuthFile, filepath.Join(sb.XDGData, "opencode", "auth.json"), true)
		}
	}
	addMount(sb.XDGCache, sb.XDGCache, false)
	addMount(sb.XDGState, sb.XDGState, false)
	usesHostTmp := strings.HasPrefix(opts.StepDir, "/tmp/") ||
		strings.HasPrefix(opts.StateDir, "/tmp/") ||
		strings.HasPrefix(sb.SBHome, "/tmp/")
	if !usesHostTmp {
		addMount(sb.TmpDir, "/tmp", false)
	}

	// 3. Step artifacts directory (writable workspace for evidence.json + output.json).
	addMount(opts.StepDir, opts.StepDir, false)

	// 4. Optional persistent rubric-extensions.md (:ro for inner/verifiers, :rw for outer senior pass).
	if opts.RubricExtensionsFile != "" {
		if opts.RubricWritable {
			if _, err := os.Stat(opts.RubricExtensionsFile); err != nil {
				_ = os.MkdirAll(filepath.Dir(opts.RubricExtensionsFile), 0o750)
				_ = os.WriteFile(opts.RubricExtensionsFile, []byte("# Rubric Extensions\n"), 0o600)
			}
		}
		if _, err := os.Stat(opts.RubricExtensionsFile); err == nil {
			addMount(opts.RubricExtensionsFile, opts.RubricExtensionsFile, !opts.RubricWritable)
		}
	}

	// 5. Role-scoped repository mounts with .git strictly :ro (Audit #7528.1/#7563.1).
	var mountedWritable []string
	var mountedReadOnly []string
	mountRepo := func(rp string, readonly bool) {
		addMount(rp, rp, readonly)
		dotGit := filepath.Join(rp, ".git")
		if !readonly {
			if _, err := os.Stat(dotGit); err == nil {
				addMount(dotGit, dotGit, true)
			}
		}
		wt := ResolveGitWorktreeDirs(rp)
		if wt.GitDir != "" {
			addMount(wt.GitDir, wt.GitDir, true)
			if wt.CommonDir != "" {
				addMount(wt.CommonDir, wt.CommonDir, true)
			}
		}
	}
	if wsAccess != WorkspaceAccessNone {
		if wsAccess == WorkspaceAccessRW {
			for _, rp := range append(slices.Clone(opts.WritableRepos), opts.Repos...) {
				if rp == "" {
					continue
				}
				if _, err := os.Stat(rp); err == nil { // #nosec G703 -- explicit repo path mount
					mountRepo(rp, false)
					if !slices.Contains(mountedWritable, rp) {
						mountedWritable = append(mountedWritable, rp)
					}
				}
			}
			for _, rp := range opts.ReadOnlyRepos {
				if rp == "" || slices.Contains(mountedWritable, rp) {
					continue
				}
				if _, err := os.Stat(rp); err == nil { // #nosec G703 -- explicit repo path mount
					mountRepo(rp, true)
					if !slices.Contains(mountedReadOnly, rp) {
						mountedReadOnly = append(mountedReadOnly, rp)
					}
				}
			}
		} else {
			all := make([]string, 0, len(opts.Repos)+len(opts.WritableRepos)+len(opts.ReadOnlyRepos))
			all = append(all, opts.Repos...)
			all = append(all, opts.WritableRepos...)
			all = append(all, opts.ReadOnlyRepos...)
			for _, rp := range all {
				if rp == "" {
					continue
				}
				if _, err := os.Stat(rp); err == nil { // #nosec G703 -- explicit repo path mount
					mountRepo(rp, true)
					if !slices.Contains(mountedReadOnly, rp) {
						mountedReadOnly = append(mountedReadOnly, rp)
					}
				}
			}
		}
	}

	containerEnv := BuildSanitizedWaypointEnv(sb)
	containerEnv["TMPDIR"] = "/tmp"
	containerEnv["SSL_CERT_FILE"] = "/etc/ssl/certs/ca-certificates.crt"
	containerEnv["PATH"] = fmt.Sprintf("%s:%s:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		filepath.Join(hostHome, ".bun", "bin"),
		filepath.Join(hostHome, ".local", "bin"),
	)
	for k, v := range opts.EnvOverrides {
		containerEnv[k] = v
	}

	envKeys := make([]string, 0, len(containerEnv))
	for k := range containerEnv {
		envKeys = append(envKeys, k)
	}
	slices.Sort(envKeys)
	for _, k := range envKeys {
		args = append(args, "-e", k+"="+containerEnv[k])
	}

	args = append(args, opts.Image, opts.InnerCmd)
	args = append(args, opts.InnerArgs...)

	mountedAll := make([]string, 0, len(mountedWritable)+len(mountedReadOnly))
	mountedAll = append(mountedAll, mountedWritable...)
	mountedAll = append(mountedAll, mountedReadOnly...)

	return &SandboxInvocation{
		Cmd:             dockerBin,
		Args:            args,
		ContainerName:   opts.ContainerName,
		SandboxHome:     sb,
		WorkspaceAccess: wsAccess,
		NetworkMode:     validatedNet,
		WritableRepos:   mountedWritable,
		ReadOnlyRepos:   mountedReadOnly,
		MountedRepos:    mountedAll,
	}, nil
}

// BuildReadOnlySandboxInvocation enforces workspaceAccess="ro", zero writable repos,
// and read-only rubric mounts.
func BuildReadOnlySandboxInvocation(opts SandboxInvocationOptions) (*SandboxInvocation, error) {
	opts.WorkspaceAccess = WorkspaceAccessRO
	opts.WritableRepos = nil
	opts.RubricWritable = false
	return BuildSandboxInvocation(opts)
}

// StopDockerContainerSafe force-removes a container best-effort with a 10s timeout.
func StopDockerContainerSafe(containerName, dockerBin string) {
	if containerName == "" {
		return
	}
	if dockerBin == "" {
		dockerBin = "docker"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = defaultExec(ctx, dockerBin, "rm", "-f", containerName)
}

// WorkerHealth reports sampled CPU usage and process table for a worker.
type WorkerHealth struct {
	CPUPercent float64
	Procs      string
}

// InspectDockerContainer samples CPU percentage and running processes of a container.
func InspectDockerContainer(containerName, dockerBin string) WorkerHealth {
	if containerName == "" {
		return WorkerHealth{}
	}
	if dockerBin == "" {
		dockerBin = "docker"
	}
	var out WorkerHealth
	ctx1, cancel1 := context.WithTimeout(context.Background(), 5*time.Second)
	if b, err := defaultExec(ctx1, dockerBin, "stats", "--no-stream", "--format", "{{.CPUPerc}}", containerName); err == nil {
		s := strings.TrimSuffix(strings.TrimSpace(string(b)), "%")
		if v, err := strconv.ParseFloat(s, 64); err == nil {
			out.CPUPercent = v
		}
	}
	cancel1()

	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	if b, err := defaultExec(ctx2, dockerBin, "top", containerName, "-eo", "pid,ppid,pcpu,etime,args"); err == nil {
		out.Procs = strings.TrimSpace(string(b))
	}
	cancel2()
	return out
}
