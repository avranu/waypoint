package main

import (
	"context"
	"encoding/json"
	"os"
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
	hostManifestProbeTimeout    = 3 * time.Second
)

// cachedHostManifest is the local on-disk cache (~/.config/waypoint/host-manifest.json)
// so SessionStart hooks stay sub-millisecond and never block on slow probes.
type cachedHostManifest struct {
	Version     int                   `json:"version"`
	RefreshedAt time.Time             `json:"refreshed_at"`
	Source      string                `json:"source"`
	Document    hostmanifest.Document `json:"document"`
	Rendered    string                `json:"rendered"`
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
Codex, OpenCode, and Gemini CLI stay sub-millisecond and never block session
startup. Set WP_HOST_MANIFEST=0 to opt out.`,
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
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	if hostmanifest.Disabled(os.Getenv) {
		if !*quiet && !c.asJSON {
			c.printf("Host manifest is disabled (WP_HOST_MANIFEST).\n")
		}
		return nil
	}
	var entry *cachedHostManifest
	if !*refresh && !*quiet {
		if cached := c.readHostManifestCache(); cached != nil && hostManifestNow().Sub(cached.RefreshedAt) < hostManifestTTL {
			entry = cached
		}
	}
	if entry == nil {
		entry = c.refreshHostManifest()
	}
	if *quiet || entry == nil {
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

func currentHostManifestHostname() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(h)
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
		entry.Document.HostManifest.Hostname == "" ||
		strings.TrimSpace(entry.Rendered) == "" ||
		entry.RefreshedAt.IsZero() {
		return nil
	}
	if host := currentHostManifestHostname(); host != "" && !strings.EqualFold(entry.Document.HostManifest.Hostname, host) {
		return nil
	}
	return &entry
}

func (c *cli) writeHostManifestCache(entry *cachedHostManifest) {
	if c.dir == "" || entry == nil {
		return
	}
	b, err := json.Marshal(entry)
	if err != nil || len(b) > 2*hostmanifest.MaxDocumentBytes {
		return
	}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(c.dir, ".host-manifest-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, c.hostManifestCachePath()); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func (c *cli) refreshHostManifest() *cachedHostManifest {
	home, _ := os.UserHomeDir()
	ctx, cancel := context.WithTimeout(context.Background(), hostManifestProbeTimeout)
	defer cancel()
	doc, src, err := hostManifestCollectFn(ctx, hostmanifest.CollectOpts{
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
	entry := &cachedHostManifest{
		Version:     hostManifestCacheVersion,
		RefreshedAt: hostManifestNow().UTC(),
		Source:      src,
		Document:    *doc,
		Rendered:    rendered,
	}
	c.writeHostManifestCache(entry)
	return entry
}

func (c *cli) maybeRefreshHostManifestInBackground() {
	if c.dir == "" {
		return
	}
	now := hostManifestNow()
	stamp := c.hostManifestRefreshStampPath()
	if raw, err := os.ReadFile(stamp); err == nil { // #nosec G304 -- fixed filename inside Waypoint's own config dir
		if ts, perr := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(raw))); perr == nil {
			if now.Sub(ts) < hostManifestRefreshCooldown {
				return
			}
		} else if fi, serr := os.Stat(stamp); serr == nil && now.Sub(fi.ModTime()) < hostManifestRefreshCooldown {
			return
		}
	}
	exe, err := selfExe()
	if err != nil || throwawayBuild(exe) {
		return
	}
	_ = os.MkdirAll(c.dir, 0o700)
	_ = os.WriteFile(stamp, []byte(now.UTC().Format(time.RFC3339Nano)+"\n"), 0o600)
	backgroundStart(exe, "host-manifest", "--refresh", "--quiet")
}

// hostManifestForHook returns the rendered host-capability block for
// SessionStart hooks without ever blocking on external probes:
//   - Fresh cache (<15m): served directly from disk in sub-millisecond time.
//   - Stale cache (15m..24h): served immediately while a detached background
//     refresh updates the cache.
//   - Cold/expired cache: triggers a detached background refresh and renders a
//     fast pure-Go local fallback in memory (no subprocesses).
func (c *cli) hostManifestForHook() string {
	defer func() {
		_ = recover()
	}()
	if hostmanifest.Disabled(os.Getenv) {
		return ""
	}
	now := hostManifestNow()
	if cached := c.readHostManifestCache(); cached != nil {
		age := now.Sub(cached.RefreshedAt)
		if age < hostManifestTTL {
			return cached.Rendered
		}
		if age < hostManifestMaxStale {
			c.maybeRefreshHostManifestInBackground()
			return cached.Rendered
		}
	}
	c.maybeRefreshHostManifestInBackground()
	home, _ := os.UserHomeDir()
	doc, _, err := hostManifestCollectFn(context.Background(), hostmanifest.CollectOpts{
		HomeDir:    home,
		SkipDoctor: true,
		Version:    version,
	})
	if err != nil || doc == nil {
		return ""
	}
	return hostmanifest.Render(doc, home)
}

// hostManifestForReport returns a fresh sanitized host-capability document for
// WP-ADR44 machine reports (`wp kit report` / `wp kit sync`).
func (c *cli) hostManifestForReport() *hostmanifest.Document {
	defer func() {
		_ = recover()
	}()
	if hostmanifest.Disabled(os.Getenv) {
		return nil
	}
	if cached := c.readHostManifestCache(); cached != nil && hostManifestNow().Sub(cached.RefreshedAt) < hostManifestTTL {
		doc := cached.Document
		doc.Sanitize()
		return &doc
	}
	entry := c.refreshHostManifest()
	if entry == nil {
		return nil
	}
	doc := entry.Document
	doc.Sanitize()
	return &doc
}
