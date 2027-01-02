package hostmanifest

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const defaultCollectTimeout = 3 * time.Second

var coreDevTools = []string{
	"rg", "fd", "jq", "git", "go", "cargo", "bun", "pnpm", "uv",
	"tmux", "docker", "gh", "t3", "wp-chat",
}

// CollectOpts configures host capability collection.
type CollectOpts struct {
	DoctorPath string
	Timeout    time.Duration
	HomeDir    string
	Getenv     func(string) string
	LookPath   func(string) (string, error)
	RunDoctor  func(ctx context.Context, bin string) ([]byte, error)
	SkipDoctor bool
	Version    string
}

// Disabled reports whether WP_HOST_MANIFEST disables manifest collection.
func Disabled(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	switch strings.ToLower(strings.TrimSpace(getenv("WP_HOST_MANIFEST"))) {
	case "0", "false", "off", "no", "none":
		return true
	default:
		return false
	}
}

// Collect gathers a sanitized host capability document via sysadmin-doctor when
// available, degrading gracefully to pure-Go CollectFallback otherwise.
// opts.Timeout bounds the sysadmin-doctor subprocess (so a hanging probe
// degrades cleanly to CollectFallback); ctx bounds the overall Collect call.
// The returned source is "sysadmin-doctor", "wp-fallback", or "disabled".
func Collect(ctx context.Context, opts CollectOpts) (*Document, string, error) {
	opts = normalizeOpts(opts)
	if Disabled(opts.Getenv) {
		return nil, "disabled", nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if !opts.SkipDoctor {
		bin := findDoctor(opts)
		if bin != "" {
			tctx, cancel := context.WithTimeout(ctx, opts.Timeout)
			raw, err := runDoctor(tctx, bin, opts.RunDoctor)
			cancel()
			if err == nil {
				if doc, perr := ParseDocument(raw); perr == nil {
					return doc, SourceDoctor, nil
				}
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, SourceFallback, err
	}
	return CollectFallback(opts), SourceFallback, nil
}

// CollectFallback gathers a strictly read-only, pure-Go host capability
// document without running slow subprocesses, reading env-var values, or
// touching NTFS or unmounted block devices.
func CollectFallback(opts CollectOpts) *Document {
	opts = normalizeOpts(opts)

	hostname, err := os.Hostname()
	if err != nil || strings.TrimSpace(hostname) == "" {
		hostname = "unknown"
	}

	var collectedAt uint64
	if ts := time.Now().Unix(); ts > 0 {
		collectedAt = uint64(ts)
	}
	doc := &Document{
		SchemaVersion: SchemaVersion,
		Tool:          SourceFallback,
		Version:       opts.Version,
		CollectedAt:   collectedAt,
		Redacted:      false,
		HostManifest: Manifest{
			Hostname: hostname,
			OS: OSInfo{
				Name: runtime.GOOS,
			},
			Hardware: HardwareInfo{
				Arch:     normalizeArch(runtime.GOARCH),
				CPUCores: runtime.NumCPU(),
			},
		},
	}

	collectPlatform(doc, opts)
	doc.Sanitize()
	return doc
}

func normalizeOpts(opts CollectOpts) CollectOpts {
	if opts.Timeout <= 0 {
		opts.Timeout = defaultCollectTimeout
	}
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.LookPath == nil {
		opts.LookPath = exec.LookPath
	}
	if opts.HomeDir == "" {
		if h := trustedUserHome(); h != "" {
			opts.HomeDir = h
		} else if h, err := os.UserHomeDir(); err == nil {
			opts.HomeDir = h
		}
	}
	return opts
}

// trustedUserHome returns the current user's home directory from the OS user
// database (immune to $HOME env overrides).
func trustedUserHome() string {
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		return u.HomeDir
	}
	return ""
}

// trustedDoctorPrefixes restricts auto-discovered sysadmin-doctor binaries
// (including symlink targets) to admin-managed system directories so an
// unattended session cannot plant an executable in user-writable dirs such as
// ~/.local/bin and achieve code execution on the next SessionStart refresh.
var trustedDoctorPrefixes = []string{
	"/usr/local/",
	"/usr/",
	"/opt/homebrew/",
}

// findDoctor resolves the sysadmin-doctor binary from fixed, admin-managed
// system install locations only. It deliberately ignores PATH, $HOME,
// ~/.local/bin, and env-var overrides so an untrusted repository or unattended
// session cannot redirect the probe to an attacker-controlled executable and
// poison the shared host-manifest cache.
func findDoctor(opts CollectOpts) string {
	// Explicit programmatic path (used by tests; never populated from env/CLI).
	if p := strings.TrimSpace(opts.DoctorPath); p != "" {
		if opts.RunDoctor != nil || isTrustedExecutable(p) {
			return p
		}
		return ""
	}
	if opts.RunDoctor != nil {
		return "sysadmin-doctor"
	}

	candidates := []string{
		"/usr/local/bin/sysadmin-doctor",
		"/usr/bin/sysadmin-doctor",
		"/opt/homebrew/bin/sysadmin-doctor",
	}
	for _, c := range candidates {
		if isTrustedSystemExecutable(c) {
			return c
		}
	}
	return ""
}

func isTrustedSystemExecutable(path string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	resolved = filepath.Clean(resolved)
	inTrusted := false
	for _, prefix := range trustedDoctorPrefixes {
		if strings.HasPrefix(resolved, prefix) {
			inTrusted = true
			break
		}
	}
	if !inTrusted {
		return false
	}
	return isTrustedExecutable(resolved)
}

func isTrustedExecutable(path string) bool {
	fi, err := os.Lstat(path)
	if err != nil {
		return false
	}
	perm := fi.Mode().Perm()
	return fi.Mode().IsRegular() && perm&0o111 != 0 && perm&0o002 == 0
}

func runDoctor(ctx context.Context, bin string, runner func(context.Context, string) ([]byte, error)) ([]byte, error) {
	if runner != nil {
		raw, err := runner(ctx, bin)
		if err != nil {
			return nil, err
		}
		if len(raw) > maxRawDocumentBytes {
			return nil, errDocumentTooLarge
		}
		return raw, nil
	}

	cmd := exec.CommandContext(ctx, bin, "--manifest", "--json")
	cmd.WaitDelay = 500 * time.Millisecond
	buf := &boundedBuffer{limit: maxRawDocumentBytes}
	cmd.Stdout = buf
	err := cmd.Run()
	if buf.overflow {
		return nil, errDocumentTooLarge
	}
	if err != nil {
		return nil, err
	}
	return buf.buf.Bytes(), nil
}

type boundedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		b.overflow = true
		return 0, errDocumentTooLarge
	}
	return b.buf.Write(p)
}

