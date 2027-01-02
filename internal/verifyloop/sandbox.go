package verifyloop

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// SafeLocalBinAllowlist lists the ONLY binaries from ~/.local/bin exposed inside
// a container (excludes t3, claude, agy, agent, cursor-agent, wp).
var SafeLocalBinAllowlist = []string{"go", "gofmt", "pnpm", "pnpx", "yarn", "yarnpkg", "shellcheck"}

// ForbiddenCLIs lists host agent/orchestrator CLIs that must be masked with
// /dev/null whenever present in /usr/local/bin or ~/go/bin.
var ForbiddenCLIs = []string{"wp", "t3", "claude", "agy", "agent", "cursor-agent", "llm-task"}

var strippedEnvPrefixes = []string{
	"T3_", "T3CODE_", "ANTIGRAVITY_", "CLAUDE_", "GEMINI_",
	"CODEX_", "CURSOR_", "MCP_", "OPENCODE_CONFIG", "OPENCODE_CLI_CONFIG", "OPENCODE_SERVER",
}

var strippedEnvExact = map[string]struct{}{
	"SSH_AUTH_SOCK": {}, "GPG_AGENT_INFO": {}, "WP_TOKEN": {},
	"WAYPOINT_TOKEN": {}, "OPENCODE_API_KEY": {}, "OPENCODE_SESSION_ID": {},
}

// StripParentAgentEnv removes parent agent/orchestrator credentials, MCP bridges,
// SSH agent sockets, Waypoint tokens, and OpenCode config/server env overrides.
func StripParentAgentEnv(env []string) []string {
	clean := make([]string, 0, len(env))
	for _, kv := range env {
		key, _, ok := strings.Cut(kv, "=")
		if !ok || key == "" {
			continue
		}
		if _, banned := strippedEnvExact[key]; banned {
			continue
		}
		if slices.ContainsFunc(strippedEnvPrefixes, func(p string) bool { return strings.HasPrefix(key, p) }) {
			continue
		}
		clean = append(clean, kv)
	}
	return clean
}

// OpenCodeIsolationEnv enforces OpenCode isolation flags in Docker and host modes.
func OpenCodeIsolationEnv(model string) map[string]string {
	env := map[string]string{
		"OPENCODE_DISABLE_CLAUDE_CODE":    "1",
		"OPENCODE_DISABLE_PROJECT_CONFIG": "1",
		"OPENCODE_DISABLE_AUTOUPDATE":     "1",
	}
	if strings.HasPrefix(strings.TrimSpace(model), "basalt-") {
		env["OPENCODE_DISABLE_FREE_MODELS"] = "1"
	}
	return env
}

// StripJSONCComments removes // and /* */ comments outside JSON string literals.
func StripJSONCComments(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	inStr, esc := false, false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if inStr {
			b.WriteByte(ch)
			if esc {
				esc = false
			} else if ch == '\\' {
				esc = true
			} else if ch == '"' {
				inStr = false
			}
			continue
		}
		if ch == '"' {
			inStr = true
			b.WriteByte(ch)
		} else if ch == '/' && i+1 < len(raw) && raw[i+1] == '/' {
			for i < len(raw) && raw[i] != '\n' {
				i++
			}
			if i < len(raw) {
				b.WriteByte('\n')
			}
		} else if ch == '/' && i+1 < len(raw) && raw[i+1] == '*' {
			i += 2
			for i+1 < len(raw) && (raw[i] != '*' || raw[i+1] != '/') {
				i++
			}
			i++
		} else {
			b.WriteByte(ch)
		}
	}
	return b.String()
}

// StripJSONCTrailingCommas removes trailing commas before '}' or ']' outside JSON string literals.
func StripJSONCTrailingCommas(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	inStr, esc := false, false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if inStr {
			b.WriteByte(ch)
			if esc {
				esc = false
			} else if ch == '\\' {
				esc = true
			} else if ch == '"' {
				inStr = false
			}
			continue
		}
		if ch == '"' {
			inStr = true
			b.WriteByte(ch)
			continue
		}
		if ch == ',' {
			j := i + 1
			for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t' || raw[j] == '\n' || raw[j] == '\r') {
				j++
			}
			if j < len(raw) && (raw[j] == '}' || raw[j] == ']') {
				continue
			}
		}
		b.WriteByte(ch)
	}
	return b.String()
}

type hostOpenCodeConfig struct {
	Provider map[string]json.RawMessage `json:"provider"`
}

type sanitizedOpenCodeConfig struct {
	Schema     string                     `json:"$schema"`
	Model      string                     `json:"model,omitempty"`
	SmallModel string                     `json:"small_model,omitempty"`
	MCP        map[string]struct{}        `json:"mcp"`
	Provider   map[string]json.RawMessage `json:"provider,omitempty"`
}

func parseHostOpenCodeConfig(hostHome string) (*hostOpenCodeConfig, error) {
	if hostHome == "" {
		return nil, nil
	}
	cfgPath := filepath.Clean(filepath.Join(hostHome, ".config", "opencode", "opencode.jsonc"))
	// #nosec G304 -- reading user's local opencode.jsonc from configured hostHome
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", cfgPath, err)
	}
	cleaned := StripJSONCTrailingCommas(StripJSONCComments(string(data)))
	var cfg hostOpenCodeConfig
	if err := json.Unmarshal([]byte(cleaned), &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", cfgPath, err)
	}
	return &cfg, nil
}

