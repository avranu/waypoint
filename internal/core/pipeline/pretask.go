package pipeline

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	defaultPreTaskTimeoutSec = 120
	minPreTaskTimeoutSec     = 5
	maxPreTaskTimeoutSec     = 600
	defaultPrepStaleHours    = 24
	minPrepStaleHours        = 1
	maxPrepStaleHours        = 720
	maxCustomPreTaskBlocks   = 16
	maxCustomCommandLen      = 2000
)

// The bounds of a pre-task step's timeout_sec, and its default, for the
// runner that enforces them.
const (
	DefaultPreTaskTimeoutSec = defaultPreTaskTimeoutSec
	MinPreTaskTimeoutSec     = minPreTaskTimeoutSec
	MaxPreTaskTimeoutSec     = maxPreTaskTimeoutSec
)

// DefaultPrepStaleHours is how old a task prep may grow before prep_refresh
// redoes it, when the step doesn't say.
const DefaultPrepStaleHours = defaultPrepStaleHours

var customBlockIDRE = lazyre.New(`^[a-z0-9][a-z0-9_-]{0,47}$`)

// KnownPreTaskBlocks returns the catalog of built-in pre-task steps executed
// before an agent starts working on a task (WP-2075).
func KnownPreTaskBlocks() []PreTaskBlockMeta {
	return []PreTaskBlockMeta{
		{
			ID:                PreTaskGitSync,
			Kind:              PreTaskGitSync,
			Label:             "Git Fetch & Prune",
			DefaultPhase:      PreTaskPhasePreLaunch,
			DefaultEnabled:    true,
			DefaultTimeoutSec: defaultPreTaskTimeoutSec,
			Description:       "Fetches latest origin refs and prunes stale remote branches before creating the task worktree.",
		},
		{
			ID:                PreTaskStackBase,
			Kind:              PreTaskStackBase,
			Label:             "Stack Base Detection",
			DefaultPhase:      PreTaskPhasePreLaunch,
			DefaultEnabled:    true,
			DefaultTimeoutSec: 30,
			Description:       "Detects open blocking, parent, or followed PRs and starts the task worktree on that branch so work stacks instead of colliding.",
		},
		{
			ID:                PreTaskPrepRefresh,
			Kind:              PreTaskPrepRefresh,
			Label:             "Task Prep Refresh",
			DefaultPhase:      PreTaskPhasePostWorktree,
			DefaultEnabled:    true,
			DefaultStaleHours: defaultPrepStaleHours,
			DefaultTimeoutSec: defaultPreTaskTimeoutSec,
			Description:       "Refreshes task preplanning bundles from the fresh worktree when missing, outdated after edits, or older than the staleness limit.",
		},
		{
			ID:                PreTaskContextMetrics,
			Kind:              PreTaskContextMetrics,
			Label:             "Code Index Refresh",
			DefaultPhase:      PreTaskPhasePostWorktree,
			DefaultEnabled:    true,
			DefaultTimeoutSec: defaultPreTaskTimeoutSec,
			Description:       "Updates the task worktree's code index so briefs, hotspots, and symbol lookups reflect the latest commits.",
		},
	}
}

var knownPreTaskSet = func() map[string]PreTaskBlockMeta {
	m := make(map[string]PreTaskBlockMeta)
	for _, b := range KnownPreTaskBlocks() {
		m[b.ID] = b
	}
	return m
}()

// IsBuiltInPreTask reports whether id is a built-in pre-task block ID.
func IsBuiltInPreTask(id string) bool {
	_, ok := knownPreTaskSet[id]
	return ok
}

// CommandDigest returns the canonical SHA-256 hex digest of a custom pre-task
// command, used to pin local runner trust to exact command text (WP-2075, C2).
func CommandDigest(cmd string) string {
	norm := strings.TrimSpace(cmd)
	if norm == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:])
}

// ValidPreTaskVerdict reports whether v is an accepted pre-task run verdict.
func ValidPreTaskVerdict(v string) bool {
	switch v {
	case VerdictPass, VerdictWarn, VerdictFail, VerdictSkipped, VerdictError:
		return true
	}
	return false
}

