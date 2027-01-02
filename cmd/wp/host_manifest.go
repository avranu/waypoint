package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/hostmanifest"
)

const (
	hostManifestCacheVersion    = 1
	hostManifestTTL             = 15 * time.Minute
	hostManifestMaxStale        = 24 * time.Hour
	hostManifestRefreshCooldown = 2 * time.Minute
	hostManifestColdHookBudget  = 150 * time.Millisecond
)

// hostManifestProbeTimeout bounds the external sysadmin-doctor subprocess.
// A var so tests can verify timeout-to-fallback degradation quickly.
var hostManifestProbeTimeout = 3 * time.Second

// cachedHostManifest is the local on-disk cache (~/.config/waypoint/host-manifest.json)
// so SessionStart hooks serve fresh/stale manifests from disk without invoking
// external probes. Only the structured Document is persisted; Rendered is always
// derived in memory from the sanitized Document on read.
type cachedHostManifest struct {
	Version     int                   `json:"version"`
	CacheHost   string                `json:"cache_host,omitempty"`
	RefreshedAt time.Time             `json:"refreshed_at"`
	Source      string                `json:"source"`
	Document    hostmanifest.Document `json:"document"`
	Rendered    string                `json:"-"`
}

// hostManifestCollectFn is swapped in tests to control live probing without
// invoking host binaries.
var hostManifestCollectFn = hostmanifest.Collect

// hostManifestNow is swapped in tests to verify TTL and cooldown logic.
var hostManifestNow = time.Now

var hostManifestCmd = &command{
	name: "host-manifest", group: "Setup", args: "[--refresh] [--json] [--quiet]",
	aliases: []string{"host-capabilities"},
	summary: "show or refresh this host's auto-generated capability manifest",
	about: `Reads this machine's auto-generated host-capability manifest from
sysadmin-doctor --manifest --json (falling back to a lightweight local probe
when sysadmin-doctor is not installed). Waypoint caches the result locally for
15 minutes so SessionStart hooks across Claude Code, Antigravity (T3/wp-chat),
Codex, OpenCode, and Gemini CLI stay fast and never block session startup.
On Linux hosts, the manifest standardizes background dev servers on:
  systemd-run --user -d -E PATH --expand-environment=no -- <cmd>
Set WP_HOST_MANIFEST=0 to opt out.`,
	examples: []string{
		"wp host-manifest",
		"wp host-manifest --refresh",
		"wp host-manifest --json",
	},
	run: hostManifestRun,
}

func hostManifestRun(c *cli, args []string) error {
	fs := c.flags()
	refresh := fs.Bool("refresh", false, "re-probe the host now instead of using the local cache")
	quiet := fs.Bool("quiet", false, "refresh the local cache silently (used by background hooks)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("host-manifest takes no positional arguments (got %q); use --refresh to re-probe", strings.Join(pos, " "))
	}
	if hostmanifest.Disabled(os.Getenv) {
		if *quiet {
			return nil
		}
		if c.asJSON {
			return c.emitValue(map[string]any{"disabled": true, "source": "disabled"})
		}
		c.printf("Host manifest is disabled (WP_HOST_MANIFEST).\n")
		return nil
	}
	var entry *cachedHostManifest
	if *refresh || *quiet {
		entry = c.refreshHostManifest()
	} else {
		if cached, fresh, _ := c.hostManifestCacheState(); fresh {
			entry = cached
		} else {
			entry = c.collectHostManifest()
		}
	}
	if *quiet {
		return nil
	}
	if entry == nil {
		if c.asJSON {
			return c.emitValue(map[string]any{"disabled": false, "source": "unavailable"})
		}
		return nil
	}
	if c.asJSON {
		out := struct {
			hostmanifest.Document
			Source      string    `json:"source"`
			RefreshedAt time.Time `json:"refreshed_at"`
			Rendered    string    `json:"rendered"`
		}{
			Document:    entry.Document,
			Source:      entry.Source,
			RefreshedAt: entry.RefreshedAt,
			Rendered:    entry.Rendered,
		}
		return c.emitValue(out)
	}
	if entry.Rendered != "" {
		c.printf("%s\n", entry.Rendered)
	}
	return nil
}

func (c *cli) hostManifestCachePath() string {
	return filepath.Join(c.dir, "host-manifest.json")
}

func (c *cli) hostManifestRefreshStampPath() string {
	return filepath.Join(c.dir, "host-manifest.refresh")
}

func (c *cli) hostManifestRefreshLockPath() string {
	return filepath.Join(c.dir, "host-manifest.refresh.lock")
}

func currentHostManifestHostname() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(h)
}

// hostManifestHomeDir returns the user's home directory from the OS user
// database so $HOME overrides cannot spoof cache-directory symlinks into the
// shared host-manifest cache.
func hostManifestHomeDir() string {
	if u, err := user.Current(); err == nil && u.HomeDir != "" {
		return u.HomeDir
	}
	home, _ := os.UserHomeDir()
	return home
}

