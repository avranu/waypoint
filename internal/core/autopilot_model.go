package core

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// DefaultAutopilotModel is who picks up autopilot's own sessions when the
// person hasn't chosen another model (WP-2241).
const DefaultAutopilotModel = "t3/antigravity/gemini-4-neon"

// AutopilotModelSpec is a parsed autopilot model selection.
type AutopilotModelSpec struct {
	Raw           string // canonical value: "t3/antigravity/gemini-4-neon", "claude", "claude/sonnet"
	Surface       string // "t3" or "tmux"
	Provider      string // for t3: "antigravity", "claudeAgent", "codex", "opencode", "cursor"
	CLI           string // runner CLI required: "antigravity", "claude", "codex", "opencode", "cursor"
	Model         string // model slug passed to --model (empty for plain "claude")
	QuotaPool     string // quota pool governed by this model ("claude", "antigravity:gemini", "antigravity:3p", or "")
	AgentIdentity string // claim identity for autopilot's own sessions
	Label         string // human-readable display label
}

// AutopilotModelOption is one selectable autopilot model option.
type AutopilotModelOption struct {
	Value     string `json:"value"`
	Label     string `json:"label"`
	Note      string `json:"note,omitempty"`
	Surface   string `json:"surface"`
	QuotaPool string `json:"quota_pool,omitempty"`
	Available bool   `json:"available"`
}

// AutopilotModelOptions lists what the person can pick for autopilot's task model.
type AutopilotModelOptions struct {
	DefaultModel string                 `json:"default_model"`
	T3           []AutopilotModelOption `json:"t3"`
	Tmux         []AutopilotModelOption `json:"tmux"`
}

type curatedAutopilotModel struct {
	value string
	label string
	note  string
}

var curatedT3AutopilotModels = []curatedAutopilotModel{
	{"t3/antigravity/gemini-4-neon", "Gemini 4 Neon", "Antigravity · Gemini quota"},
	{"t3/antigravity/gemini-4-carbon", "Gemini 4 Carbon", "Antigravity · Gemini quota"},
	{"t3/antigravity/gemini-4-hydrogen", "Gemini 4 Hydrogen", "Antigravity · Gemini quota"},
	{"t3/antigravity/gemini-pro-orchestrator-neon", "Orchestrator (Neon)", "Antigravity · Gemini quota"},
	{"t3/antigravity/claude-opus-5-5", "Claude Opus 5.5 (Antigravity)", "Antigravity · Claude & GPT quota"},
	{"t3/antigravity/claude-sonnet-5-5", "Claude Sonnet 5.5 (Antigravity)", "Antigravity · Claude & GPT quota"},
	{"t3/claudeAgent/claude-opus-5-6", "Claude Opus 5.6", "Claude Code quota"},
	{"t3/claudeAgent/claude-sonnet-5-6", "Claude Sonnet 5.6", "Claude Code quota"},
	{"t3/claudeAgent/claude-opus-5-5", "Claude Opus 5.5", "Claude Code quota"},
	{"t3/claudeAgent/claude-sonnet-5-5", "Claude Sonnet 5.5", "Claude Code quota"},
	{"t3/claudeAgent/claude-fable-5-2", "Claude Fable 5.2", "Claude Code quota"},
}

var curatedTmuxAutopilotModels = []curatedAutopilotModel{
	{"claude", "Claude Code (default model)", "tmux · Claude Code quota"},
	{"claude/opus", "Claude Code: Opus", "tmux · Claude Code quota"},
	{"claude/sonnet", "Claude Code: Sonnet", "tmux · Claude Code quota"},
	{"claude/haiku", "Claude Code: Haiku", "tmux · Claude Code quota"},
}

var autopilotModelLabels = func() map[string]string {
	m := map[string]string{}
	for _, x := range curatedT3AutopilotModels {
		m[x.value] = x.label + " (via T3)"
	}
	for _, x := range curatedTmuxAutopilotModels {
		m[x.value] = x.label
	}
	return m
}()

