package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	// Provider-aware default TTLs for warm audit worktrees and CLI sessions
	// when a job specifies WarmKey with WarmTTLSecs == 0 (WP-2571, WP-ADR178).
	warmAuditDefaultCursorTTL = 20 * time.Minute
	warmAuditDefaultClaudeTTL = 5 * time.Minute
	warmAuditDefaultOtherTTL  = 15 * time.Minute
	warmAuditMaxTTL           = 2 * time.Hour

	// warmAuditMaxLeases bounds how many retained warm audit worktrees a runner
	// keeps on disk at once; oldest idle leases are evicted first (LRU).
	warmAuditMaxLeases = 8

	// warmAuditSweepEvery is how often the runner's background sweeper reaps
	// expired warm audit leases whose provider prompt cache has gone cold.
	warmAuditSweepEvery = time.Minute
)

var (
	// warmWorktreeNameRE identifies warm audit worktrees on disk so startup and
	// shutdown cleanup can reap orphans without touching ephemeral or
	// gateway-handoff job<id>-<rand> checkouts.
	warmWorktreeNameRE = lazyre.New(`^(?:job[0-9]+-warm-|warm-)`)
	// warmKeyRE matches valid warm workspace/session reuse keys.
	warmKeyRE = lazyre.New(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,199}$`)
	// warmResumeSessionRE matches CLI session/chat IDs safe to pass to --resume
	// (alphanumeric start so a CLI can never interpret one as an option).
	warmResumeSessionRE = lazyre.New(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
)

func validWarmKey(s string) bool {
	return warmKeyRE.MatchString(s)
}

func validResumeSessionID(s string) bool {
	return warmResumeSessionRE.MatchString(s)
}

func warmAuditCLISupported(cli string) bool {
	return core.WarmAuditCLISupported(cli)
}

// warmAuditTTL resolves how long a warm audit lease should be retained after
// completion. Positive ttlSecs overrides the provider default up to
// warmAuditMaxTTL; 0 uses a provider-aware default. Negative values disable
// retention here, though job input never carries one (checkJobRefs rejects
// a negative warm_ttl_secs).
func warmAuditTTL(cli string, ttlSecs int) time.Duration {
	if ttlSecs < 0 {
		return 0
	}
	if ttlSecs > 0 {
		d := time.Duration(ttlSecs) * time.Second
		if d > warmAuditMaxTTL {
			return warmAuditMaxTTL
		}
		return d
	}
	switch cli {
	case "cursor":
		return warmAuditDefaultCursorTTL
	case "claude":
		return warmAuditDefaultClaudeTTL
	default:
		return warmAuditDefaultOtherTTL
	}
}

type warmAuditKey struct {
	bareRepo string
	warmKey  string
	cli      string
	model    string
}

type warmAuditLease struct {
	key          warmAuditKey
	bareRepo     string
	worktreePath string
	sessionID    string
	headSHA      string
	lastUsedAt   time.Time
	expiresAt    time.Time
	inUse        bool
}

type warmAuditTarget struct {
	bare string
	work string
}

// warmAuditCache manages short-lived reusable audit worktrees and CLI sessions
// on a runner so follow-up audits within a provider's prompt-cache window reuse
// the warm checkout and CLI session instead of cold-starting every time
// (WP-2571, WP-ADR178).
type warmAuditCache struct {
	mu        sync.Mutex
	leases    map[warmAuditKey]*warmAuditLease
	maxLeases int
	now       func() time.Time
	removeFn  func(bare, work string)
}

func newWarmAuditCache(maxLeases int, now func() time.Time, removeFn func(bare, work string)) *warmAuditCache {
	if maxLeases <= 0 {
		maxLeases = warmAuditMaxLeases
	}
	return &warmAuditCache{
		leases:    map[warmAuditKey]*warmAuditLease{},
		maxLeases: maxLeases,
		now:       now,
		removeFn:  removeFn,
	}
}

func (c *warmAuditCache) clock() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return runnerClock()
}

func (c *warmAuditCache) removeTargets(targets []warmAuditTarget) {
	if c == nil || c.removeFn == nil {
		return
	}
	for _, t := range targets {
		if t.work != "" {
			c.removeFn(t.bare, t.work)
		}
	}
}

// reapExpired deletes all idle leases whose TTL has expired (now >= expiresAt)
// and removes their worktrees outside the lock.
func (c *warmAuditCache) reapExpired() int {
	if c == nil {
		return 0
	}
	now := c.clock()
	var expired []warmAuditTarget
	c.mu.Lock()
	for k, l := range c.leases {
		if !l.inUse && !now.Before(l.expiresAt) {
			delete(c.leases, k)
			expired = append(expired, warmAuditTarget{bare: l.bareRepo, work: l.worktreePath})
		}
	}
	c.mu.Unlock()
	c.removeTargets(expired)
	return len(expired)
}

// acquire looks up a non-expired, idle warm lease for (bare, warmKey, cli, model).
// When found, it marks the lease inUse so no concurrent job can share the same
// worktree. If requestedSession is non-empty, it is matched or adopted for
// resume. Expired leases are reaped before lookup.
func (c *warmAuditCache) acquire(bare, warmKey, cli, model, requestedSession string) (lease *warmAuditLease, sessionID string, ok bool) {
	if c == nil || warmKey == "" || bare == "" || !warmAuditCLISupported(cli) {
		return nil, "", false
	}
	c.reapExpired()
	cleanBare := filepath.Clean(bare)
	key := warmAuditKey{bareRepo: cleanBare, warmKey: warmKey, cli: cli, model: model}
	now := c.clock()

	var drop []warmAuditTarget
	c.mu.Lock()
	l := c.leases[key]
	if l == nil || l.inUse || l.bareRepo != cleanBare || !now.Before(l.expiresAt) {
		c.mu.Unlock()
		return nil, "", false
	}
	sid := l.sessionID
	if requestedSession != "" {
		if !validResumeSessionID(requestedSession) {
			c.mu.Unlock()
			return nil, "", false
		}
		// The server picks the session from its DB without knowing which
		// runner holds the lease. A different ID belongs to another runner or
		// audit: don't adopt it, run cold instead of paying for a doomed
		// resume (Audit #5306.2). The idle lease stays for a later match.
		if sid != "" && requestedSession != sid {
			c.mu.Unlock()
			return nil, "", false
		}
		sid = requestedSession
	}
	if sid == "" || !validResumeSessionID(sid) {
		delete(c.leases, key)
		drop = append(drop, warmAuditTarget{bare: l.bareRepo, work: l.worktreePath})
		c.mu.Unlock()
		c.removeTargets(drop)
		return nil, "", false
	}
	l.inUse = true
	c.mu.Unlock()
	return l, sid, true
}

// releaseIdle marks a previously acquired lease idle again without extending
// its TTL (used when an audit had nothing to audit and did not run the CLI).
// If the lease expired while checked out, it is evicted and removed.
func (c *warmAuditCache) releaseIdle(lease *warmAuditLease) {
	if c == nil || lease == nil {
		return
	}
	now := c.clock()
	var drop []warmAuditTarget
	c.mu.Lock()
	if cur := c.leases[lease.key]; cur == lease {
		cur.inUse = false
		if !now.Before(cur.expiresAt) {
			delete(c.leases, lease.key)
			drop = append(drop, warmAuditTarget{bare: cur.bareRepo, work: cur.worktreePath})
		}
	}
	c.mu.Unlock()
	c.removeTargets(drop)
}

// retain stores or updates a warm audit lease after a clean completion,
// enforces the bounded LRU cap by evicting the oldest idle leases, and returns
// the lease's expiration time. If another concurrent job currently holds an
// in-use lease under the same key, retain returns retained=false without
// disturbing it so the caller cleans up its own ephemeral worktree.
func (c *warmAuditCache) retain(held *warmAuditLease, bare, warmKey, cli, model, worktreePath, sessionID, headSHA string, ttl time.Duration) (expiresAt time.Time, retained bool) {
	if c == nil || bare == "" || warmKey == "" || worktreePath == "" || sessionID == "" || !validResumeSessionID(sessionID) || ttl <= 0 || !warmAuditCLISupported(cli) {
		if held != nil {
			c.evict(held)
		}
		return time.Time{}, false
	}
	c.reapExpired()
	cleanBare := filepath.Clean(bare)
	cleanWork := filepath.Clean(worktreePath)
	key := warmAuditKey{bareRepo: cleanBare, warmKey: warmKey, cli: cli, model: model}
	now := c.clock()
	expiresAt = now.Add(ttl)

	var toRemove []warmAuditTarget
	c.mu.Lock()
	if existing := c.leases[key]; existing != nil && existing != held {
		if existing.inUse {
			if held != nil {
				held.inUse = false
			}
			c.mu.Unlock()
			return time.Time{}, false
		}
		if filepath.Clean(existing.worktreePath) != cleanWork {
			toRemove = append(toRemove, warmAuditTarget{bare: existing.bareRepo, work: existing.worktreePath})
		}
	}
	l := held
	if l == nil || l.key != key {
		l = &warmAuditLease{key: key}
	}
	l.bareRepo = cleanBare
	l.worktreePath = cleanWork
	l.sessionID = sessionID
	l.headSHA = headSHA
	l.lastUsedAt = now
	l.expiresAt = expiresAt
	l.inUse = false
	c.leases[key] = l

	for len(c.leases) > c.maxLeases {
		var oldestKey warmAuditKey
		var oldest *warmAuditLease
		for k, cand := range c.leases {
			if k == key || cand.inUse {
				continue
			}
			if oldest == nil || cand.lastUsedAt.Before(oldest.lastUsedAt) {
				oldestKey, oldest = k, cand
			}
		}
		if oldest == nil {
			break
		}
		delete(c.leases, oldestKey)
		toRemove = append(toRemove, warmAuditTarget{bare: oldest.bareRepo, work: oldest.worktreePath})
	}
	c.mu.Unlock()
	c.removeTargets(toRemove)
	return expiresAt, true
}

// evict removes lease from the cache if it is still the registered entry for
// its key and clears its inUse flag. It does not remove the worktree from disk;
// callers use evictAndRemove or coordinate removal with defer/helpers.
func (c *warmAuditCache) evict(lease *warmAuditLease) bool {
	if c == nil || lease == nil {
		return false
	}
	c.mu.Lock()
	removed := false
	if cur := c.leases[lease.key]; cur == lease {
		delete(c.leases, lease.key)
		removed = true
	}
	lease.inUse = false
	c.mu.Unlock()
	return removed
}

// evictAndRemove evicts lease from the cache and removes its worktree from disk.
func (c *warmAuditCache) evictAndRemove(lease *warmAuditLease) {
	if c == nil || lease == nil {
		return
	}
	c.evict(lease)
	c.removeTargets([]warmAuditTarget{{bare: lease.bareRepo, work: lease.worktreePath}})
}

// ownsPath reports whether worktreePath is currently tracked by any lease.
func (c *warmAuditCache) ownsPath(worktreePath string) bool {
	if c == nil || worktreePath == "" {
		return false
	}
	clean := filepath.Clean(worktreePath)
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range c.leases {
		if filepath.Clean(l.worktreePath) == clean {
			return true
		}
	}
	return false
}

// closeAll evicts and removes all idle retained leases (called on runner
// shutdown once running jobs have finished).
func (c *warmAuditCache) closeAll() int {
	if c == nil {
		return 0
	}
	var targets []warmAuditTarget
	c.mu.Lock()
	for k, l := range c.leases {
		if l.inUse {
			continue
		}
		delete(c.leases, k)
		targets = append(targets, warmAuditTarget{bare: l.bareRepo, work: l.worktreePath})
	}
	c.mu.Unlock()
	c.removeTargets(targets)
	return len(targets)
}

func (c *warmAuditCache) len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.leases)
}

// warmCache returns this runner's warm audit lease manager, creating it lazily
// so tests constructing runnerProc directly get one automatically.
func (p *runnerProc) warmCache() *warmAuditCache {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.warmAudits == nil {
		p.warmAudits = newWarmAuditCache(warmAuditMaxLeases, p.clock, p.cleanupWorktree)
	}
	return p.warmAudits
}

// acquireWarmAuditWorktree tries to acquire an existing warm audit lease for
// (bare, warmKey, cli, model), verify the worktree on disk, and cleanly reset
// and checkout baseSHA. If no lease exists or the worktree is invalid/corrupt,
// the broken lease (if any) is evicted and ok=false is returned so the caller
// falls back cleanly to a fresh worktree.
func (p *runnerProc) acquireWarmAuditWorktree(ctx context.Context, run *jobRun, bare, warmKey, cli, model, baseSHA, requestedSession string) (*warmAuditLease, string, string, bool) {
	lease, sessionID, ok := p.warmCache().acquire(bare, warmKey, cli, model, requestedSession)
	if !ok {
		return nil, "", "", false
	}
	if err := p.prepareWarmWorktree(ctx, bare, lease.worktreePath, baseSHA); err != nil {
		if run != nil && run.out != nil {
			fmt.Fprintf(run.out, "Warm worktree %s unusable (%v); evicting and starting fresh\n", filepath.Base(lease.worktreePath), err)
		}
		p.warmCache().evictAndRemove(lease)
		return nil, "", "", false
	}
	return lease, lease.worktreePath, sessionID, true
}

// prepareWarmWorktree verifies that work is still a valid linked git worktree
// of bare, cleans all untracked/ignored files (such as prior .waypoint-audit
// and .cursor/cli.json), and detaches HEAD at baseSHA.
func (p *runnerProc) prepareWarmWorktree(ctx context.Context, bare, work, baseSHA string) error {
	fi, err := os.Stat(work)
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("worktree missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(work, ".git")); err != nil {
		return fmt.Errorf("worktree .git missing: %v", err)
	}
	inside, err := p.git(ctx, work, "rev-parse", "--is-inside-work-tree")
	if err != nil || strings.TrimSpace(inside) != "true" {
		return fmt.Errorf("not a git worktree: %v", err)
	}
	commonDir, err := p.git(ctx, work, "rev-parse", "--git-common-dir")
	if err != nil {
		return fmt.Errorf("git common dir: %v", err)
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(work, commonDir)
	}
	realCommon, err1 := filepath.EvalSymlinks(commonDir)
	realBare, err2 := filepath.EvalSymlinks(bare)
	if err1 != nil || err2 != nil || realCommon != realBare {
		return fmt.Errorf("worktree belongs to %q, not %q", commonDir, bare)
	}
	if _, err := p.git(ctx, work, "reset", "--hard", "--quiet"); err != nil {
		return fmt.Errorf("git reset: %v", err)
	}
	if _, err := p.git(ctx, work, "clean", "-ffdxq"); err != nil {
		return fmt.Errorf("git clean: %v", err)
	}
	if _, err := p.git(ctx, work, "checkout", "--detach", "--force", "--quiet", baseSHA); err != nil {
		return fmt.Errorf("git checkout %s: %v", baseSHA[:min(len(baseSHA), 12)], err)
	}
	if _, err := p.git(ctx, work, "clean", "-ffdxq"); err != nil {
		return fmt.Errorf("git post-checkout clean: %v", err)
	}
	return nil
}

// sweepWarmAudits periodically reaps expired warm audit worktrees in the
// background while the runner is active.
func (p *runnerProc) sweepWarmAudits(ctx context.Context) {
	for sleepCtx(ctx, warmAuditSweepEvery) {
		p.warmCache().reapExpired()
	}
}

// stampWarmOwnerPID writes this runner process's PID to a sibling sidecar file
// (<work>.pid) so a second runner starting in the same cache directory never
// mistakes this live checkout or retained lease for an orphan (Audit #5295.5).
func stampWarmOwnerPID(work string) {
	if work == "" {
		return
	}
	_ = os.WriteFile(work+".pid", []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)
}

// warmWorktreeOwnedByOtherLiveProc reports whether work is owned by another
// live runner process (via its <work>.pid sidecar) or currently has a live
// process whose cwd is inside work (protecting older runners that predate the
// .pid sidecar; Audit #5295.5).
func warmWorktreeOwnedByOtherLiveProc(work string) bool {
	if raw, err := os.ReadFile(work + ".pid"); err == nil { // #nosec G304 -- runner-owned worktree sidecar
		if pid, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && pid > 0 && pid != os.Getpid() && processAlive(pid) {
			return true
		}
	}
	return hasLiveWorkdirProc(work)
}

// reapOrphanedWarmWorktrees removes any leftover warm audit worktrees on disk
// under <cacheDir>/work that are not owned by an active lease or another live
// runner process (for example after a prior runner crash or hard stop). Plain
// ephemeral and gateway-handoff job<id>-<rand> directories are left untouched.
func (p *runnerProc) reapOrphanedWarmWorktrees(ctx context.Context) int {
	workRoot := filepath.Join(p.cacheDir(), "work")
	entries, err := os.ReadDir(workRoot)
	if err != nil {
		return 0
	}
	cacheRoot, _ := filepath.Abs(p.cacheDir())
	if real, err := filepath.EvalSymlinks(cacheRoot); err == nil {
		cacheRoot = real
	}
	cache := p.warmCache()
	removed := 0
	for _, e := range entries {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		if !e.IsDir() {
			// Clean up stale orphan .pid sidecars whose warm worktree is already gone.
			if strings.HasSuffix(e.Name(), ".pid") {
				base := strings.TrimSuffix(e.Name(), ".pid")
				if warmWorktreeNameRE.MatchString(base) {
					if _, serr := os.Stat(filepath.Join(workRoot, base)); os.IsNotExist(serr) {
						_ = os.Remove(filepath.Join(workRoot, e.Name()))
					}
				}
			}
			continue
		}
		if !warmWorktreeNameRE.MatchString(e.Name()) {
			continue
		}
		full := filepath.Join(workRoot, e.Name())
		if cache.ownsPath(full) || warmWorktreeOwnedByOtherLiveProc(full) {
			continue
		}
		bare := warmWorktreeBareRepo(full, cacheRoot)
		p.cleanupWorktree(bare, full)
		removed++
	}
	return removed
}

// warmWorktreeBareRepo reads a linked worktree's .git file to recover its
// parent bare repository inside cacheRoot so git worktree prune can clear its
// metadata. Returns "" when the path cannot be verified inside cacheRoot.
func warmWorktreeBareRepo(work, cacheRoot string) string {
	f, err := os.Open(filepath.Join(work, ".git")) // #nosec G304 -- runner-owned worktree path
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(b))
	gitdir, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return ""
	}
	gitdir = strings.TrimSpace(gitdir)
	if gitdir == "" {
		return ""
	}
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(work, gitdir)
	}
	gitdir = filepath.Clean(gitdir)
	if filepath.Base(filepath.Dir(gitdir)) != "worktrees" {
		return ""
	}
	bare := filepath.Dir(filepath.Dir(gitdir))
	if cacheRoot == "" {
		return ""
	}
	realBare, err := filepath.EvalSymlinks(bare)
	if err != nil {
		return ""
	}
	if realBare == cacheRoot || !strings.HasPrefix(realBare, cacheRoot+string(filepath.Separator)) {
		return ""
	}
	return realBare
}

// extractAuditLedger pulls the updated findings/review ledger section from a
// full audit prompt so a resumed warm session receives updated finding states
// (fixed, rejected, dismissed, open) without duplicating the entire first-pass
// preamble.
func extractAuditLedger(origPrompt string) string {
	// PR audit ledger (internal/core/audit_ledger.go).
	if i := strings.Index(origPrompt, "Points already raised on this change"); i >= 0 {
		rest := origPrompt[i:]
		const endMarker = "The list narrows nothing you read or report."
		if j := strings.Index(rest, endMarker); j >= 0 {
			return strings.TrimSpace(rest[:j+len(endMarker)])
		}
		if j := strings.Index(rest, "\n## "); j >= 0 {
			return strings.TrimSpace(rest[:j])
		}
		return strings.TrimSpace(rest)
	}
	// Pre-PR round ledger (internal/core/review_profile.go).
	if i := strings.Index(origPrompt, "Earlier review rounds of this change raised these"); i >= 0 {
		rest := origPrompt[i:]
		const endMarker = "</earlier>"
		if j := strings.Index(rest, endMarker); j >= 0 {
			return strings.TrimSpace(rest[:j+len(endMarker)])
		}
		if j := strings.Index(rest, "\n## "); j >= 0 {
			return strings.TrimSpace(rest[:j])
		}
		return strings.TrimSpace(rest)
	}
	return ""
}

// compactWarmFollowUpPrompt builds the concise follow-up prompt sent to a
// resumed warm CLI session when DiffOver produced an incremental diff: it omits
// the repeated first-pass preamble (already in the session history/prompt
// cache) while keeping the updated ledger (if present), incremental diff, and
// follow-up instructions.
func compactWarmFollowUpPrompt(origPrompt, since, overPrompt, baseSHA string) string {
	short := baseSHA[:min(len(baseSHA), 12)]
	var b strings.Builder
	fmt.Fprintf(&b, "The checkout has been updated to commit %s for a follow-up audit in this resumed session. Review the incremental changes below and return the updated findings matching the required JSON schema.", short)
	if ledger := extractAuditLedger(origPrompt); ledger != "" {
		b.WriteString("\n\n## Updated findings ledger\n\n")
		b.WriteString(ledger)
	}
	b.WriteString(since)
	if strings.TrimSpace(overPrompt) != "" {
		b.WriteString("\n\n")
		b.WriteString(overPrompt)
	}
	return b.String()
}