func (c *cli) readHostManifestCache() *cachedHostManifest {
	if c.dir == "" {
		return nil
	}
	// #nosec G304 -- fixed filename inside Waypoint's own config dir
	raw, err := os.ReadFile(c.hostManifestCachePath())
	if err != nil || len(raw) == 0 || len(raw) > 2*hostmanifest.MaxDocumentBytes {
		return nil
	}
	var entry cachedHostManifest
	if json.Unmarshal(raw, &entry) != nil {
		return nil
	}
	if entry.Version != hostManifestCacheVersion ||
		entry.Document.SchemaVersion != hostmanifest.SchemaVersion ||
		entry.RefreshedAt.IsZero() {
		return nil
	}
	// Reject future timestamps so a tampered or skewed cache cannot stay fresh
	// indefinitely and suppress refreshes (Audit #7571.1).
	if hostManifestNow().Sub(entry.RefreshedAt) < 0 {
		return nil
	}
	// Always re-sanitize Document and re-render from sanitized fields rather
	// than trusting cached Rendered text from disk (Audit #7571.1 / #7571.5).
	entry.Document.Sanitize()
	if entry.Document.HostManifest.Hostname == "" {
		return nil
	}
	if host := currentHostManifestHostname(); host != "" {
		if entry.CacheHost != "" {
			if !strings.EqualFold(entry.CacheHost, host) {
				return nil
			}
		} else if !sameShortHostname(entry.Document.HostManifest.Hostname, host) {
			return nil
		}
	}
	home := hostManifestHomeDir()
	entry.Rendered = hostmanifest.Render(&entry.Document, home)
	if strings.TrimSpace(entry.Rendered) == "" {
		return nil
	}
	return &entry
}

func sameShortHostname(a, b string) bool {
	if strings.EqualFold(a, b) {
		return true
	}
	shortA, _, _ := strings.Cut(a, ".")
	shortB, _, _ := strings.Cut(b, ".")
	return shortA != "" && strings.EqualFold(shortA, shortB)
}

// hostManifestCacheState evaluates the local cache against hostManifestTTL and
// hostManifestMaxStale in one place so CLI, hook, and report paths agree.
func (c *cli) hostManifestCacheState() (entry *cachedHostManifest, fresh, usable bool) {
	entry = c.readHostManifestCache()
	if entry == nil {
		return nil, false, false
	}
	age := hostManifestNow().Sub(entry.RefreshedAt)
	if age < 0 {
		return nil, false, false
	}
	if age < hostManifestTTL {
		return entry, true, true
	}
	if age < hostManifestMaxStale {
		return entry, false, true
	}
	return nil, false, false
}

func writeAtomicFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-host-manifest-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func (c *cli) writeHostManifestCache(entry *cachedHostManifest) {
	if c.dir == "" || entry == nil {
		return
	}
	b, err := json.Marshal(entry)
	if err != nil || len(b) > 2*hostmanifest.MaxDocumentBytes {
		return
	}
	_ = writeAtomicFile(c.hostManifestCachePath(), b)
}

func (c *cli) collectHostManifest() *cachedHostManifest {
	home := hostManifestHomeDir()
	// Pass context.Background() with opts.Timeout so a hanging sysadmin-doctor
	// subprocess times out and degrades cleanly to pure-Go CollectFallback
	// instead of canceling the parent context and aborting collection.
	doc, src, err := hostManifestCollectFn(context.Background(), hostmanifest.CollectOpts{
		Timeout: hostManifestProbeTimeout,
		HomeDir: home,
		Version: version,
	})
	if err != nil || doc == nil {
		return nil
	}
	doc.Sanitize()
	rendered := hostmanifest.Render(doc, home)
	if rendered == "" {
		return nil
	}
	return &cachedHostManifest{
		Version:     hostManifestCacheVersion,
		CacheHost:   currentHostManifestHostname(),
		RefreshedAt: hostManifestNow().UTC(),
		Source:      src,
		Document:    *doc,
		Rendered:    rendered,
	}
}

func (c *cli) refreshHostManifest() *cachedHostManifest {
	entry := c.collectHostManifest()
	if entry == nil {
		return nil
	}
	c.writeHostManifestCache(entry)
	return entry
}

