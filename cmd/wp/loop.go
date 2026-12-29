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
	"sort"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/harness"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	defaultLoopMaxRounds       = 6
	maxLoopMaxRounds           = 25
	loopDoneRetention          = 7 * 24 * time.Hour
	loopAbandonedRetention     = 30 * 24 * time.Hour
	loopMaxStageNudges         = 3
	loopCheckOutputMaxBytes    = 4096
	loopDeployProbeTimeout     = 2500 * time.Millisecond
	loopFileChurnWarnThreshold = 2
	loopMaxChurnFilesReported  = 5
	defaultAutoLoopGoal        = "Complete the user's request thoroughly and verify all literal requirements against real code and tests."
)

var loopTaskKeyRE = lazyre.New(`^[A-Za-z][A-Za-z0-9]*-[0-9]+$`)

// loopRoundRecord captures one completed verification round in a session loop.
type loopRoundRecord struct {
	Round         int       `json:"round"`
	HeadSHA       string    `json:"head_sha,omitempty"`
	Verdict       string    `json:"verdict"` // "pass" | "fail"
	VerifierModel string    `json:"verifier_model,omitempty"`
	VerifierRef   string    `json:"verifier_ref,omitempty"`
	Summary       string    `json:"summary"`
	Evidence      string    `json:"evidence,omitempty"`
	Gaps          string    `json:"gaps,omitempty"`
	At            time.Time `json:"at"`
}

// sessionLoop tracks a progressive-disclosure self-driving verification loop
// (/ralph, /do, wp loop start, or auto-armed hardened session) for one
// session/checkout (WP-2537).
type sessionLoop struct {
	ID                     string            `json:"id"`
	SessionID              string            `json:"session_id,omitempty"`
	HumanArmed             bool              `json:"human_armed,omitempty"`
	AutoArmed              bool              `json:"auto_armed,omitempty"`
	AutoOnMutation         bool              `json:"auto_on_mutation,omitempty"`
	Mode                   string            `json:"mode"` // "ralph" | "do" | "auto"
	TaskKey                string            `json:"task_key,omitempty"`
	TaskFetched            bool              `json:"task_fetched,omitempty"`
	TaskExtra              string            `json:"task_extra,omitempty"`
	OriginalGoal           string            `json:"original_goal"`
	Cwd                    string            `json:"cwd"`
	Top                    string            `json:"top,omitempty"`
	Status                 string            `json:"status"` // "active" | "passed" | "stopped" | "exhausted"
	Phase                  string            `json:"phase"`  // "work" | "verify" | "ship" | "deploy" | "exhausted_notice" | "done"
	Round                  int               `json:"round"`
	MaxRounds              int               `json:"max_rounds"`
	TotalNudges            int               `json:"total_nudges,omitempty"`
	StageNudgeKey          string            `json:"stage_nudge_key,omitempty"`
	StageNudges            int               `json:"stage_nudges,omitempty"`
	NoProgressStreak       int               `json:"no_progress_streak,omitempty"`
	StartHead              string            `json:"start_head,omitempty"`
	StartHeads             map[string]string `json:"start_heads,omitempty"`
	StartDirtyHash         string            `json:"start_dirty_hash,omitempty"`
	StartDirtyHashes       map[string]string `json:"start_dirty_hashes,omitempty"`
	LastFailHead           string            `json:"last_fail_head,omitempty"`
	LastRoundHead          string            `json:"last_round_head,omitempty"`
	FileFailCounts         map[string]int    `json:"file_fail_counts,omitempty"`
	RequireGrounding       bool              `json:"require_grounding,omitempty"`
	GroundedAt             time.Time         `json:"grounded_at,omitzero"`
	GroundingSummary       string            `json:"grounding_summary,omitempty"`
	GroundingContracts     string            `json:"grounding_contracts,omitempty"`
	GroundingFile          string            `json:"grounding_file,omitempty"`
	GroundingVerifiedCount int               `json:"grounding_verified_count,omitempty"`
	RequireDiffHygiene     bool              `json:"require_diff_hygiene,omitempty"`
	LastHygieneSHA         string            `json:"last_hygiene_sha,omitempty"`
	DiffHygieneBlocks      int               `json:"diff_hygiene_blocks,omitempty"`
	RequireCrossFamily     bool              `json:"require_cross_family,omitempty"`
	RequireFrontierSignoff bool              `json:"require_frontier_signoff,omitempty"`
	AuthorModel            string            `json:"author_model,omitempty"`
	CheckCmd               string            `json:"check_cmd,omitempty"`
	CheckFileRel           string            `json:"check_file_rel,omitempty"`
	CheckFileSHA256        string            `json:"check_file_sha256,omitempty"`
	LastCheckSHA           string            `json:"last_check_sha,omitempty"`
	LastCheckPassed        bool              `json:"last_check_passed,omitempty"`
	LastCheckOutput        string            `json:"last_check_output,omitempty"`
	LastCheckAt            time.Time         `json:"last_check_at,omitzero"`
	NoVerifier             bool              `json:"no_verifier,omitempty"`
	LastVerifySHA          string            `json:"last_verify_sha,omitempty"`
	LastVerifyVerdict      string            `json:"last_verify_verdict,omitempty"`
	LastVerifyModel        string            `json:"last_verify_model,omitempty"`
	LastVerifyRef          string            `json:"last_verify_ref,omitempty"`
	LastVerifyProof        string            `json:"last_verify_proof,omitempty"`
	LastVerifySummary      string            `json:"last_verify_summary,omitempty"`
	LastFrontierSHA        string            `json:"last_frontier_sha,omitempty"`
	LastFrontierPassed     bool              `json:"last_frontier_passed,omitempty"`
	LastFrontierModel      string            `json:"last_frontier_model,omitempty"`
	LastFrontierRef        string            `json:"last_frontier_ref,omitempty"`
	LastFrontierProof      string            `json:"last_frontier_proof,omitempty"`
	RequireShip            bool              `json:"require_ship,omitempty"`
	ShippedHead            string            `json:"shipped_head,omitempty"`
	DeployURL              string            `json:"deploy_url,omitempty"`
	VerifiedDeploySHA      string            `json:"verified_deploy_sha,omitempty"`
	DeployWarnedSHA        string            `json:"deploy_warned_sha,omitempty"`
	LedgerRecorded         bool              `json:"ledger_recorded,omitempty"`
	History                []loopRoundRecord `json:"history,omitempty"`
	StartedAt              time.Time         `json:"started_at"`
	UpdatedAt              time.Time         `json:"updated_at"`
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
		`wp loop start --task WP-123 --hardened --author-model opencode-go/muse-ember-1.1`,
		`wp loop ground --summary "Verified upstream config & callers" --contracts "config.yaml:200 auto_prune=false"`,
		`wp loop status`,
		`wp loop check`,
		`wp loop verify-prompt`,
		`wp loop record --verdict pass --verifier-model opencode-go/deepseek-v4.1-flash,opencode-go/muse-ember-1.1 --summary "Verified end-to-end" --evidence "Ran .waypoint/verify: 4/4 passed"`,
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
			name: "ground-prompt", args: "",
			summary:  "print the Stage-0 read-only grounding scout prompt for the active loop",
			examples: []string{`wp loop ground-prompt`},
			run:      cmdLoopGroundPrompt,
		},
		{
			name: "ground", args: "--summary TEXT [--contracts TEXT] [--file PATH]",
			summary: "record Stage-0 verified requirements & upstream contracts before verification",
			examples: []string{
				`wp loop ground --summary "Verified Hermes v0.22.2 retention & logrotate paths" --contracts "agent/hermes/config.yaml:200 retention_days; hermes_cli/sessions.py:114"`,
			},
			run: cmdLoopGround,
		},
		{
			name: "check", args: "[--cmd CMD]",
			summary:  "run the loop's deterministic check / .waypoint/verify probe and pin it to HEAD",
			examples: []string{`wp loop check`, `wp loop check --cmd "go test ./..."`},
			run:      cmdLoopCheck,
		},
		{
			name: "verify-prompt", aliases: []string{"prompt"}, args: "[--focus all|exploit|spec]",
			summary:  "print the blind original-goal evaluation prompt for a fresh independent verifier",
			examples: []string{`wp loop verify-prompt`, `wp loop verify-prompt --focus exploit`, `wp loop verify-prompt --focus spec`},
			run:      cmdLoopVerifyPrompt,
		},
		{
			name: "record", args: "--verdict pass|fail --summary TEXT --evidence TEXT [--verifier-model M] [--verifier-ref REF] [--gaps TEXT]",
			summary: "record an independent verifier verdict pinned to current HEAD",
			examples: []string{
				`wp loop record --verdict pass --verifier-model claude-sonnet-5-5 --summary "Verified end-to-end" --evidence "Ran .waypoint/verify: 4/4 passed"`,
			},
			run: cmdLoopRecord,
		},
		{
			name: "metrics", args: "[--model FAMILY] [--days N] [--json]",
			summary:  "summarize historical loop convergence, hygiene catches, and cross-family verification metrics",
			examples: []string{`wp loop metrics`, `wp loop metrics --model muse-ember --days 30`},
			run:      cmdLoopMetrics,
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

// loopStartOpts holds parsed options for /ralph, /do, wp loop start, or
// model-gated automatic hardened loop activation.
type loopStartOpts struct {
	Mode                   string
	TaskKey                string
	TaskFetched            bool
	TaskExtra              string
	Goal                   string
	MaxRounds              int
	CheckCmd               string
	RequireShip            bool
	DeployURL              string
	NoVerifier             bool
	RequireGrounding       bool
	RequireDiffHygiene     bool
	RequireCrossFamily     bool
	RequireFrontierSignoff bool
	AuthorModel            string
	HumanArmed             bool
	AutoArmed              bool
	AutoOnMutation         bool
}

const museEmberCodingGuidance = `[Waypoint Hardened Coding Mode]
These coding-mode rules supersede any review-only "diff only / do not run tests" instructions for this main coding session.
1. Ground first: inspect authoritative local/sibling repos under /projects (check ` + "`HEAD..origin/main`" + ` and read ` + "`origin/main`" + ` when behind) and verify upstream APIs/configs in real source (` + "`path:line`" + ` — never guess or trigger interactive web search). Record citations with ` + "`wp loop ground --summary \"...\" --contracts \"path:line ...\"`" + `.
2. Solve literally & canonically: satisfy every task clause (use ` + "`wp ask`" + ` before descoping), trace real caller entrypoints, and prove behavior with real-producer TDD tests (not toy mocks).
3. Exit gates are enforced automatically on Stop: grounding citations, clean commit, deterministic diff hygiene/checks, and fresh cross-family verification on final HEAD.`

// modelNeedsHardenedHarness reports whether model should automatically receive
// Waypoint's hardened coding harness (coding-mode guidance + mutation-gated
// Stage-0 grounding and fresh cross-family verification). By default this
// targets ONLY the muse-ember family so frontier models (Gemini Neon, Claude
// Opus/Sonnet, GPT, DeepSeek, etc.) are completely unaffected.
// Override via WP_HARDENED_MODELS (comma-separated family/substring tokens, or
// "off"/"none"/"0"/"false" to disable).
func modelNeedsHardenedHarness(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return false
	}
	if env, set := os.LookupEnv("WP_HARDENED_MODELS"); set {
		trimmed := strings.ToLower(strings.TrimSpace(env))
		switch trimmed {
		case "", "off", "none", "0", "false":
			return false
		}
		mf := modelFamily(m)
		for _, rawTok := range strings.Split(trimmed, ",") {
			tok := strings.TrimSpace(rawTok)
			if tok == "" {
				continue
			}
			if mf == tok || strings.Contains(m, tok) {
				return true
			}
		}
		return false
	}
	return modelFamily(m) == "muse-ember"
}

// workspaceGitCheckouts returns the git repo top-level for dir, OR — when dir
// is a multi-repo workspace parent (e.g. a worktree containing sibling repos
// like anansi/, anansi-brain/, tools/) — all immediate child git repositories.
func workspaceGitCheckouts(dir string) []string {
	if dir == "" {
		return nil
	}
	if top := checkoutOf(dir); top != "" {
		return []string{filepath.Clean(top)}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var repos []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor" {
			continue
		}
		child := filepath.Join(dir, name)
		if _, err := os.Stat(filepath.Join(child, ".git")); err != nil {
			continue
		}
		if top := checkoutOf(child); top != "" {
			repos = append(repos, filepath.Clean(top))
		}
	}
	sort.Strings(repos)
	return repos
}

func workspaceHeadMap(repos []string) map[string]string {
	if len(repos) == 0 {
		return nil
	}
	out := make(map[string]string, len(repos))
	for _, r := range repos {
		if h := gitCurrentHead(r); h != "" {
			out[r] = h
		}
	}
	return out
}

func workspaceDirtyHashMap(repos []string) map[string]string {
	if len(repos) == 0 {
		return nil
	}
	out := make(map[string]string, len(repos))
	for _, r := range repos {
		if dh := gitDirtyHash(r); dh != "" {
			out[r] = dh
		}
	}
	return out
}

type mutatedWorkspaceRepo struct {
	Repo      string
	Head      string
	StartHead string
	Dirty     bool
	NewDirty  bool
}

