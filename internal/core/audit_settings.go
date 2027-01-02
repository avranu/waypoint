package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/strength"
)

const auditModelsSettingKey = "audit_models"

var (
	claudeSonnetAuditModel      = AgentModel{CLI: claudeCLI, Model: "sonnet"}
	antigravitySonnetAuditModel = AgentModel{CLI: assessorCLI, Model: "claude-sonnet-5-5-high"}
	antigravityAuditModel       = AgentModel{CLI: assessorCLI, Model: assessorModel}
)

// isAntigravitySonnetModel reports whether m is an Antigravity Claude Sonnet
// audit/fallback model (any version, e.g. claude-sonnet-5-5-high or 5-6-high).
func isAntigravitySonnetModel(m AgentModel) bool {
	return m.CLI == assessorCLI && strength.Parse(m.Model, "").Family == "sonnet"
}

// antigravitySonnetAuditModelFor returns the latest Claude Sonnet model
// discovered on ownerID's Antigravity runners at high effort, falling back to antigravitySonnetAuditModel
// when no runner has reported one (WP-2677).
func (s *Service) antigravitySonnetAuditModelFor(ctx context.Context, ownerID int64) AgentModel {
	return s.latestAntigravityModelFor(ctx, ownerID, "sonnet", antigravitySonnetAuditModel)
}

// latestAntigravityModelFor is the newest model of family that ownerID's online
// Antigravity runners report, at high effort, or fallback when they report none.
func (s *Service) latestAntigravityModelFor(ctx context.Context, ownerID int64, family string, fallback AgentModel) AgentModel {
	if s == nil || ownerID <= 0 {
		return fallback
	}
	id := s.latestDiscoveredModelForProvider(ctx, ownerID, "cli", assessorCLI, family)
	if id == "" {
		id = s.latestDiscoveredModelForProvider(ctx, ownerID, "t3", assessorCLI, family)
	}
	if id == "" {
		return fallback
	}
	return AgentModel{CLI: assessorCLI, Model: id + "-high"}
}

// AuditModelSettings controls which models Waypoint tries for adversarial
// audits (PR audits, footprint checks, pre-PR review rounds in auto mode, and
// wp audit without --model) when nobody names a model explicitly.
type AuditModelSettings struct {
	// AllowClaudeSonnet inserts claude/sonnet (via a runner's Claude Code
	// subscription) ahead of gateway/audit when Models is empty, so adversarial
	// reviews fall back to Claude Code instead of waiting on a slow gateway.
	AllowClaudeSonnet bool `json:"allow_claude_sonnet"`
	// ClaudeSonnetFirst puts claude/sonnet first in the chain (ahead of Cursor
	// and gateway/audit) when Models is empty, useful during weeks with spare
	// Claude subscription quota.
	ClaudeSonnetFirst bool `json:"claude_sonnet_first"`
	// Models, when non-empty, replaces the default fallback order with an
	// explicit list of cli/model entries.
	Models []string `json:"models,omitempty"`
	// Effective is the resolved order defaultAuditChain uses right now.
	Effective []string `json:"effective"`
	// Default is the built-in chain when no override is configured.
	Default []string `json:"default"`
	// Custom is true when any toggle or custom model chain is active.
	Custom bool `json:"custom"`
}

// AuditModelSettingsInput updates AuditModelSettings. Nil fields stay as they
// are; Reset clears everything back to the built-in default.
type AuditModelSettingsInput struct {
	AllowClaudeSonnet *bool     `json:"allow_claude_sonnet,omitempty"`
	ClaudeSonnetFirst *bool     `json:"claude_sonnet_first,omitempty"`
	Models            *[]string `json:"models,omitempty"`
	Reset             bool      `json:"reset,omitempty"`
}

type storedAuditModels struct {
	AllowClaudeSonnet bool     `json:"allow_claude_sonnet,omitempty"`
	ClaudeSonnetFirst bool     `json:"claude_sonnet_first,omitempty"`
	Models            []string `json:"models,omitempty"`
}

func readAuditModelSettings(ctx context.Context, q queryer) (storedAuditModels, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, auditModelsSettingKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return storedAuditModels{}, nil
	}
	if err != nil {
		return storedAuditModels{}, err
	}
	var st storedAuditModels
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return storedAuditModels{}, err
	}
	return st, nil
}

func (s *Service) builtInAuditChain(ctx context.Context) []AgentModel {
	if _, _, why := s.gatewayTasksLLM(ctx); why == "" {
		chain := make([]AgentModel, 0, len(cursorAuditChain)+1)
		chain = append(chain, cursorAuditChain...)
		return append(chain, AgentModel{CLI: GatewayCLI, Model: gatewayAuditModel})
	}
	return slices.Clone(cursorAuditChain)
}