func normalizeArch(goarch string) string {
	switch goarch {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	default:
		return goarch
	}
}

func probeTools(lookPath func(string) (string, error)) map[string]ToolCapability {
	tools := make(map[string]ToolCapability, len(coreDevTools))
	for _, name := range coreDevTools {
		p, err := lookPath(name)
		if err == nil {
			tools[name] = ToolCapability{
				Available: true,
				Path:      p,
			}
		} else {
			tools[name] = ToolCapability{
				Available: false,
			}
		}
	}
	return tools
}

func homeCacheDirs(homeDir string) []CacheDirInfo {
	if homeDir == "" {
		return nil
	}
	specs := []struct {
		name string
		rel  string
	}{
		{"ms-playwright", filepath.Join(".cache", "ms-playwright")},
		{"uv", filepath.Join(".cache", "uv")},
		{"pnpm", filepath.Join(".cache", "pnpm")},
		{"go-build", filepath.Join(".cache", "go-build")},
		{"go-mod", filepath.Join("go", "pkg", "mod")},
		{"cargo", ".cargo"},
		{"sccache", filepath.Join(".cache", "sccache")},
	}
	out := make([]CacheDirInfo, 0, len(specs))
	for _, sp := range specs {
		out = append(out, inspectCacheDir(sp.name, filepath.Join(homeDir, sp.rel)))
	}
	return out
}

func inspectCacheDir(name, path string) CacheDirInfo {
	clean := filepath.Clean(path)
	info := CacheDirInfo{
		Name: name,
		Path: clean,
	}
	if _, err := os.Stat(clean); err != nil {
		return info
	}
	info.Exists = true
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		resolved = filepath.Clean(resolved)
		if resolved != clean {
			info.ResolvedPath = resolved
		}
	}
	return info
}