// findAllMutatedWorkspaceRepos returns EVERY git repo under dir (or dir itself)
// whose HEAD changed or whose dirty status differs from its arm-time baseline
// (so pre-existing uncommitted/untracked files never trap read-only turns and
// multi-repo edits gate every changed repo, not just the first alphabetically;
// Audits 7144.1 & 7144.6).
func findAllMutatedWorkspaceRepos(dir string, startHeads, startDirtyHashes map[string]string) []mutatedWorkspaceRepo {
	repos := workspaceGitCheckouts(dir)
	var out []mutatedWorkspaceRepo
	for _, r := range repos {
		dh := gitDirtyHash(r)
		d := dh != ""
		baseDH := ""
		if startDirtyHashes != nil {
			baseDH = startDirtyHashes[r]
		}
		newDirty := d && dh != baseDH
		h := gitCurrentHead(r)
		sh := ""
		if startHeads != nil {
			sh = startHeads[r]
		}
		headMoved := h != "" && sh != "" && h != sh
		if newDirty || headMoved {
			out = append(out, mutatedWorkspaceRepo{
				Repo:      r,
				Head:      h,
				StartHead: sh,
				Dirty:     d,
				NewDirty:  newDirty,
			})
		}
	}
	return out
}

// findMutatedWorkspaceRepo locates the first git repo under dir (or dir itself)
// that has new uncommitted changes or whose HEAD differs from startHeads.
func findMutatedWorkspaceRepo(dir string, startHeads, startDirtyHashes map[string]string) (repo, head string, dirty bool) {
	if ms := findAllMutatedWorkspaceRepos(dir, startHeads, startDirtyHashes); len(ms) > 0 {
		return ms[0].Repo, ms[0].Head, ms[0].NewDirty
	}
	return "", "", false
}
func hardenedCompactionContext(l *sessionLoop, cwd string) string {
	var b strings.Builder
	b.WriteString("[Waypoint Compaction Re-Grounding]\n")
	b.WriteString("Context compacted: re-read any modified files from disk before editing or concluding; never rely on compacted memory.\n")
	if l != nil {
		if l.TaskKey != "" {
			fmt.Fprintf(&b, "- Active task: `%s`\n", l.TaskKey)
		}
		goal := strings.Join(strings.Fields(l.OriginalGoal), " ")
		if runes := []rune(goal); len(runes) > 320 {
			goal = string(runes[:320]) + "…"
		}
		if goal != "" {
			fmt.Fprintf(&b, "- Literal goal: %s\n", goal)
		}
		if l.RequireGrounding {
			if l.GroundedAt.IsZero() {
				b.WriteString("- Grounding: pending (`wp loop ground`)\n")
			} else {
				fmt.Fprintf(&b, "- Grounding: recorded (%s)\n", l.GroundingSummary)
			}
		}
		runDir, _, _ := resolveLoopRepo(l, cwd)
		if head := gitCurrentHead(runDir); head != "" {
			fmt.Fprintf(&b, "- Current HEAD: `%s` (round %d/%d)\n", short7(head), l.Round, l.MaxRounds)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// isReadOnlyReviewPrompt detects read-only verification/review/grounding
// subagent prompts anchored at the prompt opening (so ordinary coding prompts
// like "make the endpoint strictly read-only" are never excluded).
func isReadOnlyReviewPrompt(prompt string) bool {
	low := strings.ToLower(strings.TrimSpace(prompt))
	return strings.HasPrefix(low, "# independent verification assignment") ||
		strings.HasPrefix(low, "# stage 0: read-only grounding scout") ||
		strings.HasPrefix(low, "act as the review sub-agent") ||
		strings.HasPrefix(low, "you are a fresh-context, strictly read-only") ||
		strings.HasPrefix(low, "you are an independent evaluator") ||
		strings.HasPrefix(low, "you are a strictly **read-only**") ||
		strings.HasPrefix(low, "you are a strictly read-only")
}

// isSubpath reports whether child is strictly inside parent (resolving symlinks
// when possible so /var vs /private/var or worktree symlinks compare cleanly).
func isSubpath(parent, child string) bool {
	if parent == "" || child == "" {
		return false
	}
	p := filepath.Clean(parent)
	c := filepath.Clean(child)
	if rp, err := filepath.EvalSymlinks(p); err == nil {
		p = rp
	}
	if rc, err := filepath.EvalSymlinks(c); err == nil {
		c = rc
	}
	rel, err := filepath.Rel(p, c)
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// resolveLoopRepo returns the effective git repo directory, checkout root, and
// baseline HEAD for l when invoked from wd — including multi-repo workspaces
// where l.Top has not yet been bound by Stop.
func resolveLoopRepo(l *sessionLoop, wd string) (runDir, top, startHead string) {
	if l == nil {
		return wd, checkoutOf(wd), ""
	}
	if l.Top != "" {
		return l.Top, cmpStr(checkoutOf(l.Top), l.Top), l.StartHead
	}
	if wd != "" {
		if wdTop := checkoutOf(wd); wdTop != "" && (l.Cwd == "" || samePath(l.Cwd, wdTop) || isSubpath(l.Cwd, wdTop)) {
			cleanTop := filepath.Clean(wdTop)
			return cleanTop, cleanTop, cmpStr(l.StartHead, l.StartHeads[cleanTop])
		}
	}
	baseDir := cmpStr(l.Cwd, wd)
	if t := checkoutOf(baseDir); t != "" {
		cleanTop := filepath.Clean(t)
		return cleanTop, cleanTop, cmpStr(l.StartHead, l.StartHeads[cleanTop])
	}
	if mr, _, _ := findMutatedWorkspaceRepo(baseDir, l.StartHeads, l.StartDirtyHashes); mr != "" {
		cleanTop := filepath.Clean(mr)
		return cleanTop, cleanTop, cmpStr(l.StartHead, l.StartHeads[cleanTop])
	}
	if repos := workspaceGitCheckouts(baseDir); len(repos) == 1 {
		cleanTop := filepath.Clean(repos[0])
		return cleanTop, cleanTop, cmpStr(l.StartHead, l.StartHeads[cleanTop])
	}
	return baseDir, "", l.StartHead
}

// bindLoopRepo pins l.Top (and StartHead) to top and lazily auto-discovers
// the repo's .waypoint/verify reality probe when l.CheckCmd is empty (Audit 7111.4).
func bindLoopRepo(l *sessionLoop, top, startHead string) {
	if l == nil || top == "" || l.Top != "" {
		return
	}
	cleanTop := filepath.Clean(top)
	l.Top = cleanTop
	if l.StartHead == "" {
		if sh := l.StartHeads[cleanTop]; sh != "" {
			l.StartHead = sh
		} else if startHead != "" {
			l.StartHead = startHead
		} else {
			l.StartHead = gitCurrentHead(cleanTop)
		}
	}
	if l.CheckCmd == "" {
		if cmd, rel, digest := discoverVerifyProbe(cleanTop); cmd != "" {
			l.CheckCmd = cmd
			l.CheckFileRel = rel
			l.CheckFileSHA256 = digest
		}
	}
}

// hasOtherActiveLoopInWorkspace reports whether another session is currently
// active in the same checkout or workspace directory (updated within the last
// 20 minutes), across any active phase (work, verify, frontier_verify, ship),
// so a read-only Stage-0 scout or child verifier spawned inside the author's
// worktree (or a child repo under a multi-repo parent) cannot recursively
// auto-arm a nested loop while abandoned/crashed sessions (>20m) never lock
// out future sessions (Audit 7111.5).
func hasOtherActiveLoopInWorkspace(s *State, sessionID, dir string) bool {
	if s == nil || len(s.Loops) == 0 || dir == "" {
		return false
	}
	const activeParentVerifyWindow = 20 * time.Minute
	now := time.Now()
	top := checkoutOf(dir)
	for _, l := range s.Loops {
		if l == nil || l.Status != "active" {
			continue
		}
		if sessionID != "" && l.SessionID == sessionID {
			continue
		}
		if !l.UpdatedAt.IsZero() && now.Sub(l.UpdatedAt) > activeParentVerifyWindow {
			continue
		}
		if samePath(l.Cwd, dir) ||
			(top != "" && l.Top != "" && samePath(l.Top, top)) ||
			(l.Top != "" && samePath(l.Top, dir)) ||
			(top != "" && samePath(l.Cwd, top)) ||
			(l.Cwd != "" && isSubpath(l.Cwd, dir)) ||
			(l.Top != "" && isSubpath(l.Top, dir)) ||
			(l.Cwd != "" && isSubpath(dir, l.Cwd)) {
			return true
		}
	}
	return false
}

func (c *cli) unmarkHardenedGuidanceSent(sessionID string) {
	if sessionID == "" {
		return
	}
	_ = c.updateState(func(s *State) {
		if cur := s.Sessions[sessionID]; cur != nil {
			cur.HardenedGuidanceSent = false
		}
	})
}

// maybeArmHardenedSession automatically injects concise coding-mode guidance
// (once per session, plus compaction re-grounding) and arms a lazy
// mutation-gated hardened loop for primary non-runner sessions on models where
// modelNeedsHardenedHarness(hookModel) is true (default: muse-ember only).
// Frontier coding sessions receive no guidance and no auto-armed loop; read-only
// review/verifier prompts record lightweight verifier provenance so cross-family
// verification can prove delegated runs mechanically (Audit 7144.2, 7144.24).
func (c *cli) maybeArmHardenedSession(in hookEventInput, hookModel string, isPrompt bool) string {
	if in.SessionID == "" || in.AgentID != "" || isRunnerSession() {
		return ""
	}
	p := strings.TrimSpace(in.Prompt)
	// Snapshot current session/loop flags under stateMu (Audit 7144.15).
	c.stateMu.Lock()
	var existingReadOnly, existingGuidanceSent bool
	if curSess := c.state.Sessions[in.SessionID]; curSess != nil {
		existingReadOnly = curSess.ReadOnlyReviewSession
		existingGuidanceSent = curSess.HardenedGuidanceSent
	}
	_, activeLoopSnap := findLoopKey(&c.state, in.SessionID, in.Cwd, true)
	prevLoopSnap := c.state.Loops[in.SessionID]
	c.stateMu.Unlock()

	// Record read-only review/grounding scout sessions ONLY at the start of a
	// fresh session (no active loop and no prior coding-mode guidance; Audit
	// 7144.12) so a mid-session coding prompt cannot disable the loop via a
	// prefix phrase, while genuine verifier sessions record provenance for
	// verifyCrossFamilyRef (Audit 7144.2).
	if isReadOnlyReviewPrompt(p) && activeLoopSnap == nil && !existingGuidanceSent {
		_ = c.updateState(func(s *State) {
			if s.Sessions == nil {
				s.Sessions = map[string]*sessionState{}
			}
			cur := s.Sessions[in.SessionID]
			if cur == nil {
				cur = &sessionState{}
				s.Sessions[in.SessionID] = cur
			}
			cur.ReadOnlyReviewSession = true
			if m := strings.TrimSpace(hookModel); m != "" {
				cur.ReviewModel = m
			}
			if in.Cwd != "" {
				cur.ReviewCwd = in.Cwd
			}
			cur.ReviewUpdatedAt = time.Now()
		})
		return ""
	}
	if in.HookEventName == harness.EventSessionStart && in.Source == "clear" {
		_ = c.updateState(func(s *State) {
			if cur := s.Sessions[in.SessionID]; cur != nil {
				cur.ReadOnlyReviewSession = false
				cur.HardenedGuidanceSent = false
			}
		})
	} else if existingReadOnly {
		// Keep review metadata fresh (e.g. when model-sync reports the model on
		// a read-only verifier session), but never inject coding-mode guidance
		// or arm a coding loop (Audit 7132.4).
		if strings.TrimSpace(hookModel) != "" || in.Cwd != "" {
			_ = c.updateState(func(s *State) {
				if cur := s.Sessions[in.SessionID]; cur != nil && cur.ReadOnlyReviewSession {
					if m := strings.TrimSpace(hookModel); m != "" {
						cur.ReviewModel = m
					}
					if in.Cwd != "" && cur.ReviewCwd == "" {
						cur.ReviewCwd = in.Cwd
					}
					cur.ReviewUpdatedAt = time.Now()
				}
			})
		}
		return ""
	}
	if !modelNeedsHardenedHarness(hookModel) {
		return ""
	}
	if in.HookEventName == "PostCompact" || (in.HookEventName == "SessionStart" && in.Source == "compact") {
		if activeLoopSnap == nil && len(workspaceGitCheckouts(in.Cwd)) == 0 {
			return ""
		}
		return hardenedCompactionContext(activeLoopSnap, in.Cwd)
	}
	c.stateMu.Lock()
	otherActive := hasOtherActiveLoopInWorkspace(&c.state, in.SessionID, in.Cwd)
	c.stateMu.Unlock()
	if otherActive {
		return ""
	}
	activeLoop := activeLoopSnap
	shouldArm := false
	armGoal := p
	if isPrompt {
		if p != "" &&
			!strings.HasPrefix(p, "<task-notification>") &&
			!strings.HasPrefix(p, "Delegated task ") &&
			!isSessionCommand(p) &&
			!core.IsKeepWarmPing(p) &&
			p != "/compact" && p != "/exit" &&
			!strings.EqualFold(p, "/keep") {
			if _, _, ok := parseLoopSlashCommand(p); !ok {
				if _, _, _, isWp := parseWpCommand(p); !isWp {
					if activeLoop != nil || len(workspaceGitCheckouts(in.Cwd)) > 0 {
						shouldArm = true
					}
				}
			}
		}
	} else if in.HookEventName == harness.EventSessionStart {
		// Arm lazily even when SessionStart / model-sync arrives before (or
		// without) a prompt string (e.g. T3 HTTP message delivery) or after a
		// prior completed turn, and upgrade any active /ralph or /do loop that
		// started before the model was known.
		prev := prevLoopSnap
		blockedByPrior := activeLoop == nil && prev != nil && (prev.Status == "exhausted" || prev.Status == "stopped") && in.Source != "clear"
		if !blockedByPrior && (p == "" || (!strings.HasPrefix(p, "<task-notification>") &&
			!strings.HasPrefix(p, "Delegated task ") &&
			!isSessionCommand(p) &&
			!core.IsKeepWarmPing(p))) {
			if activeLoop != nil || len(workspaceGitCheckouts(in.Cwd)) > 0 {
				shouldArm = true
				armGoal = cmpStr(p, defaultAutoLoopGoal)
			}
		}
	}
	if shouldArm {
		c.stateMu.Lock()
		_, existing := findLoopKey(&c.state, in.SessionID, in.Cwd, true)
		prevQA := c.state.Loops[in.SessionID]
		c.stateMu.Unlock()
		if existing == nil {
			// If a prior auto-armed Q&A loop just released on this session and
			// the follow-up prompt is short (e.g. "yes" / "do option 2"), carry
			// the prior goal forward so verification retains original context.
			if isPrompt && len(armGoal) < 60 {
				if prevQA != nil && prevQA.AutoArmed && prevQA.Status == "passed" && len(prevQA.History) == 0 && prevQA.OriginalGoal != "" && prevQA.OriginalGoal != defaultAutoLoopGoal {
					armGoal = prevQA.OriginalGoal + "\n\nFollow-up: " + armGoal
				}
			}
			_, _ = c.armLoop(in.SessionID, in.Cwd, loopStartOpts{
				Mode:                   "auto",
				Goal:                   armGoal,
				MaxRounds:              defaultLoopMaxRounds,
				RequireGrounding:       true,
				RequireDiffHygiene:     true,
				RequireCrossFamily:     true,
				RequireFrontierSignoff: true,
				AuthorModel:            hookModel,
				AutoArmed:              true,
				AutoOnMutation:         true,
			})
		} else {
			needHarden := !existing.NoVerifier && (!existing.RequireGrounding || !existing.RequireDiffHygiene || !existing.RequireCrossFamily || !existing.RequireFrontierSignoff)
			needModel := existing.AuthorModel == "" && hookModel != ""
			needGoal := existing.AutoArmed && !existing.TaskFetched && isPrompt && p != "" &&
				(existing.OriginalGoal == defaultAutoLoopGoal || (len(p) >= 15 && !strings.Contains(existing.OriginalGoal, p) && len(existing.OriginalGoal)+len(p) < 2000))
			if needHarden || needModel || needGoal {
				_ = c.updateState(func(s *State) {
					if k, cur := findLoopKey(s, in.SessionID, in.Cwd, true); cur != nil {
						if !cur.NoVerifier {
							cur.RequireGrounding = true
							cur.RequireDiffHygiene = true
							cur.RequireCrossFamily = true
							cur.RequireFrontierSignoff = true
						}
						if cur.AuthorModel == "" && hookModel != "" {
							cur.AuthorModel = hookModel
						}
						if cur.AutoArmed && !cur.TaskFetched && isPrompt && p != "" {
							if cur.OriginalGoal == defaultAutoLoopGoal {
								cur.OriginalGoal = p
							} else if len(p) >= 15 && !strings.Contains(cur.OriginalGoal, p) && len(cur.OriginalGoal)+len(p) < 2000 {
								cur.OriginalGoal += "\n\nFollow-up user guidance:\n" + p
							}
						}
						cur.UpdatedAt = time.Now()
						s.Loops[k] = cur
					}
				})
			}
		}
	}
	// Do not pollute pure non-repo prompts/chats (e.g. standalone Q&A or
	// single-function tasks outside any git checkout) with repo-centric coding
	// mode guidance when no loop is active or armed.
	if !shouldArm && activeLoop == nil && len(workspaceGitCheckouts(in.Cwd)) == 0 {
		return ""
	}
	// Atomically check-and-set HardenedGuidanceSent under state.lock so
	// concurrent SessionStart / model-sync / UserPromptSubmit hooks never
	// double-inject the coding-mode guidance.
	sendNow := false
	_ = c.updateState(func(s *State) {
		if s.Sessions == nil {
			s.Sessions = map[string]*sessionState{}
		}
		cur := s.Sessions[in.SessionID]
		if cur == nil {
			cur = &sessionState{}
			s.Sessions[in.SessionID] = cur
		}
		if !cur.HardenedGuidanceSent {
			cur.HardenedGuidanceSent = true
			sendNow = true
		}
	})
	if !sendNow {
		return ""
	}
	return museEmberCodingGuidance
}

// bindClaimedTaskToLoop upgrades an active auto-armed loop's goal (and binds
// its target git repo in a multi-repo workspace) to the verbatim Waypoint issue
// spec when the agent claims a task with `wp next`.
func (c *cli) bindClaimedTaskToLoop(taskKey string) {
	taskKey = strings.ToUpper(strings.TrimSpace(taskKey))
	if taskKey == "" {
		return
	}
	wd, _ := os.Getwd()
	sid := c.loopSessionID(wd)
	_, cur := findLoopKeyForCLI(&c.state, sid, wd, true)
	if cur == nil || !cur.AutoArmed {
		return
	}
	top := checkoutOf(wd)
	needGoal := cur.TaskKey == "" || (strings.EqualFold(cur.TaskKey, taskKey) && !cur.TaskFetched)
	needTop := top != "" && cur.Top == ""
	if !needGoal && !needTop {
		return
	}
	var goal string
	var fetched bool
	if needGoal {
		goal, fetched = c.fetchTaskGoal(taskKey, "", 2*time.Second)
	}
	_ = c.updateState(func(s *State) {
		k, l := findLoopKeyForCLI(s, sid, wd, true)
		if l == nil || !l.AutoArmed {
			return
		}
		if top != "" && l.Top == "" {
			bindLoopRepo(l, top, "")
		}
		if needGoal {
			l.TaskKey = taskKey
			if fetched && goal != "" {
				l.OriginalGoal = goal
				l.TaskFetched = true
			}
		}
		l.UpdatedAt = time.Now()
		s.Loops[k] = l
	})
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

func gitDirtyHash(dir string) string {
	if dir == "" {
		return ""
	}
	out, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output() // #nosec G204 -- fixed git subcommand
	if err != nil {
		return ""
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256(out)
	return hex.EncodeToString(sum[:])
}

func gitDirty(dir string) bool {
	return gitDirtyHash(dir) != ""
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

func gitChangedFiles(dir, baseSHA, headSHA string) []string {
	if dir == "" || headSHA == "" {
		return nil
	}
	var args []string
	if baseSHA != "" && baseSHA != headSHA {
		args = []string{"-C", dir, "diff", "--name-only", baseSHA + ".." + headSHA}
	} else {
		args = []string{"-C", dir, "diff-tree", "--no-commit-id", "--name-only", "-r", headSHA}
	}
	out, err := exec.Command("git", args...).Output() // #nosec G204 -- fixed git subcommand
	if err != nil {
		return nil
	}
	var files []string
	seen := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.TrimSpace(line)
		if f == "" || seen[f] {
			continue
		}
		seen[f] = true
		files = append(files, f)
	}
	return files
}

func loopHotChurnFiles(l *sessionLoop) []string {
	if l == nil || len(l.FileFailCounts) == 0 {
		return nil
	}
	type pair struct {
		file  string
		count int
	}
	var hot []pair
	for f, n := range l.FileFailCounts {
		if n >= loopFileChurnWarnThreshold {
			hot = append(hot, pair{file: f, count: n})
		}
	}
	sort.Slice(hot, func(i, j int) bool {
		if hot[i].count != hot[j].count {
			return hot[i].count > hot[j].count
		}
		return hot[i].file < hot[j].file
	})
	if len(hot) > loopMaxChurnFilesReported {
		hot = hot[:loopMaxChurnFilesReported]
	}
	out := make([]string, 0, len(hot))
	for _, p := range hot {
		out = append(out, fmt.Sprintf("%s (%d failed rounds)", p.file, p.count))
	}
	return out
}

// hasModelToken reports whether tok appears in s on non-alphanumeric delimiter
// boundaries (so "ember" matches "muse-ember-1.1" or "ember-2", never "member";
// Audit 7144.27).
func hasModelToken(s, tok string) bool {
	isAlphaNum := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
	}
	for off := 0; off < len(s); {
		idx := strings.Index(s[off:], tok)
		if idx < 0 {
			return false
		}
		start := off + idx
		end := start + len(tok)
		leftOK := start == 0 || !isAlphaNum(s[start-1])
		rightOK := end == len(s) || !isAlphaNum(s[end])
		if leftOK && rightOK {
			return true
		}
		off = start + 1
	}
	return false
}

// modelFamily normalizes a provider/model identifier into its coarse model
// family so cross-family verification can reject same-family self-signoff
// (e.g., opencode-go/muse-ember-1.1 vs opencode/muse-ember-1.1-free).
func modelFamily(raw string) string {
	if hasPlaceholderModel(raw) {
		return ""
	}
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return ""
	}
	if i := strings.LastIndex(s, "/"); i >= 0 {
		s = s[i+1:]
	}
	switch s {
	case "", "auto", "inherit", "default", "none", "unknown":
		return ""
	}
	hasAlphaNum := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
			hasAlphaNum = true
			break
		}
	}
	if !hasAlphaNum {
		return ""
	}
	switch {
	case strings.Contains(s, "muse-ember") || hasModelToken(s, "ember"):
		return "muse-ember"
	case strings.Contains(s, "muse-spark") || hasModelToken(s, "spark"):
		return "muse-spark"
	case strings.Contains(s, "deepseek"):
		return "deepseek"
	case strings.Contains(s, "claude") || strings.Contains(s, "opus") || strings.Contains(s, "sonnet") || strings.Contains(s, "haiku") || strings.Contains(s, "fable"):
		return "claude"
	case strings.Contains(s, "gemini") || strings.Contains(s, "neon") || strings.Contains(s, "helium") || strings.Contains(s, "hydrogen") || strings.Contains(s, "carbon"):
		return "gemini"
	case strings.Contains(s, "qwen"):
		return "qwen"
	case strings.Contains(s, "gpt") || strings.Contains(s, "codex") || strings.HasPrefix(s, "o1") || strings.HasPrefix(s, "o3") || strings.HasPrefix(s, "o4"):
		return "openai"
	case strings.Contains(s, "grok"):
		return "grok"
	case strings.Contains(s, "glm"):
		return "glm"
	case strings.Contains(s, "llama"):
		return "llama"
	case strings.Contains(s, "gemma"):
		return "gemma"
	case strings.Contains(s, "mistral") || strings.Contains(s, "devstral"):
		return "mistral"
	}
	if head, _, ok := strings.Cut(s, "-"); ok && head != "" {
		return head
	}
	return s
}

// verifierSatisfiesCrossFamily checks whether verifierModel (which may be a
// single model or comma-separated list for multi-reviewer passes) includes at
// least one model from a distinct family than authorModel.
func verifierSatisfiesCrossFamily(authorModel, verifierModel string) bool {
	af := modelFamily(authorModel)
	if af == "" {
		return true
	}
	parts := strings.Split(verifierModel, ",")
	for _, p := range parts {
		vf := modelFamily(p)
		if vf == "" {
			continue
		}
		if vf != af {
			return true
		}
	}
	return false
}

// verifierSatisfiesFrontierTier reports whether verifierModel (single or
// comma-separated) includes at least one distinct-family model rated TierMid
// or stronger in internal/core/strength (e.g. gemini-4-neon, claude-sonnet,
// claude-opus, gpt-5.3-codex, grok-4.7), excluding fast/free/unranked models
// such as deepseek-v4.1-flash or muse-ember.
func verifierSatisfiesFrontierTier(authorModel, verifierModel string) bool {
	af := modelFamily(authorModel)
	for _, part := range strings.Split(verifierModel, ",") {
		m := strings.TrimSpace(part)
		if m == "" {
			continue
		}
		vf := modelFamily(m)
		if vf == "" || (af != "" && vf == af) {
			continue
		}
		if strength.Parse(m, "").Tier() >= strength.TierMid {
			return true
		}
	}
	return false
}

func explicitEnvSessionID() string {
	for _, k := range []string{"WAYPOINT_SESSION", "OPENCODE_SESSION_ID", "ANTIGRAVITY_CONVERSATION_ID", "CLAUDE_SESSION_ID"} {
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
	var bestExact bool
	for k, cs := range c.state.Cwds {
		if cs == nil || cs.Session == "" {
			continue
		}
		csDir := cmpStr(cs.Cwd, k)
		if csDir == "" {
			continue
		}
		exact := samePath(csDir, dir) || (top != "" && samePath(checkoutOf(csDir), top))
		parentWS := !exact && checkoutOf(csDir) == "" && isSubpath(csDir, dir)
		if !exact && !parentWS {
			continue
		}
		if (exact && !bestExact) || (exact == bestExact && cs.At.After(bestAt)) {
			bestAt, bestID, bestExact = cs.At, cs.Session, exact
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
	var bestExact bool
	for k, l := range s.Loops {
		if !matches(l) {
			continue
		}
		if sessionID != "" && l.SessionID != "" && l.SessionID != sessionID {
			continue
		}
		if dir == "" {
			continue
		}
		exact := samePath(l.Cwd, dir) || (top != "" && l.Top != "" && samePath(l.Top, top))
		parentWS := !exact && l.Top == "" && isSubpath(l.Cwd, dir)
		if !exact && !parentWS {
			continue
		}
		if best == nil || (exact && !bestExact) || (exact == bestExact && l.UpdatedAt.After(best.UpdatedAt)) {
			bestKey, best, bestExact = k, l, exact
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
	maxR := opts.MaxRounds
	if maxR <= 0 {
		maxR = defaultLoopMaxRounds
	}
	if maxR > maxLoopMaxRounds {
		maxR = maxLoopMaxRounds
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
	var startHeads map[string]string
	var startDirtyHash string
	var startDirtyHashes map[string]string
	if top != "" {
		startDirtyHash = gitDirtyHash(top)
	} else if repos := workspaceGitCheckouts(dir); len(repos) > 0 {
		startHeads = workspaceHeadMap(repos)
		startDirtyHashes = workspaceDirtyHashMap(repos)
	}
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
		if !opts.AutoArmed && sessionID != "" && s.Sessions != nil {
			if curSess := s.Sessions[sessionID]; curSess != nil {
				curSess.ReadOnlyReviewSession = false
			}
		}
		l := &sessionLoop{
			ID:                     fmt.Sprintf("loop-%d", now.UnixMilli()),
			SessionID:              sessionID,
			HumanArmed:             opts.HumanArmed,
			AutoArmed:              opts.AutoArmed,
			AutoOnMutation:         opts.AutoOnMutation,
			Mode:                   mode,
			TaskKey:                strings.ToUpper(strings.TrimSpace(opts.TaskKey)),
			TaskFetched:            opts.TaskFetched,
			TaskExtra:              strings.TrimSpace(opts.TaskExtra),
			OriginalGoal:           goal,
			Cwd:                    dir,
			Top:                    top,
			Status:                 "active",
			Phase:                  "work",
			Round:                  1,
			MaxRounds:              maxR,
			StartHead:              head,
			StartHeads:             startHeads,
			StartDirtyHash:         startDirtyHash,
			StartDirtyHashes:       startDirtyHashes,
			RequireGrounding:       opts.RequireGrounding,
			RequireDiffHygiene:     opts.RequireDiffHygiene,
			RequireCrossFamily:     opts.RequireCrossFamily,
			RequireFrontierSignoff: opts.RequireFrontierSignoff,
			AuthorModel:            strings.TrimSpace(opts.AuthorModel),
			CheckCmd:               checkCmd,
			CheckFileRel:           checkRel,
			CheckFileSHA256:        checkDigest,
			NoVerifier:             opts.NoVerifier,
			RequireShip:            opts.RequireShip,
			DeployURL:              strings.TrimSpace(opts.DeployURL),
			StartedAt:              now,
			UpdatedAt:              now,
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

// loopRunwayContext returns the minimal Stage-1 progressive-disclosure prompt
// injected when /ralph or /do starts. Intentionally concise and spoiler-free so
// the worker owns the full problem without context bloat or offloading.
func loopRunwayContext(l *sessionLoop) string {
	var b strings.Builder
	if l.Mode == "do" && l.TaskKey != "" {
		fmt.Fprintf(&b, "Loop active (`%s`, round %d/%d, task `%s`).\n", l.Mode, l.Round, l.MaxRounds, l.TaskKey)
		fmt.Fprintf(&b, "Start by claiming `%s` (`wp next %s --no-worktree` if already in a worktree, otherwise `wp next %s`).\n", l.TaskKey, l.TaskKey, l.TaskKey)
		b.WriteString("Own the task end-to-end: solve root causes directly, prove behavior with real tests (failing before fix, passing after) and real end-to-end verification (not just mocks), and finish only when the task author would genuinely be satisfied.")
	} else {
		fmt.Fprintf(&b, "Loop active (`%s`, round %d/%d).\n", l.Mode, l.Round, l.MaxRounds)
		b.WriteString("Own this goal end-to-end: reproduce the real problem, fix root causes directly, verify the actual end-user journey (not just unit tests or synthetic mocks), and finish only when the requester would genuinely be satisfied.")
	}
	if l.RequireGrounding {
		b.WriteString("\nGrounding required: before implementing, verify literal requirement clauses and upstream/runtime contracts in actual source (`file:line` or live probes — never guess), then record them via `wp loop ground --summary \"...\" --contracts \"...\"`.")
	}
	if l.CheckCmd != "" {
		fmt.Fprintf(&b, "\nA project reality check is available: `wp loop check` (`%s`).", l.CheckCmd)
	}
	return b.String()
}

// parseLoopSlashCommand parses /ralph, /do, /waypoint:ralph, /waypoint:do,
// $ralph, $do, /skill:ralph, or /skill:do at the start of a user prompt.
func parseLoopSlashCommand(prompt string) (mode, rest string, ok bool) {
	p := strings.TrimSpace(prompt)
	for _, pref := range []struct {
		token string
		mode  string
	}{
		{"/waypoint:ralph", "ralph"},
		{"/waypoint:do", "do"},
		{"/ralph", "ralph"},
		{"$ralph", "ralph"},
		{"/skill:ralph", "ralph"},
		{"/do", "do"},
		{"$do", "do"},
		{"/skill:do", "do"},
	} {
		if len(p) >= len(pref.token) && strings.EqualFold(p[:len(pref.token)], pref.token) {
			after := p[len(pref.token):]
			if after == "" || strings.ContainsAny(after[:1], " \t\n") {
				return pref.mode, strings.TrimSpace(after), true
			}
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
		MaxRounds:   defaultLoopMaxRounds,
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
		case tok == "--require-grounding" || tok == "--grounding":
			opts.RequireGrounding = true
			s = strings.TrimSpace(rem)
		case tok == "--cross-family" || tok == "--require-cross-family":
			opts.RequireCrossFamily = true
			s = strings.TrimSpace(rem)
		case tok == "--frontier-signoff" || tok == "--require-frontier":
			opts.RequireFrontierSignoff = true
			s = strings.TrimSpace(rem)
		case tok == "--hardened" || tok == "--strict":
			opts.RequireGrounding = true
			opts.RequireDiffHygiene = true
			opts.RequireCrossFamily = true
			opts.RequireFrontierSignoff = true
			s = strings.TrimSpace(rem)
		case strings.HasPrefix(tok, "--author-model="):
			opts.AuthorModel = unquoteCommand(strings.TrimPrefix(tok, "--author-model="))
			s = strings.TrimSpace(rem)
		case tok == "--author-model":
			val, rem2 := splitNextShellToken(strings.TrimSpace(rem))
			if val == "" {
				return opts, errors.New("--author-model requires a model name")
			}
			opts.AuthorModel = unquoteCommand(val)
			s = strings.TrimSpace(rem2)
		case strings.HasPrefix(tok, "--max-rounds="):
			n, err := strconv.Atoi(strings.TrimPrefix(tok, "--max-rounds="))
			if err != nil || n < 1 {
				return opts, fmt.Errorf("invalid --max-rounds %q", tok)
			}
			opts.MaxRounds = n
			s = strings.TrimSpace(rem)
		case tok == "--max-rounds":
			val, rem2 := splitNextShellToken(strings.TrimSpace(rem))
			n, err := strconv.Atoi(val)
			if err != nil || n < 1 {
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
				msg = fmt.Sprintf("Waypoint loop: stopped %s loop (%s, round %d/%d).", stopped.Mode, stopped.ID, stopped.Round, stopped.MaxRounds)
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
	effModel := strings.TrimSpace(in.Model)
	if effModel == "" && in.SessionID != "" {
		effModel, _ = harnessSessionModel(cmpStr(in.Harness, "claude"), in.SessionID, in.TranscriptPath)
	}
	if opts.AuthorModel == "" && effModel != "" {
		opts.AuthorModel = effModel
	}
	if modelNeedsHardenedHarness(opts.AuthorModel) {
		opts.RequireGrounding = true
		opts.RequireDiffHygiene = true
		opts.RequireCrossFamily = true
		opts.RequireFrontierSignoff = true
	}
	if opts.TaskKey != "" {
		opts.Goal, opts.TaskFetched = c.fetchTaskGoal(opts.TaskKey, opts.TaskExtra, 2*time.Second)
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
	return harness.Reply{
		Event:    harness.EventUserPromptSubmit,
		RawEvent: in.RawEvent,
		Context:  loopRunwayContext(l),
	}
}

func loopSlashHelp(mode string) string {
	if mode == "do" {
		return `Waypoint /do — claim, implement, independently verify, and ship a task end-to-end.
  /do WP-123 [extra guidance]
  /do --hardened WP-123 [extra guidance]
  /do --max-rounds 8 --check "./.waypoint/verify" WP-123
  /do --no-ship WP-123
  /do status | stop`
	}
	return `Waypoint /ralph — progressive-disclosure self-verifying loop (works across Claude Code & Antigravity).
  /ralph <PROMPT>
  /ralph --hardened <PROMPT>
  /ralph --max-rounds 8 --check "./.waypoint/verify" <PROMPT>
  /ralph --deploy-url http://127.0.0.1:21205/api/health <PROMPT>
  /ralph status | stop`
}

func (c *cli) stopLoop(sessionID, dir string, fromHook bool) *sessionLoop {
	var stopped *sessionLoop
	var toRecord *sessionLoop
	now := time.Now()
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
		l.UpdatedAt = now
		if !l.LedgerRecorded {
			l.LedgerRecorded = true
			cp := *l
			toRecord = &cp
		}
		s.Loops[k] = l
		cp := *l
		stopped = &cp
	})
	if toRecord != nil {
		toRecord.LedgerRecorded = false
		if err := appendLoopLedger(toRecord, "stopped", now); err != nil && c.err != nil {
			fmt.Fprintf(c.err, "wp loop: failed to record loop ledger: %v\n", err)
		}
	}
	return stopped
}

// recordLoopShip records that wp ship opened/updated a PR at current HEAD for
// an active loop and reports whether unmet gates still remain.
func (c *cli) recordLoopShip(sessionID, dir string) (activeAndUnmet bool) {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	var toRecord *sessionLoop
	now := time.Now()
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
		runDir, _, _ := resolveLoopRepo(l, dir)
		head := gitCurrentHead(runDir)
		if head != "" {
			l.ShippedHead = head
		}
		l.UpdatedAt = now
		s.Loops[k] = l
		if loopHasUnmetGates(l, head) {
			activeAndUnmet = true
		} else {
			l.Status = "passed"
			l.Phase = "done"
			if !l.LedgerRecorded {
				l.LedgerRecorded = true
				cp := *l
				toRecord = &cp
			}
		}
	})
	if toRecord != nil {
		toRecord.LedgerRecorded = false
		if err := appendLoopLedger(toRecord, "passed", now); err != nil && c.err != nil {
			fmt.Fprintf(c.err, "wp loop: failed to record loop ledger: %v\n", err)
		}
	}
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
	runDir, _, _ := resolveLoopRepo(l, dir)
	head := gitCurrentHead(runDir)
	if loopHasUnmetGates(l, head) {
		return true
	}
	return l.RequireShip && head != "" && l.ShippedHead != head
}

func loopHasUnmetGates(l *sessionLoop, head string) bool {
	if l == nil || l.Status != "active" {
		return false
	}
	if l.RequireGrounding && l.GroundedAt.IsZero() {
		return true
	}
	if l.RequireDiffHygiene && head != "" && l.LastHygieneSHA != head {
		return true
	}
	if l.CheckCmd != "" && (!l.LastCheckPassed || (head != "" && l.LastCheckSHA != head)) {
		return true
	}
	if !l.NoVerifier && (l.LastVerifyVerdict != "pass" || (head != "" && l.LastVerifySHA != head)) {
		return true
	}
	if !l.NoVerifier && l.RequireFrontierSignoff && (!l.LastFrontierPassed || (head != "" && l.LastFrontierSHA != head)) {
		return true
	}
	if l.DeployURL != "" && (head == "" || l.VerifiedDeploySHA != head) {
		return true
	}
	return false
}

// evalLoopStop enforces the progressive-disclosure loop state machine at Stop
// time. Every stage is strictly bounded (per-(stage,head) cap + total cap),
// and any exhaustion routes through exhausted_notice so the user always sees
// an honest non-completion report instead of silent fail-open or infinite loop.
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
	effModel := strings.TrimSpace(in.Model)
	if effModel == "" && in.SessionID != "" {
		effModel, _ = harnessSessionModel(cmpStr(in.Harness, "claude"), in.SessionID, in.TranscriptPath)
	}
	if cur == nil {
		// Fail-safe backstop: if a primary non-runner session on a hardened-mode
		// model mutated the checkout without having armed on UserPromptSubmit
		// (e.g. model was not reported until first assistant turn), arm now —
		// NEVER re-arming a session that already had a stopped/exhausted/passed
		// loop, a read-only review/scout session, or a child session inside a
		// workspace already owned by another active loop (Audit 7118.1).
		priorLoop := c.state.Loops[in.SessionID]
		isReadOnlySession := c.state.Sessions[in.SessionID] != nil && c.state.Sessions[in.SessionID].ReadOnlyReviewSession
		if !isRunnerSession() && modelNeedsHardenedHarness(effModel) &&
			priorLoop == nil && !isReadOnlySession && !hasOtherActiveLoopInWorkspace(&c.state, in.SessionID, in.Cwd) {
			if fallbackTop, _, fallbackDirty := findMutatedWorkspaceRepo(in.Cwd, nil, nil); fallbackTop != "" && fallbackDirty {
				goal := "Complete the current code changes cleanly and verify all literal requirements and upstream contracts."
				taskKey := ""
				fetched := false
				if claims := c.state.sessionClaims(in.SessionID); len(claims) > 0 {
					taskKey = claims[0]
					goal, fetched = c.fetchTaskGoal(taskKey, "", 2*time.Second)
				}
				if armed, err := c.armLoop(in.SessionID, fallbackTop, loopStartOpts{
					Mode:                   "auto",
					TaskKey:                taskKey,
					TaskFetched:            fetched,
					Goal:                   goal,
					MaxRounds:              defaultLoopMaxRounds,
					RequireGrounding:       true,
					RequireDiffHygiene:     true,
					RequireCrossFamily:     true,
					RequireFrontierSignoff: true,
					AuthorModel:            effModel,
					AutoArmed:              true,
					AutoOnMutation:         true,
				}); err == nil {
					cur = armed
				}
			}
		}
		if cur == nil {
			return harness.Reply{}
		}
	}
	workDir := cmpStr(cur.Top, cmpStr(cur.Cwd, in.Cwd))
	top := checkoutOf(workDir)
	head := gitCurrentHead(cmpStr(top, workDir))
	curDirtyHash := ""
	if top != "" {
		curDirtyHash = gitDirtyHash(top)
	}
	dirty := curDirtyHash != ""
	// Distinguish newly introduced uncommitted changes from pre-existing dirty
	// state captured when an auto-armed loop started (Audit 7144.1).
	newDirtyInTop := dirty && (!cur.AutoOnMutation || curDirtyHash != cur.StartDirtyHash)
	var discoveredTop, discoveredStartHead string
	var mutatedRepos []mutatedWorkspaceRepo
	if cur.Cwd != "" && checkoutOf(cur.Cwd) == "" {
		mutatedRepos = findAllMutatedWorkspaceRepos(cur.Cwd, cur.StartHeads, cur.StartDirtyHashes)
	}
	if top == "" && len(mutatedRepos) > 0 {
		m0 := mutatedRepos[0]
		top, head, dirty = m0.Repo, m0.Head, m0.Dirty
		newDirtyInTop = m0.NewDirty
		discoveredTop = m0.Repo
		discoveredStartHead = m0.StartHead
	}
	// Collect any OTHER mutated sibling repos in a multi-repo workspace that
	// still have uncommitted changes so they can never slip through unverified (Audit 7144.6).
	var dirtySiblingRepos []string
	for _, mr := range mutatedRepos {
		if top != "" && samePath(mr.Repo, top) {
			continue
		}
		if mr.NewDirty {
			dirtySiblingRepos = append(dirtySiblingRepos, filepath.Base(mr.Repo))
		}
	}
	effectiveDirty := newDirtyInTop || len(dirtySiblingRepos) > 0
	if !cur.AutoOnMutation {
		effectiveDirty = dirty || len(dirtySiblingRepos) > 0
	}

	// Zero-friction pure Q&A release: an auto-armed mutation-gated loop disarms
	// silently when the turn made no new file edits (even if pre-existing
	// uncommitted/untracked files were already in the checkout; Audit 7144.1),
	// no new commits, and claimed no task.
	if cur.AutoOnMutation && !effectiveDirty && (head == "" || head == cur.StartHead) && cur.TaskKey == "" && len(mutatedRepos) == 0 {
		_ = c.updateState(func(s *State) {
			if k, l := findLoopKey(s, in.SessionID, in.Cwd, true); l != nil && l.AutoOnMutation {
				l.Status = "passed"
				l.Phase = "done"
				l.UpdatedAt = time.Now()
				s.Loops[k] = l
			}
		})
		return harness.Reply{}
	}
	dirty = effectiveDirty

	// Run deterministic diff-hygiene checks BEFORE taking state.lock so
	// subprocess syntax checks (`bash -n`, `python3`) never block other
	// concurrent wp hook invocations.
	hygieneChecked := false
	var hygieneFindings []diffHygieneFinding
	var hygieneErr error
	if cur.RequireDiffHygiene && !dirty && head != "" && cur.LastHygieneSHA != head &&
		(!cur.RequireGrounding || !cur.GroundedAt.IsZero()) {
		hygieneBase := cmpStr(cur.StartHead, discoveredStartHead)
		hygieneFindings, hygieneErr = evalDiffHygiene(cmpStr(top, workDir), hygieneBase, head)
		if hygieneErr != nil {
			hygieneFindings = append(hygieneFindings, diffHygieneFinding{
				Rule:    "diff-hygiene-error",
				File:    "(git)",
				Message: hygieneErr.Error(),
			})
		}
		for _, mr := range mutatedRepos {
			if top != "" && samePath(mr.Repo, top) {
				continue
			}
			if mr.Head == "" || mr.Head == mr.StartHead {
				continue
			}
			if sf, serr := evalDiffHygiene(mr.Repo, mr.StartHead, mr.Head); serr != nil {
				hygieneFindings = append(hygieneFindings, diffHygieneFinding{
					Rule:    "diff-hygiene-error",
					File:    filepath.Base(mr.Repo),
					Message: serr.Error(),
				})
			} else {
				hygieneFindings = append(hygieneFindings, sf...)
			}
		}
		hygieneChecked = true
	}

	// Probe DeployURL BEFORE taking state.lock so network I/O never blocks
	// other concurrent wp hook invocations.
	var deployLiveCommit string
	var deployProbeErr error
	deployProbed := false
	if cur.DeployURL != "" && head != "" && cur.VerifiedDeploySHA != head &&
		!dirty && !loopHasPreDeployUnmet(cur, head) {
		deployLiveCommit, deployProbeErr = probeDeployCommit(cur.DeployURL)
		deployProbed = true
	}

	var rep harness.Reply
	var ledgerLoop *sessionLoop
	var ledgerOutcome string
	now := time.Now()
	for attempt := 0; attempt < 2; attempt++ {
		needHygieneRetry := false
		hygieneRetryBase := ""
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
			if l.AuthorModel == "" && effModel != "" {
				l.AuthorModel = effModel
			}
			if l.Top == "" && discoveredTop != "" {
				bindLoopRepo(l, discoveredTop, discoveredStartHead)
			}
			l.UpdatedAt = now
			s.Loops[k] = l

			// Already emitted the fail-closed exhausted notice on the prior turn:
			// disarm cleanly now so the session always terminates.
			if l.Phase == "exhausted_notice" {
				l.Status = "exhausted"
				l.Phase = "done"
				if !l.LedgerRecorded {
					l.LedgerRecorded = true
					cp := *l
					ledgerLoop = &cp
					ledgerOutcome = "exhausted"
				}
				return
			}

			failClosed := func(why string) {
				l.Phase = "exhausted_notice"
				rep = harness.Reply{
					Event:    harness.EventStop,
					RawEvent: in.RawEvent,
					Decision: "continue",
					Reason: fmt.Sprintf(
						"Loop stopped without independent sign-off (%s). Do NOT claim the goal is complete. Report honestly: (1) what was verified, (2) the exact remaining blockers/gaps, and (3) what decision or input the user needs to provide.",
						why,
					),
				}
			}

			maxTotalNudges := max(l.MaxRounds*4, 8)
			alreadyVerifiedHead := !dirty && (l.NoVerifier || (l.LastVerifyVerdict == "pass" && (head == "" || l.LastVerifySHA == head) && (!l.RequireFrontierSignoff || (l.LastFrontierPassed && (head == "" || l.LastFrontierSHA == head)))))
			if l.Round > l.MaxRounds && !alreadyVerifiedHead {
				failClosed(fmt.Sprintf("reached max rounds %d/%d", l.MaxRounds, l.MaxRounds))
				return
			}

			// trackNudge enforces bounded per-(stage,head) and global nudge budgets
			// only when a gate is actually unmet (so a clean pass after the last
			// allowed nudge still succeeds cleanly).
			trackNudge := func(stage string) bool {
				if l.TotalNudges >= maxTotalNudges {
					failClosed(fmt.Sprintf("reached nudge cap %d without converging", maxTotalNudges))
					return false
				}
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

			// Stage A0: Grounding gate — verify upstream contracts & literal requirements.
			if l.RequireGrounding && l.GroundedAt.IsZero() {
				l.Phase = "work"
				if !trackNudge("ground") {
					return
				}
				rep = harness.Reply{
					Event:    harness.EventStop,
					RawEvent: in.RawEvent,
					Decision: "continue",
					Reason: fmt.Sprintf(
						"Grounding gate (round %d/%d): before verification, record your verified literal requirements and upstream/runtime contracts (exact `file:line` citations or live probes — never guesses) via `wp loop ground --summary \"...\" --contracts \"...\"`.",
						l.Round, l.MaxRounds,
					),
				}
				return
			}

			// Stage A1: Git hygiene gate — commit cleanly before verification.
			if dirty {
				l.Phase = "work"
				if !trackNudge("dirty") {
					return
				}
				dirtyDesc := top
				if len(dirtySiblingRepos) > 0 {
					if dirtyDesc == "" {
						dirtyDesc = strings.Join(dirtySiblingRepos, ", ")
					} else {
						dirtyDesc = fmt.Sprintf("%s (and sibling repo(s): %s)", dirtyDesc, strings.Join(dirtySiblingRepos, ", "))
					}
				}
				rep = harness.Reply{
					Event:    harness.EventStop,
					RawEvent: in.RawEvent,
					Decision: "continue",
					Reason: fmt.Sprintf(
						"Uncommitted changes remain in `%s` (loop round %d/%d). Inspect `git status` / `git diff`, run relevant tests, and commit cleanly before concluding.",
						dirtyDesc, l.Round, l.MaxRounds,
					),
				}
				return
			}

			// Stage A2a: Built-in deterministic diff-hygiene & syntax gate pinned to HEAD.
			// If grounding completed concurrently after our pre-lock snapshot,
			// release state.lock to run evalDiffHygiene and retry once so Stage A2a
			// can never be skipped via TOCTOU (Audit 7105.14).
			if l.RequireDiffHygiene && head != "" && l.LastHygieneSHA != head {
				if !hygieneChecked {
					needHygieneRetry = true
					hygieneRetryBase = cmpStr(l.StartHead, discoveredStartHead)
					return
				}
				if len(hygieneFindings) > 0 {
					l.Phase = "work"
					l.DiffHygieneBlocks++
					if !trackNudge("hygiene") {
						return
					}
					var hb strings.Builder
					fmt.Fprintf(&hb, "Deterministic diff-hygiene gate failed on HEAD `%s` (round %d/%d):\n", short7(head), l.Round, l.MaxRounds)
					for _, f := range hygieneFindings {
						fmt.Fprintf(&hb, "- %s\n", f.String())
					}
					hb.WriteString("Fix every finding above, re-run tests, and commit cleanly before verification.")
					rep = harness.Reply{
						Event:    harness.EventStop,
						RawEvent: in.RawEvent,
						Decision: "continue",
						Reason:   hb.String(),
					}
					return
				}
				l.LastHygieneSHA = head
			}

			// Stage A2b: Deterministic reality probe / check pinned to current HEAD.
			if l.CheckCmd != "" && (!l.LastCheckPassed || (head != "" && l.LastCheckSHA != head)) {
				l.Phase = "work"
				if !trackNudge("check") {
					return
				}
				rep = harness.Reply{
					Event:    harness.EventStop,
					RawEvent: in.RawEvent,
					Decision: "continue",
					Reason: fmt.Sprintf(
						"Before concluding (round %d/%d), run `wp loop check` to execute `%s` against current HEAD `%s`. Fix any real failure and re-run until it passes on a clean commit.",
						l.Round, l.MaxRounds, l.CheckCmd, short7(head),
					),
				}
				return
			}

			// Stage B: Progressive disclosure of fresh-context independent verification.
			if !l.NoVerifier && (l.LastVerifyVerdict != "pass" || (head != "" && l.LastVerifySHA != head)) {
				l.Phase = "verify"
				if !trackNudge("verify") {
					return
				}
				var msg strings.Builder
				if l.NoProgressStreak >= 2 {
					fmt.Fprintf(&msg, "Stall detected (%d consecutive failed rounds on the same HEAD; round %d/%d). Stop patching symptoms: check active environment/import paths first (e.g. `PYTHONPATH`, venv, `which`, active checkout), diagnose the root architectural cause against real inputs/data, rethink the approach, then re-verify.\n\n", l.NoProgressStreak, l.Round, l.MaxRounds)
				}
				if hot := loopHotChurnFiles(l); len(hot) > 0 {
					fmt.Fprintf(&msg, "Architectural churn detected across rounds in: %s. Stop applying whack-a-mole regex/band-aid patches across commits — check active environment/import paths first (e.g. `PYTHONPATH`, venv, active checkout), unify duplicated parsers/guards into one canonical design, and add property/scaling/call-site integration tests before re-verifying.\n\n", strings.Join(hot, ", "))
				}
				fmt.Fprintf(&msg, "Verification gate (round %d/%d, HEAD `%s`): do not conclude until a fresh-context, read-only Independent Verifier evaluates this work against the verbatim original goal.\n", l.Round, l.MaxRounds, short7(head))
				if l.RequireCrossFamily {
					authorHint := ""
					if l.AuthorModel != "" {
						authorHint = fmt.Sprintf(" (must include a family other than `%s`)", modelFamily(l.AuthorModel))
					}
					msg.WriteString("1. Run `wp loop verify-prompt --focus exploit` (and `--focus spec`) YOURSELF and paste that full prompt verbatim into the verifier (do NOT tell a child verifier to run `wp loop verify-prompt`, because loops are isolated per session).\n")
					fmt.Fprintf(&msg, "2. Spawn fresh read-only cross-family verification%s:\n", authorHint)
					msg.WriteString("   - If `delegate_task` or OpenCode's native `subagent` tool is available: run a read-only `opencode-go/deepseek-v4.1-flash` verifier with `--focus exploit` AND a fresh read-only `opencode-go/muse-ember-1.1` verifier with `--focus spec`, then end your turn and wait for their completion notifications (do NOT poll `task_status`).\n")
					msg.WriteString("   - Or run synchronously via `wp loop verify-prompt --focus exploit | llm-task adversarial --repo .` (and/or `wp scout`) for cross-family adversarial review.\n")
				} else {
					msg.WriteString("1. Run `wp loop verify-prompt` yourself and paste the full prompt verbatim into the verifier.\n")
					msg.WriteString("2. Spawn a fresh read-only verifier subagent/delegate (prefer a different model family when available) with that exact prompt.\n")
				}
				msg.WriteString("3. Record any FAIL immediately (any verifier model); record PASS using the cross-family verifier (e.g. `opencode-go/deepseek-v4.1-flash`) ONLY after all launched verifiers finish cleanly (do not call `wp loop record --verdict pass` for a same-family verifier): `wp loop record --verdict pass|fail --verifier-model <model> --verifier-ref <session-or-thread-id|llm-task> --summary \"...\" --evidence \"...\" [--gaps \"...\"]`.\n")
				msg.WriteString("If it returns `fail`, fix every real gap via TDD, commit, and loop again (the new HEAD will automatically require delta re-verification).")
				rep = harness.Reply{
					Event:    harness.EventStop,
					RawEvent: in.RawEvent,
					Decision: "continue",
					Reason:   msg.String(),
				}
				return
			}

			// Stage B2: Final Frontier Sign-Off & Goal-Alignment Gate (2-Tier Escalation).
			// Cheap cross-family verifiers (Stage B1, e.g. deepseek-v4.1-flash) catch
			// ~75% of defects at $0 frontier spend; once Stage B1 passes on HEAD,
			// escalate ONCE to a frontier-tier verifier (TierMid+, e.g. gemini-4-neon,
			// claude-sonnet, grok-4.7, gpt-5.3-codex) to verify literal user-intent
			// alignment and eliminate remaining subtle Critical/High defects.
			if !l.NoVerifier && l.RequireFrontierSignoff && (!l.LastFrontierPassed || (head != "" && l.LastFrontierSHA != head)) {
				l.Phase = "frontier_verify"
				if !trackNudge("frontier") {
					return
				}
				var msg strings.Builder
				fmt.Fprintf(&msg, "Final frontier sign-off gate (round %d/%d, HEAD `%s`): inner verification passed (%s), now complete ONE final frontier-tier verification & goal-alignment check before concluding.\n", l.Round, l.MaxRounds, short7(head), cmpStr(l.LastVerifyModel, "inner"))
				msg.WriteString("1. Run `wp loop verify-prompt --focus final` YOURSELF and paste that full prompt verbatim into the frontier verifier.\n")
				msg.WriteString("2. Spawn ONE fresh read-only frontier-tier verifier (`TierMid+`, distinct family from author — via `delegate_task` with `gemini-4-neon` / `claude-sonnet-5-6` / `gpt-5.3-codex`, OR via OpenCode's native `subagent` tool with `opencode-go/gpt-6-luna`), then end your turn and wait for its completion notification (do NOT poll `task_status`).\n")
				msg.WriteString("3. Record its honest verdict with `wp loop record --verdict pass|fail --verifier-model <frontier-model> --verifier-ref <thread-or-session-id> --summary \"...\" --evidence \"...\" [--gaps \"...\"]`.\n")
				msg.WriteString("If it finds ANY Critical or High defect or unmet user-intent clause, fix every finding cleanly, commit a new HEAD, re-verify, and re-run frontier sign-off.")
				rep = harness.Reply{
					Event:    harness.EventStop,
					RawEvent: in.RawEvent,
					Decision: "continue",
					Reason:   msg.String(),
				}
				return
			}

			// Stage C1: Delivery gate — ship when required (/do or --require-ship).
			if l.RequireShip && (head == "" || l.ShippedHead != head) {
				l.Phase = "ship"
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
						"Independent verification passed on HEAD `%s`. Now ship via `%s` (and resolve any pre-PR review findings).",
						short7(head), shipHint,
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
					if l.TotalNudges >= maxTotalNudges {
						failClosed(fmt.Sprintf("deploy not live at HEAD %s (nudge cap reached)", short7(head)))
						return
					}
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
							"Delivery lifecycle check: code is verified at `%s`, but `%s` reports `%s` (not `%s`). Wait for deployment if it is actively rolling out, OR explicitly report the exact state (`VERIFIED_ON_BRANCH / AWAITING_DEPLOY`, NOT live deployed) in your final response.",
							short7(head), l.DeployURL, liveDesc, short7(head),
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
			if !l.LedgerRecorded {
				l.LedgerRecorded = true
				cp := *l
				ledgerLoop = &cp
				ledgerOutcome = "passed"
			}
		}); err != nil {
			if c.err != nil {
				fmt.Fprintf(c.err, "wp loop: failed to update loop state: %v\n", err)
			}
			return harness.Reply{}
		}
		if !needHygieneRetry {
			break
		}
		hygieneFindings, hygieneErr = evalDiffHygiene(cmpStr(top, workDir), hygieneRetryBase, head)
		if hygieneErr != nil {
			hygieneFindings = append(hygieneFindings, diffHygieneFinding{
				Rule:    "diff-hygiene-error",
				File:    "(git)",
				Message: hygieneErr.Error(),
			})
		}
		hygieneChecked = true
	}
	if ledgerLoop != nil {
		ledgerLoop.LedgerRecorded = false
		if err := appendLoopLedger(ledgerLoop, ledgerOutcome, now); err != nil && c.err != nil {
			fmt.Fprintf(c.err, "wp loop: failed to record loop ledger: %v\n", err)
		}
	}
	return rep
}

func loopHasPreDeployUnmet(l *sessionLoop, head string) bool {
	if l.RequireGrounding && l.GroundedAt.IsZero() {
		return true
	}
	if l.RequireDiffHygiene && head != "" && l.LastHygieneSHA != head {
		return true
	}
	if l.CheckCmd != "" && (!l.LastCheckPassed || (head != "" && l.LastCheckSHA != head)) {
		return true
	}
	if !l.NoVerifier && (l.LastVerifyVerdict != "pass" || (head != "" && l.LastVerifySHA != head)) {
		return true
	}
	if !l.NoVerifier && l.RequireFrontierSignoff && (!l.LastFrontierPassed || (head != "" && l.LastFrontierSHA != head)) {
		return true
	}
	if l.RequireShip && (head == "" || l.ShippedHead != head) {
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
	maxRounds := fs.Int("max-rounds", defaultLoopMaxRounds, "maximum fix/verify rounds before failing closed")
	checkCmd := fs.String("check", "", "deterministic check or reality-probe `CMD` (auto-discovers .waypoint/verify if omitted)")
	requireShip := fs.Bool("require-ship", false, "require wp ship on verified HEAD before exiting")
	noShip := fs.Bool("no-ship", false, "do not require wp ship even with --task")
	deployURL := fs.String("deploy-url", "", "health endpoint `URL` returning JSON commit/sha to verify live deployment")
	noVerifier := fs.Bool("no-verifier", false, "skip fresh-context independent verifier gate (deterministic gates only)")
	requireGrounding := fs.Bool("require-grounding", false, "require Stage-0 verified requirements & upstream contracts via `wp loop ground`")
	crossFamily := fs.Bool("cross-family", false, "require a distinct model family verifier on `wp loop record --verdict pass`")
	frontierSignoff := fs.Bool("frontier-signoff", false, "require final frontier-tier (TierMid+) sign-off on HEAD before finishing")
	hardened := fs.Bool("hardened", false, "enable hardened reliability preset (--require-grounding --cross-family --frontier-signoff)")
	authorModel := fs.String("author-model", "", "author `MODEL` used for --cross-family enforcement")
	rest, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	wd, _ := os.Getwd()
	sid := c.loopSessionID(wd)
	isAgent := inAgentShell(c)
	if isAgent {
		if _, existing := findLoopKeyForCLI(&c.state, sid, wd, true); existing != nil && (existing.HumanArmed || existing.AutoArmed) {
			return errors.New("an active verification loop is already running; complete it instead of replacing or weakening it from an agent shell")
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
	effAuthor := strings.TrimSpace(*authorModel)
	if effAuthor == "" && sid != "" {
		if hName := activeHarnessNameFromEnv(); hName != "" {
			effAuthor, _ = harnessSessionModel(hName, sid, "")
		}
	}
	l, err := c.armLoop(sid, wd, loopStartOpts{
		Mode:                   mode,
		TaskKey:                *taskKey,
		TaskFetched:            fetched,
		TaskExtra:              taskExtra,
		Goal:                   goal,
		MaxRounds:              *maxRounds,
		CheckCmd:               *checkCmd,
		RequireShip:            ship,
		DeployURL:              *deployURL,
		NoVerifier:             *noVerifier,
		RequireGrounding:       *requireGrounding || *hardened,
		RequireDiffHygiene:     *hardened,
		RequireCrossFamily:     *crossFamily || *hardened,
		RequireFrontierSignoff: *frontierSignoff || *hardened,
		AuthorModel:            effAuthor,
		HumanArmed:             !isAgent,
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

func activeHarnessNameFromEnv() string {
	switch {
	case os.Getenv("OPENCODE") != "" || os.Getenv("OPENCODE_SESSION_ID") != "":
		return "opencode"
	case os.Getenv("CLAUDECODE") != "" || os.Getenv("CLAUDE_SESSION_ID") != "":
		return "claude"
	case os.Getenv("ANTIGRAVITY_AGENT") != "" || os.Getenv("ANTIGRAVITY_CONVERSATION_ID") != "":
		return "antigravity"
	case os.Getenv("CODEX_SANDBOX") != "":
		return "codex"
	default:
		return ""
	}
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
	runDir, _, startHead := resolveLoopRepo(l, wd)
	head := gitCurrentHead(runDir)
	var b strings.Builder
	owner := ""
	if l.HumanArmed {
		owner = ", user-armed"
	}
	fmt.Fprintf(&b, "Loop %s (%s%s) — %s [phase: %s, round %d/%d]\n", l.ID, l.Mode, owner, l.Status, l.Phase, l.Round, l.MaxRounds)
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
		if startHead != "" && startHead != head {
			fmt.Fprintf(&b, " (started at %s)", short7(startHead))
		}
		b.WriteByte('\n')
	}
	if l.RequireGrounding {
		gState := "pending (`wp loop ground`)"
		if !l.GroundedAt.IsZero() {
			gState = "RECORDED (" + l.GroundingSummary + ")"
			if l.GroundingVerifiedCount > 0 {
				gState += fmt.Sprintf(" [%d verified citations]", l.GroundingVerifiedCount)
			}
		}
		fmt.Fprintf(&b, "Grounding: %s\n", gState)
	}
	if l.RequireDiffHygiene {
		hState := "pending on HEAD"
		if head != "" && l.LastHygieneSHA == head {
			hState = "PASS on HEAD"
		}
		fmt.Fprintf(&b, "Diff hygiene: %s\n", hState)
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
			if l.LastVerifyProof != "" {
				vState += " [" + l.LastVerifyProof + "]"
			}
		} else if l.LastVerifySHA != "" {
			vState = fmt.Sprintf("stale (%s on %s)", l.LastVerifyVerdict, short7(l.LastVerifySHA))
		}
		if l.RequireCrossFamily {
			vState += " [cross-family required]"
		}
		fmt.Fprintf(&b, "Independent verifier: %s\n", vState)
		if l.RequireFrontierSignoff {
			fState := "pending on HEAD"
			if l.LastFrontierPassed && (head == "" || l.LastFrontierSHA == head) {
				fState = "PASS on HEAD"
				if l.LastFrontierModel != "" {
					fState += " (" + l.LastFrontierModel + ")"
				}
				if l.LastFrontierProof != "" {
					fState += " [" + l.LastFrontierProof + "]"
				}
			} else if l.LastFrontierSHA != "" {
				fState = fmt.Sprintf("stale (signed off on %s)", short7(l.LastFrontierSHA))
			}
			fmt.Fprintf(&b, "Frontier sign-off: %s\n", fState)
		}
	}
	if hot := loopHotChurnFiles(l); len(hot) > 0 {
		fmt.Fprintf(&b, "Churn warning: %s\n", strings.Join(hot, ", "))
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
	if len(l.History) > 0 {
		fmt.Fprintf(&b, "History (%d round%s):\n", len(l.History), plural(len(l.History)))
		for _, h := range l.History {
			fmt.Fprintf(&b, "  R%d [%s] %s (%s): %s\n", h.Round, strings.ToUpper(h.Verdict), short7(h.HeadSHA), cmpStr(h.VerifierModel, "self"), h.Summary)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func cmdLoopGroundPrompt(c *cli, args []string) error {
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
	runDir, _, _ := resolveLoopRepo(l, wd)
	fence := markdownFence(l.OriginalGoal)
	var b strings.Builder
	b.WriteString("# Stage 0: Read-Only Grounding Scout Assignment\n\n")
	b.WriteString("You are a strictly **READ-ONLY** grounding scout preparing a verified Grounding Contract for an implementation worker. Do NOT modify files or git state. Verify locally from source, binaries, `man`, and CLI `--help` (never guess external contracts or trigger interactive web-search prompts).\n\n")
	b.WriteString("## Verbatim Original Goal\n" + fence + "\n")
	b.WriteString(l.OriginalGoal)
	b.WriteString("\n" + fence + "\n\n")
	fmt.Fprintf(&b, "- Target directory: `%s`\n", runDir)
	if l.TaskKey != "" {
		fmt.Fprintf(&b, "- Task key: `%s`\n", l.TaskKey)
	}
	b.WriteString("\n## Required Output (<= 150 lines, strictly code-cited)\n" +
		"1. **Git Freshness & Literal Requirement Clauses:** First run `git -C <repo> log -1 --format='%h %cs %s' HEAD` and `git -C <repo> rev-list --count HEAD..origin/main` on every local/sibling repo you inspect (when behind, read `origin/main` via `git show`/`git grep` — NEVER declare a feature absent from a stale checkout). Enumerate every obligation in the Original Goal (flag any existing `wp request` decisions; no silent descoping).\n" +
		"2. **Verified Upstream & Runtime Fact Sheet (Exhaustive Sweep):** Verify every external library, API endpoint/schema, config flag, binary, or hook in actual `origin/main` or pinned source (`path:line`). Run an exhaustive grep for all lifecycle/deletion/bypass paths (`cleanup`, `prune`, `unlink`, `MAX_AGE`, `rotate`, `force-recreate`, sibling scripts) — never stop after the first 1–2 obvious config keys. Mark anything not locally verifiable as `UNVERIFIED: <why>`.\n" +
		"3. **Real Integration Choke Points, Production Cardinality & Lifecycle:** Exact caller entrypoints, config-pinning lists, real production config/data cardinality (e.g. total providers/rows so defaults don't silently drop key items), and all 5 lifecycle transitions (*fresh install, existing-host upgrade incl. self-updating scripts, service/container recreate, crash/error recovery, automated alerting*).\n" +
		"4. **Anti-Bait-and-Switch & Resource-Bounds Constraints:** What counts as a genuine canonical fix vs compliance theater, O(delta) storage/memory bounds over 100+ runs, and untrusted-input/per-item fault-isolation boundaries.\n" +
		"5. **Real-Producer, Stream- & Transport-Parity Test Matrix:** Tests invoking real local upstream producers/schemas/binaries/shell branches with BOTH `stdout` and `stderr`, real production transports (`rsync`, `curl --config`, `jq`), NO toy fixtures or string-grep tests, plus 5x repeatability for any timing/fs-ordering tests.\n\n" +
		"After reviewing the Grounding Contract, record it with:\n" +
		"  `wp loop ground --summary \"<concise verified summary>\" --contracts \"<key path:line verified contracts>\"`\n")
	c.println(b.String())
	return nil
}

func cmdLoopGround(c *cli, args []string) error {
	fs := c.flags()
	summary := fs.String("summary", "", "concise grounding `TEXT` (at least 15 chars)")
	contracts := fs.String("contracts", "", "verified literal requirements & upstream/runtime contracts (`path:line` or live probes)")
	fileFlag := fs.String("file", "", "optional `PATH` to a markdown/text grounding contract file")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	sumText := strings.TrimSpace(*summary)
	if len(sumText) < 15 {
		return errors.New("--summary must be at least 15 chars describing verified requirements and upstream checks")
	}
	contractText := strings.TrimSpace(*contracts)
	fileRel := strings.TrimSpace(*fileFlag)
	if fileRel != "" {
		b, err := os.ReadFile(fileRel) // #nosec G304 -- explicit CLI --file argument
		if err != nil {
			return fmt.Errorf("read --file %s: %w", fileRel, err)
		}
		fileBody := strings.TrimSpace(string(b))
		if len(fileBody) > 8000 {
			fileBody = fileBody[:8000] + "\n… (truncated)"
		}
		if contractText != "" {
			contractText += "\n\n" + fileBody
		} else {
			contractText = fileBody
		}
	}
	if len(contractText) < 20 {
		return errors.New("provide verified contracts via --contracts or --file (at least 20 chars with concrete file:line or runtime evidence)")
	}
	wd, _ := os.Getwd()
	sid := c.loopSessionID(wd)
	_, cur := findLoopKeyForCLI(&c.state, sid, wd, true)
	if cur == nil {
		return errors.New("no active verification loop; start one with `wp loop start` or `/ralph`")
	}
	verifiedCitations, verr := verifyGroundingContracts(contractText, cur.Top, cur.Cwd, wd)
	if verr != nil {
		return verr
	}
	var updated *sessionLoop
	err := c.updateState(func(s *State) {
		k, l := findLoopKeyForCLI(s, sid, wd, true)
		if l == nil {
			return
		}
		now := time.Now()
		l.GroundedAt = now
		l.GroundingSummary = sumText
		l.GroundingContracts = contractText
		l.GroundingFile = fileRel
		l.GroundingVerifiedCount = verifiedCitations
		l.StageNudgeKey = ""
		l.StageNudges = 0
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
	c.printf("Recorded Stage-0 grounding contract (%d verified file:line citations): %s\n", updated.GroundingVerifiedCount, updated.GroundingSummary)
	return nil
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
	if *cmdFlag != "" && (l.HumanArmed || l.AutoArmed) && inAgentShell(c) {
		return errors.New("cannot override --cmd on a protected loop from an agent shell")
	}
	checkCmd := strings.TrimSpace(*cmdFlag)
	if checkCmd == "" {
		checkCmd = l.CheckCmd
	}
	runDir, top, startHead := resolveLoopRepo(l, wd)
	dirty := top != "" && gitDirty(top)
	head := gitCurrentHead(cmpStr(top, runDir))
	if checkCmd == "" && top != "" && l.Top == "" {
		if discoveredCmd, _, _ := discoverVerifyProbe(top); discoveredCmd != "" {
			checkCmd = discoveredCmd
			_ = c.updateState(func(s *State) {
				if k, cur := findLoopKeyForCLI(s, sid, wd, true); cur != nil && cur.Top == "" {
					bindLoopRepo(cur, top, startHead)
					cur.UpdatedAt = time.Now()
					s.Loops[k] = cur
				}
			})
		}
	}

	if l.RequireDiffHygiene && head != "" {
		findings, herr := evalDiffHygiene(cmpStr(top, runDir), startHead, head)
		if herr != nil {
			return fmt.Errorf("diff-hygiene check error on HEAD %s: %w", short7(head), herr)
		}
		if len(findings) > 0 {
			_ = c.updateState(func(s *State) {
				if k, cur := findLoopKeyForCLI(s, sid, wd, true); cur != nil {
					cur.DiffHygieneBlocks++
					cur.UpdatedAt = time.Now()
					s.Loops[k] = cur
				}
			})
			for _, f := range findings {
				fmt.Fprintf(c.err, "diff-hygiene: %s\n", f.String())
			}
			return fmt.Errorf("deterministic diff-hygiene check failed (%d finding%s)", len(findings), plural(len(findings)))
		}
		if !dirty {
			_ = c.updateState(func(s *State) {
				if k, cur := findLoopKeyForCLI(s, sid, wd, true); cur != nil {
					if cur.Top == "" && top != "" {
						cur.Top = top
						if cur.StartHead == "" {
							cur.StartHead = startHead
						}
					}
					cur.LastHygieneSHA = head
					cur.UpdatedAt = time.Now()
					s.Loops[k] = cur
				}
			})
		}
		if checkCmd == "" {
			if dirty {
				c.println("Diff hygiene passed, but working tree has uncommitted changes — commit cleanly and re-run `wp loop check`.")
			} else {
				c.printf("Diff hygiene passed and pinned to HEAD %s.\n", short7(head))
			}
			return nil
		}
	}
	if checkCmd == "" {
		return errors.New("no check command configured (pass --cmd CMD or add executable .waypoint/verify)")
	}
	// Anti-tampering check: if auto-discovered .waypoint/verify was modified
	// since the loop started, refuse to let the modified probe clear the
	// gate silently without noting it.
	if *cmdFlag == "" && (l.HumanArmed || l.AutoArmed) && inAgentShell(c) && l.CheckFileRel != "" && l.CheckFileSHA256 != "" {
		curHash := fileSHA256(filepath.Join(runDir, filepath.FromSlash(l.CheckFileRel)))
		if curHash != "" && curHash != l.CheckFileSHA256 {
			return fmt.Errorf("%s was modified after this loop started; cannot self-clear the check gate with a modified probe (restore it or ask the user to confirm)", l.CheckFileRel)
		}
	}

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
		cur.LastCheckSHA = pinnedSHA
		cur.LastCheckPassed = passed && !dirty
		cur.LastCheckOutput = strings.TrimSpace(tail)
		cur.LastCheckAt = time.Now()
		cur.UpdatedAt = time.Now()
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
	focusFlag := fs.String("focus", "all", "verification focus: `all` (default), `exploit` (systems/security/upstream), `spec` (requirements/wiring/tests/lifecycle), or `final` (frontier ship-readiness & goal-alignment sign-off)")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	focus := strings.ToLower(strings.TrimSpace(*focusFlag))
	if focus == "" {
		focus = "all"
	}
	if focus != "all" && focus != "exploit" && focus != "spec" && focus != "final" {
		return c.usage("--focus must be all, exploit, spec, or final")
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
	runDir, _, startHead := resolveLoopRepo(l, wd)
	head := gitCurrentHead(runDir)
	diffStat := gitDiffStat(runDir, startHead)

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
		if startHead != "" && startHead != head {
			fmt.Fprintf(&b, " (base: `%s`)", startHead)
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "- Loop round: %d/%d\n", l.Round, l.MaxRounds)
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
	if l.GroundingSummary != "" || l.GroundingContracts != "" {
		b.WriteString("\n## Recorded Grounding Contract (Spot-Check Against Actual Source!)\n")
		if l.GroundingSummary != "" {
			sf := markdownFence(l.GroundingSummary)
			b.WriteString("### Grounding Summary\n" + sf + "\n" + l.GroundingSummary + "\n" + sf + "\n")
		}
		if l.GroundingContracts != "" {
			gf := markdownFence(l.GroundingContracts)
			b.WriteString(gf + "\n" + l.GroundingContracts + "\n" + gf + "\n")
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
	if hot := loopHotChurnFiles(l); len(hot) > 0 {
		fmt.Fprintf(&b, "\n## Architectural Churn Alert\nRepeated failed rounds touched: %s. Check whether the author is stacking band-aid patches instead of fixing the underlying canonical architecture.\n", strings.Join(hot, ", "))
	}
	b.WriteString("\n## Evaluation Rules (Anti-Proxy-Substitution & Anti-Bait-and-Switch)\n" +
		"1. **Strict read-only:** Do NOT modify tracked repository files or live production databases. Throwaway repro scripts in `/tmp` are strongly encouraged (clean up after).\n")
	switch focus {
	case "exploit":
		b.WriteString("2. **Focus — Exploit, Upstream Contracts & Systems Boundaries:** Check git freshness (`HEAD..origin/main`) on every sibling/upstream repo before citing it (prefer authoritative `/projects/...` repos over stale `$HOME` clones). Attack pinned upstream/runtime assumptions (never trust comments asserting \"verified\"), asymptotic growth/memory over 100+ runs (O(delta) vs O(N²)), pairwise state-machine transitions (`create→append→unchanged→rewrite→delete`), scalar+list JSON size-cap invariants (valid JSON under `MAX_TOOL_OUTPUT` even on 100-item pages, 30k-char scalar fields, and `1e400`/NaN — never mid-JSON slicing or skipped cursors), secret/temp-file hygiene (`umask 077`/`mktemp` on every `.env` copy — flag `> \"$tmp.2\"`, tokens on `curl` argv, or cleartext `http://` bearer transport), untrusted-input & filesystem boundaries (iterative walks with depth caps—no recursive Python `rec()`, symlinks/TOCTOU, dir-vs-file flips, 250+ char names & 4k paths, sparse/oversize payloads, U+2028/U+2029/U+0085, lone surrogates, invalid UTF-8, 5k-digit ints, deep nesting, truncated/corrupt DEFLATE streams), shell/Dockerfile traps (`done; echo` masking prior `&&` errors, `grep -q CHANGED`, `grep '401|403'` on raw JSON numbers, `2>/dev/null` dropping stderr, `curl --config` backslash/quote injection, octal `08`, missing `TZ`/env parity across `hermes`+`sandbox` containers), concurrency/temp-file leaks, and broad per-item `Exception` fault isolation (incl. `gather(return_exceptions=True)` unpacking).\n" +
			"3. **Real-producer, call-site & transport parity:** Run live `/tmp` repros against actual `origin/main` / pinned upstream libraries, schemas, `rsync`, and binaries rather than trusting toy unit tests; verify how callers invoke scripts (e.g. `bash -s < script.sh` stdin piping breaks relative `source ./helper.sh`) and match real proxy/protocol codes from sibling probes.\n")
	case "spec":
		b.WriteString("2. **Focus — Literal Requirements, Call-Site Wiring, Test Reality & Operational Lifecycle:** Check git freshness (`HEAD..origin/main`) on sibling/upstream repos before claiming anything is absent (prefer `/projects/...` repos over stale `$HOME` clones). Enumerate every requirement clause in the Original Goal and fail closed on any bait-and-switch, silent descoping, or unapproved substitution. Verify approval-gated mutations fetch and show human-verifiable target identity + before/after values (never an opaque agent-supplied ID/slug alone) and surface any documented upstream side effects (e.g. community/wiki publishing, notifications, destructive loss). Trace every new guard/policy/config from real caller entrypoints (catching dead keys, sanitization ordering bugs, unpinned config, production-scale truncation dropping primary target items, multi-container env/TZ drift between `hermes` and `sandbox`, unchecked sibling scripts).\n" +
			"3. **Anti-toy-fixture, stream-parity & lifecycle audit:** Flag any test that string-greps shell logic, skips `stderr`, substitutes `cp` for `rsync`, or uses a toy schema/mock when the real upstream producer exists locally. Verify all 5 operational lifecycle transitions (*fresh install, existing-host update incl. self-updating script traps, container/service recreate across all setup scripts, error/restart recovery, automated alerting*) and reject any README/doc claim not backed by live code.\n")
	case "final":
		b.WriteString("2. **Focus — Final Frontier Ship-Readiness & Literal User-Intent Alignment:** Inner cheap verification has already passed; your job is to catch the final 1–2 subtle Critical/High defects that fast models miss before this ships to a real user:\n" +
			"   - **Clause-by-clause User-Intent Table:** Break the Verbatim Original Goal into every explicit and implicit requirement clause and verify each is genuinely met end-to-end (zero bait-and-switch, zero silent descoping, zero unverified assumptions).\n" +
			"   - **Boundary & Library-Contract Assertions:** Probe subtle edge cases fast models miss (empty/tiny/large inputs, default/missing args, upstream behavior quirks, post-`ANALYZE` / cold-cache / config edge cases, exact return types & error contracts).\n" +
			"   - **Subtle Upstream/Domain/Runtime Blind Spots:** Audit upstream API semantics (e.g. parent/block deletion scope, pagination cursors, schema edge cases against `origin/main` or live docs), container/host environment parity (UTC vs local TZ, stdin piping `bash -s`, temp-file/secret permissions), approval UX (human-verifiable target identity + before/after values, never opaque IDs alone), and fail-closed safety boundaries.\n" +
			"   - **Ship-Readiness Bar:** Issue `VERDICT: PASS` ONLY if there are **0 Critical and 0 High** defects and you would personally merge and deploy this commit right now. Any subtle bug, secret leak, broken live probe, or unmet user expectation MUST be `VERDICT: FAIL` with exact `file:line` and repro.\n")
	default:
		b.WriteString("2. **Literal requirements traceability & git freshness (zero bait-and-switch):** Check `HEAD..origin/main` on any sibling/upstream repo before citing it. Enumerate every requirement clause in the Original Goal; fail closed if any clause was silently relabeled, substituted with compliance theater, or descoped without an approved decision request.\n" +
			"3. **Upstream & runtime contract grounding:** Verify claims about external libraries, binaries, config keys, APIs, or sibling services against actual `origin/main` or pinned source (including exhaustive cleanup/prune/bypass sweeps) — never trust code comments asserting \"verified\".\n" +
			"4. **Call-site wiring, real-producer tests & systems boundaries:** Trace every new guard, mapping, or policy from real caller entrypoints (catching dead keys, ordering bugs, unpinned config, production-scale truncation dropping target items, string-grep/toy-fixture/stdout-only tests). Execute concrete adversarial repros: O(delta) vs O(N²) growth, scalar+list JSON bounds, untrusted boundaries (symlinks/TOCTOU, dir-flip, long filenames/paths, U+2028/surrogates/invalid UTF-8/deep JSON/corrupt DEFLATE), shell traps (`grep -q CHANGED`, `2>/dev/null`, `curl --config` injection, raw JSON grep), broad per-item fault isolation, and operational lifecycle (*fresh install, existing-host update, container recreate, alerting*).\n")
	}
	b.WriteString("5. **Separate observed reality from assumptions & delivery states:** Explicitly distinguish (a) directly observed real-flow evidence, (b) unit/mock coverage, and (c) unverified dependencies; check for undecided `wp audit` rounds or stale sibling docs; never conflate `verified_local`, `pr_open`, `merged`, and `live_deployed`.\n" +
		"6. **Fail closed on any real user-facing gap:** Issue `VERDICT: PASS` ONLY if you have concrete evidence that the literal Original Goal is satisfied with zero blocking defects. Otherwise issue `VERDICT: FAIL` with exact reproduction steps and file:line evidence.\n\n" +
		"## Required Output Format\n" +
		"- `VERDICT: PASS` or `VERDICT: FAIL`\n" +
		"- `EVIDENCE:` concise bullet list of exact commands/checks run and observed results\n" +
		"- `GAPS:` concrete remaining defects or unverified real-journey gaps (or `none`)\n" +
		"- Exact recording command for the orchestrator:\n" +
		"  `wp loop record --verdict <pass|fail> --verifier-model <your-model> [--verifier-ref <thread-or-subagent-id>] --summary \"<one-line verdict>\" --evidence \"<concrete observed evidence>\" [--gaps \"<remaining gaps>\"]`\n")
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
	runDir, top, startHead := resolveLoopRepo(cur, wd)
	head := gitCurrentHead(cmpStr(top, runDir))
	if *shaFlag != "" && head != "" && !commitMatches(*shaFlag, head) {
		return fmt.Errorf("HEAD is %s, does not match --sha %s", short7(head), *shaFlag)
	}

	// Anti-gaming checks on PASS.
	if v == "pass" {
		if *selfVerify && (cur.HumanArmed || cur.AutoArmed) && inAgentShell(c) {
			return errors.New("cannot use --self-verify on a protected loop from an agent shell; run a fresh independent verifier")
		}
		if cur.RequireGrounding && cur.GroundedAt.IsZero() {
			return errors.New("cannot record PASS before Stage-0 grounding is recorded (run `wp loop ground --summary ... --contracts ...` first)")
		}
		if top != "" && gitDirty(top) {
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
		if cur.RequireCrossFamily && !*selfVerify && cur.AuthorModel != "" && !verifierSatisfiesCrossFamily(cur.AuthorModel, *verifierModel) {
			return fmt.Errorf("cannot record PASS: --verifier-model %q is in the same model family (%s) as author %q (--cross-family requires a distinct family)", *verifierModel, modelFamily(cur.AuthorModel), cur.AuthorModel)
		}
		// Never let a later PASS from one parallel verifier erase an earlier
		// unresolved FAIL on the exact same HEAD commit.
		if head != "" {
			for _, prev := range cur.History {
				if prev.Verdict == "fail" && prev.HeadSHA == head {
					return fmt.Errorf("cannot record PASS on HEAD %s: an earlier verifier (%s) already recorded FAIL on this commit; fix the gaps and commit a new HEAD before re-verifying", short7(head), cmpStr(prev.VerifierModel, "prior"))
				}
			}
		}
	}
	verifyProof := ""
	verifiedModel := ""
	if v == "pass" && (cur.RequireCrossFamily || cur.RequireFrontierSignoff) && !*selfVerify {
		var perr error
		c.stateMu.Lock()
		sessSnap := make(map[string]*sessionState, len(c.state.Sessions))
		for k, v := range c.state.Sessions {
			if v != nil {
				cp := *v
				sessSnap[k] = &cp
			}
		}
		c.stateMu.Unlock()
		verifyProof, verifiedModel, perr = verifyCrossFamilyRef(cur.AuthorModel, *verifierModel, *verifierRef, cmpStr(top, runDir), head, sessSnap)
		if perr != nil {
			return perr
		}
	}
	inStageB2 := v == "pass" && cur.RequireFrontierSignoff && !cur.NoVerifier &&
		cur.LastVerifyVerdict == "pass" && (head == "" || cur.LastVerifySHA == head) &&
		(!cur.LastFrontierPassed || (head != "" && cur.LastFrontierSHA != head))
	if inStageB2 && !*selfVerify {
		effectiveFrontier := cmpStr(verifiedModel, strings.TrimSpace(*verifierModel))
		if !verifierSatisfiesFrontierTier(cur.AuthorModel, effectiveFrontier) {
			return fmt.Errorf("cannot clear Stage B2 frontier sign-off: verified model %q is below frontier tier (TierMid+ distinct family required, e.g. gemini-4-neon, claude-sonnet, grok-4.7, or gpt-5.3-codex)", effectiveFrontier)
		}
	}

	var failedFiles []string
	if v == "fail" && head != "" {
		base := cmpStr(cur.LastRoundHead, startHead)
		failedFiles = gitChangedFiles(cmpStr(top, runDir), base, head)
		if len(failedFiles) == 0 && startHead != "" && startHead != head {
			failedFiles = gitChangedFiles(cmpStr(top, runDir), startHead, head)
		}
	}

	var updated *sessionLoop
	err := c.updateState(func(s *State) {
		k, l := findLoopKeyForCLI(s, sid, wd, true)
		if l == nil {
			return
		}
		if l.Top == "" && top != "" {
			bindLoopRepo(l, top, startHead)
		}
		now := time.Now()
		model := strings.TrimSpace(*verifierModel)
		if model == "" && *selfVerify {
			model = "self-verified"
		}
		parallelSameHeadFail := false
		if v == "fail" && head != "" && head == l.LastFailHead && model != "" {
			seenDifferent := false
			seenSame := false
			for _, prev := range l.History {
				if prev.Verdict != "fail" || prev.HeadSHA != head {
					continue
				}
				if strings.EqualFold(prev.VerifierModel, model) {
					seenSame = true
				} else if prev.VerifierModel != "" {
					seenDifferent = true
				}
			}
			parallelSameHeadFail = seenDifferent && !seenSame
		}
		recRound := l.Round
		if parallelSameHeadFail && recRound > 1 {
			recRound--
		}
		// Record the mechanically verified model when available so a spoofed
		// CLI --verifier-model cannot pollute History, status, or loop-history.jsonl
		// alongside opencode_db/llm_task_log/local_transcript proof (Audit 7123.8).
		recordedModel := cmpStr(verifiedModel, model)
		l.History = append(l.History, loopRoundRecord{
			Round:         recRound,
			HeadSHA:       head,
			Verdict:       v,
			VerifierModel: recordedModel,
			VerifierRef:   strings.TrimSpace(*verifierRef),
			Summary:       strings.TrimSpace(*summary),
			Evidence:      strings.TrimSpace(*evidence),
			Gaps:          strings.TrimSpace(*gaps),
			At:            now,
		})
		if !inStageB2 {
			l.LastVerifySHA = head
			l.LastVerifyVerdict = v
			l.LastVerifyModel = recordedModel
			l.LastVerifyRef = strings.TrimSpace(*verifierRef)
			l.LastVerifyProof = verifyProof
			l.LastVerifySummary = strings.TrimSpace(*summary)
		} else if l.LastVerifyProof == "" || l.LastVerifyProof == "declared" {
			l.LastVerifyProof = verifyProof
		}
		l.StageNudgeKey = ""
		l.StageNudges = 0
		l.UpdatedAt = now
		if v == "fail" {
			l.LastFrontierPassed = false
			if !parallelSameHeadFail {
				if head != "" && head == l.LastFailHead {
					l.NoProgressStreak++
				} else {
					l.NoProgressStreak = 1
				}
				l.LastFailHead = head
				if len(failedFiles) > 0 {
					if l.FileFailCounts == nil {
						l.FileFailCounts = map[string]int{}
					}
					for _, f := range failedFiles {
						l.FileFailCounts[f]++
					}
				}
				l.LastRoundHead = head
				l.Round++
			}
			l.Phase = "work"
		} else {
			l.NoProgressStreak = 0
			l.LastRoundHead = head
			effectiveFrontierModel := cmpStr(verifiedModel, model)
			if *selfVerify || verifierSatisfiesFrontierTier(l.AuthorModel, effectiveFrontierModel) {
				l.LastFrontierSHA = head
				l.LastFrontierPassed = true
				l.LastFrontierModel = effectiveFrontierModel
				l.LastFrontierRef = strings.TrimSpace(*verifierRef)
				l.LastFrontierProof = verifyProof
			}
			if l.RequireFrontierSignoff && !l.NoVerifier && (!l.LastFrontierPassed || (head != "" && l.LastFrontierSHA != head)) {
				l.Phase = "frontier_verify"
			} else if l.RequireShip && (head == "" || l.ShippedHead != head) {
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
	if c.asJSON {
		b, _ := json.Marshal(updated)
		return c.emit(b, nil)
	}
	if v == "pass" {
		if updated.Phase == "frontier_verify" {
			c.printf("Recorded inner PASS on HEAD %s (verifier: %s). Next: run ONE final frontier-tier verification (`wp loop verify-prompt --focus final`) with a TierMid+ distinct-family model (via `delegate_task` with `gemini-4-neon`/`claude-sonnet-5-6`/`gpt-5.3-codex`, OR OpenCode `subagent` with explicit `model: \"opencode-go/gpt-6-luna\"` — do NOT omit `model` or reuse same-family) and record its verdict.\n", short7(head), cmpStr(updated.LastVerifyModel, "self"))
			return nil
		}
		c.printf("Recorded PASS on HEAD %s (verifier: %s).\n", short7(head), cmpStr(updated.LastVerifyModel, "self"))
		if updated.Phase == "ship" {
			c.println("Next: ship cleanly via `wp ship`.")
		}
		return nil
	}
	c.printf("Recorded FAIL on HEAD %s — advancing to round %d/%d.\n", short7(head), updated.Round, updated.MaxRounds)
	if updated.NoProgressStreak >= 2 {
		c.println("Stall warning: 2+ failed rounds on the same HEAD — diagnose root architectural cause before patching again.")
	}
	if hot := loopHotChurnFiles(updated); len(hot) > 0 {
		c.printf("Architectural churn warning (%s): stop patching symptoms across commits — unify into one canonical design with property/integration tests.\n", strings.Join(hot, ", "))
	}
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
		if _, active := findLoopKeyForCLI(&c.state, sid, wd, true); active != nil && (active.HumanArmed || active.AutoArmed) {
			return errors.New("cannot stop a protected loop from an agent shell; ask the user to type `/ralph stop` or run `wp loop stop` directly")
		}
	}
	stopped := c.stopLoop(sid, wd, false)
	if stopped == nil {
		c.println("No active verification loop in this session/checkout.")
		return nil
	}
	c.printf("Stopped %s loop %s (round %d/%d).\n", stopped.Mode, stopped.ID, stopped.Round, stopped.MaxRounds)
	return nil
}
