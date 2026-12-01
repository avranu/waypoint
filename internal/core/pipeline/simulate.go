package pipeline

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// The simulator's input caps are request-size guards, not measurements of
// real changes: each bounds the work one dry-run may ask of the server, which
// parses the whole diff and glob-matches every path in memory, and all of
// them together stay under the API's 4 MiB request body cap (audit 2603.29).
// A change past them is better reviewed in parts than dry-run in one go.
const (
	maxSimulatePaths   = 500
	maxSimulatePathLen = 512
	// maxSimulateTotalPathBytes bounds the paths list as a whole, so 500
	// paths of 512 bytes each can't add up to a quarter-megabyte request.
	maxSimulateTotalPathBytes = 64 * 1024
	// MaxSimulateDiffBytes is the maximum unified diff size accepted by
	// SimulatePipeline and read by wp pipeline simulate --diff-file.
	MaxSimulateDiffBytes = 256 * 1024
	// MaxSimulateRound is the maximum review round accepted by
	// SimulatePipeline: the highest loop.max_rounds an override may set, as
	// no loop gets past it.
	MaxSimulateRound = MaxLoopRounds
)

// SimulateInput describes a hypothetical change and review context to dry-run
// against a project/repo's resolved quality pipeline (WP-2078).
type SimulateInput struct {
	Repo      string          `json:"repo,omitempty"`
	Overrides *ConfigOverride `json:"overrides,omitempty"`
	Paths     []string        `json:"paths,omitempty"`
	Diff      string          `json:"diff,omitempty"`
	Stakes    string          `json:"stakes,omitempty"`     // high | elevated | normal | unknown (default unknown)
	Round     int             `json:"round,omitempty"`      // 1-based review round (default 1)
	HumanTask *bool           `json:"human_task,omitempty"` // default true
}

// SimulatedPreTaskStep reports whether one pre-task step is enabled and any
// runtime precondition governing whether it executes for a given task.
type SimulatedPreTaskStep struct {
	ID            string `json:"id"`
	Label         string `json:"label"`
	Kind          string `json:"kind"`
	Phase         string `json:"phase"`
	Enabled       bool   `json:"enabled"`
	Blocking      bool   `json:"blocking,omitempty"`
	WillRun       bool   `json:"will_run"`
	SkipReason    string `json:"skip_reason,omitempty"`
	Condition     string `json:"condition,omitempty"`
	Source        string `json:"source"`
	TimeoutSec    int    `json:"timeout_sec,omitempty"`
	CommandSHA256 string `json:"command_sha256,omitempty"`
}

// SimulatedDeterministicGate reports whether one zero-token gate runs and
// whether the simulated diff/paths would trigger its evaluator or heuristic.
type SimulatedDeterministicGate struct {
	ID            string   `json:"id"`
	Label         string   `json:"label"`
	Mode          string   `json:"mode"`
	WillRun       bool     `json:"will_run"`
	SkipReason    string   `json:"skip_reason,omitempty"`
	TriggeredHint string   `json:"triggered_hint,omitempty"`
	Source        string   `json:"source"`
	UIGlobs       []string `json:"ui_globs,omitempty"`
}

// SimulatedCheck reports whether one LLM panel check runs for the simulated
// diff, round, and task author.
type SimulatedCheck struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	Tier       string `json:"tier"`
	Expanded   bool   `json:"expanded,omitempty"`
	EveryRound bool   `json:"every_round"`
	HumanOnly  bool   `json:"human_only,omitempty"`
	Model      string `json:"model"`
	JudgeModel string `json:"judge_model,omitempty"`
	WillRun    bool   `json:"will_run"`
	SkipReason string `json:"skip_reason,omitempty"`
	Source     string `json:"source"`
}