// resolveAuditChain is the order the settings give right now. A custom chain
// loses a gateway entry saved while a gateway ran agent tasks once none does,
// which would otherwise refuse every default audit; with nothing left, the
// order is the one without a custom chain.
func (s *Service) resolveAuditChain(ctx context.Context, st storedAuditModels) []AgentModel {
	if len(st.Models) > 0 {
		var out []AgentModel
		for _, v := range st.Models {
			m, err := parseAuditModel(v)
			if err != nil {
				continue
			}
			if m.CLI == GatewayCLI {
				if _, _, why := s.gatewayTasksLLM(ctx); why != "" {
					continue
				}
			}
			out = append(out, m)
		}
		if len(out) > 0 {
			return out
		}
	}
	base := s.builtInAuditChain(ctx)
	if st.ClaudeSonnetFirst {
		out := make([]AgentModel, 0, len(base)+1)
		out = append(out, claudeSonnetAuditModel)
		return append(out, base...)
	}
	if st.AllowClaudeSonnet {
		out := make([]AgentModel, 0, len(base)+1)
		inserted := false
		for _, m := range base {
			if m.CLI == GatewayCLI && !inserted {
				out = append(out, claudeSonnetAuditModel)
				inserted = true
			}
			out = append(out, m)
		}
		if !inserted {
			out = append(out, claudeSonnetAuditModel)
		}
		return out
	}
	return base
}

func (s *Service) resolvedAuditChain(ctx context.Context) []AgentModel {
	st, err := readAuditModelSettings(ctx, s.db.R)
	if err != nil {
		s.log.WarnContext(ctx, "read audit model settings", "err", err)
		return s.builtInAuditChain(ctx)
	}
	return s.resolveAuditChain(ctx, st)
}

var legacyCursorAuditChain = []AgentModel{
	{CLI: "cursor", Model: "grok-4.7-high"},
	{CLI: "cursor", Model: "grok-4.7-medium"},
}

// isStaticDefaultAuditModels reports whether models matches the unrouted
// built-in, legacy, or currently resolved default audit chain (for example when
// the web UI or a caller submits AuditDefaults.Models unchanged).
func (s *Service) isStaticDefaultAuditModels(ctx context.Context, models []string) bool {
	if len(models) == 0 {
		return true
	}
	gw := auditModelName(AgentModel{CLI: GatewayCLI, Model: gatewayAuditModel})
	for _, base := range [][]AgentModel{cursorAuditChain, legacyCursorAuditChain} {
		cursor := auditModelNames(base)
		withGW := append(slices.Clone(cursor), gw)
		if slices.Equal(models, cursor) || slices.Equal(models, withGW) {
			return true
		}
		// Chains stored under AllowClaudeSonnet / ClaudeSonnetFirst: claude/sonnet
		// after the Cursor entries or ahead of them, with or without the gateway.
		sonnet := auditModelName(claudeSonnetAuditModel)
		after := append(slices.Clone(cursor), sonnet)
		first := append([]string{sonnet}, cursor...)
		for _, v := range [][]string{after, first} {
			if slices.Equal(models, v) || slices.Equal(models, append(slices.Clone(v), gw)) {
				return true
			}
		}
	}
	return slices.Equal(models, auditModelNames(s.resolvedAuditChain(ctx)))
}

func (s *Service) isDefaultAuditModels(ctx context.Context, models []string) bool {
	if s.isStaticDefaultAuditModels(ctx, models) {
		return true
	}
	gw := auditModelName(AgentModel{CLI: GatewayCLI, Model: gatewayAuditModel})
	for _, tc := range trustedCursorAuditModels {
		name := auditModelName(tc)
		if slices.Equal(models, []string{name, gw}) || slices.Equal(models, []string{gw, name}) {
			return true
		}
	}
	resolved := auditModelNames(s.resolvedAuditChain(ctx))
	// When no custom admin st.Models chain is configured, also recognize
	// routing permutations and adaptive Cursor effort variants of resolved so
	// local fallbacks and reruns treat routed default chains as default
	// (WP-2573, WP-ADR178).
	if st, err := readAuditModelSettings(ctx, s.db.R); err == nil && len(st.Models) == 0 && len(models) == len(resolved) {
		norm := func(list []string) []string {
			out := make([]string, len(list))
			for i, v := range list {
				if m, perr := parseAuditModel(v); perr == nil && isTrustedCursorModel(m) {
					out[i] = auditModelName(cursorAuditChain[0])
				} else {
					out[i] = v
				}
			}
			slices.Sort(out)
			return out
		}
		if slices.Equal(norm(models), norm(resolved)) {
			return true
		}
	}
	return false
}

func (s *Service) auditModelSettingsView(ctx context.Context, st storedAuditModels) *AuditModelSettings {
	def := auditModelNames(s.builtInAuditChain(ctx))
	eff := auditModelNames(s.resolveAuditChain(ctx, st))
	custom := len(st.Models) > 0 || st.AllowClaudeSonnet || st.ClaudeSonnetFirst
	return &AuditModelSettings{
		AllowClaudeSonnet: st.AllowClaudeSonnet,
		ClaudeSonnetFirst: st.ClaudeSonnetFirst,
		Models:            slices.Clone(st.Models),
		Effective:         eff,
		Default:           def,
		Custom:            custom,
	}
}

