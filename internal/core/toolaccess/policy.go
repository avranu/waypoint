// Package toolaccess decides which models may use which tools (WP-ADR180, WP-2808).
//
// A Policy has, for each tool, the least reasoning effort each model needs
// before it may use it. What a person set (Settings) is laid over Waypoint's
// defaults on the server; the hooks on their machines keep a copy of the
// result and judge every tool call by it, in every session, whoever or
// whatever started it. This file is the pure part both sides share; service.go
// and store.go are the server's.
//
// It is a domain leaf: of Waypoint it imports only kernel, lazyre and the model
// name parser (WP-ADR151).
package toolaccess

import (
	"path"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Level is what a model needs to use a tool: Never, Any, or the lowest
// reasoning effort that may ("medium").
type Level string

const (
	Never Level = "never"
	Any   Level = "any"
)

// Levels are the levels a person can choose, loosest first.
var Levels = []Level{Any, "low", "medium", "high", "xhigh", "max", Never}

// Valid says whether l is a level a person can choose.
func (l Level) Valid() bool { return slices.Contains(Levels, l) }

// strictness orders levels: the higher, the fewer calls it lets through. One
// this version doesn't know is as strict as Never.
func (l Level) strictness() int {
	if i := slices.Index(Levels, l); i >= 0 {
		return i
	}
	return len(Levels)
}

// Other is the model key of every model no other key matches, including one
// that can't be told.
const Other = "*"

// The tools Waypoint knows. What a shell command uses is worked out by the
// hooks' shell reader (cmd/wp); a tool of the agent's own by Names.
const (
	SSH       = "ssh"
	Cluster   = "cluster"
	Root      = "root"
	Install   = "install"
	Web       = "web"
	MCP       = "mcp"
	Subagents = "subagents"
)

// Tool is something whose use a person can limit by model.
type Tool struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Covers says what counts as using it.
	Covers string `json:"covers"`
	// Names are the agent's own tools that use it, as path.Match patterns.
	Names []string `json:"names,omitempty"`
	// Commands are the shell commands that use it, for a tool a person added:
	// a program and words that must follow it, in order ("aws s3").
	Commands []string `json:"commands,omitempty"`
	// Unattended: the guard (WP-ADR10) refuses this tool in unattended
	// sessions, and the person may let the policy decide there instead.
	Unattended bool `json:"unattended,omitempty"`

	levels    map[string]Level
	autopilot bool
}

// Models are the models every tool lists, each a key Match understands.
var Models = []string{"fable", "opus", "sonnet", "haiku", "neon", "gemini", "gpt", "grok", "deepseek"}

// builtin are Waypoint's tools and defaults. Only reaching other machines is
// limited until a person says otherwise: it needs a strong model that is
// thinking. Everything else is as it was without a policy.
var builtin = []Tool{
	{ID: SSH, Label: "SSH and other machines", Covers: "ssh, scp, sftp, rsync to another machine, mosh, telnet, nc, socat, nmap, ssh-keyscan, ansible, virsh",
		Unattended: true, autopilot: true,
		levels: map[string]Level{"fable": "high", "opus": "high", "neon": "medium", "deepseek": Never, Other: Never}},
	{ID: Cluster, Label: "Clusters and remote containers", Covers: "kubectl, helm, k9s, talosctl, Docker or Podman on another host"},
	{ID: Root, Label: "Root", Covers: "sudo, su, doas, pkexec"},
	{ID: Install, Label: "Installing software", Covers: "System and language package managers, and running packages straight from a registry"},
	{ID: Web, Label: "Web", Covers: "The agent's web search and page reading, and curl or wget to other hosts",
		Names: []string{"WebFetch", "WebSearch", "web_fetch", "web_search", "google_web_search", "search_web", "read_url_content"}},
	{ID: MCP, Label: "MCP servers", Covers: "Every tool that comes from an MCP server",
		Names: []string{"mcp__*", "mcp_*", "call_mcp_tool"}},
	{ID: Subagents, Label: "Starting other agents", Covers: "Sub-agents, and agent CLIs run from the shell (claude, codex, gemini and others)",
		Names: []string{"Agent", "Task"}},
}

// Settings are what a person changed: only that is stored, so a default
// Waypoint improves later reaches everyone who didn't choose otherwise.
type Settings struct {
	Levels    map[string]map[string]Level `json:"levels,omitempty"` // tool → model key → level
	Autopilot map[string]bool             `json:"autopilot,omitempty"`
	Custom    []Tool                      `json:"custom,omitempty"`
}

// ToolPolicy is one tool with everything that decides its use filled in.
type ToolPolicy struct {
	Tool
	Levels    map[string]Level `json:"levels"`
	Autopilot bool             `json:"autopilot"`
}