// SimulatedCouncil reports whether the multi-model adversarial council
// activates for the simulated stakes tier and round.
type SimulatedCouncil struct {
	Enabled              bool              `json:"enabled"`
	WillRun              bool              `json:"will_run"`
	SkipReason           string            `json:"skip_reason,omitempty"`
	Families             []string          `json:"families"`
	FamilyTargets        map[string]string `json:"family_targets,omitempty"`
	TriggerStakes        []string          `json:"trigger_stakes"`
	FirstRoundOnly       bool              `json:"first_round_only"`
	MaxConcurrentGateway int               `json:"max_concurrent_gateway"`
	ReportOpenLLMs       bool              `json:"report_openllms"`
	Source               string            `json:"source"`
	// FamilyCaveat, set when the council runs, says that Families is what
	// the config asks for: at run time a family is skipped when it has no
	// runnable target, gateway or runner, or waits past the gateway cap
	// (audit 2603.9). A dry-run can't see those.
	FamilyCaveat string `json:"family_caveat,omitempty"`
}

// CouncilFamilyCaveat is SimulatedCouncil.FamilyCaveat's text.
const CouncilFamilyCaveat = "configured families; at run time a family with no runnable target, gateway or runner, or over max_concurrent_gateway, is skipped"

// SimulateCounts summarizes active vs skipped blocks across all phases.
type SimulateCounts struct {
	PreTaskActive      int `json:"pre_task_active"`
	PreTaskTotal       int `json:"pre_task_total"`
	DeterministicBlock int `json:"deterministic_block"`
	DeterministicWarn  int `json:"deterministic_warn"`
	DeterministicOff   int `json:"deterministic_off"`
	ChecksActive       int `json:"checks_active"`
	ChecksSkipped      int `json:"checks_skipped"`
	CouncilFamilies    int `json:"council_families"`
}

// SimulateResult is returned by POST /api/v1/projects/{key}/pipeline/simulate.
// Source is one of system | user | project | repo | draft (when unsaved
// Overrides are previewed).
type SimulateResult struct {
	Repo          string                       `json:"repo,omitempty"`
	Source        string                       `json:"source"`
	Stakes        string                       `json:"stakes"`
	Round         int                          `json:"round"`
	HumanTask     bool                         `json:"human_task"`
	DiffProfile   DiffProfile                  `json:"diff_profile"`
	PreTask       []SimulatedPreTaskStep       `json:"pre_task"`
	Deterministic []SimulatedDeterministicGate `json:"deterministic"`
	Checks        []SimulatedCheck             `json:"checks"`
	Council       SimulatedCouncil             `json:"council"`
	Loop          LoopPolicy                   `json:"loop"`
	// LoopEnded is true when Round is past Loop.MaxRounds: the review loop
	// stops at its cap, so no panel check or council runs in that round
	// (audit 2603.8).
	LoopEnded  bool             `json:"loop_ended,omitempty"`
	Aggregator AggregatorConfig `json:"aggregator"`
	Counts     SimulateCounts   `json:"counts"`
}