// ReadProviderBaseURL extracts provider.<id>.options.baseURL from host opencode.jsonc.
func ReadProviderBaseURL(hostHome, model string) string {
	providerID, _, ok := strings.Cut(strings.TrimSpace(model), "/")
	if !ok || providerID == "" {
		return ""
	}
	cfg, err := parseHostOpenCodeConfig(hostHome)
	if err != nil || cfg == nil {
		return ""
	}
	var prov struct {
		Options struct {
			BaseURL string `json:"baseURL"`
		} `json:"options"`
	}
	if raw, exists := cfg.Provider[providerID]; exists && json.Unmarshal(raw, &prov) == nil {
		return strings.TrimSpace(prov.Options.BaseURL)
	}
	return ""
}

// BuildSanitizedOpenCodeConfig emits an ephemeral read-only opencode.jsonc with
// "mcp": {}, pinned model/small_model, and ONLY the matching provider entry.
// Returns an error if host opencode.jsonc exists and is malformed.
func BuildSanitizedOpenCodeConfig(hostHome, model string) ([]byte, error) {
	modelStr := strings.TrimSpace(model)
	providerID, modelID, hasSlash := strings.Cut(modelStr, "/")
	out := sanitizedOpenCodeConfig{
		Schema:     "https://opencode.ai/config.json",
		Model:      modelStr,
		SmallModel: modelStr,
		MCP:        map[string]struct{}{},
	}
	if hasSlash && providerID != "" {
		hostCfg, err := parseHostOpenCodeConfig(hostHome)
		if err != nil {
			return nil, err
		}
		if hostCfg != nil {
			if rawProv, ok := hostCfg.Provider[providerID]; ok {
				filtered, fErr := filterProviderEntry(rawProv, modelID)
				if fErr != nil {
					return nil, fmt.Errorf("filter provider %q: %w", providerID, fErr)
				}
				out.Provider = map[string]json.RawMessage{providerID: filtered}
			}
		}
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal sanitized opencode config: %w", err)
	}
	return append(b, '\n'), nil
}

func filterProviderEntry(rawProv json.RawMessage, modelID string) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rawProv, &fields); err != nil {
		return nil, err
	}
	if rawModels, ok := fields["models"]; ok {
		var models map[string]json.RawMessage
		if json.Unmarshal(rawModels, &models) == nil {
			filtered := make(map[string]json.RawMessage)
			if exact, exists := models[modelID]; modelID != "" && exists {
				filtered[modelID] = exact
			} else {
				for k, v := range models {
					if strings.Contains(strings.ToLower(k), "qwen") {
						filtered[k] = v
					}
				}
			}
			if len(filtered) > 0 {
				enc, err := json.Marshal(filtered)
				if err != nil {
					return nil, err
				}
				fields["models"] = enc
			} else {
				delete(fields, "models")
			}
		}
	}
	return json.Marshal(fields)
}

func IsLoopbackURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if h == "localhost" {
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// ResolveNetworkModeForModel selects bridge for cloud, remote LAN, and unknown
// endpoints (failing closed), and host (or LocalModelNetworkMode) ONLY when a
// basalt-* provider explicitly resolves to a loopback baseURL.
func ResolveNetworkModeForModel(cfg *Config, model string) (NetworkMode, error) {
	if cfg != nil && cfg.NetworkMode != "" {
		return ValidateNetworkMode(string(cfg.NetworkMode))
	}
	if strings.HasPrefix(strings.TrimSpace(model), "basalt-") {
		hostHome, localMode := "", NetworkHost
		if cfg != nil {
			hostHome = cfg.HostHome
			if cfg.LocalModelNetworkMode != "" {
				localMode = cfg.LocalModelNetworkMode
			}
		}
		if baseURL := ReadProviderBaseURL(hostHome, model); baseURL != "" && IsLoopbackURL(baseURL) {
			return ValidateNetworkMode(string(localMode))
		}
	}
	return NetworkBridge, nil
}

func forbiddenWorktreeHostDirs(hostHome, hostLogDir string) []string {
	dirs := []string{"/etc", "/proc", "/sys", "/dev"}
	if hostLogDir != "" {
		dirs = append(dirs, filepath.Clean(hostLogDir))
	}
	homes := make([]string, 0, 2)
	if hostHome != "" {
		homes = append(homes, filepath.Clean(hostHome))
	}
	if uh, err := os.UserHomeDir(); err == nil && uh != "" {
		uh = filepath.Clean(uh)
		if !slices.Contains(homes, uh) {
			homes = append(homes, uh)
		}
	}
	for _, h := range homes {
		dirs = append(dirs,
			filepath.Join(h, ".ssh"),
			filepath.Join(h, ".config", "waypoint"),
			filepath.Join(h, ".config", "opencode"),
		)
	}
	return dirs
}

func isForbiddenWorktreePath(candidate string, forbiddenDirs []string) (string, bool) {
	for _, f := range forbiddenDirs {
		if pathsOverlapResolved(candidate, f) {
			return f, true
		}
	}
	return "", false
}

func isRegularFileNoFollow(p string) bool {
	// #nosec G703 -- path has already been symlink-resolved and validated by caller
	info, err := os.Lstat(p)
	return err == nil && info.Mode().IsRegular()
}

func isDirNoFollow(p string) bool {
	// #nosec G703 -- path has already been symlink-resolved and validated by caller
	info, err := os.Lstat(p)
	return err == nil && info.IsDir()
}

func resolveValidatedGitWorktreeDirs(repoPath, hostHome, hostLogDir string) (gitdir, commondir string, err error) {
	if repoPath == "" {
		return "", "", nil
	}
	repoPath = filepath.Clean(repoPath)
	dotGit := filepath.Join(repoPath, ".git")
	info, lErr := os.Lstat(dotGit)
	if lErr != nil {
		if os.IsNotExist(lErr) {
			return "", "", nil
		}
		return "", "", fmt.Errorf("lstat %s: %w", dotGit, lErr)
	}
	if info.IsDir() {
		return "", "", nil
	}
	if !info.Mode().IsRegular() {
		return "", "", fmt.Errorf("refusing non-regular .git pointer %s", dotGit)
	}

	data, exists, rErr := ReadRegularFileNoFollow(dotGit)
	if rErr != nil || !exists {
		return "", "", fmt.Errorf("read .git pointer %s: %w", dotGit, rErr)
	}
	firstLine, _, _ := strings.Cut(string(data), "\n")
	rawDir, ok := strings.CutPrefix(strings.TrimRight(firstLine, "\r"), "gitdir:")
	if !ok {
		return "", "", fmt.Errorf("invalid .git pointer %s: missing gitdir prefix", dotGit)
	}
	rawPath := strings.TrimSpace(rawDir)
	if rawPath == "" {
		return "", "", fmt.Errorf("invalid .git pointer %s: empty gitdir", dotGit)
	}
	if !filepath.IsAbs(rawPath) {
		rawPath = filepath.Join(repoPath, rawPath)
	}
	rawPath = filepath.Clean(rawPath)

	forbidden := forbiddenWorktreeHostDirs(hostHome, hostLogDir)
	if f, blocked := isForbiddenWorktreePath(rawPath, forbidden); blocked {
		return "", "", fmt.Errorf("refusing .git gitdir %s overlapping forbidden host directory %s", rawPath, f)
	}
	resolvedGitDir, symErr := filepath.EvalSymlinks(rawPath)
	if symErr != nil {
		return "", "", fmt.Errorf("resolve .git gitdir %s: %w", rawPath, symErr)
	}
	resolvedGitDir = filepath.Clean(resolvedGitDir)
	if f, blocked := isForbiddenWorktreePath(resolvedGitDir, forbidden); blocked {
		return "", "", fmt.Errorf("refusing resolved .git gitdir %s overlapping forbidden host directory %s", resolvedGitDir, f)
	}
	// #nosec G703 -- gitdir has been symlink-resolved and verified against forbidden host paths
	gdInfo, gdErr := os.Stat(resolvedGitDir)
	if gdErr != nil || !gdInfo.IsDir() {
		return "", "", fmt.Errorf("invalid .git gitdir %s: not a directory", resolvedGitDir)
	}
	if !isRegularFileNoFollow(filepath.Join(resolvedGitDir, "HEAD")) {
		return "", "", fmt.Errorf("invalid .git gitdir %s: missing regular HEAD marker", resolvedGitDir)
	}
	gitdir = resolvedGitDir

	commonFile := filepath.Join(gitdir, "commondir")
	// #nosec G703 -- commonFile is joined under validated gitdir
	cfInfo, cfErr := os.Lstat(commonFile)
	if cfErr != nil {
		if os.IsNotExist(cfErr) {
			return gitdir, "", nil
		}
		return "", "", fmt.Errorf("lstat commondir %s: %w", commonFile, cfErr)
	}
	if !cfInfo.Mode().IsRegular() {
		return "", "", fmt.Errorf("refusing non-regular commondir file %s", commonFile)
	}
	commonBytes, _, cReadErr := ReadRegularFileNoFollow(commonFile)
	if cReadErr != nil {
		return "", "", fmt.Errorf("read commondir %s: %w", commonFile, cReadErr)
	}
	line, _, _ := strings.Cut(string(commonBytes), "\n")
	rel := strings.TrimSpace(strings.TrimRight(line, "\r"))
	if rel == "" {
		return gitdir, "", nil
	}
	cRaw := rel
	if !filepath.IsAbs(cRaw) {
		cRaw = filepath.Join(gitdir, cRaw)
	}
	cRaw = filepath.Clean(cRaw)
	if f, blocked := isForbiddenWorktreePath(cRaw, forbidden); blocked {
		return "", "", fmt.Errorf("refusing .git commondir %s overlapping forbidden host directory %s", cRaw, f)
	}
	resolvedCommon, cSymErr := filepath.EvalSymlinks(cRaw)
	if cSymErr != nil {
		return "", "", fmt.Errorf("resolve .git commondir %s: %w", cRaw, cSymErr)
	}
	resolvedCommon = filepath.Clean(resolvedCommon)
	if f, blocked := isForbiddenWorktreePath(resolvedCommon, forbidden); blocked {
		return "", "", fmt.Errorf("refusing resolved .git commondir %s overlapping forbidden host directory %s", resolvedCommon, f)
	}
	// #nosec G703 -- commondir has been symlink-resolved and verified against forbidden host paths
	cdInfo, cdErr := os.Stat(resolvedCommon)
	if cdErr != nil || !cdInfo.IsDir() {
		return "", "", fmt.Errorf("invalid .git commondir %s: not a directory", resolvedCommon)
	}
	if !isRegularFileNoFollow(filepath.Join(resolvedCommon, "HEAD")) && !isDirNoFollow(filepath.Join(resolvedCommon, "objects")) {
		return "", "", fmt.Errorf("invalid .git commondir %s: missing HEAD or objects git marker", resolvedCommon)
	}
	return gitdir, resolvedCommon, nil
}

// ResolveGitWorktreeDirs resolves and validates gitdir and commondir when
// <repo>/.git is a linked worktree pointer file (`gitdir: ...`).
func ResolveGitWorktreeDirs(repoPath string) (gitdir, commondir string) {
	hostHome, _ := os.UserHomeDir()
	gd, cd, err := resolveValidatedGitWorktreeDirs(repoPath, hostHome, "")
	if err != nil {
		return "", ""
	}
	return gd, cd
}

// SandboxHome holds ephemeral per-attempt isolated HOME/XDG paths.
type SandboxHome struct {
	HomeDir            string
	XDGConfig          string
	XDGData            string
	XDGCache           string
	XDGState           string
	TmpDir             string
	SafeBinDir         string
	OpenCodeConfigFile string
	AuthFile           string
}

func (sb *SandboxHome) SanitizedWaypointEnv() map[string]string {
	return map[string]string{
		"HOME":                sb.HomeDir,
		"XDG_CONFIG_HOME":     sb.XDGConfig,
		"XDG_DATA_HOME":       sb.XDGData,
		"XDG_CACHE_HOME":      sb.XDGCache,
		"XDG_STATE_HOME":      sb.XDGState,
		"WP_TOKEN":            "",
		"WAYPOINT_TOKEN":      "",
		"WAYPOINT_CONFIG_DIR": filepath.Join(sb.XDGConfig, "waypoint-disabled"),
	}
}

// PrepareSandboxHome creates an ephemeral HOME/XDG tree with a sanitized opencode.jsonc
// and optional auth.json (stored as sibling :ro files outside XDG dirs in Docker mode).
func PrepareSandboxHome(baseDir, hostHome, model string, includeOpenCodeAuth, forHostMode bool) (sb *SandboxHome, err error) {
	if err = os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("create sandbox homes base %s: %w", baseDir, err)
	}
	sbHome, mkErr := os.MkdirTemp(baseDir, "sb-")
	if mkErr != nil {
		return nil, fmt.Errorf("create ephemeral sandbox home: %w", mkErr)
	}
	sb = &SandboxHome{
		HomeDir:    sbHome,
		XDGConfig:  filepath.Join(sbHome, "xdg-config"),
		XDGData:    filepath.Join(sbHome, "xdg-data"),
		XDGCache:   filepath.Join(sbHome, "xdg-cache"),
		XDGState:   filepath.Join(sbHome, "xdg-state"),
		TmpDir:     filepath.Join(sbHome, "tmp"),
		SafeBinDir: filepath.Join(sbHome, "safe-local-bin"),
	}
	defer func() {
		if err != nil {
			if cleanErr := CleanupSandboxHome(sb); cleanErr != nil {
				err = fmt.Errorf("%w (cleanup: %v)", err, cleanErr)
			}
			sb = nil
		}
	}()

	for _, d := range []string{
		sb.XDGConfig, filepath.Join(sb.XDGConfig, "opencode"),
		sb.XDGData, filepath.Join(sb.XDGData, "opencode"),
		sb.XDGCache, sb.XDGState, sb.TmpDir, sb.SafeBinDir,
	} {
		if err = os.MkdirAll(d, 0o700); err != nil {
			return nil, fmt.Errorf("create %s: %w", d, err)
		}
	}
	if err = os.WriteFile(filepath.Join(sb.HomeDir, ".gitconfig"), nil, 0o600); err != nil {
		return nil, fmt.Errorf("create .gitconfig stub: %w", err)
	}
	sanitizedJSON, cfgErr := BuildSanitizedOpenCodeConfig(hostHome, model)
	if cfgErr != nil {
		return nil, cfgErr
	}

	if forHostMode {
		if err = os.WriteFile(filepath.Join(sb.XDGConfig, "opencode", "opencode.jsonc"), sanitizedJSON, 0o400); err != nil {
			return nil, err
		}
		if includeOpenCodeAuth && hostHome != "" {
			copyAuthIfPresent(filepath.Join(hostHome, ".local", "share", "opencode", "auth.json"), filepath.Join(sb.XDGData, "opencode", "auth.json"))
		}
		return sb, nil
	}

	baseName := filepath.Base(sbHome)
	sb.OpenCodeConfigFile = filepath.Join(baseDir, baseName+"-opencode.jsonc")
	if err = os.WriteFile(sb.OpenCodeConfigFile, sanitizedJSON, 0o400); err != nil {
		return nil, err
	}
	if err = os.WriteFile(filepath.Join(sb.XDGConfig, "opencode", "opencode.jsonc"), nil, 0o600); err != nil {
		return nil, err
	}
	if includeOpenCodeAuth && hostHome != "" {
		siblingAuth := filepath.Join(baseDir, baseName+"-auth.json")
		if copyAuthIfPresent(filepath.Join(hostHome, ".local", "share", "opencode", "auth.json"), siblingAuth) {
			sb.AuthFile = siblingAuth
			if err = os.WriteFile(filepath.Join(sb.XDGData, "opencode", "auth.json"), nil, 0o600); err != nil {
				return nil, err
			}
		}
	}
	return sb, nil
}