// Policy is what the hooks judge by.
type Policy struct {
	Tools []ToolPolicy `json:"tools"`
}

// Resolve lays s over the defaults. A person's maker-wide setting (such as
// "claude" or "gemini") supersedes Waypoint's default entries for that maker's
// families unless the person also set that family explicitly.
func Resolve(s Settings) Policy {
	var p Policy
	for _, t := range append(slices.Clone(builtin), s.Custom...) {
		tp := ToolPolicy{Tool: t, Levels: map[string]Level{Other: Any}, Autopilot: t.autopilot}
		user := s.Levels[t.ID]
		for m, l := range t.levels {
			if m != Other && overriddenByUserMaker(m, user) {
				continue
			}
			tp.Levels[m] = l
		}
		for m, l := range user {
			tp.Levels[m] = l
		}
		if on, ok := s.Autopilot[t.ID]; ok && t.Unattended {
			tp.Autopilot = on
		}
		p.Tools = append(p.Tools, tp)
	}
	return p
}

func overriddenByUserMaker(defKey string, user map[string]Level) bool {
	if len(user) == 0 {
		return false
	}
	if _, ok := user[defKey]; ok {
		return false
	}
	words := modelWords(defKey)
	for uk := range user {
		if uk == Other {
			continue
		}
		fields := strings.Fields(uk)
		if len(fields) == 0 || slices.ContainsFunc(fields, func(w string) bool { return !makers[w] }) {
			continue
		}
		if matches(fields, words, "") {
			return true
		}
	}
	return false
}

// Tool is the policy for the tool with this id, nil when there is none.
func (p Policy) Tool(id string) *ToolPolicy {
	for i := range p.Tools {
		if p.Tools[i].ID == id {
			return &p.Tools[i]
		}
	}
	return nil
}

// Limited: some model may not use the tool, or not at every effort.
func (t *ToolPolicy) Limited() bool {
	for _, l := range t.Levels {
		if l != Any {
			return true
		}
	}
	return false
}

// ByName are the tools a call to the agent's tool name uses.
func (p Policy) ByName(name string) []*ToolPolicy {
	var out []*ToolPolicy
	for i := range p.Tools {
		for _, pat := range p.Tools[i].Names {
			if ok, _ := path.Match(pat, name); ok {
				out = append(out, &p.Tools[i])
				break
			}
		}
	}
	return out
}

// ByCommand are the tools a person added that running name with args uses.
func (p Policy) ByCommand(name string, args []string) []*ToolPolicy {
	var out []*ToolPolicy
	for i := range p.Tools {
		if slices.ContainsFunc(p.Tools[i].Commands, func(c string) bool { return commandMatches(c, name, args) }) {
			out = append(out, &p.Tools[i])
		}
	}
	return out
}

func commandMatches(command, name string, args []string) bool {
	words := strings.Fields(command)
	if len(words) == 0 || words[0] != name {
		return false
	}
	words = words[1:]
	if len(words) == 0 {
		return true
	}
	// Match remaining words as the leading subcommand sequence, skipping leading
	// flags (and at most one option value before the first subcommand, e.g.
	// `aws --profile x s3`), without letting a later option value or unrelated
	// subcommand match (`aws ec2 describe-instances --query s3` != `aws s3`).
	maybeVal := false
	matched := 0
	for _, a := range args {
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			maybeVal = !strings.Contains(a, "=")
			continue
		}
		if a == words[matched] {
			matched++
			maybeVal = false
			if matched == len(words) {
				return true
			}
			continue
		}
		if matched == 0 && maybeVal {
			maybeVal = false
			continue
		}
		return false
	}
	return false
}

// Decision is whether a model may use a tool, and which setting said so.
type Decision struct {
	Allowed bool   `json:"allowed"`
	Level   Level  `json:"level"`
	Key     string `json:"key"`    // the model key the level was set for
	Effort  string `json:"effort"` // the effort judged, "" when not known
}

// Decide says whether model may use t at effort ("" when either can't be
// told: an unknown model is judged as Other, and an unknown effort is below
// every one).
func (t *ToolPolicy) Decide(model, effort string) Decision {
	key, level := t.levelFor(model)
	d := Decision{Level: level, Key: key, Effort: strength.Parse(model, effort).Effort}
	switch level {
	case Any:
		d.Allowed = true
	case Never:
	default:
		need := slices.Index(strength.Efforts, string(level))
		d.Allowed = need >= 0 && slices.Index(strength.Efforts, d.Effort) >= need
	}
	return d
}

// levelFor is the level of the most specific key that matches model; of two
// equally specific, the stricter.
func (t *ToolPolicy) levelFor(model string) (string, Level) {
	return t.levelForExcept(model, "")
}

