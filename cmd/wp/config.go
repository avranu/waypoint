package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// Config is what `wp` remembers between runs, in the user's config dir
// (e.g. ~/.config/waypoint/config.json), readable only by them.
type Config struct {
	Server  string `json:"server"`
	Token   string `json:"token,omitempty"`
	Project string `json:"project,omitempty"` // default project for new issues and pages
	Agent   string `json:"agent,omitempty"`   // agent identity, e.g. anthropic/claude-opus-5-5
}

// State is scratch data: which task each working directory's agent took,
// and how far the Claude Code hook has read each session's transcript.
type State struct {
	Claims   map[string]*claim        `json:"claims,omitempty"` // by absolute working directory
	Sessions map[string]*sessionState `json:"sessions,omitempty"`
	// Hook events the server couldn't be reached with, sent with the next
	// one (WP-D16); and the agent session started in each directory, for
	// wp run from an agent's shell that didn't get WAYPOINT_SESSION.
	Outbox []queuedEvent `json:"outbox,omitempty"`
	// Hook data the outbox dropped and the server hasn't been told of,
	// "reason/event": overflow, expired, refused, unqueued (WP-1468).
	Drops    map[string]int64       `json:"drops,omitempty"`
	DropsOut *dropReport            `json:"drops_out,omitempty"`
	Cwds     map[string]*cwdSession `json:"cwds,omitempty"`
	// The Claude Code hooks installed, so a hook can bring an older set up
	// to date; per-harness hook installs for non-Claude harnesses; the runner
	// service's settings, which wp setup keeps; and the last automatic look
	// for a new wp.
	Hooks        *hooksInstalled            `json:"hooks,omitempty"`
	HarnessHooks map[string]*hooksInstalled `json:"harness_hooks,omitempty"`
	// DeferredNotes holds advisory hook messages (nudges, burn, CI lint, wait)
	// queued by PreToolUse/PostToolUse for harnesses whose tool hooks cannot
	// inject context directly (Antigravity, Gemini CLI BeforeTool); flushed on
	// the next PreInvocation, AfterTool, or prompt hook.
	DeferredNotes map[string][]string `json:"deferred_notes,omitempty"`
	// DeferredStops holds a pending turn-stop reason (e.g. from wp ship) for
	// harnesses whose PostToolUse hook cannot terminate a turn directly.
	DeferredStops map[string]string `json:"deferred_stops,omitempty"`
	// HarnessPrompts remembers the last prompt digest (sha256, never raw
	// prompt text) reported per session so PreInvocation fires
	// UserPromptSubmit once per turn. HarnessPromptMeta tracks per-turn
	// counters, turn-ended markers, and recency so a turn that ends without a
	// clearing Stop does not suppress the same prompt on a later turn (WP-2166).
	HarnessPrompts    map[string]string             `json:"harness_prompts,omitempty"`
	HarnessPromptMeta map[string]*harnessPromptMeta `json:"harness_prompt_meta,omitempty"`
	// HarnessContinuation records the sha256 digest of a Stop continuation
	// reason (or last prompt for Stop(fullyIdle=false) background work) per
	// session so the resulting continuation is not mistaken for a person typing
	// a new prompt. HarnessContinuationUntil is each entry's deadline: a
	// Stop(continue) continuation lasts harnessPromptTTL and a background-work
	// one harnessBackgroundTTL, so >30m background jobs keep Unattended on
	// resume (2784.1) yet one that never resumes cannot swallow the person's
	// repeated prompt for ever (2786.1). An entry without a deadline (written
	// by an older wp) counts as expired (WP-2166).
	HarnessContinuation      map[string]string    `json:"harness_continuation,omitempty"`
	HarnessContinuationUntil map[string]time.Time `json:"harness_continuation_until,omitempty"`
	// SubagentPrompts holds the sha256 digests of the prompts an Antigravity
	// session handed its subagents, so a subagent conversation's first
	// prompt, which its model wrote, is not taken for a person's.
	SubagentPrompts map[string]time.Time `json:"subagent_prompts,omitempty"`
	// SubagentLaunches are the invoke_subagent calls behind those digests:
	// who started each subagent and as what, until its first PreInvocation
	// binds the conversation to it and its Stop reports it to the parent
	// (WP-2282). Newest last, at most subagentLaunchMax.
	SubagentLaunches []subagentLaunch `json:"subagent_launches,omitempty"`
	// PendingSessionStarts holds Antigravity SessionStart payloads deferred
	// while an unbound invoke_subagent launch is in flight, so a subagent's
	// SessionStart (which fires before PreInvocation can bind it) never
	// registers a phantom top-level session, while a simultaneous new main
	// session flushes on its first PreInvocation (WP-2282).
	PendingSessionStarts map[string]*pendingSessionStart `json:"pending_session_starts,omitempty"`
	// SessionRoots records the initial session working directory per session ID
	// so harnesses that put per-call workdir in PreToolUse cwd (Codex) cannot
	// move the guard's repository boundary.
	SessionRoots map[string]string `json:"session_roots,omitempty"`
	// SessionModels tracks the last observed resolved model per non-Claude
	// session so a mid-session model change can be emitted as a synthetic
	// PostModelSwitch (WP-2283). Bounded at harnessStateCap with oldest-first
	// eviction and cleared on SessionEnd.
	SessionModels map[string]*harnessModelState `json:"session_models,omitempty"`
	Runner        *runnerInstalled              `json:"runner,omitempty"`
	Update        *updateCheck                  `json:"update,omitempty"`
	// How many times each nudge was shown (WP-47), and the SessionStart
	// tidy hint's daily count by repo (WP-136).
	Nudges map[string]*nudgeStat `json:"nudges,omitempty"`
	Tidy   map[string]*tidyCache `json:"tidy,omitempty"`
	// Live subagents by session: the fan-out gate records each agent's model here and the slot queue (WP-1443) counts those not waiting on background agents.
	Agents map[string]map[string]liveAgent `json:"agents,omitempty"`
	// Who started each background subagent, by session and agent id, for wp
	// agents wait; Agent calls the gate let through that no SubagentStart has
	// answered yet, for its slot queue; the short-lived claims a Bash call to
	// wp agents wait leaves so the command knows its caller; and when each
	// once-per-run agent note was told (WP-1443).
	AgentParents map[string]map[string]agentParent `json:"agent_parents,omitempty"`
	Reserved     map[string][]reservation          `json:"reserved,omitempty"`
	WaitClaims   []waitClaim                       `json:"wait_claims,omitempty"`
	Told         map[string]time.Time              `json:"told,omitempty"`
	// The agent kit (WP-ADR2): what each checkout last applied and which
	// plugins wp enabled there; and what each repo was last sent, which
	// SessionStart reuses for a while.
	Kit        map[string]*kitCheckout `json:"kit,omitempty"`
	KitResolve map[string]*kitResolved `json:"kit_resolve,omitempty"`
	// Sessions autopilot drives: it pasted their last prompt and no person
	// has typed one since, so the guard is on there (WP-277). When marked.
	Unattended map[string]time.Time `json:"unattended,omitempty"`
	// When this machine's agent files were last sent (WP-ADR44).
	MachineReport time.Time `json:"machine_report,omitzero"`
	// Prompts autopilot pasted, by the session they went to (WP-308), so
	// its hook tells them from the person's.
	Pasted map[string]*pastedPrompt `json:"pasted,omitempty"`
	// Messages Waypoint's runner posted to a session's inbox or pane, by
	// session (WP-1359), so UserPromptSubmit doesn't mistake them for a
	// person typing and lift a quota guard stop.
	Posted map[string][]postedMessage `json:"posted,omitempty"`
	// Worktrees autopilot left in place and told the person about (WP-ADR57),
	// by path and why, so it says so once.
	WorktreesKept map[string]time.Time `json:"worktrees_kept,omitempty"`
	// The hosts of each repo's environments whose addresses a person set,
	// by repo (owner/name, lower case), as its last SessionStart was told:
	// an unattended session may read from them (WP-749).
	EnvHosts map[string][]string `json:"env_hosts,omitempty"`
	// What /wp btw and /wp exe left for the agent, by the session whose
	// next prompt or tool result carries it (WP-562).
	Notes map[string][]*sessionNote `json:"session_notes,omitempty"`
	// Turns wp ship may end, by session, and the --summary each task's next
	// wp ship uses, by task key (WP-1093).
	ShipEnds  map[string]*shipEnd     `json:"ship_ends,omitempty"`
	Summaries map[string]*keptSummary `json:"ship_summaries,omitempty"`
	// Branches whose wp ship was held for pre-PR review before a pull request
	// opened, keyed by checkout+branch, so a later wp ship after pushing
	// review fixes still recognizes the branch even if commit subjects omit
	// the task key (WP-2259).
	HeldShips map[string]*heldShipRecord `json:"held_ships,omitempty"`
	// Local machine trust for custom pre-task commands, keyed by normalized
	// repo slug ("owner/repo"). Never writable from the server or agent shells
	// (WP-2075, C2).
	PreTaskTrust map[string]*preTaskRepoTrust `json:"pre_task_trust,omitempty"`
	// Active and recent progressive-disclosure verification loops (/ralph, /do,
	// wp loop), keyed by session ID (or "cwd:<checkout>" when started from CLI
	// outside a known session) (WP-2537).
	Loops map[string]*sessionLoop `json:"loops,omitempty"`
	// Antigravity skills synced by wp kit sync, keyed by skill name, so sync
	// updates or prunes only Waypoint-managed skills without touching
	// user-authored skills in ~/.gemini/config/skills (WP-2537).
	AntigravityKitSkills map[string]*antigravityKitSkill `json:"antigravity_kit_skills,omitempty"`
}

