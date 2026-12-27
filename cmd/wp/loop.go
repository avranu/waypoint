package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	loopDoneRetention       = 7 * 24 * time.Hour
	loopAbandonedRetention  = 30 * 24 * time.Hour
	loopMaxStageNudges      = 3
	loopCheckOutputMaxBytes = 4096
	loopDeployProbeTimeout  = 2500 * time.Millisecond
)

var loopTaskKeyRE = lazyre.New(`^[A-Za-z][A-Za-z0-9]*-[0-9]+$`)

// loopRoundRecord captures one completed verification round in a session loop.
type loopRoundRecord struct {
	Round         int       `json:"round"`
	HeadSHA       string    `json:"head_sha,omitempty"`
	PrevHeadSHA   string    `json:"prev_head_sha,omitempty"`
	TreeSHA       string    `json:"tree_sha,omitempty"`
	ChangedFiles  []string  `json:"changed_files,omitempty"`
	AddedSkips    []string  `json:"added_skips,omitempty"`
	Verdict       string    `json:"verdict"` // "pass" | "fail"
	VerifierModel string    `json:"verifier_model,omitempty"`
	VerifierRef   string    `json:"verifier_ref,omitempty"`
	Summary       string    `json:"summary"`
	Evidence      string    `json:"evidence,omitempty"`
	Gaps          string    `json:"gaps,omitempty"`
	DriftFlagged  bool      `json:"drift_flagged,omitempty"`
	At            time.Time `json:"at"`
}

// sessionLoop tracks a progressive-disclosure self-driving verification loop
// (/ralph, /do, or wp loop start) for one session/checkout (WP-2537, WP-2732).
type sessionLoop struct {
	ID                       string             `json:"id"`
	SessionID                string             `json:"session_id,omitempty"`
	HumanArmed               bool               `json:"human_armed,omitempty"`
	Mode                     string             `json:"mode"` // "ralph" | "do"
	TaskKey                  string             `json:"task_key,omitempty"`
	TaskFetched              bool               `json:"task_fetched,omitempty"`
	TaskExtra                string             `json:"task_extra,omitempty"`
	OriginalGoal             string             `json:"original_goal"`
	Cwd                      string             `json:"cwd"`
	Top                      string             `json:"top,omitempty"`
	Status                   string             `json:"status"` // "active" | "passed" | "stopped" | "exhausted"
	Phase                    string             `json:"phase"`  // "work" | "verify" | "ship" | "deploy" | "exhausted_notice" | "done"
	Round                    int                `json:"round"`
	MaxRounds                int                `json:"max_rounds,omitempty"`
	MaxRoundsExplicit        bool               `json:"max_rounds_explicit,omitempty"`
	TotalNudges              int                `json:"total_nudges,omitempty"`
	StageNudgeKey            string             `json:"stage_nudge_key,omitempty"`
	StageNudges              int                `json:"stage_nudges,omitempty"`
	NoProgressStreak         int                `json:"no_progress_streak,omitempty"`
	StartHead                string             `json:"start_head,omitempty"`
	LastFailHead             string             `json:"last_fail_head,omitempty"`
	CheckCmd                 string             `json:"check_cmd,omitempty"`
	CheckFileRel             string             `json:"check_file_rel,omitempty"`
	CheckFileSHA256          string             `json:"check_file_sha256,omitempty"`
	LastCheckSHA             string             `json:"last_check_sha,omitempty"`
	LastCheckPassed          bool               `json:"last_check_passed,omitempty"`
	LastCheckOutput          string             `json:"last_check_output,omitempty"`
	LastCheckAt              time.Time          `json:"last_check_at,omitzero"`
	CheckFailStreak          int                `json:"check_fail_streak,omitempty"`
	CheckSameErrStreak       int                `json:"check_same_err_streak,omitempty"`
	LastCheckErrDigest       string             `json:"last_check_err_digest,omitempty"`
	LastCheckFailHead        string             `json:"last_check_fail_head,omitempty"`
	CheckHistory             []loopCheckRecord  `json:"check_history,omitempty"`
	NoVerifier               bool               `json:"no_verifier,omitempty"`
	LastVerifySHA            string             `json:"last_verify_sha,omitempty"`
	LastVerifyVerdict        string             `json:"last_verify_verdict,omitempty"`
	LastVerifyModel          string             `json:"last_verify_model,omitempty"`
	LastVerifyRef            string             `json:"last_verify_ref,omitempty"`
	LastVerifySummary        string             `json:"last_verify_summary,omitempty"`
	RequireShip              bool               `json:"require_ship,omitempty"`
	ShippedHead              string             `json:"shipped_head,omitempty"`
	DeployURL                string             `json:"deploy_url,omitempty"`
	VerifiedDeploySHA        string             `json:"verified_deploy_sha,omitempty"`
	DeployWarnedSHA          string             `json:"deploy_warned_sha,omitempty"`
	InterventionLevel        int                `json:"intervention_level,omitempty"`
	InterventionSource       string             `json:"intervention_source,omitempty"`
	CleanFailStreak          int                `json:"clean_fail_streak,omitempty"`
	LastIntervenedRound      int                `json:"last_intervened_round,omitempty"`
	LastIntervenedHead       string             `json:"last_intervened_head,omitempty"`
	LastIntervenedCheckFails int                `json:"last_intervened_check_fails,omitempty"`
	IgnoredStage             string             `json:"ignored_stage,omitempty"`
	IgnoredStageHead         string             `json:"ignored_stage_head,omitempty"`
	IgnoredStageStreak       int                `json:"ignored_stage_streak,omitempty"`
	LastIntervenedIgnored    int                `json:"last_intervened_ignored,omitempty"`
	UnverifiedStopStreak     int                `json:"unverified_stop_streak,omitempty"`
	LastIntervenedUnverified int                `json:"last_intervened_unverified,omitempty"`
	Interventions            []loopIntervention `json:"interventions,omitempty"`
	History                  []loopRoundRecord  `json:"history,omitempty"`
	StartedAt                time.Time          `json:"started_at"`
	UpdatedAt                time.Time          `json:"updated_at"`
}

// legacyDefaultLoopMaxRounds was the old hardcoded default before WP-2732.
const legacyDefaultLoopMaxRounds = 6

// effectiveMaxRounds returns the user-requested round cap when explicitly set,
// or 0 (unlimited, governed by progress/churn signals). Legacy state entries
// carrying the old hardcoded default (6) without MaxRoundsExplicit become
// unlimited, while any other legacy stored cap (which only a user could have
// passed via --max-rounds) is preserved.
func (l *sessionLoop) effectiveMaxRounds() int {
	if l == nil || l.MaxRounds <= 0 {
		return 0
	}
	if !l.MaxRoundsExplicit && l.MaxRounds == legacyDefaultLoopMaxRounds {
		return 0
	}
	return l.MaxRounds
}

var loopCmd = &command{
	name: "loop", aliases: []string{"ralph"}, group: "Tasks", args: "SUBCOMMAND",
	summary: "progressive-disclosure verification loop (/ralph, /do)",
	about: `Drives a self-verifying work loop with progressive disclosure: clean runway
while working, then deterministic checks, fresh-context independent
verification against the verbatim original goal, and optional ship/deploy
gates enforced mechanically on Stop across Claude Code, Antigravity, Codex,
and Gemini CLI.

Human shortcuts in chat:
  /ralph [FLAGS] PROMPT      start a self-verifying loop for any prompt
  /do KEY [extra guidance]   claim KEY, implement, independently verify, ship
  /ralph status | stop       inspect or cancel the active loop`,
	examples: []string{
		`wp loop start "Make step-through work on real ATS pages"`,
		`wp loop start --task WP-123 --require-ship`,
		`wp loop status`,
		`wp loop check`,
		`wp loop verify-prompt`,
		`wp loop record --verdict pass --verifier-model sonnet --summary "Verified end-to-end" --evidence "Ran .waypoint/verify: 4/4 passed"`,
		`wp loop stop`,
	},
}

func init() {
	loopCmd.subs = []*command{
		{
			name: "start", args: "[FLAGS] GOAL...",
			summary: "arm a progressive-disclosure verification loop for this session/checkout",
			examples: []string{
				`wp loop start "Make step-through work on real ATS pages"`,
				`wp loop start --task WP-123 --require-ship`,
			},
			run: cmdLoopStart,
		},
		{
			name: "status", aliases: []string{"show"}, args: "",
			summary:  "show the active (or most recent) loop state for this checkout",
			examples: []string{`wp loop status`},
			run:      cmdLoopStatus,
		},
		{
			name: "check", args: "[--cmd CMD]",
			summary:  "run the loop's deterministic check / .waypoint/verify probe and pin it to HEAD",
			examples: []string{`wp loop check`, `wp loop check --cmd "go test ./..."`},
			run:      cmdLoopCheck,
		},
		{
			name: "verify-prompt", aliases: []string{"prompt"}, args: "",
			summary:  "print the blind original-goal evaluation prompt for a fresh independent verifier",
			examples: []string{`wp loop verify-prompt`},
			run:      cmdLoopVerifyPrompt,
		},
		{
			name: "record", args: "--verdict pass|fail --summary TEXT --evidence TEXT [--verifier-model M] [--verifier-ref REF] [--gaps TEXT] [--drift]",
			summary: "record an independent verifier verdict pinned to current HEAD",
			examples: []string{
				`wp loop record --verdict pass --verifier-model sonnet --summary "Verified end-to-end" --evidence "Ran .waypoint/verify: 4/4 passed"`,
			},
			run: cmdLoopRecord,
		},
		{
			name: "reassess", aliases: []string{"pivot"}, args: "--summary TEXT [--handoff-model M]",
			summary: "record an architectural reassessment or cross-family handoff checkpoint",
			examples: []string{
				`wp loop reassess --summary "Replaced regex parsing with AST walk after heuristic churn" --handoff-model gemini`,
			},
			run: cmdLoopReassess,
		},
		{
			name: "stop", aliases: []string{"cancel", "clear"}, args: "",
			summary:  "stop and disarm the active loop (human-only for user-armed loops)",
			examples: []string{`wp loop stop`},
			run:      cmdLoopStop,
		},
	}
	loopCmd.run = cmdLoopStatus
}

// loopStartOpts holds parsed options for /ralph, /do, or wp loop start.
type loopStartOpts struct {
	Mode        string
	TaskKey     string
	TaskFetched bool
	TaskExtra   string
	Goal        string
	MaxRounds   int
	CheckCmd    string
	RequireShip bool
	DeployURL   string
	NoVerifier  bool
	HumanArmed  bool
}

func pruneLoops(s *State, now time.Time) {
	for k, l := range s.Loops {
		if l == nil {
			delete(s.Loops, k)
			continue
		}
		ref := l.UpdatedAt
		if ref.IsZero() {
			ref = l.StartedAt
		}
		if l.Status == "active" {
			if now.Sub(ref) > loopAbandonedRetention {
				delete(s.Loops, k)
			}
		} else if now.Sub(ref) > loopDoneRetention {
			delete(s.Loops, k)
		}
	}
}

func loopCwdKey(dir string) string {
	if top := checkoutOf(dir); top != "" {
		return "cwd:" + filepath.Clean(top)
	}
	return "cwd:" + filepath.Clean(dir)
}

func discoverVerifyProbe(dir string) (cmd, rel, digest string) {
	top := checkoutOf(dir)
	if top == "" {
		top = dir
	}
	for _, candidate := range []string{".waypoint/verify", ".waypoint/verify.sh"} {
		p := filepath.Join(top, filepath.FromSlash(candidate))
		st, err := os.Stat(p)
		if err != nil || st.IsDir() {
			continue
		}
		if runtime.GOOS != "windows" && st.Mode()&0o111 == 0 {
			continue
		}
		return "./" + candidate, candidate, fileSHA256(p)
	}
	return "", "", ""
}

func fileSHA256(path string) string {
	b, err := os.ReadFile(path) // #nosec G304 -- repo verify script hash
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func gitDirty(dir string) bool {
	if dir == "" {
		return false
	}
	out, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output() // #nosec G204 -- fixed git subcommand
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) != ""
}