// ParseAutopilotModel parses and validates an autopilot task model string.
// Empty resolves to DefaultAutopilotModel.
//
// Supported forms:
//   - "claude" or "claude/<model>" (Claude Code in tmux)
//   - "t3/<provider>/<model>" (T3 Code thread)
func ParseAutopilotModel(raw string) (AutopilotModelSpec, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		s = DefaultAutopilotModel
	}
	low := strings.ToLower(s)
	if low == "claude" || low == "claude/default" {
		return AutopilotModelSpec{
			Raw:           "claude",
			Surface:       "tmux",
			CLI:           "claude",
			QuotaPool:     QuotaPoolClaude,
			AgentIdentity: autopilotOwnAgent,
			Label:         "Claude Code (tmux)",
		}, nil
	}
	if rest, ok := strings.CutPrefix(s, "claude/"); ok {
		model := strings.TrimSpace(rest)
		if model == "" || !modelRE.MatchString(model) {
			return AutopilotModelSpec{}, invalid("model %q is not a valid Claude model name", s)
		}
		canon := "claude/" + model
		label := autopilotModelLabels[canon]
		if label == "" {
			label = fmt.Sprintf("Claude Code: %s (tmux)", model)
		}
		return AutopilotModelSpec{
			Raw:           canon,
			Surface:       "tmux",
			CLI:           "claude",
			Model:         model,
			QuotaPool:     QuotaPoolClaude,
			AgentIdentity: autopilotOwnAgent,
			Label:         label,
		}, nil
	}
	if rest, ok := strings.CutPrefix(s, "t3/"); ok {
		prov, model, hasSlash := strings.Cut(rest, "/")
		prov = strings.TrimSpace(prov)
		model = strings.TrimSpace(model)
		if !hasSlash || prov == "" || model == "" {
			return AutopilotModelSpec{}, invalid("T3 model must be t3/<provider>/<model>, e.g. %s", DefaultAutopilotModel)
		}
		cli, canonProv, agentID, err := t3ProviderInfo(prov)
		if err != nil {
			return AutopilotModelSpec{}, err
		}
		if !modelRE.MatchString(model) {
			return AutopilotModelSpec{}, invalid("model %q is not a valid model slug", model)
		}
		canon := "t3/" + canonProv + "/" + model
		pool := quotaPoolForT3(canonProv, model)
		label := autopilotModelLabels[canon]
		if label == "" {
			label = fmt.Sprintf("%s (via T3)", model)
		}
		return AutopilotModelSpec{
			Raw:           canon,
			Surface:       "t3",
			Provider:      canonProv,
			CLI:           cli,
			Model:         model,
			QuotaPool:     pool,
			AgentIdentity: agentID,
			Label:         label,
		}, nil
	}
	return AutopilotModelSpec{}, invalid("model must be claude, claude/<model>, or t3/<provider>/<model> (e.g. %s)", DefaultAutopilotModel)
}

func t3ProviderInfo(prov string) (cli, canonProv, agentID string, err error) {
	switch strings.ToLower(prov) {
	case "antigravity", "agy":
		return "antigravity", "antigravity", "google/antigravity", nil
	case "claudeagent", "claude":
		return "claude", "claudeAgent", "anthropic/claude-code", nil
	case "codex":
		return "codex", "codex", "openai/codex", nil
	case "cursor":
		return "cursor", "cursor", "cursor/cursor-agent", nil
	case "opencode":
		return "opencode", "opencode", "opencode", nil
	}
	return "", "", "", invalid("unknown T3 provider %q (expected antigravity, claudeAgent, codex, cursor, or opencode)", prov)
}

func quotaPoolForT3(provider, model string) string {
	switch provider {
	case "claudeAgent":
		return QuotaPoolClaude
	case "antigravity":
		low := strings.ToLower(model)
		if strings.HasPrefix(low, "claude-") || strings.HasPrefix(low, "gpt-") {
			return QuotaPoolAntigravity3P
		}
		return QuotaPoolAntigravityGemini
	}
	return ""
}

// autopilotModelSpec returns the effective parsed model spec for l.
func (l AutopilotLimits) autopilotModelSpec() AutopilotModelSpec {
	spec, err := ParseAutopilotModel(valueOf(l.Model))
	if err != nil {
		spec, _ = ParseAutopilotModel(DefaultAutopilotModel)
	}
	return spec
}

// normalizeAutopilotModel canonicalizes l.Model when set.
func (l *AutopilotLimits) normalizeAutopilotModel() {
	if l.Model == nil {
		return
	}
	m := strings.TrimSpace(*l.Model)
	if m == "" {
		l.Model = nil
		return
	}
	if spec, err := ParseAutopilotModel(m); err == nil {
		m = spec.Raw
	}
	l.Model = &m
}

// AutopilotModelOptions returns the models a person can pick for autopilot tasks,
// annotated with whether any of their runners can currently launch each one.
func (s *Service) AutopilotModelOptions(ctx context.Context, a *Actor) (*AutopilotModelOptions, error) {
	if err := a.Need(PermAgentsRead); err != nil {
		return nil, err
	}
	runners, err := s.ListRunners(ctx, a, false)
	if err != nil {
		return nil, err
	}
	hasFeatureCLI := func(feature, cli string) bool {
		for _, r := range runners {
			if !r.Online || r.Owner.ID != a.ID() || !slices.Contains(r.Features, feature) {
				continue
			}
			if cli == "" {
				return true
			}
			for _, c := range r.CLIs {
				if c.Name == cli && (c.SignedIn == nil || *c.SignedIn) {
					return true
				}
			}
		}
		return false
	}
	out := &AutopilotModelOptions{
		DefaultModel: DefaultAutopilotModel,
		T3:           make([]AutopilotModelOption, 0, len(curatedT3AutopilotModels)),
		Tmux:         make([]AutopilotModelOption, 0, len(curatedTmuxAutopilotModels)),
	}
	for _, m := range curatedT3AutopilotModels {
		spec, _ := ParseAutopilotModel(m.value)
		out.T3 = append(out.T3, AutopilotModelOption{
			Value:     m.value,
			Label:     m.label,
			Note:      m.note,
			Surface:   "t3",
			QuotaPool: spec.QuotaPool,
			Available: hasFeatureCLI(FeatureAutopilotT3, spec.CLI),
		})
	}
	tmuxOK := hasFeatureCLI(FeatureAutopilotStart, "claude")
	for _, m := range curatedTmuxAutopilotModels {
		out.Tmux = append(out.Tmux, AutopilotModelOption{
			Value:     m.value,
			Label:     m.label,
			Note:      m.note,
			Surface:   "tmux",
			QuotaPool: QuotaPoolClaude,
			Available: tmuxOK,
		})
	}
	return out, nil
}