// preTaskRepoTrust records a user's explicit local consent on this machine for
// custom pre-task shell commands in one repository (WP-2075, C2).
type preTaskRepoTrust struct {
	AllCommands bool                 `json:"all_commands,omitempty"`
	Digests     map[string]time.Time `json:"digests,omitempty"` // sha256 hex -> approved at
	UpdatedAt   time.Time            `json:"updated_at,omitzero"`
}

// claim is a task taken with next/batch from one directory, so parallel
// agents in different checkouts each finish (and report usage for) their own.
type claim struct {
	Key   string `json:"key"`
	Agent string `json:"agent,omitempty"` // identity sent when claiming
	// Identity is the agent header sent when claiming (given or detected),
	// so hooks act as the same agent.
	Identity  string    `json:"identity,omitempty"`
	ClaimedAt time.Time `json:"claimed_at"`
	// Checked says Top was recorded when the task was taken: the git
	// checkout (its top-level directory) the directory was in, or "" outside
	// any repo. An older claim has neither; its checkout is looked up (WP-162).
	Checked bool   `json:"checked,omitempty"`
	Top     string `json:"top,omitempty"`
	// Taken is where and when each of the claim's tasks was taken here, by
	// key upper-cased: wp ship tells by it which task a generic branch's
	// unkeyed commits are for, while every task taken here stays claimed. A
	// key it lacks (an older claim) owns no branch (WP-2259).
	Taken map[string]claimTake `json:"taken,omitempty"`
	// Session is the agent session that took it, so wp done finds it from
	// another directory of that session (a worktree) too (WP-242).
	Session string `json:"session,omitempty"`
	// Also are the other tasks taken here and not finished: the ones
	// before Key, and a batch's others. wp done without a KEY then asks
	// which (WP-242).
	Also []string `json:"also,omitempty"`
	// Shots are the screenshots the hook attached to Key, by content (WP-263).
	Shots []string `json:"shots,omitempty"`
	// Arms are Key's arms in the experiments wp carries out, as the server
	// gave them when it was taken (WP-254); none is the control.
	Arms map[string]string `json:"arms,omitempty"`
}