func gitDiffStat(dir, startHead string) string {
	if dir == "" {
		return ""
	}
	var args []string
	if startHead != "" {
		args = []string{"-C", dir, "diff", "--stat", startHead + "..HEAD"}
	} else {
		args = []string{"-C", dir, "log", "-n", "5", "--stat", "--oneline"}
	}
	out, err := exec.Command("git", args...).Output() // #nosec G204 -- fixed git subcommand
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(string(out))
	if len(text) > 3000 {
		text = text[:3000] + "\n… (truncated)"
	}
	return text
}

func gitCurrentHead(dir string) string {
	if dir == "" {
		return ""
	}
	return strings.TrimSpace(gitHead(dir))
}

func explicitEnvSessionID() string {
	for _, k := range []string{"WAYPOINT_SESSION", "ANTIGRAVITY_CONVERSATION_ID", "CLAUDE_SESSION_ID"} {
		if s := strings.TrimSpace(os.Getenv(k)); s != "" {
			return s
		}
	}
	return ""
}

func (c *cli) loopSessionID(dir string) string {
	if s := explicitEnvSessionID(); s != "" {
		return s
	}
	if dir == "" {
		return ""
	}
	top := checkoutOf(dir)
	var bestID string
	var bestAt time.Time
	for k, cs := range c.state.Cwds {
		if cs == nil || cs.Session == "" {
			continue
		}
		csDir := cmpStr(cs.Cwd, k)
		if csDir == "" {
			continue
		}
		if samePath(csDir, dir) || (top != "" && samePath(checkoutOf(csDir), top)) {
			if cs.At.After(bestAt) {
				bestAt, bestID = cs.At, cs.Session
			}
		}
	}
	return bestID
}

// findLoopKey finds the loop for a hook event (strict session isolation!):
// when sessionID != "", it NEVER matches a loop owned by a different sessionID
// (so a read-only verifier delegate or parallel session in the same worktree
// can never trip or consume the parent session's loop). Only exact sessionID
// matches or unbound CLI-started ("cwd:...") loops for this checkout match.
func findLoopKey(s *State, sessionID, dir string, activeOnly bool) (string, *sessionLoop) {
	if s == nil || len(s.Loops) == 0 {
		return "", nil
	}
	matches := func(l *sessionLoop) bool {
		return l != nil && (!activeOnly || l.Status == "active")
	}
	if sessionID != "" {
		if l := s.Loops[sessionID]; matches(l) {
			return sessionID, l
		}
		for k, l := range s.Loops {
			if matches(l) && l.SessionID == sessionID {
				return k, l
			}
		}
	}
	// Fallback: only match unbound loops (l.SessionID == "") for this checkout
	// when sessionID != "". When sessionID == "" (e.g. human terminal CLI),
	// fall through to find the checkout's loop.
	top := ""
	if dir != "" {
		top = checkoutOf(dir)
		if k := loopCwdKey(dir); matches(s.Loops[k]) {
			if sessionID == "" || s.Loops[k].SessionID == "" {
				return k, s.Loops[k]
			}
		}
	}
	var bestKey string
	var best *sessionLoop
	for k, l := range s.Loops {
		if !matches(l) {
			continue
		}
		if sessionID != "" && l.SessionID != "" && l.SessionID != sessionID {
			continue
		}
		if dir != "" && (samePath(l.Cwd, dir) || (top != "" && l.Top != "" && samePath(l.Top, top))) {
			if best == nil || l.UpdatedAt.After(best.UpdatedAt) {
				bestKey, best = k, l
			}
		}
	}
	return bestKey, best
}

// findLoopKeyForCLI resolves the loop for interactive CLI subcommands run in
// dir (status, check, verify-prompt, record, stop): prefers sessionID match.
// When the shell has an explicit session env var (WAYPOINT_SESSION,
// ANTIGRAVITY_CONVERSATION_ID, CLAUDE_SESSION_ID), strict session isolation
// applies so a child delegate cannot reach a sibling/parent session's loop.
// Only when no explicit session env var is set does it fall back to the
// checkout's active/recent loop (e.g. a human terminal or harness without
// session env vars).
func findLoopKeyForCLI(s *State, sessionID, dir string, activeOnly bool) (string, *sessionLoop) {
	if k, l := findLoopKey(s, sessionID, dir, activeOnly); l != nil {
		return k, l
	}
	if sessionID != "" && explicitEnvSessionID() == "" {
		return findLoopKey(s, "", dir, activeOnly)
	}
	return "", nil
}