func copyAuthIfPresent(src, dst string) bool {
	// #nosec G304 -- copies user's local opencode auth.json into ephemeral sandbox path
	data, err := os.ReadFile(filepath.Clean(src))
	if err != nil {
		return false
	}
	// #nosec G703 -- dst is an internal ephemeral sandbox path created by PrepareSandboxHome
	return os.WriteFile(filepath.Clean(dst), data, 0o400) == nil
}

func CleanupSandboxHome(sb *SandboxHome) error {
	if sb == nil {
		return nil
	}
	var firstErr error
	if sb.HomeDir != "" {
		if err := os.RemoveAll(sb.HomeDir); err != nil && !os.IsNotExist(err) {
			firstErr = err
		}
	}
	for _, sibling := range []string{sb.OpenCodeConfigFile, sb.AuthFile} {
		if sibling != "" {
			if err := os.Remove(sibling); err != nil && !os.IsNotExist(err) && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func SanitizeContainerName(prefix, title string) string {
	lower := strings.ToLower(strings.TrimSpace(title))
	var slug strings.Builder
	prevDash := false
	for i := 0; i < len(lower) && slug.Len() < 36; i++ {
		c := lower[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-' {
			slug.WriteByte(c)
			prevDash = false
		} else if !prevDash && slug.Len() > 0 {
			slug.WriteByte('-')
			prevDash = true
		}
	}
	s := strings.Trim(slug.String(), "-")
	if s == "" {
		s = "worker"
	}
	return fmt.Sprintf("%s-%s-%d-%s", prefix, s, os.Getpid(), strconv.FormatInt(time.Now().UnixNano(), 36))
}

type BindMount struct {
	Src      string
	Dst      string
	ReadOnly bool
}

type SandboxOptions struct {
	Image                string
	ContainerName        string
	InnerCmd             string
	InnerArgs            []string
	StepDir              string
	StateDir             string
	HostLogDir           string
	WorkspaceAccess      WorkspaceAccess
	ReadOnly             bool
	WritableRepos        []string
	ReadOnlyRepos        []string
	ReadOnlyFiles        []string
	RubricExtensionsFile string
	RubricWritable       bool
	MemoryLimit          string
	CPULimit             string
	HostHome             string
	UID                  int
	GID                  int
	EnvOverrides         map[string]string
	DockerBin            string
	SandboxHome          *SandboxHome
	NetworkMode          NetworkMode
	IncludeOpenCodeAuth  bool
	Model                string
	Workdir              string
}

type SandboxInvocation struct {
	Cmd             string
	Args            []string
	ContainerName   string
	SandboxHome     *SandboxHome
	WorkspaceAccess WorkspaceAccess
	NetworkMode     NetworkMode
	WritableRepos   []string
	ReadOnlyRepos   []string
	Mounts          []BindMount
}

type mountBuilder struct {
	hostLogDir string
	seen       map[string]struct{}
	mounts     []BindMount
	args       []string
	err        error
}

// add normalizes src and dst with filepath.Clean BEFORE deduplicating so paths
// like /repo/.git/ or /repo/./.git can never bypass .git:ro protection, and
// checks both lexical and symlink-resolved paths against HostLogDir.
func (m *mountBuilder) add(src, dst string, readonly bool) {
	if m.err != nil || src == "" {
		return
	}
	cleanSrc := filepath.Clean(src)
	if dst == "" {
		dst = cleanSrc
	}
	cleanDst := filepath.Clean(dst)
	if pathsOverlapResolved(cleanSrc, m.hostLogDir) || pathsOverlapResolved(cleanDst, m.hostLogDir) {
		m.err = fmt.Errorf("refusing to mount HostLogDir path %s -> %s into container", cleanSrc, cleanDst)
		return
	}
	if _, err := os.Stat(cleanSrc); err != nil {
		return
	}
	if _, exists := m.seen[cleanDst]; exists {
		return
	}
	m.seen[cleanDst] = struct{}{}
	m.mounts = append(m.mounts, BindMount{Src: cleanSrc, Dst: cleanDst, ReadOnly: readonly})
	spec := fmt.Sprintf("type=bind,src=%s,dst=%s", cleanSrc, cleanDst)
	if readonly {
		spec += ",readonly"
	}
	m.args = append(m.args, "--mount", spec)
}

func maskForbiddenCLIs(mb *mountBuilder, binDirs, mountedRoots []string) {
	for _, binDir := range binDirs {
		if binDir == "" {
			continue
		}
		for _, cli := range ForbiddenCLIs {
			candidate := filepath.Join(binDir, cli)
			info, err := os.Lstat(candidate)
			if err != nil {
				continue
			}
			if !info.IsDir() {
				mb.add("/dev/null", candidate, true)
			}
			if target, symErr := filepath.EvalSymlinks(candidate); symErr == nil {
				cleanTarget := filepath.Clean(target)
				if cleanTarget != filepath.Clean(candidate) {
					// #nosec G703 -- target comes from EvalSymlinks of local binDir entry and is only checked before masking with /dev/null
					if tInfo, tErr := os.Stat(cleanTarget); tErr == nil && !tInfo.IsDir() {
						for _, root := range mountedRoots {
							if root == "" {
								continue
							}
							if isSubpathOrEqual(filepath.Clean(root), cleanTarget) || isSubpathOrEqual(resolvePathForOverlap(root), cleanTarget) {
								mb.add("/dev/null", cleanTarget, true)
								break
							}
						}
					}
				}
			}
		}
	}
}

// BuildSandboxInvocation constructs a hardened Docker `run` invocation with
// full qwen-loop containment parity.
func BuildSandboxInvocation(opts SandboxOptions) (inv *SandboxInvocation, err error) {
	if opts.Image == "" {
		return nil, fmt.Errorf("build sandbox invocation requires a Docker image")
	}
	if opts.StepDir == "" {
		return nil, fmt.Errorf("build sandbox invocation requires StepDir")
	}
	access := opts.WorkspaceAccess
	if access == "" {
		access = AccessRO
	}
	if _, err := ValidateWorkspaceAccess(string(access)); err != nil {
		return nil, err
	}
	writableRepos, readOnlyRepos, rubricWritable := opts.WritableRepos, opts.ReadOnlyRepos, opts.RubricWritable
	if opts.ReadOnly {
		access = AccessRO
		readOnlyRepos = append(append([]string(nil), writableRepos...), readOnlyRepos...)
		writableRepos = nil
		rubricWritable = false
	}
	netMode := opts.NetworkMode
	if netMode == "" {
		netMode = NetworkBridge
	}
	if _, err := ValidateNetworkMode(string(netMode)); err != nil {
		return nil, err
	}

	stepDir := absCleanPath(opts.StepDir)
	if err := os.MkdirAll(stepDir, 0o750); err != nil {
		return nil, fmt.Errorf("create step dir %s: %w", stepDir, err)
	}
	stateDir := absCleanPath(firstNonEmpty(opts.StateDir, filepath.Dir(stepDir)))
	hostLogDir := absCleanPath(firstNonEmpty(opts.HostLogDir, HostLogDirPath(stateDir)))
	if pathsOverlapResolved(stepDir, hostLogDir) {
		return nil, fmt.Errorf("refusing to mount stepDir %s overlapping HostLogDir %s", stepDir, hostLogDir)
	}

	hostHome := opts.HostHome
	if hostHome == "" {
		if h, err := os.UserHomeDir(); err == nil {
			hostHome = h
		}
	}
	createdSB := opts.SandboxHome == nil
	sb := opts.SandboxHome
	if sb == nil {
		sb, err = PrepareSandboxHome(filepath.Join(stateDir, ".sandbox-homes"), hostHome, opts.Model, opts.IncludeOpenCodeAuth, false)
		if err != nil {
			return nil, err
		}
		defer func() {
			if err != nil && createdSB {
				if cleanErr := CleanupSandboxHome(sb); cleanErr != nil {
					err = fmt.Errorf("%w (cleanup sandbox home: %v)", err, cleanErr)
				}
			}
		}()
	}

	uid, gid := opts.UID, opts.GID
	if uid == 0 && gid == 0 {
		uid, gid = currentUIDGID()
	}
	containerName := firstNonEmpty(opts.ContainerName, SanitizeContainerName("wp-verify", "worker"))
	workdir := absCleanPath(firstNonEmpty(opts.Workdir, stepDir))

	mb := &mountBuilder{
		hostLogDir: hostLogDir,
		seen:       make(map[string]struct{}),
		args: []string{
			"run", "--rm", "--init", "--entrypoint", "",
			"--name", containerName,
			"--user", fmt.Sprintf("%d:%d", uid, gid),
			"--cap-drop=ALL",
			"--security-opt=no-new-privileges",
			"--pids-limit=512",
			"--memory", firstNonEmpty(opts.MemoryLimit, "4g"),
			"--cpus", firstNonEmpty(opts.CPULimit, "2"),
			"--network=" + string(netMode),
			"-w", workdir,
		},
	}

	// 1. Read-only host toolchains & TLS certs (never ~/.ssh, ~/.config/waypoint, ~/.config/opencode).
	var hostGoRoot, hostGoModCache, hostGoBin string
	if hostHome != "" {
		hostGoRoot = filepath.Join(hostHome, ".local", "share", "go")
		hostGoModCache = filepath.Join(hostHome, "go", "pkg", "mod")
		hostGoBin = filepath.Join(hostHome, "go", "bin")
		for _, p := range []string{
			filepath.Join(hostHome, ".bun"), hostGoRoot, hostGoModCache, hostGoBin,
			filepath.Join(hostHome, ".local", "share", "pnpm"), filepath.Join(hostHome, ".cache", "node"),
		} {
			mb.add(p, p, true)
		}
	}
	mb.add("/usr/local", "/usr/local", true)
	maskForbiddenCLIs(mb, []string{"/usr/local/bin", hostGoBin}, []string{"/usr/local", hostGoBin})
	mb.add("/etc/ssl/certs", "/etc/ssl/certs", true)

	// Mount ONLY allowlisted ~/.local/bin tools (excludes t3, claude, agy, agent, cursor-agent, wp).
	if hostHome != "" && sb.SafeBinDir != "" {
		mountSafeLocalBins(mb, filepath.Join(hostHome, ".local", "bin"), sb.SafeBinDir, hostGoRoot)
	}

	// 2. Ephemeral HOME/XDG + sanitized opencode.jsonc :ro + optional auth.json :ro.
	mb.add(sb.HomeDir, sb.HomeDir, false)
	if hostHome != "" {
		mb.add(filepath.Join(hostHome, ".gitconfig"), filepath.Join(sb.HomeDir, ".gitconfig"), true)
	}
	mb.add(sb.XDGConfig, sb.XDGConfig, false)
	mb.add(sb.OpenCodeConfigFile, filepath.Join(sb.XDGConfig, "opencode", "opencode.jsonc"), true)
	mb.add(sb.XDGData, sb.XDGData, false)
	if opts.IncludeOpenCodeAuth && sb.AuthFile != "" {
		mb.add(sb.AuthFile, filepath.Join(sb.XDGData, "opencode", "auth.json"), true)
	}
	mb.add(sb.XDGCache, sb.XDGCache, false)
	mb.add(sb.XDGState, sb.XDGState, false)
	tmpPrefix := "/tmp" + string(os.PathSeparator)
	if !strings.HasPrefix(stepDir, tmpPrefix) && !strings.HasPrefix(stateDir, tmpPrefix) && !strings.HasPrefix(sb.HomeDir, tmpPrefix) {
		mb.add(sb.TmpDir, "/tmp", false)
	}

	// 3. Step work directory + explicit read-only files + optional rubric-extensions.md.
	mb.add(stepDir, stepDir, false)
	for _, f := range opts.ReadOnlyFiles {
		af := absCleanPath(f)
		mb.add(af, af, true)
	}
	if opts.RubricExtensionsFile != "" {
		rubricFile := absCleanPath(opts.RubricExtensionsFile)
		if info, lErr := os.Lstat(rubricFile); lErr == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				return nil, fmt.Errorf("refusing symlink or non-regular RubricExtensionsFile %s", rubricFile)
			}
		} else if !os.IsNotExist(lErr) {
			return nil, fmt.Errorf("lstat RubricExtensionsFile %s: %w", rubricFile, lErr)
		} else if rubricWritable {
			if mkErr := os.MkdirAll(filepath.Dir(rubricFile), 0o750); mkErr != nil {
				return nil, mkErr
			}
			// #nosec G304 -- rubricFile was verified non-existent via Lstat and is opened with O_CREATE|O_EXCL
			f, openErr := os.OpenFile(rubricFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if openErr != nil {
				return nil, fmt.Errorf("create RubricExtensionsFile %s: %w", rubricFile, openErr)
			}
			if _, wErr := f.WriteString("# Rubric Extensions\n"); wErr != nil {
				_ = f.Close()
				return nil, wErr
			}
			if cErr := f.Close(); cErr != nil {
				return nil, cErr
			}
		}
		mb.add(rubricFile, rubricFile, !rubricWritable)
	}

	// 4. Role-scoped repo mounts with strict .git:ro and linked worktree support.
	var mountedRW, mountedRO []string
	mountRepo := func(rawRepo string, readonly bool) {
		if rawRepo == "" {
			return
		}
		rp := absCleanPath(rawRepo)
		if _, statErr := os.Stat(rp); statErr != nil {
			return
		}
		mb.add(rp, rp, readonly)
		if !readonly {
			mb.add(filepath.Join(rp, ".git"), filepath.Join(rp, ".git"), true)
		}
		gitdir, commondir, wtErr := resolveValidatedGitWorktreeDirs(rp, hostHome, hostLogDir)
		if wtErr != nil {
			mb.err = wtErr
			return
		}
		if gitdir != "" {
			mb.add(gitdir, gitdir, true)
			mb.add(commondir, commondir, true)
		}
		if readonly {
			if !slices.Contains(mountedRO, rp) {
				mountedRO = append(mountedRO, rp)
			}
		} else if !slices.Contains(mountedRW, rp) {
			mountedRW = append(mountedRW, rp)
		}
	}
	switch access {
	case AccessRW:
		for _, rp := range writableRepos {
			mountRepo(rp, false)
		}
		for _, rp := range readOnlyRepos {
			if !slices.Contains(mountedRW, filepath.Clean(rp)) {
				mountRepo(rp, true)
			}
		}
	case AccessRO:
		for _, rp := range append(append([]string(nil), writableRepos...), readOnlyRepos...) {
			mountRepo(rp, true)
		}
	}
	if mb.err != nil {
		return nil, mb.err
	}

	// 5. Sanitized container environment.
	envMap := buildContainerEnv(sb, hostHome, hostGoRoot, hostGoModCache, hostGoBin, opts.Model, opts.EnvOverrides)
	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		mb.args = append(mb.args, "-e", k+"="+envMap[k])
	}
	mb.args = append(mb.args, opts.Image, opts.InnerCmd)
	mb.args = append(mb.args, opts.InnerArgs...)

	return &SandboxInvocation{
		Cmd:             firstNonEmpty(opts.DockerBin, "docker"),
		Args:            mb.args,
		ContainerName:   containerName,
		SandboxHome:     sb,
		WorkspaceAccess: access,
		NetworkMode:     netMode,
		WritableRepos:   mountedRW,
		ReadOnlyRepos:   mountedRO,
		Mounts:          mb.mounts,
	}, nil
}

func mountSafeLocalBins(mb *mountBuilder, hostLocalBin, safeBinDir, hostGoRoot string) {
	info, err := os.Stat(hostLocalBin)
	if err != nil || !info.IsDir() {
		return
	}
	var overlays []BindMount
	for _, tool := range SafeLocalBinAllowlist {
		hostTool := filepath.Join(hostLocalBin, tool)
		if _, err := os.Stat(hostTool); err != nil {
			continue
		}
		realTarget, err := filepath.EvalSymlinks(hostTool)
		if err != nil {
			continue
		}
		realTarget = filepath.Clean(realTarget)
		inTree := strings.HasPrefix(realTarget, "/usr/local/") ||
			(hostGoRoot != "" && strings.HasPrefix(realTarget, filepath.Clean(hostGoRoot)+string(os.PathSeparator)))
		stubPath := filepath.Join(safeBinDir, tool)
		if inTree {
			if err := os.Symlink(realTarget, stubPath); err != nil && !os.IsExist(err) {
				continue
			}
		} else {
			if err := os.WriteFile(stubPath, nil, 0o600); err != nil {
				continue
			}
			overlays = append(overlays, BindMount{Src: realTarget, Dst: filepath.Join(hostLocalBin, tool), ReadOnly: true})
		}
	}
	mb.add(safeBinDir, hostLocalBin, true)
	for _, ov := range overlays {
		mb.add(ov.Src, ov.Dst, true)
	}
}

func buildContainerEnv(sb *SandboxHome, hostHome, hostGoRoot, hostGoModCache, hostGoBin, model string, overrides map[string]string) map[string]string {
	var pathEntries []string
	if hostHome != "" {
		pathEntries = append(pathEntries, filepath.Join(hostHome, ".bun", "bin"), filepath.Join(hostHome, ".local", "bin"))
		if hostGoBin != "" {
			if _, err := os.Stat(hostGoBin); err == nil {
				pathEntries = append(pathEntries, hostGoBin)
			}
		}
	}
	pathEntries = append(pathEntries, "/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin")

	env := sb.SanitizedWaypointEnv()
	for k, v := range OpenCodeIsolationEnv(model) {
		env[k] = v
	}
	env["TMPDIR"] = "/tmp"
	env["SSL_CERT_FILE"] = "/etc/ssl/certs/ca-certificates.crt"
	env["PATH"] = strings.Join(pathEntries, ":")
	env["GOCACHE"] = "/tmp/go-build"
	env["GOPATH"] = "/tmp/gopath"
	if hostGoRoot != "" {
		if _, err := os.Stat(hostGoRoot); err == nil {
			env["GOROOT"] = hostGoRoot
		}
	}
	if hostGoModCache != "" {
		if _, err := os.Stat(hostGoModCache); err == nil {
			env["GOMODCACHE"] = hostGoModCache
		}
	}
	if hostHome != "" {
		corepackHome := filepath.Join(hostHome, ".cache", "node", "corepack")
		if _, err := os.Stat(corepackHome); err == nil {
			env["COREPACK_HOME"] = corepackHome
			env["COREPACK_ENABLE_NETWORK"] = "0"
		}
	}
	for k, v := range overrides {
		env[k] = v
	}
	return env
}

func isSubpathOrEqual(parent, child string) bool {
	if parent == "" || child == "" {
		return false
	}
	if parent == child {
		return true
	}
	sep := string(os.PathSeparator)
	if parent == sep {
		return strings.HasPrefix(child, sep)
	}
	return strings.HasPrefix(child, parent+sep)
}

func pathsOverlap(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	return isSubpathOrEqual(ca, cb) || isSubpathOrEqual(cb, ca)
}

func absCleanPath(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

func resolvePathForOverlap(p string) string {
	if p == "" {
		return ""
	}
	clean := absCleanPath(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func pathsOverlapResolved(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if pathsOverlap(a, b) {
		return true
	}
	ra := resolvePathForOverlap(a)
	rb := resolvePathForOverlap(b)
	return pathsOverlap(ra, b) || pathsOverlap(a, rb) || pathsOverlap(ra, rb)
}

func IsDockerAvailable(ctx context.Context, dockerBin string) bool {
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	// #nosec G204 -- intentional invocation of configured docker CLI binary
	return exec.CommandContext(qctx, firstNonEmpty(dockerBin, "docker"), "info", "--format", "{{.ServerVersion}}").Run() == nil
}

func SelectDockerImage(ctx context.Context, preferredImage, dockerBin string) string {
	bin := firstNonEmpty(dockerBin, "docker")
	cands := []string{
		"gate-job:1", "ubuntu:24.04", "node:24.20.0-trixie-slim",
		"golang:1.27-bookworm", "node:24-bookworm-slim", "node:24-slim", "debian:bookworm-slim",
	}
	if preferredImage != "" {
		cands = append([]string{preferredImage}, cands...)
	}
	for _, img := range cands {
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		// #nosec G204 -- intentional invocation of configured docker CLI binary to inspect cached image
		err := exec.CommandContext(qctx, bin, "image", "inspect", img).Run()
		cancel()
		if err == nil {
			return img
		}
	}
	return ""
}

func StopDockerContainer(ctx context.Context, containerName, dockerBin string) error {
	if containerName == "" {
		return nil
	}
	qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// #nosec G204 -- intentional invocation of configured docker CLI binary to stop owned container
	out, err := exec.CommandContext(qctx, firstNonEmpty(dockerBin, "docker"), "rm", "-f", containerName).CombinedOutput()
	if err != nil && !strings.Contains(strings.ToLower(string(out)), "no such container") {
		return fmt.Errorf("docker rm -f %s: %w (%s)", containerName, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func InspectDockerContainer(ctx context.Context, containerName, dockerBin string) (float64, string) {
	if containerName == "" {
		return 0, ""
	}
	bin := firstNonEmpty(dockerBin, "docker")
	var cpu float64
	q1, c1 := context.WithTimeout(ctx, 5*time.Second)
	// #nosec G204 -- intentional invocation of configured docker CLI binary to inspect container CPU
	if out, err := exec.CommandContext(q1, bin, "stats", "--no-stream", "--format", "{{.CPUPerc}}", containerName).Output(); err == nil {
		if v, pErr := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(string(out)), "%"), 64); pErr == nil {
			cpu = v
		}
	}
	c1()

	var procs string
	q2, c2 := context.WithTimeout(ctx, 5*time.Second)
	// #nosec G204 -- intentional invocation of configured docker CLI binary to inspect container processes
	if out, err := exec.CommandContext(q2, bin, "top", containerName, "-eo", "pid,ppid,pcpu,etime,args").Output(); err == nil {
		procs = strings.TrimSpace(string(out))
	}
	c2()
	return cpu, procs
}