// keys are the tasks the claim holds, Key (the newest) first.
func (cl *claim) keys() []string { return append([]string{cl.Key}, cl.Also...) }

// claimTake is one task's take: the git branch checked out ("" on a
// detached HEAD) and when.
type claimTake struct {
	Branch string    `json:"branch,omitempty"`
	At     time.Time `json:"at"`
}

// takenOf is where and when key was taken, if the claim knows.
func (cl *claim) takenOf(key string) (claimTake, bool) {
	t, ok := cl.Taken[strings.ToUpper(strings.TrimSpace(key))]
	return t, ok
}

// keepTaken copies from's record of the keys' takes into cl.
func (cl *claim) keepTaken(from *claim, keys ...string) {
	if from == nil {
		return
	}
	for _, k := range keys {
		if t, ok := from.takenOf(k); ok {
			if cl.Taken == nil {
				cl.Taken = map[string]claimTake{}
			}
			cl.Taken[strings.ToUpper(strings.TrimSpace(k))] = t
		}
	}
}

// has says whether the claim holds the task.
func (cl *claim) has(key string) bool {
	return slices.ContainsFunc(cl.keys(), func(k string) bool { return sameKey(k, key) })
}

// checkouts caches `git rev-parse --show-toplevel` by directory for the run
// of this process: claimFor runs in hooks, on every event.
var checkouts sync.Map

// checkoutOf is the top-level directory of the git checkout dir is in (a
// worktree is its own checkout), or "" when dir isn't in one. A directory
// that is gone is looked up from its nearest parent that exists.
func checkoutOf(dir string) string {
	if v, ok := checkouts.Load(dir); ok {
		return v.(string)
	}
	at := dir
	for {
		if _, err := os.Stat(at); err == nil {
			break
		}
		if p := filepath.Dir(at); p != at {
			at = p
			continue
		}
		break
	}
	top := ""
	cmd := exec.Command("git", "-C", at, "rev-parse", "--show-toplevel") // #nosec G204 -- fixed subcommand; at is an argument
	if out, err := cmd.Output(); err == nil {
		top = strings.TrimSpace(string(out))
	}
	checkouts.Store(dir, top)
	return top
}

// top is the checkout the claim was made in.
func (cl *claim) top(dir string) string {
	if cl.Checked {
		return cl.Top
	}
	if _, err := os.Stat(dir); err != nil {
		return ""
	}
	return checkoutOf(dir)
}