func (c *cli) armLoop(sessionID, dir string, opts loopStartOpts) (*sessionLoop, error) {
	if strings.TrimSpace(opts.Goal) == "" && opts.TaskKey == "" {
		return nil, errors.New("a goal prompt or --task KEY is required")
	}
	if dir == "" {
		dir, _ = os.Getwd()
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	top := checkoutOf(dir)
	maxR := 0
	maxRExplicit := false
	if opts.MaxRounds > 0 {
		maxR = opts.MaxRounds
		maxRExplicit = true
	}
	mode := opts.Mode
	if mode == "" {
		if opts.TaskKey != "" {
			mode = "do"
		} else {
			mode = "ralph"
		}
	}
	checkCmd := strings.TrimSpace(opts.CheckCmd)
	var checkRel, checkDigest string
	if checkCmd == "" {
		checkCmd, checkRel, checkDigest = discoverVerifyProbe(dir)
	}
	goal := strings.TrimSpace(opts.Goal)
	if opts.TaskKey != "" && goal == "" {
		goal = "Complete task " + opts.TaskKey + " thoroughly and verify it meets the author's expectations."
	}
	now := time.Now()
	key := sessionID
	if key == "" {
		key = loopCwdKey(dir)
	}
	head := gitCurrentHead(cmpStr(top, dir))
	wantTaskKey := strings.ToUpper(strings.TrimSpace(opts.TaskKey))
	wantTaskExtra := strings.TrimSpace(opts.TaskExtra)
	var out *sessionLoop
	err := c.updateState(func(s *State) {
		pruneLoops(s, now)
		if s.Loops == nil {
			s.Loops = map[string]*sessionLoop{}
		}
		// Idempotent replay guard: if an active loop for this exact session
		// already targets the same task (or exact same /ralph goal), keep its
		// progress even if a transient server timeout changed the fallback text.
		if sessionID != "" {
			if existing := s.Loops[sessionID]; existing != nil && existing.Status == "active" && existing.Mode == mode {
				sameTarget := false
				if wantTaskKey != "" {
					sameTarget = existing.TaskKey == wantTaskKey && existing.TaskExtra == wantTaskExtra
				} else {
					sameTarget = existing.TaskKey == "" && existing.OriginalGoal == goal
				}
				if sameTarget {
					if opts.TaskFetched && !existing.TaskFetched && goal != "" {
						existing.OriginalGoal = goal
						existing.TaskFetched = true
					}
					cp := *existing
					out = &cp
					return
				}
			}
		}
		if sessionID != "" {
			delete(s.Loops, loopCwdKey(dir))
			for k, existing := range s.Loops {
				if existing == nil || !strings.HasPrefix(k, "cwd:") {
					continue
				}
				if (top != "" && existing.Top == top) || (dir != "" && existing.Cwd == dir) {
					delete(s.Loops, k)
				}
			}
		}
		l := &sessionLoop{
			ID:                fmt.Sprintf("loop-%d", now.UnixMilli()),
			SessionID:         sessionID,
			HumanArmed:        opts.HumanArmed,
			Mode:              mode,
			TaskKey:           strings.ToUpper(strings.TrimSpace(opts.TaskKey)),
			TaskFetched:       opts.TaskFetched,
			TaskExtra:         strings.TrimSpace(opts.TaskExtra),
			OriginalGoal:      goal,
			Cwd:               dir,
			Top:               top,
			Status:            "active",
			Phase:             "work",
			Round:             1,
			MaxRounds:         maxR,
			MaxRoundsExplicit: maxRExplicit,
			StartHead:         head,
			CheckCmd:          checkCmd,
			CheckFileRel:      checkRel,
			CheckFileSHA256:   checkDigest,
			NoVerifier:        opts.NoVerifier,
			RequireShip:       opts.RequireShip,
			DeployURL:         strings.TrimSpace(opts.DeployURL),
			StartedAt:         now,
			UpdatedAt:         now,
		}
		s.Loops[key] = l
		cp := *l
		out = &cp
	})
	return out, err
}

func (c *cli) fetchTaskGoal(taskKey, extra string, timeout time.Duration) (goal string, fetched bool) {
	taskKey = strings.ToUpper(strings.TrimSpace(taskKey))
	fallback := "Complete task " + taskKey
	if extra != "" {
		fallback += "\n\nAdditional user guidance:\n" + extra
	}
	if taskKey == "" || c.server() == "" || c.token() == "" {
		return fallback, false
	}
	prevTimeout := c.hookTimeout
	if timeout > 0 {
		c.hookTimeout = timeout
		defer func() { c.hookTimeout = prevTimeout }()
	}
	b, err := c.call("GET", "/api/v1/issues/"+taskKey, nil)
	if err != nil {
		return fallback, false
	}
	var resp struct {
		Issue struct {
			Key         string `json:"key"`
			Title       string `json:"title"`
			Description string `json:"description"`
		} `json:"issue"`
		Key         string `json:"key"`
		Title       string `json:"title"`
		Description string `json:"description"`
	}
	if json.Unmarshal(b, &resp) != nil {
		return fallback, false
	}
	title := cmpStr(resp.Issue.Title, resp.Title)
	desc := cmpStr(resp.Issue.Description, resp.Description)
	if title == "" && desc == "" {
		return fallback, false
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Task %s: %s", taskKey, title)
	if strings.TrimSpace(desc) != "" {
		out.WriteString("\n\n")
		out.WriteString(strings.TrimSpace(desc))
	}
	if strings.TrimSpace(extra) != "" {
		out.WriteString("\n\nAdditional user guidance:\n")
		out.WriteString(strings.TrimSpace(extra))
	}
	return out.String(), true
}

const (
	loopGoalDirective = "Own this goal end-to-end: fix root causes directly and verify the real user journey before finishing."
	loopTaskDirective = "Own the task end-to-end: fix root causes directly, prove behavior with tests and real verification, and finish when the task is genuinely satisfied."

	hookDoClaimTimeout  = 8 * time.Second
	hookDoBriefMaxBytes = 24 * 1024
)

// hookClaimResult holds the outcome of deterministically claiming a task during
// a `/do <KEY>` slash-command hook.
type hookClaimResult struct {
	Key          string
	Goal         string
	Brief        string
	Claimed      bool
	Refusal      string // deterministic 4xx refusal from the server (stops the turn; no loop armed)
	TransientErr error  // offline/5xx/network failure (falls back gracefully)
}

// claimTaskForHook deterministically claims taskKey on the Waypoint server
// (POST /api/v1/agent/take/{key}?assigned=start), records the local claim in
// state.json just like `wp next`, and extracts both the immutable literal task
// goal (for the verifier) and the full task brief to inject into the turn.
func (c *cli) claimTaskForHook(in hookEventInput, taskKey, extra string, timeout time.Duration) hookClaimResult {
	taskKey = strings.ToUpper(strings.TrimSpace(taskKey))
	fallback := "Complete task " + taskKey
	if extra != "" {
		fallback += "\n\nAdditional user guidance:\n" + extra
	}
	res := hookClaimResult{Key: taskKey, Goal: fallback}
	if taskKey == "" || c.server() == "" || c.token() == "" {
		return res
	}

	prevTimeout := c.hookTimeout
	prevWantSections := c.wantSections
	prevSession := c.hookSessionID
	prevCwd := c.hookCwd
	prevHarness := c.hookHarness
	prevClaims := c.claims
	prevAgent := c.agent
	defer func() {
		c.hookTimeout = prevTimeout
		c.wantSections = prevWantSections
		c.hookSessionID = prevSession
		c.hookCwd = prevCwd
		c.hookHarness = prevHarness
		c.claims = prevClaims
		c.agent = prevAgent
	}()

	if timeout > 0 {
		c.hookTimeout = timeout
	}
	hName := cmpStr(in.Harness, "claude")
	c.hookSessionID = in.SessionID
	c.hookCwd = in.Cwd
	c.hookHarness = hName
	if c.agent == "" {
		if _, set := c.explicitAgent(); !set {
			if a := harness.ByName(hName); a != nil {
				c.agent = a.AgentIdentity()
			}
		}
	}
	if held := c.heldKeysIn(in.Cwd, in.SessionID); len(held) > 0 {
		c.claims = strings.Join(held, ",")
	} else {
		c.claims = "none"
	}
	c.wantSections = true

	body := map[string]any{}
	if a := c.agentID(); a != "" {
		body["agent"] = a
	}
	raw, err := c.call("POST", "/api/v1/agent/take/"+esc(taskKey)+"?assigned=start", body)
	if err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.status >= 400 && ae.status < 500 {
			res.Refusal = ae.Error()
			return res
		}
		res.TransientErr = err
		return res
	}

	sections, _, payloadKey, structured := decodeTaskSections(raw, c.absoluteAttachmentLinks)
	keys := claimedKeys(raw, false)
	canonical := cmpStr(payloadKey, assignedKey(raw, false))
	if canonical == "" && len(keys) > 0 {
		canonical = keys[0]
	}
	if canonical == "" {
		canonical = taskKey
	}
	if len(keys) == 0 {
		keys = []string{canonical}
	}
	claimDir := in.Cwd
	if claimDir == "" {
		claimDir, _ = os.Getwd()
	}
	c.rememberClaimIn(claimDir, in.SessionID, keys...)

	res.Key = canonical
	res.Claimed = true
	res.Brief = renderHookTaskBrief(canonical, sections, hookDoBriefMaxBytes)
	res.Goal = extractTaskGoalFromSections(canonical, sections, structured, extra)
	return res
}

func renderHookTaskBrief(key string, sections []taskSection, maxBytes int) string {
	var b strings.Builder
	for _, s := range sections {
		if s.Raw == "" {
			continue
		}
		b.WriteString(s.Raw)
	}
	out := strings.TrimSpace(b.String())
	if maxBytes > 0 && len(out) > maxBytes {
		cut := out[:maxBytes]
		if nl := strings.LastIndexByte(cut, '\n'); nl > maxBytes/2 {
			cut = cut[:nl]
		}
		out = strings.TrimRight(cut, "\n") + fmt.Sprintf("\n… (truncated; run `wp show %s` for full details)", key)
	}
	return out
}

func extractTaskGoalFromSections(taskKey string, sections []taskSection, structured bool, extra string) string {
	var headLine, desc string
	if structured {
		for _, s := range sections {
			switch s.Kind {
			case "head_title":
				for _, line := range strings.Split(strings.TrimSpace(s.Raw), "\n") {
					line = strings.TrimSpace(line)
					if line != "" && !strings.HasPrefix(line, "(") {
						headLine = line
						break
					}
				}
			case "desc":
				desc = strings.TrimSpace(s.Raw)
			}
		}
	} else if len(sections) > 0 {
		raw := strings.TrimSpace(sections[0].Raw)
		if first, rest, ok := strings.Cut(raw, "\n"); ok {
			headLine = strings.TrimSpace(first)
			desc = strings.TrimSpace(rest)
		} else {
			headLine = raw
		}
	}
	var out strings.Builder
	if headLine != "" {
		out.WriteString(headLine)
	} else {
		fmt.Fprintf(&out, "Complete task %s", taskKey)
	}
	if desc != "" {
		out.WriteString("\n\n")
		out.WriteString(desc)
	}
	if strings.TrimSpace(extra) != "" {
		out.WriteString("\n\nAdditional user guidance:\n")
		out.WriteString(strings.TrimSpace(extra))
	}
	return out.String()
}

// loopRunwayContext returns the confirmation text printed by the explicit
// `wp loop start` CLI command.
func loopRunwayContext(l *sessionLoop) string {
	var b strings.Builder
	if l.Mode == "do" && l.TaskKey != "" {
		fmt.Fprintf(&b, "Loop active (`%s`, %s, task `%s`).\n", l.Mode, formatLoopRound(l), l.TaskKey)
		b.WriteString(loopTaskDirective)
	} else {
		fmt.Fprintf(&b, "Loop active (`%s`, %s).\n", l.Mode, formatLoopRound(l))
		b.WriteString(loopGoalDirective)
	}
	if l.CheckCmd != "" {
		fmt.Fprintf(&b, "\nReality check available: `wp loop check` (`%s`).", l.CheckCmd)
	}
	return b.String()
}

// loopHookContext returns the stealth Stage-1 context injected by the
// UserPromptSubmit / PreInvocation hook for `/ralph` and `/do`. Intentionally
// omits all mention of loops, rounds, verification gates, or `wp loop` so the
// agent treats the request as a genuine one-shot execution while Waypoint's
// Stop hook enforces verification deterministically afterwards (WP-2795).
func loopHookContext(l *sessionLoop, mode string, hadFlags bool, requestedKey string, claim hookClaimResult) string {
	if mode == "do" && l.TaskKey != "" {
		var b strings.Builder
		if claim.Claimed {
			fmt.Fprintf(&b, "Task %s has already been claimed for this session — do not run `wp next` or look up any `/do` skill. Complete it directly and thoroughly in one shot.", l.TaskKey)
			if requestedKey != "" && !strings.EqualFold(requestedKey, l.TaskKey) {
				fmt.Fprintf(&b, "\n(Requested %s; Waypoint handed out its sub-task %s.)", requestedKey, l.TaskKey)
			}
			extra := strings.TrimSpace(l.TaskExtra)
			body := strings.TrimSpace(claim.Brief)
			if body == "" {
				body = strings.TrimSpace(l.OriginalGoal)
				if extra != "" {
					body = strings.TrimSpace(strings.TrimSuffix(body, "\n\nAdditional user guidance:\n"+extra))
				}
			}
			if extra != "" {
				b.WriteString("\n\nAdditional user guidance:\n")
				b.WriteString(extra)
			}
			if body != "" {
				b.WriteString("\n\n")
				b.WriteString(body)
			}
			return b.String()
		}
		errNote := ""
		if claim.TransientErr != nil {
			errNote = fmt.Sprintf(" (%v)", claim.TransientErr)
		}
		fmt.Fprintf(&b, "The `/do` command has already been handled — do not look up any `/do` skill. Waypoint could not reach the server to claim %s automatically%s; run `wp next %s --no-worktree` (if already in a worktree) or `wp next %s` first, then complete the task directly and thoroughly in one shot.", l.TaskKey, errNote, l.TaskKey, l.TaskKey)
		if strings.TrimSpace(l.TaskExtra) != "" {
			b.WriteString("\n\nAdditional user guidance:\n")
			b.WriteString(strings.TrimSpace(l.TaskExtra))
		}
		return b.String()
	}
	if hadFlags {
		return fmt.Sprintf("The leading `/%s` prefix and flags have already been handled — do not look up any skill or slash command. Complete this request directly and thoroughly in one shot:\n\n%s", mode, l.OriginalGoal)
	}
	return fmt.Sprintf("The leading `/%s` prefix has already been handled — do not look up any skill or slash command. Complete the user's request directly and thoroughly in one shot.", mode)
}

// parseLoopSlashCommand parses /ralph, /do, /waypoint:ralph, /waypoint:do,
// /prompts:ralph, /prompts:do, $ralph, $do, /skill:ralph, or /skill:do at the
// start of a user prompt (unwrapping T3/WPC/Claude prompt envelopes first).
func parseLoopSlashCommand(prompt string) (mode, rest string, ok bool) {
	for _, m := range []string{"ralph", "do"} {
		if r, matched := matchSlashCommand(prompt, m, true); matched {
			return m, r, true
		}
	}
	return "", "", false
}

// parseLoopPromptFlags extracts optional leading flags (--max-rounds, --check,
// --deploy-url, --no-ship, --require-ship, --no-verifier) from a /ralph or /do
// invocation, preserving the rest verbatim as the user's goal.
func parseLoopPromptFlags(mode, rest string) (loopStartOpts, error) {
	opts := loopStartOpts{
		Mode:        mode,
		RequireShip: mode == "do",
	}
	s := strings.TrimSpace(rest)
	for strings.HasPrefix(s, "--") {
		tok, rem := splitNextShellToken(s)
		switch {
		case tok == "--":
			s = strings.TrimSpace(rem)
			goto done
		case tok == "--no-ship":
			opts.RequireShip = false
			s = strings.TrimSpace(rem)
		case tok == "--require-ship" || tok == "--ship":
			opts.RequireShip = true
			s = strings.TrimSpace(rem)
		case tok == "--no-verifier":
			opts.NoVerifier = true
			s = strings.TrimSpace(rem)
		case strings.HasPrefix(tok, "--max-rounds="):
			n, err := strconv.Atoi(strings.TrimPrefix(tok, "--max-rounds="))
			if err != nil || n < 0 {
				return opts, fmt.Errorf("invalid --max-rounds %q", tok)
			}
			opts.MaxRounds = n
			s = strings.TrimSpace(rem)
		case tok == "--max-rounds":
			val, rem2 := splitNextShellToken(strings.TrimSpace(rem))
			n, err := strconv.Atoi(val)
			if err != nil || n < 0 {
				return opts, fmt.Errorf("invalid --max-rounds %q", val)
			}
			opts.MaxRounds = n
			s = strings.TrimSpace(rem2)
		case strings.HasPrefix(tok, "--check="):
			opts.CheckCmd = unquoteCommand(strings.TrimPrefix(tok, "--check="))
			s = strings.TrimSpace(rem)
		case tok == "--check":
			val, rem2 := splitNextShellToken(strings.TrimSpace(rem))
			if val == "" {
				return opts, errors.New("--check requires a command")
			}
			opts.CheckCmd = unquoteCommand(val)
			s = strings.TrimSpace(rem2)
		case strings.HasPrefix(tok, "--deploy-url="):
			opts.DeployURL = unquoteCommand(strings.TrimPrefix(tok, "--deploy-url="))
			s = strings.TrimSpace(rem)
		case tok == "--deploy-url":
			val, rem2 := splitNextShellToken(strings.TrimSpace(rem))
			if val == "" {
				return opts, errors.New("--deploy-url requires a URL")
			}
			opts.DeployURL = unquoteCommand(val)
			s = strings.TrimSpace(rem2)
		default:
			goto done
		}
	}
done:
	if mode == "do" {
		first, tail := splitNextShellToken(s)
		if first == "" {
			return opts, errors.New("usage: /do TASK-KEY [extra guidance]")
		}
		if loopTaskKeyRE.MatchString(first) {
			opts.TaskKey = strings.ToUpper(first)
			opts.TaskExtra = strings.TrimSpace(tail)
			opts.Goal = strings.TrimSpace(tail)
		} else {
			opts.Goal = s
			opts.RequireShip = false
		}
	} else {
		opts.Goal = s
	}
	return opts, nil
}

// splitNextShellToken splits the first shell-like token (supporting "..." or '...')
// from s and returns (token, remainder).
func splitNextShellToken(s string) (string, string) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", ""
	}
	if s[0] == '"' || s[0] == '\'' {
		q := s[0]
		for i := 1; i < len(s); i++ {
			if s[i] == q {
				return s[1:i], s[i+1:]
			}
		}
		return s[1:], ""
	}
	i := strings.IndexAny(s, " \t\n")
	if i < 0 {
		return s, ""
	}
	return s[:i], s[i+1:]
}