// SimulatePipeline evaluates the effective pipeline (optionally with unsaved
// draft overrides applied to the active scope) against custom changed paths,
// unified diff, stakes tier, review round, and task author without modifying
// any stored state (WP-2078).
func (s *Service) SimulatePipeline(ctx context.Context, actor *kernel.Actor, projectKey string, in SimulateInput) (*SimulateResult, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	pid, err := s.roles.ProjectIDByKey(ctx, projectKey)
	if err != nil {
		return nil, err
	}
	if err := s.roles.RequireRead(ctx, actor, pid); err != nil {
		return nil, err
	}
	if len(in.Paths) > maxSimulatePaths {
		return nil, kernel.Invalid("too many paths (%d; max %d)", len(in.Paths), maxSimulatePaths)
	}
	totalPathBytes := 0
	for _, p := range in.Paths {
		if len(p) > maxSimulatePathLen {
			return nil, kernel.Invalid("path exceeds max length (%d bytes)", maxSimulatePathLen)
		}
		totalPathBytes += len(p)
		if totalPathBytes > maxSimulateTotalPathBytes {
			return nil, kernel.Invalid("paths payload exceeds max size (%d bytes)", maxSimulateTotalPathBytes)
		}
	}
	if len(in.Diff) > MaxSimulateDiffBytes {
		return nil, kernel.Invalid("diff is too large (%d bytes; max %d)", len(in.Diff), MaxSimulateDiffBytes)
	}
	if in.Diff != "" {
		diffFiles := ParseDiffFiles(in.Diff, nil)
		distinct := make(map[string]struct{}, len(diffFiles)+len(in.Paths))
		for _, p := range in.Paths {
			if norm := cleanDiffPath(p); norm != "" {
				distinct[norm] = struct{}{}
			}
		}
		for _, df := range diffFiles {
			if len(df.Path) > maxSimulatePathLen {
				return nil, kernel.Invalid("diff file path exceeds max length (%d bytes)", maxSimulatePathLen)
			}
			if norm := cleanDiffPath(df.Path); norm != "" {
				distinct[norm] = struct{}{}
			}
		}
		if len(distinct) > maxSimulatePaths {
			return nil, kernel.Invalid("too many files in diff + paths (max %d)", maxSimulatePaths)
		}
	}
	round := in.Round
	if round <= 0 {
		round = 1
	}
	if round > MaxSimulateRound {
		return nil, kernel.Invalid("round must be between 1 and %d", MaxSimulateRound)
	}
	stakes := strings.ToLower(strings.TrimSpace(in.Stakes))
	if stakes == "" {
		stakes = "unknown"
	}
	if stakes == "all" || !knownTriggerStakes[stakes] {
		return nil, kernel.Invalid("stakes must be high, elevated, normal, or unknown")
	}
	humanTask := true
	if in.HumanTask != nil {
		humanTask = *in.HumanTask
	}

	normRepo := NormalizeRepo(in.Repo)
	res, err := s.st.Resolve(ctx, actor.ID(), pid, normRepo)
	if err != nil {
		return nil, err
	}

	eff := res.Effective
	prov := res.Provenance
	source := res.Source

	if in.Overrides != nil {
		if err := ValidateOverride(*in.Overrides); err != nil {
			return nil, err
		}
		cleaned := CleanOverride(*in.Overrides)
		projOv := res.ProjectOverride
		repoOv := res.RepoOverride
		if normRepo == "" {
			projOv = cleaned
		} else {
			repoOv = cleaned
		}
		eff, prov = Merge(res.UserDefaults, projOv, repoOv)
		source = "draft"
	}
	// A dry-run never needs a custom command's text, only its digest; blank
	// it here as GetPipeline does for readers, so no future field of the
	// result can carry it (audit 2603.21).
	eff.PreTask = slices.Clone(eff.PreTask)
	for i := range eff.PreTask {
		eff.PreTask[i].Command = ""
	}

	return SimulateConfig(eff, prov, SimulateOptions{
		Repo:      normRepo,
		Source:    source,
		Paths:     in.Paths,
		Diff:      in.Diff,
		Stakes:    stakes,
		Round:     round,
		HumanTask: humanTask,
	}), nil
}

// SimulateOptions holds normalized inputs for SimulateConfig.
type SimulateOptions struct {
	Repo      string
	Source    string
	Paths     []string
	Diff      string
	Stakes    string
	Round     int
	HumanTask bool
}