// claimFor finds the claim that applies to dir: one taken in dir itself, or
// in a parent directory that is in the same git checkout (so a subdirectory
// of the checkout shares its task, but a worktree doesn't inherit the main
// checkout's, nor a checkout the claim of the non-repo directory around it).
// A directory outside any repo only has a claim of its own (WP-162).
func (s *State) claimFor(dir string) (string, *claim) {
	dir = filepath.Clean(dir)
	if cl := s.Claims[dir]; cl != nil {
		return dir, cl
	}
	top := ""
	looked := false
	for d := filepath.Dir(dir); ; d = filepath.Dir(d) {
		if cl := s.Claims[d]; cl != nil {
			if !looked {
				top, looked = checkoutOf(dir), true
			}
			if top == "" {
				return "", nil
			}
			if cl.top(d) == top {
				return d, cl
			}
		}
		if p := filepath.Dir(d); p == d {
			return "", nil
		}
	}
}

// pruneGoneClaims drops claims for directories that no longer exist.
func (s *State) pruneGoneClaims() {
	for d := range s.Claims {
		if _, err := os.Stat(d); errors.Is(err, fs.ErrNotExist) {
			delete(s.Claims, d)
		}
	}
}

// sameKey compares issue keys however they're written (app12, APP-12).
func sameKey(a, b string) bool {
	norm := func(k string) string { return strings.ToUpper(strings.ReplaceAll(k, "-", "")) }
	return norm(a) == norm(b)
}

// sessionClaims are the tasks the agent session took, by key.
func (s *State) sessionClaims(session string) []string {
	var keys []string
	if session == "" {
		return nil
	}
	for _, cl := range s.Claims {
		if cl.Session == session {
			keys = addKeys(keys, cl.keys()...)
		}
	}
	sort.Strings(keys)
	return keys
}

// addKeys appends the keys not already in list.
func addKeys(list []string, keys ...string) []string {
	for _, k := range keys {
		if !slices.ContainsFunc(list, func(l string) bool { return sameKey(l, k) }) {
			list = append(list, k)
		}
	}
	return list
}

// claimByKey finds a claim for a task key (in any directory).
func (s *State) claimByKey(key string) (string, *claim) {
	for d, cl := range s.Claims {
		if cl.has(key) {
			return d, cl
		}
	}
	return "", nil
}

type sessionState struct {
	Offset int64    `json:"offset"` // bytes of the transcript already counted
	Seen   []string `json:"seen"`   // message ids already counted (recent ones)
	// Pending is a report sent but not confirmed: it's sent again, same id,
	// until the server answers, so a lost response can't count it twice.
	Pending *pendingReport `json:"pending,omitempty"`
	// Whole-session totals for the sessions list (not charged to a task),
	// counted from TotOffset; sent as running totals, so a repeat is harmless.
	TotOffset int64    `json:"tot_offset,omitempty"`
	TotSeen   []string `json:"tot_seen,omitempty"`
	TotIn     int64    `json:"tot_in,omitempty"`
	TotOut    int64    `json:"tot_out,omitempty"`
	// TotCtx is the context the session's last model call carried (WP-34).
	TotCtx int64 `json:"tot_ctx,omitempty"`
	// TotTTL is the prompt-cache tier ("1h", "5m") its last main-conversation
	// call that wrote the cache asked for (WP-192).
	TotTTL string `json:"tot_ttl,omitempty"`
	// WatchUntil (unix seconds): until then the PostToolUse hook tells
	// Waypoint about Bash calls, because a refused call or a command request
	// of this session may be satisfied by one (WP-126). Otherwise it stays
	// silent and costs nothing.
	WatchUntil int64 `json:"watch_until,omitempty"`
	// HardenedGuidanceSent records whether the concise coding-mode guidance for
	// models requiring the hardened harness (e.g. muse-ember) has already been
	// injected once into this session.
	HardenedGuidanceSent bool `json:"hardened_guidance_sent,omitempty"`
	// ReadOnlyReviewSession records that this session was prompted as a
	// read-only reviewer/grounding scout so evalLoopStop's dirty-worktree
	// backstop never traps it in a coding loop (Audit 7118.1), and records its
	// observed model/cwd/timestamp so verifyCrossFamilyRef can mechanically
	// verify delegated verifier sessions without an honor-system fallback.
	ReadOnlyReviewSession bool      `json:"read_only_review_session,omitempty"`
	ReviewModel           string    `json:"review_model,omitempty"`
	ReviewCwd             string    `json:"review_cwd,omitempty"`
	ReviewUpdatedAt       time.Time `json:"review_updated_at,omitzero"`
}

type pendingReport struct {
	Path   string         `json:"path"`
	Body   map[string]any `json:"body"`
	Model  string         `json:"model,omitempty"` // for the fallback agent name
	Offset int64          `json:"offset"`          // where the transcript is counted to once it lands
	Seen   []string       `json:"seen"`
}

// configKeys are what `wp config get|set` accept.
var configKeys = []string{"server", "token", "project", "agent"}

func configDir() (string, error) {
	if d := os.Getenv("WAYPOINT_CONFIG_DIR"); d != "" {
		return d, nil
	}
	d, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "waypoint"), nil
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path) // #nosec G304 -- our own config file
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("%s is not valid JSON: %w", path, err)
	}
	return nil
}