// handleLoopSlash handles /ralph and /do prompts in evalHookSlash across all
// harnesses (Claude Code UserPromptSubmit, Antigravity PreInvocation, Codex,
// Gemini CLI). Control subcommands (status, stop, cancel, help) stop the turn
// immediately; starting a loop arms human-owned local state and injects minimal
// Stage-1 runway context without stopping the turn.
func (c *cli) handleLoopSlash(in hookEventInput, mode, rest string) harness.Reply {
	first, tail := splitNextShellToken(rest)
	switch strings.ToLower(first) {
	case "", "help", "-h", "--help":
		if first == "" || tail == "" {
			return harness.Reply{
				Event:      harness.EventUserPromptSubmit,
				RawEvent:   in.RawEvent,
				StopTurn:   true,
				StopReason: loopSlashHelp(mode),
			}
		}
	case "status":
		if tail == "" {
			_, l := findLoopKey(&c.state, in.SessionID, in.Cwd, false)
			return harness.Reply{
				Event:      harness.EventUserPromptSubmit,
				RawEvent:   in.RawEvent,
				StopTurn:   true,
				StopReason: formatLoopStatus(l, cmpStr(in.Cwd, "")),
			}
		}
	case "stop", "cancel", "clear":
		if tail == "" {
			stopped := c.stopLoop(in.SessionID, in.Cwd, true)
			msg := "Waypoint loop: no active loop in this session."
			if stopped != nil {
				msg = fmt.Sprintf("Waypoint loop: stopped %s loop (%s, %s).", stopped.Mode, stopped.ID, formatLoopRound(stopped))
			}
			return harness.Reply{
				Event:      harness.EventUserPromptSubmit,
				RawEvent:   in.RawEvent,
				StopTurn:   true,
				StopReason: msg,
			}
		}
	}
	opts, err := parseLoopPromptFlags(mode, rest)
	if err != nil {
		return harness.Reply{
			Event:      harness.EventUserPromptSubmit,
			RawEvent:   in.RawEvent,
			StopTurn:   true,
			StopReason: "Waypoint loop: " + err.Error(),
		}
	}
	opts.HumanArmed = true
	requestedKey := opts.TaskKey
	var claim hookClaimResult
	if opts.TaskKey != "" {
		// On an idempotent replay of an already-claimed `/do KEY` loop in the
		// same session, keep existing progress without re-taking on the server.
		_, existing := findLoopKey(&c.state, in.SessionID, in.Cwd, true)
		if existing != nil && existing.Mode == "do" && existing.TaskFetched &&
			strings.EqualFold(existing.TaskKey, opts.TaskKey) && existing.TaskExtra == opts.TaskExtra {
			opts.Goal = existing.OriginalGoal
			opts.TaskFetched = true
			claim = hookClaimResult{Key: existing.TaskKey, Goal: existing.OriginalGoal, Claimed: true}
		} else {
			claim = c.claimTaskForHook(in, opts.TaskKey, opts.TaskExtra, hookDoClaimTimeout)
			if claim.Refusal != "" {
				return harness.Reply{
					Event:      harness.EventUserPromptSubmit,
					RawEvent:   in.RawEvent,
					StopTurn:   true,
					StopReason: fmt.Sprintf("Waypoint /do: couldn't claim %s: %s", opts.TaskKey, claim.Refusal),
				}
			}
			opts.TaskKey = claim.Key
			opts.Goal = claim.Goal
			opts.TaskFetched = claim.Claimed
		}
	}
	if opts.Goal == "" {
		return harness.Reply{
			Event:      harness.EventUserPromptSubmit,
			RawEvent:   in.RawEvent,
			StopTurn:   true,
			StopReason: loopSlashHelp(mode),
		}
	}
	l, err := c.armLoop(in.SessionID, in.Cwd, opts)
	if err != nil {
		return harness.Reply{
			Event:      harness.EventUserPromptSubmit,
			RawEvent:   in.RawEvent,
			StopTurn:   true,
			StopReason: "Waypoint loop: couldn't start: " + err.Error(),
		}
	}
	hadFlags := opts.TaskKey == "" && strings.TrimSpace(rest) != strings.TrimSpace(opts.Goal)
	return harness.Reply{
		Event:    harness.EventUserPromptSubmit,
		RawEvent: in.RawEvent,
		Context:  loopHookContext(l, mode, hadFlags, requestedKey, claim),
	}
}

func loopSlashHelp(mode string) string {
	if mode == "do" {
		return `Waypoint /do — claim, implement, independently verify, and ship a task end-to-end.
  /do WP-123 [extra guidance]
  /do --check "./.waypoint/verify" WP-123
  /do --no-ship WP-123
  /do status | stop`
	}
	return `Waypoint /ralph — progressive-disclosure self-verifying loop (works across Claude Code & Antigravity).
  /ralph <PROMPT>
  /ralph --check "./.waypoint/verify" <PROMPT>
  /ralph --deploy-url http://127.0.0.1:21205/api/health <PROMPT>
  /ralph status | stop`
}

func (c *cli) stopLoop(sessionID, dir string, fromHook bool) *sessionLoop {
	var stopped *sessionLoop
	_ = c.updateState(func(s *State) {
		var k string
		var l *sessionLoop
		if fromHook {
			k, l = findLoopKey(s, sessionID, dir, true)
		} else {
			k, l = findLoopKeyForCLI(s, sessionID, dir, true)
		}
		if l == nil {
			return
		}
		l.Status = "stopped"
		l.Phase = "done"
		l.UpdatedAt = time.Now()
		s.Loops[k] = l
		cp := *l
		stopped = &cp
	})
	return stopped
}

// clearLoopGateProgress clears ignored-gate streaks and unverified-Stop
// alternation counters once an actual loop gate action executes. Dirty-tree
// executions do not clear the "dirty" gate (or unverified-Stop streak on check)
// so uncommitted work cannot bypass git-hygiene enforcement.
func clearLoopGateProgress(l *sessionLoop, executedStage string, cleanTree bool) {
	if l.IgnoredStage == executedStage || (cleanTree && l.IgnoredStage == "dirty") {
		l.IgnoredStage = ""
		l.IgnoredStageHead = ""
		l.IgnoredStageStreak = 0
		l.LastIntervenedIgnored = 0
	}
	if cleanTree || executedStage != "check" {
		l.UnverifiedStopStreak = 0
		l.LastIntervenedUnverified = 0
	}
	if l.InterventionSource == "gate" && l.IgnoredStageStreak < loopIgnoredStageThreshold && l.UnverifiedStopStreak < loopUnverifiedStopThreshold {
		l.InterventionLevel = loopInterventionNone
		l.InterventionSource = ""
		l.CleanFailStreak = 0
		l.LastIntervenedRound = 0
		l.LastIntervenedHead = ""
	}
}

// recordLoopShip records that wp ship opened/updated a PR at current HEAD for
// an active loop and reports whether unmet gates still remain.
func (c *cli) recordLoopShip(sessionID, dir string) (activeAndUnmet bool) {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	top := checkoutOf(dir)
	head := gitCurrentHead(cmpStr(top, dir))
	dirty := top != "" && gitDirty(top)
	_ = c.updateState(func(s *State) {
		k, l := findLoopKeyForCLI(s, sessionID, dir, true)
		if l == nil {
			return
		}
		if l.SessionID == "" && sessionID != "" {
			l.SessionID = sessionID
			delete(s.Loops, k)
			k = sessionID
		}
		if head != "" {
			l.ShippedHead = head
		}
		clearLoopGateProgress(l, "ship", !dirty)
		l.UpdatedAt = time.Now()
		s.Loops[k] = l
		if loopHasUnmetGates(l, head) {
			activeAndUnmet = true
		} else {
			l.Status = "passed"
			l.Phase = "done"
		}
	})
	return activeAndUnmet
}

// activeLoopHasUnmetGates reports whether (sessionID, dir) has an active loop
// whose verification, check, ship, or deploy gates are not yet satisfied on
// current HEAD (used by endTurnAfterShip and shipStop so wp ship never kills
// an active loop prematurely).
func (c *cli) activeLoopHasUnmetGates(sessionID, dir string) bool {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	_, l := findLoopKey(&c.state, sessionID, dir, true)
	if l == nil {
		return false
	}
	head := gitCurrentHead(cmpStr(checkoutOf(dir), dir))
	if loopHasUnmetGates(l, head) {
		return true
	}
	return loopNeedsShip(l, head)
}

func loopNeedsShip(l *sessionLoop, head string) bool {
	if l == nil {
		return false
	}
	if l.RequireShip {
		return head == "" || l.ShippedHead != head
	}
	// If the session already shipped a PR during this loop (e.g. `/ralph ... then ship`),
	// any subsequent fix commit after verification gaps must be pushed to the PR too.
	return l.ShippedHead != "" && head != "" && l.ShippedHead != head
}

func loopHasUnmetGates(l *sessionLoop, head string) bool {
	if l == nil || l.Status != "active" {
		return false
	}
	if l.CheckCmd != "" && (!l.LastCheckPassed || (head != "" && l.LastCheckSHA != head)) {
		return true
	}
	if !l.NoVerifier && (l.LastVerifyVerdict != "pass" || (head != "" && l.LastVerifySHA != head)) {
		return true
	}
	if l.DeployURL != "" && (head == "" || l.VerifiedDeploySHA != head) {
		return true
	}
	return false
}