// SimulateConfig runs a pure, stateless dry-run against a resolved Config and
// LayerProvenance using ClassifyDiff, ScanSecrets, scanDiffHygiene,
// Runs/GatedOff, AppliesToDiff, HumanOnly, and ShouldRunMultiModel. Because a
// dry-run has no live run history or stored issue domains, once-per-run checks
// on round > 1 assume round 1 answered them (the live panel, roundHelpers,
// skips a once-per-run check only when a recorded run of it exists, so a
// round-1 check that errored or was skipped runs again there), and domains
// are derived solely from the supplied paths/diff.
func SimulateConfig(eff Config, prov LayerProvenance, opts SimulateOptions) *SimulateResult {
	round := opts.Round
	if round <= 0 {
		round = 1
	}
	stakes := strings.ToLower(strings.TrimSpace(opts.Stakes))
	if stakes == "" {
		stakes = "unknown"
	}

	uiGlobs := eff.Deterministic["ui_screenshots"].UIGlobs
	prof := ClassifyDiff(opts.Paths, opts.Diff, "", uiGlobs)
	loopEnded := eff.Loop.MaxRounds > 0 && round > eff.Loop.MaxRounds
	loopEndedReason := fmt.Sprintf("review loop ends at max_rounds %d (round %d)", eff.Loop.MaxRounds, round)

	out := &SimulateResult{
		Repo:          opts.Repo,
		Source:        cmp.Or(opts.Source, SourceSystem),
		Stakes:        stakes,
		Round:         round,
		HumanTask:     opts.HumanTask,
		DiffProfile:   prof,
		PreTask:       make([]SimulatedPreTaskStep, 0, len(eff.PreTask)),
		Deterministic: make([]SimulatedDeterministicGate, 0, len(KnownDeterministicChecks())),
		Checks:        make([]SimulatedCheck, 0, len(KnownChecks())),
		Loop:          eff.Loop,
		LoopEnded:     loopEnded,
		Aggregator:    eff.Aggregator,
	}

	for _, blk := range eff.PreTask {
		step := SimulatedPreTaskStep{
			ID:            blk.ID,
			Label:         cmp.Or(blk.Label, blk.ID),
			Kind:          blk.Kind,
			Phase:         blk.EffectivePhase(),
			Enabled:       blk.Enabled,
			Blocking:      blk.Blocking,
			WillRun:       blk.Enabled,
			Source:        cmp.Or(blk.Source, prov.PreTask[blk.ID], SourceSystem),
			TimeoutSec:    blk.TimeoutSec,
			CommandSHA256: blk.CommandSHA256,
		}
		if !blk.Enabled {
			step.SkipReason = "disabled"
		} else {
			out.Counts.PreTaskActive++
			step.Condition = preTaskCondition(blk)
		}
		out.Counts.PreTaskTotal++
		out.PreTask = append(out.PreTask, step)
	}

	for _, dm := range KnownDeterministicChecks() {
		d, ok := eff.Deterministic[dm.ID]
		mode := dm.DefaultMode
		if ok && d.Mode != "" {
			mode = d.Mode
		}
		gate := SimulatedDeterministicGate{
			ID:      dm.ID,
			Label:   dm.Label,
			Mode:    mode,
			WillRun: mode != ModeOff,
			Source:  cmp.Or(prov.Deterministic[dm.ID], SourceSystem),
			UIGlobs: slices.Clone(d.UIGlobs),
		}
		switch mode {
		case ModeBlock:
			out.Counts.DeterministicBlock++
		case ModeWarn:
			out.Counts.DeterministicWarn++
		default:
			out.Counts.DeterministicOff++
			gate.SkipReason = "mode off"
		}
		if gate.WillRun {
			gate.TriggeredHint = deterministicHint(dm.ID, prof, opts.Diff)
		}
		out.Deterministic = append(out.Deterministic, gate)
	}

	for _, meta := range KnownChecks() {
		chk := eff.Checks[meta.ID]
		judgeModel := ""
		if meta.Tier == TierTwoStage || meta.Tier == TierProposeJudge {
			judgeModel = cmp.Or(chk.JudgeModel, meta.DefaultJudgeModel)
		}
		sc := SimulatedCheck{
			ID:         meta.ID,
			Label:      meta.Label,
			Tier:       meta.Tier,
			Expanded:   meta.Expanded,
			EveryRound: meta.EveryRound,
			HumanOnly:  meta.HumanOnly,
			Model:      cmp.Or(chk.Model, meta.DefaultModel),
			JudgeModel: judgeModel,
			Source:     cmp.Or(prov.Checks[meta.ID], SourceSystem),
		}
		switch {
		case !chk.Enabled:
			sc.SkipReason = "disabled"
		case eff.GatedOff(meta.ID):
			sc.SkipReason = "expanded checks off"
		case loopEnded:
			sc.SkipReason = loopEndedReason
		case round > 1 && !meta.EveryRound:
			sc.SkipReason = fmt.Sprintf("once per run (assumes answered in round 1; round %d)", round)
		case !prof.Unknown && !meta.AppliesToDiff(prof.DiffType):
			sc.SkipReason = fmt.Sprintf("skipped for %s diff", prof.DiffType)
		case meta.HumanOnly && !opts.HumanTask:
			sc.SkipReason = "human-filed tasks only"
		default:
			sc.WillRun = true
		}
		if sc.WillRun {
			out.Counts.ChecksActive++
		} else {
			out.Counts.ChecksSkipped++
		}
		out.Checks = append(out.Checks, sc)
	}

	mm := eff.MultiModel
	councilRuns := !loopEnded && mm.ShouldRunMultiModel(stakes, round)
	council := SimulatedCouncil{
		Enabled:              mm.Enabled,
		WillRun:              councilRuns,
		Families:             slices.Clone(mm.Families),
		FamilyTargets:        maps.Clone(mm.FamilyTargets),
		TriggerStakes:        slices.Clone(mm.TriggerStakes),
		FirstRoundOnly:       mm.FirstRoundOnly,
		MaxConcurrentGateway: mm.MaxConcurrentGateway,
		ReportOpenLLMs:       mm.ReportOpenLLMs,
		Source:               cmp.Or(prov.MultiModel, SourceSystem),
	}
	if !councilRuns {
		switch {
		case !mm.Enabled:
			council.SkipReason = "council disabled"
		case len(mm.Families) < 2:
			council.SkipReason = "requires at least 2 model families"
		case loopEnded:
			council.SkipReason = loopEndedReason
		case mm.FirstRoundOnly && round > 1:
			council.SkipReason = fmt.Sprintf("first round only (round %d)", round)
		default:
			council.SkipReason = fmt.Sprintf("stakes %q not in [%s]", stakes, strings.Join(mm.TriggerStakes, ", "))
		}
	} else {
		out.Counts.CouncilFamilies = len(mm.Families)
		council.FamilyCaveat = CouncilFamilyCaveat
	}
	out.Council = council
	return out
}

