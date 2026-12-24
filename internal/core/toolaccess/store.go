package toolaccess

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Bounds on what one person can add, so the copy each hook reads stays small.
const (
	maxCustom  = 30
	maxMatches = 30
	maxModels  = 60
	maxText    = 80
)

// Store reads and writes tool_access_settings. It checks no access.
type Store struct{ k *kernel.Kernel }

// NewStore constructs a Store over k.
func NewStore(k *kernel.Kernel) *Store { return &Store{k: k} }

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Store) settings(ctx context.Context, q querier, uid int64) (Settings, error) {
	var raw string
	err := q.QueryRowContext(ctx, `SELECT settings FROM tool_access_settings WHERE user_id = ?`, uid).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Settings{}, nil
	}
	if err != nil {
		return Settings{}, err
	}
	var set Settings
	if err := json.Unmarshal([]byte(raw), &set); err != nil {
		return Settings{}, fmt.Errorf("tool access settings of user %d: %w", uid, err)
	}
	return set, nil
}

// Policy is what uid's hooks judge by.
func (s *Store) Policy(ctx context.Context, uid int64) (*Policy, error) {
	set, err := s.settings(ctx, s.k.DB.R, uid)
	if err != nil {
		return nil, err
	}
	p := Resolve(set)
	return &p, nil
}

func (s *Store) change(ctx context.Context, actor *kernel.Actor, f func(*Settings) error) (Settings, error) {
	var set Settings
	err := s.k.Write(ctx, actor, func(t *kernel.Tx) error {
		cur, err := s.settings(ctx, t, actor.ID())
		if err != nil {
			return err
		}
		if err := f(&cur); err != nil {
			return err
		}
		raw, err := json.Marshal(cur)
		if err != nil {
			return err
		}
		set = cur
		_, err = t.ExecContext(ctx, `INSERT INTO tool_access_settings(user_id, settings, updated_at) VALUES (?,?,?)
			ON CONFLICT(user_id) DO UPDATE SET settings = excluded.settings, updated_at = excluded.updated_at`,
			actor.ID(), string(raw), s.k.NowMS())
		return err
	})
	return set, err
}

func isCustom(s Settings, id string) bool {
	return slices.ContainsFunc(s.Custom, func(t Tool) bool { return t.ID == id })
}

// apply makes one change to cur.
func apply(cur *Settings, in Change) error {
	if len(in.Add) > 0 {
		return addTool(cur, in.Tool, in.Add)
	}
	id := toolID(in.Tool)
	tool := Resolve(*cur).Tool(id)
	if tool == nil {
		return kernel.Invalid("no tool %q: they are %s", in.Tool, strings.Join(toolIDs(*cur), ", "))
	}
	switch {
	case in.Remove:
		if !isCustom(*cur, id) {
			return kernel.Invalid("%s is one of Waypoint's own tools: set every model to any instead", id)
		}
		cur.Custom = slices.DeleteFunc(cur.Custom, func(t Tool) bool { return t.ID == id })
		delete(cur.Levels, id)
		return nil
	case in.Reset:
		delete(cur.Levels, id)
		delete(cur.Autopilot, id)
		return nil
	case in.Autopilot != nil:
		if !tool.Unattended {
			return kernel.Invalid("the autopilot setting is only for %s", SSH)
		}
		if cur.Autopilot == nil {
			cur.Autopilot = map[string]bool{}
		}
		cur.Autopilot[id] = *in.Autopilot
		return nil
	}
	key := ModelKey(in.Model)
	if key == "" {
		return kernel.Invalid("name a model, or %q for every other model", "other")
	}
	if len(key) > maxText {
		return kernel.Invalid("a model's name is at most %d characters", maxText)
	}
	if in.Level == nil {
		delete(cur.Levels[id], key)
		if len(cur.Levels[id]) == 0 {
			delete(cur.Levels, id)
		}
		return nil
	}
	if !in.Level.Valid() {
		return kernel.Invalid("a level is one of %s", joinLevels())
	}
	if cur.Levels == nil {
		cur.Levels = map[string]map[string]Level{}
	}
	if cur.Levels[id] == nil {
		cur.Levels[id] = map[string]Level{}
	}
	cur.Levels[id][key] = *in.Level
	if len(cur.Levels[id]) > maxModels {
		return kernel.Invalid("at most %d models for one tool", maxModels)
	}
	return nil
}