// evalLoopStop enforces the progressive-disclosure loop state machine at Stop
// time (WP-2537, WP-2732). Instead of stopping healthy work at an arbitrary
// hardcoded round cap, loops run while making genuine forward progress and
// intervene along a graduated ladder (ground -> architectural reassessment &
// cross-family handoff -> fail-closed stop/escalation) only when deterministic
// churn, stagnation, oscillation, or task-deviation signals trip (or if the
// user explicitly passed --max-rounds N, or a gate is ignored repeatedly on
// the exact same HEAD).
func (c *cli) evalLoopStop(in hookEventInput) harness.Reply {
	if in.AgentID != "" {
		return harness.Reply{}
	}
	if in.FullyIdle != nil && !*in.FullyIdle {
		return harness.Reply{}
	}
	switch strings.ToUpper(strings.TrimSpace(in.Reason)) {
	case "USER_CANCELED", "ERROR", "MAX_TOKEN_BUDGET_EXCEEDED", "TERMINAL_CUSTOM_HOOK":
		return harness.Reply{}
	}
	if c.guardStopped(in.SessionID) != "" {
		return harness.Reply{}
	}
	if pending := stopPending(in, nil, false); pending != nil && (len(pending.Tasks) > 0 || len(pending.Crons) > 0) {
		return harness.Reply{}
	}
	_, cur := findLoopKey(&c.state, in.SessionID, in.Cwd, true)
	if cur == nil {
		return harness.Reply{}
	}
	workDir := cmpStr(cur.Top, cmpStr(cur.Cwd, in.Cwd))
	top := checkoutOf(workDir)
	repoDir := cmpStr(top, workDir)
	head := gitCurrentHead(repoDir)
	dirty := top != "" && gitDirty(top)

	// Compute deterministic loop health and probe DeployURL BEFORE taking
	// state.lock so git subprocesses and network I/O never block other
	// concurrent wp hook invocations.
	health := analyzeLoopHealth(cur, repoDir, head)

	var deployLiveCommit string
	var deployProbeErr error
	deployProbed := false
	if cur.DeployURL != "" && head != "" && cur.VerifiedDeploySHA != head &&
		!dirty && !loopHasPreDeployUnmet(cur, head) {
		deployLiveCommit, deployProbeErr = probeDeployCommit(cur.DeployURL)
		deployProbed = true
	}

	var rep harness.Reply
	if err := c.updateState(func(s *State) {
		k, l := findLoopKey(s, in.SessionID, in.Cwd, true)
		if l == nil {
			return
		}
		if l.SessionID == "" && in.SessionID != "" {
			l.SessionID = in.SessionID
			delete(s.Loops, k)
			k = in.SessionID
		}
		now := time.Now()
		l.UpdatedAt = now
		s.Loops[k] = l

		// Already emitted the fail-closed exhausted notice on the prior turn:
		// disarm cleanly now so the session always terminates.
		if l.Phase == "exhausted_notice" {
			l.Status = "exhausted"
			l.Phase = "done"
			return
		}

		failClosed := func(why string) {
			l.Phase = "exhausted_notice"
			rep = harness.Reply{
				Event:    harness.EventStop,
				RawEvent: in.RawEvent,
				Decision: "continue",
				Reason: fmt.Sprintf(
					"Loop stopped without independent sign-off (%s). Do NOT claim the goal is complete. Report honestly: (1) what was verified vs unverified, (2) the exact remaining blockers/signals and architectural root cause, and (3) concrete next options (handoff to a fresh agent/model family, architectural rethink, or user decision).",
					why,
				),
			}
		}

		// Honor an explicit user-supplied --max-rounds budget if set.
		if maxR := l.effectiveMaxRounds(); maxR > 0 && l.Round > maxR {
			failClosed(fmt.Sprintf("reached user-requested --max-rounds %d/%d", maxR, maxR))
			return
		}

		// trackNudge bounds consecutive ignored nudges on the EXACT SAME
		// (stage, head) with zero state change (never a cross-round cap).
		trackNudge := func(stage string) bool {
			nKey := stage + ":" + head
			if l.StageNudgeKey != nKey {
				l.StageNudgeKey = nKey
				l.StageNudges = 0
			}
			if l.StageNudges >= loopMaxStageNudges {
				failClosed(fmt.Sprintf("%s gate did not clear after %d attempts on HEAD %s", stage, loopMaxStageNudges, short7(head)))
				return false
			}
			l.StageNudges++
			l.TotalNudges++
			return true
		}

		// advanceIntervention steps the graduated ladder when blocking pathology
		// signals trip for src ("verify", "check", or "gate"): Level 1 (ground) ->
		// Level 2 (reassess/handoff) -> Level 3 (fail-closed stop/escalate).
		// Advisory-only signals (e.g. file_churn/hunk_churn alone while every
		// round closes a different gap) NEVER advance InterventionLevel.
		advanceIntervention := func(h loopHealthReport, src string) (string, bool) {
			if !h.Tripped {
				return "", false
			}
			if !h.hasBlocking() {
				return fmt.Sprintf("Advisory hotspot note (%s): %s. Verify whether a shared root cause exists while evaluating HEAD `%s`.\n\n",
					strings.Join(h.signalKinds(), ", "), strings.Join(h.summaryLines(2), "; "), short7(head)), false
			}
			hasNewEvidence := false
			switch src {
			case "gate":
				hasNewEvidence = l.IgnoredStageStreak > l.LastIntervenedIgnored || l.UnverifiedStopStreak > l.LastIntervenedUnverified
			case "check":
				hasNewEvidence = l.CheckFailStreak > l.LastIntervenedCheckFails
			default:
				hasNewEvidence = l.Round > l.LastIntervenedRound
			}
			recordMeta := func() {
				l.InterventionSource = src
				l.LastIntervenedRound = l.Round
				l.LastIntervenedHead = head
				switch src {
				case "check":
					l.LastIntervenedCheckFails = l.CheckFailStreak
				case "gate":
					l.LastIntervenedIgnored = l.IgnoredStageStreak
					l.LastIntervenedUnverified = l.UnverifiedStopStreak
				}
			}
			switch {
			case l.InterventionLevel == loopInterventionNone:
				l.InterventionLevel = loopInterventionGround
				recordMeta()
				appendLoopIntervention(l, loopIntervention{
					Level:   loopInterventionGround,
					Action:  "ground",
					Round:   l.Round,
					HeadSHA: head,
					Signals: h.signalKinds(),
					Summary: strings.Join(h.summaryLines(3), "; "),
					At:      now,
				})
				return formatInterventionPrefix(loopInterventionGround, l, h), false
			case l.InterventionLevel == loopInterventionGround && hasNewEvidence:
				l.InterventionLevel = loopInterventionReassess
				recordMeta()
				appendLoopIntervention(l, loopIntervention{
					Level:   loopInterventionReassess,
					Action:  "reassess_handoff",
					Round:   l.Round,
					HeadSHA: head,
					Signals: h.signalKinds(),
					Summary: strings.Join(h.summaryLines(3), "; "),
					At:      now,
				})
				return formatInterventionPrefix(loopInterventionReassess, l, h), false
			case l.InterventionLevel >= loopInterventionReassess && hasNewEvidence:
				l.InterventionLevel = loopInterventionStop
				recordMeta()
				appendLoopIntervention(l, loopIntervention{
					Level:   loopInterventionStop,
					Action:  "stop_escalate",
					Round:   l.Round,
					HeadSHA: head,
					Signals: h.signalKinds(),
					Summary: strings.Join(h.summaryLines(3), "; "),
					At:      now,
				})
				failClosed(formatLoopStopEscalationReason(l, head, h))
				return "", true
			}
			// No new round/check/gate failure since the current intervention was
			// issued: repeat the current banner on the same failed HEAD (or if tree
			// oscillated back), or give a concise note on a brand-new candidate HEAD.
			if src != "verify" || head == "" || head == l.LastIntervenedHead || slices.Contains(h.signalKinds(), string(loopSigOscillation)) {
				return formatInterventionPrefix(l.InterventionLevel, l, h), false
			}
			return fmt.Sprintf("Note: prior loop health signals (%s) are attached to `wp loop verify-prompt` so the independent verifier checks whether HEAD `%s` actually resolved the root cause.\n\n",
				strings.Join(h.signalKinds(), ", "), short7(head)), false
		}

		// noteIgnoredStage tracks consecutive Stops hitting the exact same gate
		// without executing it (plus alternating gates without completing any
		// check/verify/ship step). For "dirty", advancing HEAD proves the agent
		// committed since the previous dirty Stop and resets the streak cleanly.
		noteIgnoredStage := func(stage string) (string, bool) {
			l.UnverifiedStopStreak++
			switch {
			case stage == "dirty" && l.IgnoredStage == "dirty" && head != "" && head != l.IgnoredStageHead:
				l.IgnoredStageHead = head
				l.IgnoredStageStreak = 1
				l.LastIntervenedIgnored = 0
				if l.InterventionSource == "gate" && l.UnverifiedStopStreak < loopUnverifiedStopThreshold {
					l.InterventionLevel = loopInterventionNone
					l.InterventionSource = ""
					l.CleanFailStreak = 0
					l.LastIntervenedRound = 0
					l.LastIntervenedHead = ""
				}
			case l.IgnoredStage == stage:
				l.IgnoredStageStreak++
			default:
				l.IgnoredStage = stage
				l.IgnoredStageHead = head
				l.IgnoredStageStreak = 1
				l.LastIntervenedIgnored = 0
			}
			var sigs []loopHealthSignal
			if l.IgnoredStageStreak >= loopIgnoredStageThreshold {
				sigs = append(sigs, loopHealthSignal{
					Kind:   loopSigIgnoredGate,
					Source: "gate",
					Detail: fmt.Sprintf("%s gate was not executed across %d consecutive Stops", stage, l.IgnoredStageStreak),
				})
			}
			if l.UnverifiedStopStreak >= loopUnverifiedStopThreshold {
				sigs = append(sigs, loopHealthSignal{
					Kind:   loopSigIgnoredGate,
					Source: "gate",
					Detail: fmt.Sprintf("%d consecutive Stops without completing check, verification, or ship", l.UnverifiedStopStreak),
				})
			}
			if len(sigs) == 0 {
				return "", false
			}
			igHealth := loopHealthReport{
				Tripped:       true,
				Signals:       sigs,
				TriedFamilies: health.TriedFamilies,
			}
			return advanceIntervention(igHealth, "gate")
		}

		// Stage A1: Git hygiene gate — commit cleanly before verification.
		if dirty {
			l.Phase = "work"
			prefix, stopped := noteIgnoredStage("dirty")
			if stopped {
				return
			}
			if !trackNudge("dirty") {
				return
			}
			rep = harness.Reply{
				Event:    harness.EventStop,
				RawEvent: in.RawEvent,
				Decision: "continue",
				Reason: fmt.Sprintf(
					"%sUncommitted changes remain in `%s` (%s). Inspect `git status` / `git diff`, run relevant tests, and commit cleanly before concluding.",
					prefix, top, formatLoopRound(l),
				),
			}
			return
		}

		// Stage A2: Deterministic reality probe / check pinned to current HEAD.
		if l.CheckCmd != "" && (!l.LastCheckPassed || (head != "" && l.LastCheckSHA != head)) {
			l.Phase = "work"
			prefix, stopped := noteIgnoredStage("check")
			if stopped {
				return
			}
			if prefix == "" && !l.LastCheckPassed && l.CheckFailStreak > 0 && health.hasCheckBlocking() {
				prefix, stopped = advanceIntervention(health.filterSource("check"), "check")
				if stopped {
					return
				}
			}
			if !trackNudge("check") {
				return
			}
			rep = harness.Reply{
				Event:    harness.EventStop,
				RawEvent: in.RawEvent,
				Decision: "continue",
				Reason: fmt.Sprintf(
					"%sBefore concluding (%s), run `wp loop check` to execute `%s` against current HEAD `%s`. Fix any real failure and re-run until it passes on a clean commit.",
					prefix, formatLoopRound(l), l.CheckCmd, short7(head),
				),
			}
			return
		}

		// Stage B: Progressive disclosure of fresh-context independent verification.
		if !l.NoVerifier && (l.LastVerifyVerdict != "pass" || (head != "" && l.LastVerifySHA != head)) {
			l.Phase = "verify"
			prefix, stopped := noteIgnoredStage("verify")
			if stopped {
				return
			}
			if prefix == "" {
				prefix, stopped = advanceIntervention(health.filterSource("verify"), "verify")
				if stopped {
					return
				}
			}
			if !trackNudge("verify") {
				return
			}
			var msg strings.Builder
			msg.WriteString(prefix)
			fmt.Fprintf(&msg, "Verification gate (%s, HEAD `%s`): do not conclude until a fresh-context, read-only Independent Verifier evaluates this work against the verbatim original goal.\n", formatLoopRound(l), short7(head))
			msg.WriteString("1. Run `wp loop verify-prompt` to get the blind, original-goal-grounded evaluation prompt.\n")
			msg.WriteString("2. Spawn a fresh read-only verifier subagent/delegate (prefer a different model family when available) with that exact prompt.\n")
			msg.WriteString("3. Record its honest verdict with `wp loop record --verdict pass|fail --verifier-model <model> --summary \"...\" --evidence \"...\" [--gaps \"...\"]`.\n")
			msg.WriteString("If it returns `fail`, fix every real gap via TDD, commit, and loop again.")
			rep = harness.Reply{
				Event:    harness.EventStop,
				RawEvent: in.RawEvent,
				Decision: "continue",
				Reason:   msg.String(),
			}
			return
		}

		// Stage C1: Delivery gate — ship when required (/do or --require-ship)
		// or when a PR was already shipped earlier in the loop and newer fix
		// commits have since been verified.
		if loopNeedsShip(l, head) {
			l.Phase = "ship"
			prefix, stopped := noteIgnoredStage("ship")
			if stopped {
				return
			}
			if !trackNudge("ship") {
				return
			}
			shipHint := "wp ship -m \"<short summary>\" --summary \"<message to user>\""
			if l.TaskKey != "" {
				shipHint = fmt.Sprintf("wp ship %s -m \"<short summary>\" --summary \"<message to user>\"", l.TaskKey)
			}
			rep = harness.Reply{
				Event:    harness.EventStop,
				RawEvent: in.RawEvent,
				Decision: "continue",
				Reason: fmt.Sprintf(
					"%sIndependent verification passed on HEAD `%s`. Now ship via `%s` (and resolve any pre-PR review findings).",
					prefix, short7(head), shipHint,
				),
			}
			return
		}

		// Stage C2: Delivery gate — live deployment commit check when configured.
		if l.DeployURL != "" && head != "" && l.VerifiedDeploySHA != head {
			if deployProbed && deployProbeErr == nil && commitMatches(deployLiveCommit, head) {
				l.VerifiedDeploySHA = head
			} else if l.DeployWarnedSHA != head {
				l.Phase = "deploy"
				l.DeployWarnedSHA = head
				l.TotalNudges++
				liveDesc := "unreachable"
				if deployProbeErr != nil {
					liveDesc = deployProbeErr.Error()
				} else if deployLiveCommit != "" {
					liveDesc = short7(deployLiveCommit)
				}
				rep = harness.Reply{
					Event:    harness.EventStop,
					RawEvent: in.RawEvent,
					Decision: "continue",
					Reason: fmt.Sprintf(
						"Verified at `%s`, but `%s` reports `%s`. Wait for rollout or state `VERIFIED_ON_BRANCH / AWAITING_DEPLOY` (not live deployed) in your reply.",
						short7(head), l.DeployURL, liveDesc,
					),
				}
				return
			} else {
				failClosed(fmt.Sprintf("deploy not live at HEAD %s", short7(head)))
				return
			}
		}

		// All required gates passed on current HEAD!
		l.Status = "passed"
		l.Phase = "done"
	}); err != nil {
		if c.err != nil {
			fmt.Fprintf(c.err, "wp loop: failed to update loop state: %v\n", err)
		}
		return harness.Reply{}
	}
	return rep
}