// DefaultPreTaskBlocks returns the system-default pre-task block list.
func DefaultPreTaskBlocks() []PreTaskBlock {
	meta := KnownPreTaskBlocks()
	out := make([]PreTaskBlock, 0, len(meta))
	for _, m := range meta {
		out = append(out, PreTaskBlock{
			ID:         m.ID,
			Kind:       m.Kind,
			Label:      m.Label,
			Phase:      m.DefaultPhase,
			Enabled:    m.DefaultEnabled,
			Blocking:   false,
			StaleHours: m.DefaultStaleHours,
			TimeoutSec: m.DefaultTimeoutSec,
			Source:     SourceSystem,
		})
	}
	return out
}

// ValidatePreTaskOverrides validates built-in pre-task overrides and custom commands.
func ValidatePreTaskOverrides(ov ConfigOverride, allowCustom bool) error {
	if len(ov.PreTask) > 32 {
		return kernel.Invalid("too many pre-task overrides (%d; max 32)", len(ov.PreTask))
	}
	for id, p := range ov.PreTask {
		if _, ok := knownPreTaskSet[id]; !ok {
			return kernel.Invalid("unknown pre-task block %q", id)
		}
		if p.StaleHours != nil {
			if id != PreTaskPrepRefresh {
				return kernel.Invalid("stale_hours is only supported on %q, not %q", PreTaskPrepRefresh, id)
			}
			if *p.StaleHours < minPrepStaleHours || *p.StaleHours > maxPrepStaleHours {
				return kernel.Invalid("stale_hours for %q must be between %d and %d", id, minPrepStaleHours, maxPrepStaleHours)
			}
		}
		if p.TimeoutSec != nil {
			if *p.TimeoutSec < minPreTaskTimeoutSec || *p.TimeoutSec > maxPreTaskTimeoutSec {
				return kernel.Invalid("timeout_sec for %q must be between %d and %d", id, minPreTaskTimeoutSec, maxPreTaskTimeoutSec)
			}
		}
	}
	if len(ov.CustomPreTask) > 0 && !allowCustom {
		return kernel.Invalid("custom pre-task commands must be configured at project or repository scope, not user defaults")
	}
	if len(ov.CustomPreTask) > maxCustomPreTaskBlocks {
		return kernel.Invalid("too many custom pre-task commands (%d; max %d)", len(ov.CustomPreTask), maxCustomPreTaskBlocks)
	}
	seen := make(map[string]bool, len(ov.CustomPreTask))
	for _, c := range ov.CustomPreTask {
		id := strings.TrimSpace(c.ID)
		if !customBlockIDRE.MatchString(id) {
			return kernel.Invalid("invalid custom pre-task ID %q: must start with lowercase letter/digit and use only [a-z0-9_-] (max 48 chars)", c.ID)
		}
		if IsBuiltInPreTask(id) {
			return kernel.Invalid("custom pre-task ID %q conflicts with a built-in pre-task block", id)
		}
		if seen[id] {
			return kernel.Invalid("duplicate custom pre-task ID %q", id)
		}
		seen[id] = true

		phase := strings.TrimSpace(c.Phase)
		if phase != "" && phase != PreTaskPhasePreLaunch && phase != PreTaskPhasePostWorktree {
			return kernel.Invalid("invalid phase %q for custom pre-task %q: must be %q or %q", c.Phase, id, PreTaskPhasePreLaunch, PreTaskPhasePostWorktree)
		}
		cmd := strings.TrimSpace(c.Command)
		if cmd == "" {
			return kernel.Invalid("custom pre-task %q requires a non-empty command", id)
		}
		if len(cmd) > maxCustomCommandLen {
			return kernel.Invalid("custom pre-task %q command exceeds %d characters", id, maxCustomCommandLen)
		}
		if strings.ContainsRune(cmd, 0) {
			return kernel.Invalid("custom pre-task %q command cannot contain NUL bytes", id)
		}
		if c.TimeoutSec != 0 && (c.TimeoutSec < minPreTaskTimeoutSec || c.TimeoutSec > maxPreTaskTimeoutSec) {
			return kernel.Invalid("timeout_sec for custom pre-task %q must be between %d and %d", id, minPreTaskTimeoutSec, maxPreTaskTimeoutSec)
		}
	}
	return nil
}