// writeJSON saves atomically with owner-only permissions (it may hold a
// token). A symlinked file (dotfile managers) is written through the link.
func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeJSONBytes(path, b)
}

// writeCompactJSON saves v as compact JSON (no indentation) atomically with
// owner-only permissions, for large machine-written state files such as
// usage-state.json.
func writeCompactJSON(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeJSONBytes(path, b)
}

func writeJSONBytes(path string, b []byte) error {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		path = target
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

const (
	// staleTempMaxAge is well past any hook or CLI write timeout so in-flight
	// atomic .tmp-* files are never touched, while SIGKILLed leftovers are
	// reclaimed on the next hourly sweep.
	staleTempMaxAge = time.Hour
	// staleTempSweepEvery amortizes directory scans to at most once per hour.
	staleTempSweepEvery = time.Hour
	tmpSweepStampFile   = "tmp-sweep.stamp"
	tmpSweepLockFile    = "tmp-sweep.lock"
	tmpSweepLockStale   = 2 * time.Minute
)

// sweepWindowDue reports whether a periodic maintenance sweep guarded by stamp
// is due at now. A future stamp mtime (clock skew) is treated as due so the
// window cannot stall indefinitely.
func sweepWindowDue(stamp string, now time.Time, interval time.Duration) bool {
	if fi, err := os.Stat(stamp); err == nil {
		if age := now.Sub(fi.ModTime()); age >= 0 && age < interval {
			return false
		}
	}
	return true
}

// recordSweepWindow records a completed sweep at now in stamp.
func recordSweepWindow(stamp string, now time.Time) {
	if err := os.MkdirAll(filepath.Dir(stamp), 0o700); err != nil {
		return
	}
	if err := os.WriteFile(stamp, []byte(strconv.FormatInt(now.UnixMilli(), 10)), 0o600); err != nil {
		return
	}
	_ = os.Chtimes(stamp, now, now)
}

// tryLockAt takes a lock file without waiting, treating an existing lock whose
// mtime is older than stale relative to now as abandoned. The returned unlock
// removes the lock only if its nonce still matches.
func tryLockAt(path string, now time.Time, stale time.Duration) (unlock func(), ok bool) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false
	}
	for range 2 {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- our own lock file
		if err == nil {
			nonce := newNonce()
			_, werr := f.WriteString(nonce)
			_ = f.Close()
			if werr != nil {
				_ = os.Remove(path)
				return nil, false
			}
			return func() {
				if b, err := os.ReadFile(path); err == nil && string(b) == nonce { // #nosec G304 -- our own lock file
					_ = os.Remove(path)
				}
			}, true
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, false
		}
		fi, serr := os.Lstat(path)
		if serr != nil || !fi.Mode().IsRegular() || now.Sub(fi.ModTime()) <= stale {
			return nil, false
		}
		_ = os.Remove(path)
	}
	return nil, false
}

// maybeSweepTempFiles removes orphaned .tmp-* files older than staleTempMaxAge
// in c.dir and its burn/, nudge/, and posted-taken/ subdirectories, rate-limited
// to once per staleTempSweepEvery via a stamp file in c.dir.
func (c *cli) maybeSweepTempFiles(now time.Time) {
	if c == nil || c.dir == "" {
		return
	}
	if _, err := os.Stat(c.dir); err != nil {
		return
	}
	stamp := filepath.Join(c.dir, tmpSweepStampFile)
	if !sweepWindowDue(stamp, now, staleTempSweepEvery) {
		return
	}
	unlock, ok := tryLockAt(filepath.Join(c.dir, tmpSweepLockFile), now, tmpSweepLockStale)
	if !ok {
		return
	}
	defer unlock()
	if !sweepWindowDue(stamp, now, staleTempSweepEvery) {
		return
	}
	c.sweepTempFiles(now)
	recordSweepWindow(stamp, now)
}

func (c *cli) sweepTempFiles(now time.Time) {
	if c == nil || c.dir == "" {
		return
	}
	for _, dir := range []string{
		c.dir,
		filepath.Join(c.dir, "burn"),
		filepath.Join(c.dir, "nudge"),
		filepath.Join(c.dir, "posted-taken"),
	} {
		sweepTempDir(dir, now, staleTempMaxAge)
	}
}