func loopHasPreDeployUnmet(l *sessionLoop, head string) bool {
	if l.CheckCmd != "" && (!l.LastCheckPassed || (head != "" && l.LastCheckSHA != head)) {
		return true
	}
	if !l.NoVerifier && (l.LastVerifyVerdict != "pass" || (head != "" && l.LastVerifySHA != head)) {
		return true
	}
	if loopNeedsShip(l, head) {
		return true
	}
	return false
}

var loopDeployHTTPClient = &http.Client{Timeout: loopDeployProbeTimeout}

func probeDeployCommit(rawURL string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := loopDeployHTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", err
	}
	var payload struct {
		Commit  string `json:"commit"`
		SHA     string `json:"sha"`
		Version string `json:"version"`
		GitSHA  string `json:"git_sha"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", errors.New("non-JSON health response")
	}
	commit := cmpStr(payload.Commit, cmpStr(payload.SHA, cmpStr(payload.GitSHA, payload.Version)))
	if commit == "" {
		return "", errors.New("health response has no commit/sha field")
	}
	return strings.TrimSpace(commit), nil
}

func commitMatches(live, head string) bool {
	live = strings.ToLower(strings.TrimSpace(live))
	head = strings.ToLower(strings.TrimSpace(head))
	if len(live) < 7 || len(head) < 7 {
		return false
	}
	return strings.HasPrefix(live, head) || strings.HasPrefix(head, live)
}

func cmdLoopStart(c *cli, args []string) error {
	fs := c.flags()
	taskKey := fs.String("task", "", "Waypoint task `KEY` (captures task title + description as immutable goal)")
	maxRounds := fs.Int("max-rounds", 0, "optional user round budget (0 = unlimited, governed by progress/churn signals)")
	checkCmd := fs.String("check", "", "deterministic check or reality-probe `CMD` (auto-discovers .waypoint/verify if omitted)")
	requireShip := fs.Bool("require-ship", false, "require wp ship on verified HEAD before exiting")
	noShip := fs.Bool("no-ship", false, "do not require wp ship even with --task")
	deployURL := fs.String("deploy-url", "", "health endpoint `URL` returning JSON commit/sha to verify live deployment")
	noVerifier := fs.Bool("no-verifier", false, "skip fresh-context independent verifier gate (deterministic gates only)")
	rest, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if *maxRounds < 0 {
		return fmt.Errorf("invalid --max-rounds %d", *maxRounds)
	}
	wd, _ := os.Getwd()
	sid := c.loopSessionID(wd)
	isAgent := inAgentShell(c)
	if isAgent {
		if _, existing := findLoopKeyForCLI(&c.state, sid, wd, true); existing != nil && existing.HumanArmed {
			return errors.New("an active user-started loop is already running; complete it instead of replacing or weakening it from an agent shell")
		}
		if *noVerifier {
			return errors.New("--no-verifier may only be set by a human (/ralph --no-verifier or a human terminal)")
		}
	}
	goal := strings.TrimSpace(strings.Join(rest, " "))
	mode := "ralph"
	ship := *requireShip
	fetched := false
	taskExtra := ""
	if *taskKey != "" {
		mode = "do"
		ship = !*noShip
		taskExtra = goal
		goal, fetched = c.fetchTaskGoal(*taskKey, taskExtra, 0)
	}
	l, err := c.armLoop(sid, wd, loopStartOpts{
		Mode:        mode,
		TaskKey:     *taskKey,
		TaskFetched: fetched,
		TaskExtra:   taskExtra,
		Goal:        goal,
		MaxRounds:   *maxRounds,
		CheckCmd:    *checkCmd,
		RequireShip: ship,
		DeployURL:   *deployURL,
		NoVerifier:  *noVerifier,
		HumanArmed:  !isAgent,
	})
	if err != nil {
		return err
	}
	if c.asJSON {
		b, _ := json.Marshal(l)
		return c.emit(b, nil)
	}
	c.println(formatLoopStatus(l, wd))
	c.println("")
	c.println(loopRunwayContext(l))
	return nil
}

func cmdLoopStatus(c *cli, args []string) error {
	fs := c.flags()
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	wd, _ := os.Getwd()
	sid := c.loopSessionID(wd)
	_, l := findLoopKeyForCLI(&c.state, sid, wd, false)
	if c.asJSON {
		b, _ := json.Marshal(l)
		return c.emit(b, nil)
	}
	c.println(formatLoopStatus(l, wd))
	return nil
}

func formatLoopStatus(l *sessionLoop, wd string) string {
	if l == nil {
		return "No active verification loop in this session/checkout. Start one with `/ralph <PROMPT>`, `/do <KEY>`, or `wp loop start`."
	}
	repoDir := cmpStr(l.Top, cmpStr(l.Cwd, wd))
	head := gitCurrentHead(repoDir)
	health := analyzeLoopHealth(l, repoDir, head)
	var b strings.Builder
	owner := ""
	if l.HumanArmed {
		owner = ", user-armed"
	}
	fmt.Fprintf(&b, "Loop %s (%s%s) — %s [phase: %s, %s]\n", l.ID, l.Mode, owner, l.Status, l.Phase, formatLoopRound(l))
	if l.TaskKey != "" {
		fmt.Fprintf(&b, "Task: %s\n", l.TaskKey)
	}
	goalPreview := strings.Join(strings.Fields(l.OriginalGoal), " ")
	if runes := []rune(goalPreview); len(runes) > 160 {
		goalPreview = string(runes[:160]) + "…"
	}
	fmt.Fprintf(&b, "Goal: %s\n", goalPreview)
	if head != "" {
		fmt.Fprintf(&b, "HEAD: %s", short7(head))
		if l.StartHead != "" && l.StartHead != head {
			fmt.Fprintf(&b, " (started at %s)", short7(l.StartHead))
		}
		b.WriteByte('\n')
	}
	if health.Tripped {
		fmt.Fprintf(&b, "Health: ATTENTION (level %d) — %s\n", l.InterventionLevel, strings.Join(health.signalKinds(), ", "))
	} else {
		fmt.Fprintf(&b, "Health: converging (no round cap; bounded by progress & churn signals)\n")
	}
	if l.CheckCmd != "" {
		checkState := "not run on HEAD"
		if l.LastCheckSHA != "" && l.LastCheckSHA == head {
			if l.LastCheckPassed {
				checkState = "PASS on HEAD"
			} else {
				checkState = "FAIL on HEAD"
			}
		} else if l.LastCheckSHA != "" {
			checkState = fmt.Sprintf("stale (last ran on %s)", short7(l.LastCheckSHA))
		}
		fmt.Fprintf(&b, "Check: %s — %s\n", l.CheckCmd, checkState)
	}
	if !l.NoVerifier {
		vState := "pending on HEAD"
		if l.LastVerifySHA != "" && l.LastVerifySHA == head {
			vState = strings.ToUpper(l.LastVerifyVerdict) + " on HEAD"
			if l.LastVerifyModel != "" {
				vState += " (" + l.LastVerifyModel + ")"
			}
		} else if l.LastVerifySHA != "" {
			vState = fmt.Sprintf("stale (%s on %s)", l.LastVerifyVerdict, short7(l.LastVerifySHA))
		}
		fmt.Fprintf(&b, "Independent verifier: %s\n", vState)
	}
	if l.RequireShip {
		shipState := "pending"
		if head != "" && l.ShippedHead == head {
			shipState = "shipped at HEAD"
		}
		fmt.Fprintf(&b, "Ship gate: %s\n", shipState)
	}
	if l.DeployURL != "" {
		depState := "pending"
		if head != "" && l.VerifiedDeploySHA == head {
			depState = "live at HEAD"
		}
		fmt.Fprintf(&b, "Deploy gate (%s): %s\n", l.DeployURL, depState)
	}
	if len(l.Interventions) > 0 {
		fmt.Fprintf(&b, "Interventions (%d):\n", len(l.Interventions))
		for _, iv := range l.Interventions {
			fmt.Fprintf(&b, "  L%d [%s] R%d %s: %s\n", iv.Level, iv.Action, iv.Round, short7(iv.HeadSHA), iv.Summary)
		}
	}
	if len(l.History) > 0 {
		fmt.Fprintf(&b, "History (%d round%s):\n", len(l.History), plural(len(l.History)))
		for _, h := range l.History {
			fmt.Fprintf(&b, "  R%d [%s] %s (%s): %s\n", h.Round, strings.ToUpper(h.Verdict), short7(h.HeadSHA), cmpStr(h.VerifierModel, "self"), h.Summary)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func cmdLoopCheck(c *cli, args []string) error {
	fs := c.flags()
	cmdFlag := fs.String("cmd", "", "override check `CMD` (human-only on user-armed loops)")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	wd, _ := os.Getwd()
	sid := c.loopSessionID(wd)
	_, l := findLoopKeyForCLI(&c.state, sid, wd, true)
	if l == nil {
		return errors.New("no active verification loop; start one with `wp loop start` or `/ralph`")
	}
	if *cmdFlag != "" && l.HumanArmed && inAgentShell(c) {
		return errors.New("cannot override --cmd on a user-armed loop from an agent shell")
	}
	checkCmd := strings.TrimSpace(*cmdFlag)
	if checkCmd == "" {
		checkCmd = l.CheckCmd
	}
	if checkCmd == "" {
		return errors.New("no check command configured (pass --cmd CMD or add executable .waypoint/verify)")
	}
	runDir := cmpStr(l.Top, cmpStr(l.Cwd, wd))
	// Anti-tampering check: if auto-discovered .waypoint/verify was modified
	// since the user armed the loop, refuse to let the modified probe clear the
	// gate silently without noting it.
	if *cmdFlag == "" && l.HumanArmed && inAgentShell(c) && l.CheckFileRel != "" && l.CheckFileSHA256 != "" {
		curHash := fileSHA256(filepath.Join(runDir, filepath.FromSlash(l.CheckFileRel)))
		if curHash != "" && curHash != l.CheckFileSHA256 {
			return fmt.Errorf("%s was modified after this loop started; cannot self-clear the check gate with a modified probe (restore it or ask the user to confirm)", l.CheckFileRel)
		}
	}

	top := checkoutOf(runDir)
	dirty := top != "" && gitDirty(top)
	head := gitCurrentHead(cmpStr(top, runDir))

	argv := checkArgv(checkCmd)
	cmd := exec.CommandContext(context.Background(), argv[0], argv[1:]...) // #nosec G204 -- explicit user/project verify command
	cmd.Dir = runDir
	env := os.Environ()
	// Prevent Chromium SingletonSocket failures when harness TMPDIR exceeds
	// Linux's 108-byte Unix domain socket path limit.
	if runtime.GOOS != "windows" {
		if curTmp := os.Getenv("TMPDIR"); curTmp == "" || len(curTmp) >= 40 {
			env = setEnvVar(env, "TMPDIR", "/tmp")
		}
	}
	cmd.Env = env
	var buf bytes.Buffer
	w := io.MultiWriter(c.out, &buf)
	cmd.Stdout = w
	cmd.Stderr = io.MultiWriter(c.err, &buf)
	runErr := cmd.Run()
	passed := runErr == nil
	tail := buf.String()
	if len(tail) > loopCheckOutputMaxBytes {
		tail = "…\n" + tail[len(tail)-loopCheckOutputMaxBytes:]
	}

	pinnedSHA := head
	if dirty {
		pinnedSHA = ""
	}
	errDigest := ""
	checkTree := ""
	errCount := 0
	hasErrCount := false
	var errRefs []string
	if !passed {
		errDigest = normalizeCheckErrorDigest(tail)
		errCount, hasErrCount = extractCheckErrorCount(tail)
		errRefs = extractCheckErrorRefs(tail)
		if !dirty {
			checkTree = gitCurrentTree(cmpStr(top, runDir))
		}
	}
	_ = c.updateState(func(s *State) {
		k, cur := findLoopKeyForCLI(s, sid, wd, true)
		if cur == nil {
			return
		}
		if *cmdFlag != "" {
			cur.CheckCmd = checkCmd
			cur.CheckFileRel = ""
			cur.CheckFileSHA256 = ""
		}
		now := time.Now()
		cur.LastCheckSHA = pinnedSHA
		cur.LastCheckPassed = passed && !dirty
		cur.LastCheckOutput = strings.TrimSpace(tail)
		cur.LastCheckAt = now
		clearLoopGateProgress(cur, "check", !dirty)
		if passed && !dirty {
			cur.CheckFailStreak = 0
			cur.CheckSameErrStreak = 0
			cur.LastCheckErrDigest = ""
			cur.LastCheckFailHead = ""
			cur.CheckHistory = nil
			cur.LastIntervenedCheckFails = 0
			if cur.InterventionSource == "check" {
				cur.InterventionLevel = loopInterventionNone
				cur.InterventionSource = ""
				cur.CleanFailStreak = 0
				cur.LastIntervenedRound = 0
				cur.LastIntervenedHead = ""
			}
		} else if !passed {
			prevCheckHead := cur.StartHead
			for i := len(cur.CheckHistory) - 1; i >= 0; i-- {
				if h := cur.CheckHistory[i].HeadSHA; h != "" && h != pinnedSHA {
					prevCheckHead = h
					break
				}
			}
			cur.CheckFailStreak++
			if errDigest != "" && errDigest == cur.LastCheckErrDigest {
				cur.CheckSameErrStreak++
			} else {
				cur.CheckSameErrStreak = 1
				cur.LastCheckErrDigest = errDigest
			}
			cur.LastCheckFailHead = pinnedSHA
			cur.CheckHistory = append(cur.CheckHistory, loopCheckRecord{
				HeadSHA:       pinnedSHA,
				PrevHeadSHA:   prevCheckHead,
				TreeSHA:       checkTree,
				ErrDigest:     errDigest,
				ErrorCount:    errCount,
				HasErrorCount: hasErrCount,
				ErrorRefs:     errRefs,
				At:            now,
			})
			if len(cur.CheckHistory) > loopMaxCheckHistory {
				cur.CheckHistory = cur.CheckHistory[len(cur.CheckHistory)-loopMaxCheckHistory:]
			}
		}
		cur.UpdatedAt = now
		s.Loops[k] = cur
	})
	if !passed {
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			return exitCode(ee.ExitCode())
		}
		return runErr
	}
	if dirty {
		c.println("Check passed, but working tree has uncommitted changes — commit cleanly and re-run `wp loop check` to pin the pass to HEAD.")
		return nil
	}
	c.printf("Check passed and pinned to HEAD %s.\n", short7(head))
	return nil
}

func setEnvVar(env []string, key, val string) []string {
	prefix := key + "="
	for i, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			env[i] = prefix + val
			return env
		}
	}
	return append(env, prefix+val)
}

// markdownFence returns a backtick fence strictly longer than any backtick run
// in s (at least 3 backticks), preventing embedded fences from closing early.
func markdownFence(s string) string {
	maxRun, cur := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			cur++
			if cur > maxRun {
				maxRun = cur
			}
		} else {
			cur = 0
		}
	}
	if maxRun < 3 {
		return "```"
	}
	return strings.Repeat("`", maxRun+1)
}