func cleanPreTaskOverrides(ov ConfigOverride) (map[string]PreTaskBlockOverride, []CustomPreTaskCommand) {
	var cleanPre map[string]PreTaskBlockOverride
	if len(ov.PreTask) > 0 {
		m := make(map[string]PreTaskBlockOverride)
		for id, p := range ov.PreTask {
			var entry PreTaskBlockOverride
			if p.Enabled != nil {
				v := *p.Enabled
				entry.Enabled = &v
			}
			if p.Blocking != nil {
				v := *p.Blocking
				entry.Blocking = &v
			}
			if p.StaleHours != nil {
				v := *p.StaleHours
				entry.StaleHours = &v
			}
			if p.TimeoutSec != nil {
				v := *p.TimeoutSec
				entry.TimeoutSec = &v
			}
			if entry.Enabled != nil || entry.Blocking != nil || entry.StaleHours != nil || entry.TimeoutSec != nil {
				m[id] = entry
			}
		}
		if len(m) > 0 {
			cleanPre = m
		}
	}
	var cleanCustom []CustomPreTaskCommand
	if len(ov.CustomPreTask) > 0 {
		cleanCustom = make([]CustomPreTaskCommand, 0, len(ov.CustomPreTask))
		for _, c := range ov.CustomPreTask {
			phase := strings.TrimSpace(c.Phase)
			if phase == "" {
				phase = PreTaskPhasePostWorktree
			}
			cleanCustom = append(cleanCustom, CustomPreTaskCommand{
				ID:         strings.TrimSpace(c.ID),
				Label:      strings.TrimSpace(c.Label),
				Phase:      phase,
				Command:    strings.TrimSpace(c.Command),
				Enabled:    c.Enabled,
				Blocking:   c.Blocking,
				TimeoutSec: c.TimeoutSec,
			})
		}
	}
	return cleanPre, cleanCustom
}

func mergePreTask(userOv, projectOv, repoOv ConfigOverride) ([]PreTaskBlock, map[string]string) {
	blocks := DefaultPreTaskBlocks()
	idx := make(map[string]int, len(blocks))
	prov := make(map[string]string, len(blocks))
	for i, b := range blocks {
		idx[b.ID] = i
		prov[b.ID] = SourceSystem
	}

	applyBuiltIn := func(source string, ov ConfigOverride) {
		for id, p := range ov.PreTask {
			i, ok := idx[id]
			if !ok {
				continue
			}
			changed := false
			if p.Enabled != nil {
				blocks[i].Enabled = *p.Enabled
				changed = true
			}
			if p.Blocking != nil {
				blocks[i].Blocking = *p.Blocking
				changed = true
			}
			if p.StaleHours != nil && id == PreTaskPrepRefresh {
				blocks[i].StaleHours = *p.StaleHours
				changed = true
			}
			if p.TimeoutSec != nil {
				blocks[i].TimeoutSec = *p.TimeoutSec
				changed = true
			}
			if changed {
				blocks[i].Source = source
				prov[id] = source
			}
		}
	}

	applyCustom := func(source string, cmds []CustomPreTaskCommand) {
		for _, c := range cmds {
			id := strings.TrimSpace(c.ID)
			cmd := strings.TrimSpace(c.Command)
			if id == "" || cmd == "" || IsBuiltInPreTask(id) {
				continue
			}
			label := strings.TrimSpace(c.Label)
			if label == "" {
				label = id
			}
			phase := strings.TrimSpace(c.Phase)
			if phase == "" {
				phase = PreTaskPhasePostWorktree
			}
			timeout := c.TimeoutSec
			if timeout <= 0 {
				timeout = defaultPreTaskTimeoutSec
			}
			blk := PreTaskBlock{
				ID:            id,
				Kind:          PreTaskCustomCommand,
				Label:         label,
				Phase:         phase,
				Enabled:       c.Enabled,
				Blocking:      c.Blocking,
				TimeoutSec:    timeout,
				Command:       cmd,
				CommandSHA256: CommandDigest(cmd),
				Source:        source,
				AuthorID:      c.AuthorID,
			}
			if existing, ok := idx[id]; ok {
				blocks[existing] = blk
			} else {
				idx[id] = len(blocks)
				blocks = append(blocks, blk)
			}
			prov[id] = source
		}
	}

	applyBuiltIn(SourceUser, userOv)
	applyBuiltIn(SourceProject, projectOv)
	applyBuiltIn(SourceRepo, repoOv)
	applyCustom(SourceProject, projectOv.CustomPreTask)
	applyCustom(SourceRepo, repoOv.CustomPreTask)

	return blocks, prov
}