func sweepTempDir(dir string, now time.Time, maxAge time.Duration) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		name := e.Name()
		if !strings.HasPrefix(name, ".tmp-") || e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if now.Sub(info.ModTime()) > maxAge {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// cli carries settings and output for one invocation.
type cli struct {
	dir string
	cfg Config
	// stateMu is a non-reentrant mutex guarding in-memory c.state for
	// multi-goroutine *cli callers (runner, gateway, gate queue, pasted/posted
	// helpers). In memory mode (c.dir == "") it is held across caller callbacks
	// in changeState/readState/readStateErr, so callbacks must not re-enter
	// state helpers or cli.send/addSessionHeaders. Single-command CLI/hook
	// invocations run sequentially on one goroutine. Only the helpers named
	// above take it; other direct c.state readers (claims, hooks, guard, kit)
	// run on one goroutine and must not be called concurrently with a write.
	stateMu          sync.Mutex
	state            State
	out              io.Writer
	err              io.Writer
	asJSON           bool
	agent            string
	cur              *command
	fs               *flag.FlagSet
	legacy           string       // an old name's note, led into the next help shown
	sawVersion       atomic.Value // string: the X-Waypoint-Version of the latest answer
	session          string
	hookSessionID    string // transient override during hook API calls (e.g. /do claim)
	hookCwd          string
	hookHarness      string
	hookTimeout      time.Duration
	hookLimit        time.Duration
	longPoll         time.Duration
	wholeBody        int64 // when set, send's size limit, and a longer answer fails
	contextTokens    int64
	claims           string
	wantSections     bool
	noOwnWorktree    bool
	takenKeys        []string
	delegation       string
	sandboxed        *bool
	harnessModelMu   sync.Mutex
	harnessModelKey  string
	harnessModelVal  string
	harnessEffortVal string
	gitHeaderMu      sync.Mutex
	gitHeaderDir     string
	gitHeaderRepo    string
	gitHeaderBranch  string
	gitHeaderSet     bool
}

func newCLI(out, errw io.Writer) (*cli, error) {
	dir, err := configDir()
	if err != nil {
		return nil, err
	}
	c := &cli{dir: dir, out: out, err: errw}
	if err := readJSON(filepath.Join(dir, "config.json"), &c.cfg); err != nil {
		return nil, err
	}
	c.state = c.loadState()
	return c, nil
}

func (c *cli) saveConfig() error { return writeJSON(filepath.Join(c.dir, "config.json"), c.cfg) }

func (c *cli) loadState() State {
	var s State
	if err := readJSON(filepath.Join(c.dir, "state.json"), &s); err != nil {
		return State{}
	}
	return s
}

// readState invokes fn with the current State. When c.dir != "", it reads a
// fresh snapshot from state.json (falling back to an empty State on error);
// when c.dir == "", it holds the non-reentrant c.stateMu across fn so in-place
// map mutations in changeState cannot race with readers. Callbacks must not
// mutate *State or re-enter state helpers.
func (c *cli) readState(fn func(*State)) {
	if err := c.readStateErr(fn); err != nil {
		var empty State
		fn(&empty)
	}
}

// readStateErr is readState that returns any state.json read/parse error
// without invoking fn, rather than substituting an empty State. Callbacks must
// not mutate *State or re-enter state helpers (c.stateMu is non-reentrant).
func (c *cli) readStateErr(fn func(*State)) error {
	if c.dir != "" {
		var st State
		if err := readJSON(filepath.Join(c.dir, "state.json"), &st); err != nil {
			return err
		}
		fn(&st)
		return nil
	}
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	fn(&c.state)
	return nil
}

// cloneState returns an independent copy of the current State (loaded from
// state.json when c.dir != "", or deep-copied from in-memory c.state under
// c.stateMu when c.dir == "") so callers can inspect it after returning.
func (c *cli) cloneState() (State, error) {
	if c.dir != "" {
		var st State
		if err := readJSON(filepath.Join(c.dir, "state.json"), &st); err != nil {
			return State{}, err
		}
		return st, nil
	}
	c.stateMu.Lock()
	b, err := json.Marshal(c.state)
	c.stateMu.Unlock()
	if err != nil {
		return State{}, err
	}
	var out State
	if err := json.Unmarshal(b, &out); err != nil {
		return State{}, err
	}
	return out, nil
}

// freshState is the state as saved now, for a decision another wp may have
// changed since this one loaded it; the loaded one when there is no file
// (WP-2259). The loaded one's maps are shared, not copied.
func (c *cli) freshState() State {
	if c.dir != "" {
		var s State
		if err := readJSON(filepath.Join(c.dir, "state.json"), &s); err == nil {
			return s
		}
	}
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	return c.state
}

// updateState re-reads the state, applies change and saves it, under a
// lock file so concurrent hooks and commands don't overwrite each other.
func (c *cli) updateState(change func(*State)) error {
	return c.updateStateWithin(stateLockWait, change)
}

// stateLockWait is how long updateState waits for the state lock (a test
// shortens it).
var stateLockWait = 5 * time.Second

// updateStateWithin is updateState waiting at most wait for the lock; wait <= 0
// tries once.
func (c *cli) updateStateWithin(wait time.Duration, change func(*State)) error {
	return c.changeState(wait, false, change)
}

// claimStateWithin is updateStateWithin for a claim: a state file it can't
// read is an error, and is left as it is, since a claim in it may be unseen.
func (c *cli) claimStateWithin(wait time.Duration, change func(*State)) error {
	return c.changeState(wait, true, change)
}

func (c *cli) changeState(wait time.Duration, mustRead bool, change func(*State)) error {
	if c.dir == "" {
		c.stateMu.Lock()
		defer c.stateMu.Unlock()
		change(&c.state)
		return nil
	}
	err := func() error {
		unlock, err := lockFileWithin(filepath.Join(c.dir, "state.lock"), wait)
		if err != nil {
			return err
		}
		defer unlock()
		path := filepath.Join(c.dir, "state.json")
		var s State
		if err := readJSON(path, &s); err != nil && !errors.Is(err, os.ErrNotExist) {
			if mustRead {
				return err
			}
			var syn *json.SyntaxError
			var typ *json.UnmarshalTypeError
			if !errors.As(err, &syn) && !errors.As(err, &typ) {
				return err
			}
			if berr := setBadStateAside(path); berr != nil {
				return berr
			}
			s = State{}
		}
		change(&s)
		s.pruneGoneClaims()
		c.stateMu.Lock()
		c.state = s
		c.stateMu.Unlock()
		return writeJSON(path, s)
	}()
	if err == nil {
		c.maybeSweepTempFiles(time.Now())
	}
	return err
}

// setBadStateAside saves a corrupt state.json as state.json.bad before a fresh
// state replaces it, so outbox records, sessions and claims aren't silently
// lost (WP-2023). An earlier state.json.bad is never replaced: the later copy
// keeps a name of its own, state.json.bad.*.
func setBadStateAside(path string) error {
	b, err := os.ReadFile(path) // #nosec G304 -- our own state file
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "state.json.bad.*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	bad := filepath.Join(dir, "state.json.bad")
	if _, err := os.Lstat(bad); !errors.Is(err, os.ErrNotExist) { // #nosec G703 -- backup beside our own state.json
		return nil
	}
	if err := os.Rename(tmpName, bad); err != nil { // #nosec G703 -- backup beside our own state.json
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// lockFile takes an exclusive lock by creating path (works on every OS).
// A lock older than staleLockAge is assumed abandoned by a crashed process.
func lockFile(path string) (func(), error) { return lockFileWithin(path, 5*time.Second) }

// staleLockAge: a lock file older than this is taken over.
const staleLockAge = 30 * time.Second

// lockFileWithin is lockFile waiting at most wait; wait <= 0 tries once and
// fails at once if the lock is held (a stale one is still taken over).
func lockFileWithin(path string, wait time.Duration) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- our own lock file
		if err == nil {
			nonce := newNonce()
			_, werr := f.WriteString(nonce)
			_ = f.Close()
			if werr != nil {
				_ = os.Remove(path)
				return nil, werr
			}
			return func() {
				if b, err := os.ReadFile(path); err == nil && string(b) == nonce { // #nosec G304 -- our own lock file
					_ = os.Remove(path)
				}
			}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if fi, err := os.Stat(path); err == nil && time.Since(fi.ModTime()) > staleLockAge {
			_ = os.Remove(path)
			continue
		}
		if wait <= 0 || time.Now().After(deadline) {
			return nil, errors.New("state is locked by another wp; try again")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func newNonce() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// server, token and agent apply environment overrides.
func (c *cli) server() string {
	if v := os.Getenv("WAYPOINT_SERVER"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return strings.TrimRight(c.cfg.Server, "/")
}

func (c *cli) token() string {
	if v := os.Getenv("WAYPOINT_TOKEN"); v != "" {
		return v
	}
	return c.cfg.Token
}

// agentID is the identity set explicitly: --agent, WAYPOINT_AGENT or the
// configured agent. "none" (or "human") means a person.
func (c *cli) agentID() string {
	v, _ := c.explicitAgent()
	return v
}

func (c *cli) explicitAgent() (id string, set bool) {
	for _, v := range []string{c.agent, os.Getenv("WAYPOINT_AGENT"), c.cfg.Agent} {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "":
			continue
		case "none", "human":
			return "", true
		}
		return v, true
	}
	return "", false
}

// agentHeader is the identity sent with every request: the explicit one,
// or else a coding agent's shell recognised from its environment (WP-D10),
// so agents count as agents without setup. It goes only in the
// X-Waypoint-Agent header, which an agent token's own identity overrides.
func (c *cli) agentHeader() string {
	if v, set := c.explicitAgent(); set {
		return v
	}
	return detectAgent(os.Getenv)
}

// detectAgent recognises the shells coding agents run commands in.
func detectAgent(getenv func(string) string) string {
	return harness.DetectAgent(getenv)
}

// detectHarness returns the short harness CLI name for a coding agent shell.
func detectHarness(getenv func(string) string) string {
	return harness.DetectCLI(getenv)
}

var configCmd = &command{
	name: "config", group: "Setup", args: "[get KEY | set KEY [VALUE]]",
	summary: "local CLI settings (same as wp settings cli)",
	about: `Local CLI settings live in config.json in your config directory (WAYPOINT_CONFIG_DIR).
For project settings (or both together), use "wp settings".
Keys:
  server   the Waypoint URL (changing it forgets the token)
  token    the API token (wp auth login sets it)
  project  default project outside git repos
  agent    provider/model sent with every request; defaults to the agent
           you run inside; "none" means you're a person
No arguments shows them all.`,
	examples: []string{"wp config", "wp config set project APP", "wp config get server", "wp config set project"},
	run:      configShow,
}

func init() {
	configCmd.subs = []*command{
		{name: "get", args: "KEY", summary: "print one local CLI setting", examples: []string{"wp config get project"}, run: configGet},
		{name: "set", args: "KEY [VALUE]", summary: "change a local CLI setting (no VALUE clears it)", examples: []string{"wp config set project APP", "wp config set agent anthropic/claude-opus"}, run: configSet},
		{name: "server", args: "URL", summary: "set the server (same as set server URL)", examples: []string{"wp config server https://waypoint.example.com"}, hidden: true,
			run: func(c *cli, args []string) error { return configSet(c, append([]string{"server"}, args...)) }},
		{name: "doctor", summary: "the same as wp setup doctor", hidden: true, run: setupDoctorCmd.run},
	}
}

func configShow(c *cli, args []string) error {
	fs := c.flags()
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("no config command %q", pos[0])
	}
	if c.asJSON {
		return c.emitValue(c.cliConfigPayload())
	}
	fmt.Fprintf(c.out, "config: %s\n", filepath.Join(c.dir, "config.json"))
	fmt.Fprintf(c.out, "server:  %s\n", orDash(c.server()))
	fmt.Fprintf(c.out, "token:   %s\n", maskToken(c.token()))
	fmt.Fprintf(c.out, "project: %s\n", orDash(c.cfg.Project))
	fmt.Fprintf(c.out, "agent:   %s\n", orDash(c.agentHeader()))
	return nil
}

func configGet(c *cli, args []string) error {
	pos, err := c.parse(c.flags(), args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("expected one KEY: %s", strings.Join(configKeys, ", "))
	}
	return c.emitCLIGet(pos[0])
}

func configSet(c *cli, args []string) error {
	pos, err := c.parse(c.flags(), args)
	if err != nil {
		return err
	}
	switch len(pos) {
	case 1:
		return c.setConfig(pos[0], "")
	case 2:
		return c.setConfig(pos[0], pos[1])
	}
	return c.usage("expected KEY [VALUE]")
}

func (c *cli) getConfig(key string) (string, error) {
	switch key {
	case "server":
		return c.server(), nil
	case "token":
		return c.token(), nil
	case "project":
		return c.cfg.Project, nil
	case "agent":
		return c.agentHeader(), nil
	}
	return "", c.usage("keys are %s", strings.Join(configKeys, ", "))
}

func (c *cli) setConfig(key, value string) error {
	value = strings.TrimSpace(value)
	tokenCleared := false
	switch key {
	case "server":
		value = strings.TrimRight(value, "/")
		if value != "" && !strings.HasPrefix(value, "http://") && !strings.HasPrefix(value, "https://") {
			return c.usage("server must start with http:// or https://")
		}
		if value != c.cfg.Server && c.cfg.Token != "" {
			c.cfg.Token = ""
			tokenCleared = true
		}
		c.cfg.Server = value
	case "token":
		c.cfg.Token = value
	case "project":
		value = strings.ToUpper(value)
		c.cfg.Project = value
	case "agent":
		c.cfg.Agent = value
	default:
		return c.usage("keys are %s", strings.Join(configKeys, ", "))
	}
	if err := c.saveConfig(); err != nil {
		return err
	}
	if c.asJSON {
		jsonVal := value
		out := map[string]any{
			"scope":         "cli",
			"key":           key,
			"value":         jsonVal,
			"token_cleared": tokenCleared,
			"config_path":   filepath.Join(c.dir, "config.json"),
		}
		if key == "token" {
			out["value"] = maskTokenJSON(value)
			out["token_set"] = value != ""
		}
		return c.emitValue(out)
	}
	shown := value
	if key == "token" {
		shown = maskToken(value)
	}
	fmt.Fprintf(c.out, "%s = %s\n", key, orDash(shown))
	if tokenCleared {
		c.println("Forgot the token for the old server; run wp auth login.")
	}
	return nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func maskToken(t string) string {
	if len(t) <= 12 {
		return orDash(t)
	}
	return t[:12] + "…"
}

// maskTokenJSON masks tokens for JSON responses while preserving "" for unset
// tokens (instead of text-display "-").
func maskTokenJSON(t string) string {
	if t == "" {
		return ""
	}
	if len(t) <= 12 {
		return t
	}
	return t[:12] + "…"
}