func (c *cli) maybeRefreshHostManifestInBackground() {
	if c.dir == "" {
		return
	}
	now := hostManifestNow()
	unlock, ok := tryLockAt(c.hostManifestRefreshLockPath(), now, 30*time.Second)
	if !ok {
		return
	}
	defer unlock()

	stamp := c.hostManifestRefreshStampPath()
	if raw, err := os.ReadFile(stamp); err == nil { // #nosec G304 -- fixed filename inside Waypoint's own config dir
		if ts, perr := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(raw))); perr == nil {
			if age := now.Sub(ts); age >= 0 && age < hostManifestRefreshCooldown {
				return
			}
		} else if fi, serr := os.Stat(stamp); serr == nil {
			if age := now.Sub(fi.ModTime()); age >= 0 && age < hostManifestRefreshCooldown {
				return
			}
		}
	}
	exe, err := selfExe()
	if err != nil || throwawayBuild(exe) {
		return
	}
	if err := writeAtomicFile(stamp, []byte(now.UTC().Format(time.RFC3339Nano)+"\n")); err != nil {
		c.countDrop("host_manifest_stamp_error", "SessionStart", 1)
		return
	}
	if !backgroundStart(exe, "host-manifest", "--refresh", "--quiet") {
		c.countDrop("host_manifest_bg_spawn_failed", "SessionStart", 1)
		return
	}
}

// hostManifestSessionUnattended reports whether the SessionStart belongs to an
// unattended session where Waypoint's PreToolUse guard blocks systemd-run
// (Audit #7571.2).
func (c *cli) hostManifestSessionUnattended(in hookEventInput) bool {
	if strings.TrimSpace(os.Getenv("WAYPOINT_UNATTENDED")) != "" ||
		strings.TrimSpace(os.Getenv("WAYPOINT_FOLLOWUP")) != "" ||
		strings.TrimSpace(os.Getenv("WP_TASK")) != "" {
		return true
	}
	return in.SessionID != "" && !c.state.Unattended[in.SessionID].IsZero()
}

func renderHostManifestForSession(doc *hostmanifest.Document, home string, unattended bool) string {
	if doc == nil {
		return ""
	}
	if !unattended {
		return hostmanifest.Render(doc, home)
	}
	cp := *doc
	cp.HostManifest.Conventions.BackgroundDevServer = ""
	return hostmanifest.Render(&cp, home)
}

// hostManifestForHook returns the rendered host-capability block for
// SessionStart hooks without blocking on external probes:
//   - Fresh cache (<15m): served directly from disk without spawning probes.
//   - Stale cache (15m..24h): served immediately while a detached background
//     refresh updates the cache.
//   - Cold/expired cache: triggers a detached background refresh and runs a
//     bounded pure-Go fallback (150ms ceiling) so a hung mount never stalls
//     SessionStart.
func (c *cli) hostManifestForHook(in hookEventInput) (out string) {
	defer func() {
		if r := recover(); r != nil {
			out = ""
			fmt.Fprintf(os.Stderr, "wp hook: host manifest panic recovered: %v\n", r)
			c.countDrop("host_manifest_panic", "SessionStart", 1)
		}
	}()
	if hostmanifest.Disabled(os.Getenv) {
		return ""
	}
	unattended := c.hostManifestSessionUnattended(in)
	home := hostManifestHomeDir()
	if cached, fresh, usable := c.hostManifestCacheState(); usable {
		if !fresh {
			c.maybeRefreshHostManifestInBackground()
		}
		if unattended {
			return renderHostManifestForSession(&cached.Document, home, true)
		}
		return cached.Rendered
	}
	c.maybeRefreshHostManifestInBackground()
	out, timedOut := runBoundedColdHookFallback(hostManifestColdHookBudget, unattended)
	if timedOut {
		c.countDrop("host_manifest_cold_timeout", "SessionStart", 1)
	}
	return out
}

func runBoundedColdHookFallback(budget time.Duration, unattended bool) (string, bool) {
	home := hostManifestHomeDir()
	collectFn := hostManifestCollectFn
	ver := version
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	ch := make(chan string, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintf(os.Stderr, "wp hook: cold host manifest fallback panic: %v\n", r)
				ch <- ""
			}
		}()
		doc, _, err := collectFn(ctx, hostmanifest.CollectOpts{
			Timeout:    budget,
			HomeDir:    home,
			SkipDoctor: true,
			Version:    ver,
		})
		if err != nil || doc == nil {
			ch <- ""
			return
		}
		ch <- renderHostManifestForSession(doc, home, unattended)
	}()
	select {
	case rendered := <-ch:
		return rendered, false
	case <-ctx.Done():
		return "", true
	}
}

// hostManifestForReport returns a fresh sanitized host-capability document for
// WP-ADR44 machine reports (`wp kit report` / `wp kit sync`).
func (c *cli) hostManifestForReport() (out *hostmanifest.Document) {
	defer func() {
		if r := recover(); r != nil {
			out = nil
			fmt.Fprintf(os.Stderr, "wp kit report: host manifest panic recovered: %v\n", r)
		}
	}()
	if hostmanifest.Disabled(os.Getenv) {
		return nil
	}
	if cached, fresh, _ := c.hostManifestCacheState(); fresh {
		doc := cached.Document
		doc.Sanitize()
		return &doc
	}
	entry := c.collectHostManifest()
	if entry == nil {
		return nil
	}
	doc := entry.Document
	doc.Sanitize()
	return &doc
}