func preTaskCondition(blk PreTaskBlock) string {
	switch blk.Kind {
	case PreTaskStackBase:
		return "conditional: skips if no open stacked PR is found on an attached repo"
	case PreTaskPrepRefresh:
		hours := blk.StaleHours
		if hours <= 0 {
			hours = defaultPrepStaleHours
		}
		return fmt.Sprintf("conditional: runs only when auto-prep is enabled and task prep is missing, stale (>%dh), or task text changed", hours)
	case PreTaskCustomCommand:
		return "conditional: requires active project-owner author, editor+ caller, attached repo, and local runner digest trust"
	default:
		return ""
	}
}

// unscannedAddedDiffLines returns how many raw '+' added lines in diff were
// not consumed by parseDiffHunks (e.g. when a pasted diff has an @@ header
// whose +count is shorter than its body, audit 2590.2, or a file section with
// no "+++ " header, 2603.7). A "+++ " line is a file header only right after a
// "--- " line, as git writes them; any other is an added line whose text
// starts with "++" (2603.6).
func unscannedAddedDiffLines(diff string, hunks []diffHunk) int {
	rawAdded := 0
	prevOld := false
	for _, line := range strings.Split(diff, "\n") {
		isHeader := prevOld && (strings.HasPrefix(line, "+++ ") || line == "+++")
		if strings.HasPrefix(line, "+") && !isHeader {
			rawAdded++
		}
		prevOld = strings.HasPrefix(line, "--- ")
	}
	parsedAdded := 0
	for _, h := range hunks {
		parsedAdded += len(h.added)
	}
	if rawAdded > parsedAdded {
		return rawAdded - parsedAdded
	}
	return 0
}