func (t *ToolPolicy) levelForExcept(model, skip string) (string, Level) {
	key, level, best := Other, Never, 0
	if l, ok := t.Levels[Other]; ok {
		level = l
	}
	if model == "" {
		return key, level
	}
	name := modelWords(model)
	for k, l := range t.Levels {
		if k == Other || k == skip {
			continue
		}
		w := weight(k)
		if w < best || !matches(strings.Fields(k), name, "") {
			continue
		}
		if w > best || l.strictness() > level.strictness() || (l == level && k < key) {
			key, level, best = k, l, w
		}
	}
	return key, level
}

var (
	wordBreak = lazyre.New(`[^a-z0-9]+`)
	version   = lazyre.New(`^v\d+$`)
	number    = lazyre.New(`^\d+$`)
)

// nameWords splits a model's name, without its effort: "gateway/deepseek-v4.1"
// is gateway, deepseek, 4, 1.
func nameWords(model string) []string {
	base, _ := strength.SplitEffort(model)
	words := strings.Fields(wordBreak.ReplaceAllString(base, " "))
	for i, w := range words {
		if version.MatchString(w) {
			words[i] = w[1:]
		}
	}
	return words
}

// makers say who makes a model. Alone one means all of that maker's models;
// beside another word it adds nothing ("claude opus" is opus).
var makers = map[string]bool{"claude": true, "anthropic": true, "gemini": true, "google": true, "openai": true}

// familyMakers associates bare model family keys and maker aliases with the
// maker keys that cover them, so maker-wide settings apply consistently to
// bare keys (like "neon" or "sonnet") and full model IDs alike.
var familyMakers = map[string][]string{
	"fable":     {"claude", "anthropic"},
	"opus":      {"claude", "anthropic"},
	"sonnet":    {"claude", "anthropic"},
	"haiku":     {"claude", "anthropic"},
	"claude":    {"anthropic"},
	"anthropic": {"claude"},
	"neon":      {"gemini", "google"},
	"gemini":    {"google"},
	"google":    {"gemini"},
	"gpt":       {"openai"},
}

// modelWords splits a model name into words and prepends any implied maker
// words not already present, preserving adjacency between family and version
// tokens.
func modelWords(model string) []string {
	words := nameWords(model)
	var extra []string
	for _, w := range words {
		for _, m := range familyMakers[w] {
			if !slices.Contains(words, m) && !slices.Contains(extra, m) {
				extra = append(extra, m)
			}
		}
	}
	if len(extra) == 0 {
		return words
	}
	return append(extra, words...)
}

// ModelKey is the key for a model as a person writes it ("Gemini Neon",
// "claude-opus-5-6", "opus 5.6"), "" when there is nothing to go by.
func ModelKey(s string) string {
	s = strings.TrimSpace(s)
	if s == Other || strings.EqualFold(s, "other") || strings.EqualFold(s, "others") {
		return Other
	}
	words := nameWords(s)
	named := slices.ContainsFunc(words, func(w string) bool { return !makers[w] && !number.MatchString(w) })
	if named {
		words = slices.DeleteFunc(words, func(w string) bool { return makers[w] })
	}
	return strings.Join(words, " ")
}

// weight says how specific a key is: a maker's name less than a model's.
func weight(key string) int {
	n := 0
	for _, w := range strings.Fields(key) {
		if makers[w] {
			n++
		} else {
			n += 2
		}
	}
	return n
}

// matches: name has key's words in order. A number must directly follow the
// word before it, so "opus 5" is not Opus 4.5; after a maker's name only a
// model's name may come between, so "claude 5" is Claude Opus 5 too.
func matches(key, name []string, after string) bool {
	if len(key) == 0 {
		return true
	}
	for i, w := range name {
		if w == key[0] && matches(key[1:], name[i+1:], w) {
			return true
		}
		if after != "" && number.MatchString(key[0]) && (!makers[after] || number.MatchString(w)) {
			return false
		}
	}
	return false
}

// labels are the model keys whose name isn't the key with capitals.
var labels = map[string]string{Other: "Every other model", "neon": "Gemini Neon", "gemini": "Gemini (others)", "gpt": "GPT", "deepseek": "DeepSeek"}

// ModelLabel is how a key reads to a person.
func ModelLabel(key string) string {
	if l, ok := labels[key]; ok {
		return l
	}
	var b strings.Builder
	afterNumber := false
	for i, w := range strings.Fields(key) {
		isNumber := number.MatchString(w)
		switch {
		case i == 0:
		case isNumber && afterNumber:
			b.WriteByte('.')
		default:
			b.WriteByte(' ')
		}
		afterNumber = isNumber
		if l, ok := labels[w]; ok && w != "gemini" && w != "neon" {
			b.WriteString(l)
			continue
		}
		b.WriteString(strings.ToUpper(w[:1]) + w[1:])
	}
	return b.String()
}