func addTool(cur *Settings, label string, match []string) error {
	label = strings.Join(strings.Fields(label), " ")
	id := toolID(label)
	if id == "" || len(label) > maxText {
		return kernel.Invalid("give the tool a name of up to %d characters", maxText)
	}
	if slices.ContainsFunc(builtin, func(t Tool) bool { return t.ID == id }) {
		return kernel.Invalid("%s is one of Waypoint's own tools: choose another name", id)
	}
	t := Tool{ID: id, Label: label}
	for _, m := range match {
		m = strings.Join(strings.Fields(m), " ")
		switch {
		case m == "":
			continue
		case len(m) > maxText:
			return kernel.Invalid("a command or tool name is at most %d characters", maxText)
		case isToolName(m):
			if _, err := path.Match(m, ""); err != nil {
				return kernel.Invalid("%q isn't a tool name or pattern", m)
			}
			t.Names = append(t.Names, m)
		case strings.ContainsAny(m, "*?[]|;&<>$`\"'\\"):
			return kernel.Invalid("%q isn't a plain command: write the program and the words after it, like aws s3", m)
		default:
			words := strings.Fields(m)
			words[0] = path.Base(words[0])
			if capitalized.MatchString(words[0]) {
				words[0] = strings.ToLower(words[0])
			}
			t.Commands = append(t.Commands, strings.Join(words, " "))
		}
	}
	if len(t.Names)+len(t.Commands) == 0 {
		return kernel.Invalid("say which commands or tools it covers, like terraform or mcp__github__*")
	}
	if len(t.Names)+len(t.Commands) > maxMatches {
		return kernel.Invalid("at most %d commands and tool names", maxMatches)
	}
	t.Covers = strings.Join(append(slices.Clone(t.Commands), t.Names...), ", ")
	if i := slices.IndexFunc(cur.Custom, func(c Tool) bool { return c.ID == id }); i >= 0 {
		cur.Custom[i] = t
		return nil
	}
	if len(cur.Custom) >= maxCustom {
		return kernel.Invalid("at most %d tools of your own", maxCustom)
	}
	cur.Custom = append(cur.Custom, t)
	return nil
}

// toolID is a tool's id from its name: "AWS storage" is aws-storage.
func toolID(name string) string {
	return strings.Trim(wordBreak.ReplaceAllString(strings.ToLower(name), "-"), "-")
}

// agentTools are the agents' own tools whose name could be a command's.
var agentTools = []string{"Agent", "Bash", "Edit", "Glob", "Grep", "Monitor", "Read", "Skill", "Task", "Write"}

// isToolName tells an agent's own tool from a shell command: an MCP tool's
// name has a double underscore, and Claude Code's are in CamelCase. Any other
// capitalized word is a command as a person writes it ("Terraform").
func isToolName(m string) bool {
	if strings.Contains(m, " ") {
		return false
	}
	return strings.Contains(m, "__") || slices.Contains(agentTools, m) || camelCase.MatchString(m)
}

var (
	camelCase   = lazyre.New(`^[A-Z][A-Za-z]*[a-z][A-Z]`)
	capitalized = lazyre.New(`^[A-Z][a-z0-9-]+$`)
)

func toolIDs(s Settings) []string {
	var ids []string
	for _, t := range Resolve(s).Tools {
		ids = append(ids, t.ID)
	}
	return ids
}

func joinLevels() string {
	var out []string
	for _, l := range Levels {
		out = append(out, string(l))
	}
	return strings.Join(out, ", ")
}