func deterministicHint(id string, prof DiffProfile, diff string) string {
	hasDiff := strings.TrimSpace(diff) != ""
	var hunks []diffHunk
	unscanned := 0
	if hasDiff {
		hunks = parseDiffHunks(diff)
		unscanned = unscannedAddedDiffLines(diff, hunks)
	}
	hasHunks := len(hunks) > 0
	switch id {
	case "secrets":
		if hasDiff {
			if !hasHunks {
				return "supplied diff has no unified hunk headers (+++ / @@); paste a full git diff to run secret scan"
			}
			if findings := ScanSecrets(diff); len(findings) > 0 {
				return fmt.Sprintf("would flag %d potential secret(s): %s", len(findings), findings[0].Rule)
			}
			if unscanned > 0 {
				return fmt.Sprintf("0 secret findings in scanned hunks, but %d added line(s) were outside any parsed hunk (an @@ line count short or missing, or a file section without a +++ header)", unscanned)
			}
			return "clean on supplied diff (0 secret findings)"
		}
		return "scans added diff lines when a unified diff is supplied"
	case "diff_hygiene":
		if !prof.Unknown && (prof.DiffType == DiffDocsOnly || prof.DiffType == DiffConfigOnly) {
			return fmt.Sprintf("%s diff — skipped by hygiene scanner", prof.DiffType)
		}
		if hasDiff {
			if !hasHunks {
				return "supplied diff has no unified hunk headers (+++ / @@); paste a full git diff to run hygiene scan"
			}
			if findings := scanDiffHygiene(diff); len(findings) > 0 {
				return fmt.Sprintf("would flag %d hygiene finding(s): %s", len(findings), findings[0].Rule)
			}
			if unscanned > 0 {
				return fmt.Sprintf("0 hygiene findings in scanned hunks, but %d added line(s) were outside any parsed hunk (an @@ line count short or missing, or a file section without a +++ header)", unscanned)
			}
			return "clean on supplied diff (0 hygiene findings)"
		}
		return "scans added code/test lines when a unified diff is supplied"
	case "ui_screenshots":
		if prof.RenderedUI {
			return fmt.Sprintf("triggered by %d rendered UI file(s)", len(prof.UIFiles))
		}
		if prof.Unknown {
			return "provide changed paths or a diff to test UI glob matching"
		}
		return "no rendered UI files matched"
	case "targeted_tests":
		if len(prof.CodeFiles) > 0 || len(prof.TestFiles) > 0 {
			return fmt.Sprintf("verifies passing test evidence for %d code and %d test file(s)", len(prof.CodeFiles), len(prof.TestFiles))
		}
		if prof.Unknown {
			return "verifies passing test evidence for changed code/test packages"
		}
		return "no code or test files changed"
	case "test_coverage_delta":
		if !prof.Unknown && len(prof.CodeFiles) == 0 {
			return "no production code files changed"
		}
		if len(prof.NewCodeFiles) > 0 && len(prof.TestFiles) == 0 {
			return fmt.Sprintf("flags %d new code file(s) without test changes", len(prof.NewCodeFiles))
		}
		if prof.AddedCodeLines >= coverageDeltaLineThreshold && len(prof.TestFiles) == 0 {
			return fmt.Sprintf("flags %d added code lines without test changes", prof.AddedCodeLines)
		}
		if len(prof.TestFiles) > 0 {
			return fmt.Sprintf("satisfied (%d test file(s) included)", len(prof.TestFiles))
		}
		return fmt.Sprintf("flags new production files or >=%d added code lines without tests", coverageDeltaLineThreshold)
	default:
		return ""
	}
}