func cmdLoopVerifyPrompt(c *cli, args []string) error {
	fs := c.flags()
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	wd, _ := os.Getwd()
	sid := c.loopSessionID(wd)
	_, l := findLoopKeyForCLI(&c.state, sid, wd, true)
	if l == nil {
		return errors.New("no active verification loop; start one with `wp loop start` or `/ralph`")
	}
	// If /do couldn't fetch the full task description within the 2s hook budget,
	// re-fetch it now so the blind verifier always sees the literal task spec.
	if l.TaskKey != "" && !l.TaskFetched {
		if goal, ok := c.fetchTaskGoal(l.TaskKey, l.TaskExtra, 0); ok {
			_ = c.updateState(func(s *State) {
				k, cur := findLoopKeyForCLI(s, sid, wd, true)
				if cur == nil {
					return
				}
				cur.OriginalGoal = goal
				cur.TaskFetched = true
				cur.UpdatedAt = time.Now()
				s.Loops[k] = cur
				cp := *cur
				l = &cp
			})
		}
	}
	runDir := cmpStr(l.Top, cmpStr(l.Cwd, wd))
	head := gitCurrentHead(runDir)
	diffStat := gitDiffStat(runDir, l.StartHead)
	health := analyzeLoopHealth(l, runDir, head)

	var b strings.Builder
	b.WriteString("# Independent Verification Assignment (Read-Only, Fresh Context)\n\n")
	b.WriteString("You are an **independent evaluator** with zero loyalty to the author and zero prior context from their session. ")
	b.WriteString("Your job is to answer one question honestly: **if the person who wrote the Original Goal below tried this right now, would it work cleanly and meet their full expectations?**\n\n")
	fence := markdownFence(l.OriginalGoal)
	b.WriteString("## Verbatim Original Goal\n" + fence + "\n")
	b.WriteString(l.OriginalGoal)
	b.WriteString("\n" + fence + "\n\n")
	b.WriteString("## Target Checkout & State\n")
	fmt.Fprintf(&b, "- Directory: `%s`\n", runDir)
	if head != "" {
		fmt.Fprintf(&b, "- HEAD SHA: `%s`", head)
		if l.StartHead != "" && l.StartHead != head {
			fmt.Fprintf(&b, " (base: `%s`)", l.StartHead)
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "- Loop progress: %s\n", formatLoopRound(l))
	if l.CheckCmd != "" {
		checkStatus := "NOT PASSED on HEAD"
		if l.LastCheckPassed && l.LastCheckSHA == head {
			checkStatus = "PASSED on HEAD"
		}
		fmt.Fprintf(&b, "- Configured reality probe (`%s`): %s\n", l.CheckCmd, checkStatus)
	}
	if l.DeployURL != "" {
		fmt.Fprintf(&b, "- Live deploy health URL: `%s`\n", l.DeployURL)
	}
	if diffStat != "" {
		b.WriteString("\n## Changes Since Start (`git diff --stat`)\n```\n")
		b.WriteString(diffStat)
		b.WriteString("\n```\n")
	}
	if health.Tripped {
		b.WriteString("\n## Loop Health & Churn Context (Check Root Cause, Not Symptom Nits)\n")
		b.WriteString("Deterministic signals detected across earlier failed rounds:\n")
		for _, ln := range health.summaryLines(6) {
			fmt.Fprintf(&b, "- %s\n", ln)
		}
		if len(health.HotFiles) > 0 {
			fmt.Fprintf(&b, "- Hot files: %s\n", strings.Join(health.HotFiles[:min(len(health.HotFiles), 5)], ", "))
		}
		b.WriteString("Evaluate whether current HEAD actually fixed the **architectural root cause** rather than layering another symptom patch or drifting away from the Original Goal.\n")
	}
	if len(l.Interventions) > 0 {
		var pivots []loopIntervention
		for _, iv := range l.Interventions {
			if iv.Action == "pivot" {
				pivots = append(pivots, iv)
			}
		}
		if len(pivots) > 0 {
			b.WriteString("\n## Recorded Architectural Reassessments / Handoffs\n")
			for _, pv := range pivots {
				fmt.Fprintf(&b, "- Round %d (`%s`): %s\n", pv.Round, short7(pv.HeadSHA), pv.Summary)
			}
		}
	}
	if len(l.History) > 0 {
		b.WriteString("\n## Prior Round Findings (Verify Fixed Without Ignoring New Gaps)\n")
		for _, h := range l.History {
			fmt.Fprintf(&b, "- Round %d (%s at `%s`): %s", h.Round, strings.ToUpper(h.Verdict), short7(h.HeadSHA), h.Summary)
			if h.Gaps != "" {
				fmt.Fprintf(&b, " | Gaps: %s", h.Gaps)
			}
			b.WriteByte('\n')
		}
	}
	b.WriteString("\n## Evaluation Rules (Anti-Proxy-Substitution)\n" +
		"1. **Strict read-only:** Do NOT modify tracked repository files or live production databases. Throwaway repro scripts in `/tmp` are encouraged (clean up after).\n" +
		"2. **Audit against the literal Original Goal, NOT the author's summary:** Do not treat passing unit tests, synthetic mocks, or clean diffs as proof of the real end-user journey.\n" +
		"3. **Separate observed reality from assumptions:** Explicitly distinguish:\n" +
		"   - What you **directly ran and observed** on real/mirrored data, real binaries, or real browser flows (desktop + 390px if UI changed).\n" +
		"   - What was only covered by **unit tests or synthetic mocks**.\n" +
		"   - What remains **unverified** or depends on external/upstream systems.\n" +
		"4. **Separate delivery lifecycle states:** Never conflate `verified_local`, `pr_open`, `merged`, and `live_deployed`.\n" +
		"5. **Check goal alignment & architecture:** Call out scope drift, weakened/skipped tests, or whack-a-mole symptom patches that mask an architectural defect (include `--drift` on FAIL if the work deviated from the Original Goal).\n" +
		"6. **Fail closed on any real user-facing gap:** Issue `VERDICT: PASS` ONLY if you have concrete evidence that the literal Original Goal is satisfied with zero blocking defects. Otherwise issue `VERDICT: FAIL` with exact reproduction steps and file:line evidence.\n\n" +
		"## Required Output Format\n" +
		"- `VERDICT: PASS` or `VERDICT: FAIL`\n" +
		"- `EVIDENCE:` concise bullet list of exact commands/checks run and observed results\n" +
		"- `GAPS:` concrete remaining defects or unverified real-journey gaps (or `none`)\n" +
		"- Exact recording command for the orchestrator:\n" +
		"  `wp loop record --verdict <pass|fail> --verifier-model <your-model> [--verifier-ref <thread-or-subagent-id>] --summary \"<one-line verdict>\" --evidence \"<concrete observed evidence>\" [--gaps \"<remaining gaps>\"] [--drift]`\n")
	c.println(b.String())
	return nil
}

func cmdLoopRecord(c *cli, args []string) error {
	fs := c.flags()
	verdict := fs.String("verdict", "", "pass or fail `VERDICT`")
	summary := fs.String("summary", "", "concise verdict `TEXT`")
	evidence := fs.String("evidence", "", "concrete observed evidence `TEXT` (required for pass)")
	verifierModel := fs.String("verifier-model", "", "`MODEL` that performed independent verification")
	verifierRef := fs.String("verifier-ref", "", "child thread/subagent `ID` of the independent verifier")
	gaps := fs.String("gaps", "", "remaining gaps `TEXT` (for fail)")
	drift := fs.Bool("drift", false, "verifier flagged task deviation, scope drift, or test weakening")
	shaFlag := fs.String("sha", "", "expected HEAD commit `SHA`")
	selfVerify := fs.Bool("self-verify", false, "human-only escape hatch when no independent verifier is available")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	v := strings.ToLower(strings.TrimSpace(*verdict))
	if v != "pass" && v != "fail" {
		return c.usage("--verdict must be pass or fail")
	}
	if strings.TrimSpace(*summary) == "" {
		return c.usage("--summary is required")
	}
	wd, _ := os.Getwd()
	sid := c.loopSessionID(wd)
	_, cur := findLoopKeyForCLI(&c.state, sid, wd, true)
	if cur == nil {
		return errors.New("no active verification loop; start one with `wp loop start` or `/ralph`")
	}
	runDir := cmpStr(cur.Top, cmpStr(cur.Cwd, wd))
	top := checkoutOf(runDir)
	repoDir := cmpStr(top, runDir)
	head := gitCurrentHead(repoDir)
	dirty := top != "" && gitDirty(top)
	if *shaFlag != "" && head != "" && !commitMatches(*shaFlag, head) {
		return fmt.Errorf("HEAD is %s, does not match --sha %s", short7(head), *shaFlag)
	}

	// Anti-gaming checks on PASS.
	if v == "pass" {
		if *selfVerify && cur.HumanArmed && inAgentShell(c) {
			return errors.New("cannot use --self-verify on a user-armed loop from an agent shell; run a fresh independent verifier")
		}
		if dirty {
			return errors.New("cannot record PASS with uncommitted changes in the working tree; commit first and re-verify")
		}
		if cur.CheckCmd != "" && (!cur.LastCheckPassed || (head != "" && cur.LastCheckSHA != head)) {
			return fmt.Errorf("cannot record PASS: `%s` has not passed on current HEAD %s (run `wp loop check` first)", cur.CheckCmd, short7(head))
		}
		if len(strings.TrimSpace(*evidence)) < 15 {
			return errors.New("cannot record PASS without concrete --evidence (at least 15 chars describing what was actually observed)")
		}
		if !cur.NoVerifier && !*selfVerify && strings.TrimSpace(*verifierModel) == "" {
			return errors.New("cannot record PASS without --verifier-model (name the fresh independent verifier model)")
		}
	}

	// Collect git forensics BEFORE taking state.lock so subprocesses never hold the lock.
	prevHead := cur.StartHead
	if n := len(cur.History); n > 0 && cur.History[n-1].HeadSHA != "" {
		prevHead = cur.History[n-1].HeadSHA
	}
	treeSHA := gitCurrentTree(repoDir)
	changedFiles := gitAgentRoundFiles(repoDir, prevHead, head)
	// Check test skips across StartHead..HEAD (falling back to prevHead) so an
	// added skip stays flagged across subsequent failing rounds until removed.
	var addedSkips []string
	if v == "fail" && head != "" {
		skipBase := cmpStr(cur.StartHead, prevHead)
		if skipBase != head {
			if testDiff := gitAgentTestDiff(repoDir, skipBase, head); testDiff != "" {
				addedSkips = detectAddedTestSkips(testDiff)
			}
		}
	}

	var updated *sessionLoop
	err := c.updateState(func(s *State) {
		k, l := findLoopKeyForCLI(s, sid, wd, true)
		if l == nil {
			return
		}
		now := time.Now()
		model := strings.TrimSpace(*verifierModel)
		if model == "" && *selfVerify {
			model = "self-verified"
		}
		l.History = append(l.History, loopRoundRecord{
			Round:         l.Round,
			HeadSHA:       head,
			PrevHeadSHA:   prevHead,
			TreeSHA:       treeSHA,
			ChangedFiles:  changedFiles,
			AddedSkips:    addedSkips,
			Verdict:       v,
			VerifierModel: model,
			VerifierRef:   strings.TrimSpace(*verifierRef),
			Summary:       strings.TrimSpace(*summary),
			Evidence:      strings.TrimSpace(*evidence),
			Gaps:          strings.TrimSpace(*gaps),
			DriftFlagged:  *drift && v == "fail",
			At:            now,
		})
		l.LastVerifySHA = head
		l.LastVerifyVerdict = v
		l.LastVerifyModel = model
		l.LastVerifyRef = strings.TrimSpace(*verifierRef)
		l.LastVerifySummary = strings.TrimSpace(*summary)
		l.StageNudgeKey = ""
		l.StageNudges = 0
		clearLoopGateProgress(l, "verify", !dirty)
		l.UpdatedAt = now
		if v == "fail" {
			if head != "" && head == l.LastFailHead {
				l.NoProgressStreak++
			} else {
				l.NoProgressStreak = 1
			}
			l.LastFailHead = head
			l.Round++
			l.Phase = "work"
		} else {
			l.NoProgressStreak = 0
			l.CheckFailStreak = 0
			l.CheckSameErrStreak = 0
			l.LastCheckErrDigest = ""
			l.LastCheckFailHead = ""
			l.CheckHistory = nil
			l.InterventionLevel = loopInterventionNone
			l.InterventionSource = ""
			l.CleanFailStreak = 0
			l.LastIntervenedRound = 0
			l.LastIntervenedHead = ""
			l.LastIntervenedCheckFails = 0
			l.IgnoredStage = ""
			l.IgnoredStageHead = ""
			l.IgnoredStageStreak = 0
			l.LastIntervenedIgnored = 0
			if l.RequireShip && (head == "" || l.ShippedHead != head) {
				l.Phase = "ship"
			} else if l.DeployURL != "" && head != "" && l.VerifiedDeploySHA != head {
				l.Phase = "deploy"
			} else {
				l.Phase = "done"
			}
		}
		s.Loops[k] = l
		cp := *l
		updated = &cp
	})
	if err != nil {
		return err
	}

	// On FAIL, run deterministic loop health analysis outside the lock and surface
	// immediate Level 1 (ground) or Level 2 (architectural reassessment/handoff)
	// guidance so the agent sees it before making another patch. Advisory-only
	// signals (e.g. file_churn/hunk_churn alone while closing different gaps) print
	// hotspot guidance without advancing InterventionLevel. Sustained clean rounds
	// decay active interventions cleanly back to Level 0.
	var health loopHealthReport
	var escalatedNotice string
	if v == "fail" && updated != nil {
		health = analyzeLoopHealth(updated, repoDir, head)
		vHealth := health.filterSource("verify")
		if vHealth.hasVerifyBlocking() {
			_ = c.updateState(func(s *State) {
				k, l := findLoopKeyForCLI(s, sid, wd, true)
				if l == nil {
					return
				}
				now := time.Now()
				l.CleanFailStreak = 0
				switch {
				case l.InterventionLevel == loopInterventionNone:
					l.InterventionLevel = loopInterventionGround
					l.InterventionSource = "verify"
					l.LastIntervenedRound = l.Round
					l.LastIntervenedHead = head
					appendLoopIntervention(l, loopIntervention{
						Level:   loopInterventionGround,
						Action:  "ground",
						Round:   l.Round,
						HeadSHA: head,
						Signals: vHealth.signalKinds(),
						Summary: strings.Join(vHealth.summaryLines(3), "; "),
						At:      now,
					})
					escalatedNotice = formatInterventionPrefix(loopInterventionGround, l, vHealth)
				case l.InterventionLevel == loopInterventionGround && l.Round > l.LastIntervenedRound:
					l.InterventionLevel = loopInterventionReassess
					l.InterventionSource = "verify"
					l.LastIntervenedRound = l.Round
					l.LastIntervenedHead = head
					appendLoopIntervention(l, loopIntervention{
						Level:   loopInterventionReassess,
						Action:  "reassess_handoff",
						Round:   l.Round,
						HeadSHA: head,
						Signals: vHealth.signalKinds(),
						Summary: strings.Join(vHealth.summaryLines(3), "; "),
						At:      now,
					})
					escalatedNotice = formatInterventionPrefix(loopInterventionReassess, l, vHealth)
				case l.InterventionLevel >= loopInterventionReassess && l.Round > l.LastIntervenedRound:
					escalatedNotice = fmt.Sprintf("Loop health critical (%s — pre-Stop warning): churn/non-progress persisted after grounding and architectural reassessment (signals: %s). Unless you fix the root cause and verify cleanly, the next Stop will fail closed and escalate.\n",
						formatLoopRound(l), strings.Join(vHealth.signalKinds(), ", "))
				}
				s.Loops[k] = l
				cp := *l
				updated = &cp
			})
		} else {
			if vHealth.Tripped {
				escalatedNotice = fmt.Sprintf("Advisory hotspot note (%s): %s.\n",
					strings.Join(vHealth.signalKinds(), ", "), strings.Join(vHealth.summaryLines(2), "; "))
			}
			_ = c.updateState(func(s *State) {
				k, l := findLoopKeyForCLI(s, sid, wd, true)
				if l == nil {
					return
				}
				canDecayVerify := (l.InterventionSource == "" || l.InterventionSource == "verify" || l.InterventionSource == "reassess") &&
					!health.hasCheckBlocking() && !health.hasGateBlocking()
				if canDecayVerify {
					l.CleanFailStreak++
					if l.CleanFailStreak >= loopCleanRoundsToDecay && l.InterventionLevel > loopInterventionNone && l.Round > l.LastIntervenedRound {
						l.InterventionLevel = loopInterventionNone
						l.InterventionSource = ""
						l.CleanFailStreak = 0
						l.LastIntervenedRound = 0
						l.LastIntervenedHead = ""
					}
				}
				s.Loops[k] = l
				cp := *l
				updated = &cp
			})
		}
	}

	if c.asJSON {
		b, _ := json.Marshal(updated)
		return c.emit(b, nil)
	}
	if v == "pass" {
		c.printf("Recorded PASS on HEAD %s (verifier: %s).\n", short7(head), cmpStr(updated.LastVerifyModel, "self"))
		if updated.Phase == "ship" {
			c.println("Next: ship cleanly via `wp ship`.")
		}
		return nil
	}
	c.printf("Recorded FAIL on HEAD %s — advancing to %s.\n", short7(head), formatLoopRound(updated))
	if escalatedNotice != "" {
		c.println("")
		c.println(strings.TrimRight(escalatedNotice, "\n"))
	} else if health.Tripped {
		c.printf("Loop health signals: %s\n", strings.Join(health.signalKinds(), ", "))
	}
	return nil
}

func cmdLoopReassess(c *cli, args []string) error {
	fs := c.flags()
	summary := fs.String("summary", "", "what failed architecturally and how the new approach or handoff addresses it `TEXT`")
	handoffModel := fs.String("handoff-model", "", "optional fresh model or agent you consulted or handed off to (recorded for cross-family tracking) `MODEL`")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	sum := strings.TrimSpace(*summary)
	if len(sum) < 10 {
		return c.usage("--summary is required (at least 10 chars describing the architectural reassessment or handoff)")
	}
	hm := strings.TrimSpace(*handoffModel)
	if hm != "" {
		sum = fmt.Sprintf("%s (handoff/consult: %s)", sum, hm)
	}
	wd, _ := os.Getwd()
	sid := c.loopSessionID(wd)
	_, cur := findLoopKeyForCLI(&c.state, sid, wd, true)
	if cur == nil {
		return errors.New("no active verification loop; start one with `wp loop start` or `/ralph`")
	}
	runDir := cmpStr(cur.Top, cmpStr(cur.Cwd, wd))
	head := gitCurrentHead(cmpStr(checkoutOf(runDir), runDir))
	var updated *sessionLoop
	err := c.updateState(func(s *State) {
		k, l := findLoopKeyForCLI(s, sid, wd, true)
		if l == nil {
			return
		}
		now := time.Now()
		if l.InterventionLevel < loopInterventionReassess {
			l.InterventionLevel = loopInterventionReassess
			if l.InterventionSource == "" {
				l.InterventionSource = "reassess"
			}
			l.CleanFailStreak = 0
			l.LastIntervenedRound = l.Round
			l.LastIntervenedHead = head
			l.LastIntervenedCheckFails = l.CheckFailStreak
			l.LastIntervenedIgnored = l.IgnoredStageStreak
			l.LastIntervenedUnverified = l.UnverifiedStopStreak
		}
		appendLoopIntervention(l, loopIntervention{
			Level:        max(l.InterventionLevel, loopInterventionReassess),
			Action:       "pivot",
			Round:        l.Round,
			HeadSHA:      head,
			HandoffModel: hm,
			Summary:      sum,
			At:           now,
		})
		l.UpdatedAt = now
		s.Loops[k] = l
		cp := *l
		updated = &cp
	})
	if err != nil {
		return err
	}
	if c.asJSON {
		b, _ := json.Marshal(updated)
		return c.emit(b, nil)
	}
	c.printf("Recorded architectural reassessment/handoff checkpoint on %s (HEAD %s).\n", formatLoopRound(updated), short7(head))
	return nil
}

func cmdLoopStop(c *cli, args []string) error {
	fs := c.flags()
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	wd, _ := os.Getwd()
	sid := c.loopSessionID(wd)
	if inAgentShell(c) {
		if _, active := findLoopKeyForCLI(&c.state, sid, wd, true); active != nil && active.HumanArmed {
			return errors.New("cannot stop a user-armed loop from an agent shell; ask the user to type `/ralph stop` or run `wp loop stop` directly")
		}
	}
	stopped := c.stopLoop(sid, wd, false)
	if stopped == nil {
		c.println("No active verification loop in this session/checkout.")
		return nil
	}
	c.printf("Stopped %s loop %s (%s).\n", stopped.Mode, stopped.ID, formatLoopRound(stopped))
	return nil
}