// GetAuditModelSettings shows the server-wide adversarial audit model chain
// settings to an admin.
func (s *Service) GetAuditModelSettings(ctx context.Context, actor *Actor) (*AuditModelSettings, error) {
	if !actor.IsAdmin() {
		return nil, forbidden("only admins can see the adversarial audit model settings")
	}
	st, err := readAuditModelSettings(ctx, s.db.R)
	if err != nil {
		return nil, err
	}
	return s.auditModelSettingsView(ctx, st), nil
}

// apply is the settings after in; models is in.Models as parseAuditModelChain
// read it.
func (st storedAuditModels) apply(in AuditModelSettingsInput, models []string) storedAuditModels {
	if in.Reset {
		return storedAuditModels{}
	}
	if in.AllowClaudeSonnet != nil {
		st.AllowClaudeSonnet = *in.AllowClaudeSonnet
		if !st.AllowClaudeSonnet {
			st.ClaudeSonnetFirst = false
		}
	}
	if in.ClaudeSonnetFirst != nil {
		st.ClaudeSonnetFirst = *in.ClaudeSonnetFirst
		if st.ClaudeSonnetFirst {
			st.AllowClaudeSonnet = true
		}
	}
	if in.Models != nil {
		st.Models = models
	}
	return st
}

// parseAuditModelChain reads a custom chain as it is saved: each entry once,
// and only models that can run now. An empty list clears the chain; a blank
// entry is refused, as dropping it would turn a list of blanks into a clear.
func (s *Service) parseAuditModelChain(ctx context.Context, list []string) ([]string, error) {
	var parsed []string
	for _, raw := range list {
		v := strings.TrimSpace(raw)
		if v == "" {
			return nil, invalid("an audit model can't be blank (an empty list restores the order without a custom chain)")
		}
		m, err := parseAuditModel(v)
		if err != nil {
			return nil, err
		}
		if m.CLI == GatewayCLI {
			if _, _, why := s.gatewayTasksLLM(ctx); why != "" {
				return nil, invalid("%s can't run: %s", auditModelName(m), why)
			}
		}
		name := auditModelName(m)
		if !slices.Contains(parsed, name) {
			parsed = append(parsed, name)
		}
	}
	if len(parsed) > auditMaxModels {
		return nil, invalid("an audit can try at most %d models", auditMaxModels)
	}
	return parsed, nil
}

// SetAuditModelSettings updates the server-wide adversarial audit model chain
// (admins, people only).
func (s *Service) SetAuditModelSettings(ctx context.Context, actor *Actor, in AuditModelSettingsInput) (*AuditModelSettings, error) {
	if !actor.IsAdmin() {
		return nil, forbidden("only admins can change the adversarial audit models")
	}
	if err := actor.RequireHuman("changing the adversarial audit models"); err != nil {
		return nil, err
	}
	var models []string
	if in.Models != nil && !in.Reset {
		var err error
		if models, err = s.parseAuditModelChain(ctx, *in.Models); err != nil {
			return nil, err
		}
	}
	var next storedAuditModels
	// Read on the writing transaction: two saves at once each change what the
	// other left, instead of the second overwriting the first.
	err := s.write(ctx, actor, func(t *tx) error {
		before, err := readAuditModelSettings(ctx, t)
		if err != nil {
			return err
		}
		next = before.apply(in, models)
		isDefault := !next.AllowClaudeSonnet && !next.ClaudeSonnetFirst && len(next.Models) == 0
		if isDefault {
			_, err = t.ExecContext(ctx, `DELETE FROM server_settings WHERE key = ?`, auditModelsSettingKey)
		} else {
			var raw []byte
			if raw, err = json.Marshal(next); err != nil {
				return err
			}
			_, err = t.ExecContext(ctx, `INSERT INTO server_settings(key, value) VALUES (?, ?)
				ON CONFLICT(key) DO UPDATE SET value = excluded.value`, auditModelsSettingKey, string(raw))
		}
		if err != nil {
			return err
		}
		if before.AllowClaudeSonnet != next.AllowClaudeSonnet || before.ClaudeSonnetFirst != next.ClaudeSonnetFirst ||
			!slices.Equal(before.Models, next.Models) {
			eff := auditModelNames(s.resolveAuditChain(ctx, next))
			detail := "set chain to " + strings.Join(eff, " → ")
			if isDefault {
				detail = "reset to default (" + strings.Join(eff, " → ") + ")"
			}
			t.audit(AuditEntry{Action: "settings.audit_models", Category: AuditSettings, TargetType: "setting",
				Target: "Adversarial audit models", URL: "/admin?tab=ai", Detail: detail})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.auditModelSettingsView(ctx, next), nil
}
