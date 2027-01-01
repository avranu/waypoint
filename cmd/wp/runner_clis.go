package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"
	"unicode"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// runnerCLI is a coding-agent CLI found on this machine and whether it is
// signed in, as reported to the server.
type runnerCLI struct {
	Name                string             `json:"name"`
	Version             string             `json:"version,omitempty"`
	SignedIn            *bool              `json:"signed_in"`
	Detail              string             `json:"detail,omitempty"`
	Models              []core.RunnerModel `json:"models,omitempty"`
	excludeDynamic      bool
	excludeDynamicKnown bool
	disableSlash        bool
	disableSlashKnown   bool
}

// cliBinaries maps the server's names for the CLIs to their programs.
var cliBinaries = map[string]string{"claude": "claude", "codex": "codex", "opencode": "opencode", "cursor": "cursor-agent", "antigravity": "agy"}

var cliOrder = []string{"claude", "codex", "opencode", "cursor", "antigravity"}

var (
	ansiRE    = lazyre.New(`\x1b\[[0-9;?]*[A-Za-z]`)
	versionRE = lazyre.New(`\d+\.\d+(\.\d+)?[\w.+-]*`)
	credsRE   = lazyre.New(`(\d+) credentials?`)
)

// cliProbeTimeout is how long a CLI's status command may take.
var cliProbeTimeout = 5 * time.Second

// cliProbe runs a CLI's status command; the API keys a job wouldn't see
// aren't seen here either, so "signed in" means the subscription.
func cliProbe(ctx context.Context, bin string, args ...string) (out string, code int) {
	ctx, cancel := context.WithTimeout(ctx, cliProbeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...) // #nosec G204 -- fixed status commands of the CLIs we drive
	cmd.Env = jobEnv(os.Environ(), nil, false)
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	out = strings.TrimSpace(ansiRE.ReplaceAllString(b.String(), ""))
	if err == nil {
		return out, 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return out, ee.ExitCode()
	}
	return out, -1
}

// probeKilled is cliProbe's code for a status command that didn't finish:
// it timed out (a loaded machine can take longer than 5 seconds to start a
// CLI) or couldn't run.
const probeKilled = -1

// probeUnfinished is the detail of a CLI whose sign-in check didn't finish:
// its sign-in is unknown, not signed out. A runner keeps what it last knew
// (keepKnownSignIn), so a slow check doesn't take it off the work that
// needs that CLI (WP-501).
const probeUnfinished = "the sign-in check didn't finish"

// keepKnownSignIn keeps, for each CLI whose checks didn't finish this time,
// what the last detection knew: its sign-in and version.
func keepKnownSignIn(prev, next []runnerCLI) []runnerCLI {
	out := slices.Clone(next)
	for i, c := range out {
		j := slices.IndexFunc(prev, func(p runnerCLI) bool { return p.Name == c.Name })
		if j < 0 {
			continue
		}
		if c.Detail == probeUnfinished {
			out[i].SignedIn, out[i].Detail = prev[j].SignedIn, prev[j].Detail
		}
		if (c.Detail == probeUnfinished || c.SignedIn == nil) && len(out[i].Models) == 0 && len(prev[j].Models) > 0 {
			out[i].Models = slices.Clone(prev[j].Models)
		}
		if c.Version == "" {
			out[i].Version = prev[j].Version
		}
		if !c.excludeDynamicKnown && prev[j].excludeDynamicKnown {
			out[i].excludeDynamic = prev[j].excludeDynamic
			out[i].excludeDynamicKnown = true
		}
		if !c.disableSlashKnown && prev[j].disableSlashKnown {
			out[i].disableSlash = prev[j].disableSlash
			out[i].disableSlashKnown = true
		}
	}
	return out
}

// signInChanges says, a line per CLI, how its sign-in changed between two
// detections, for the runner's log.
func signInChanges(prev, next []runnerCLI) []string {
	state := func(c runnerCLI) string {
		switch {
		case c.SignedIn == nil:
			return "sign-in unknown"
		case *c.SignedIn:
			return "signed in"
		}
		return "signed out"
	}
	var out []string
	for _, c := range next {
		j := slices.IndexFunc(prev, func(p runnerCLI) bool { return p.Name == c.Name })
		was := "not found"
		if j >= 0 {
			was = state(prev[j])
		}
		if now := state(c); now != was {
			line := c.Name + ": " + now + " (was " + was + ")"
			if c.Detail != "" {
				line += ": " + c.Detail
			}
			out = append(out, line)
		}
	}
	for _, p := range prev {
		if !slices.ContainsFunc(next, func(c runnerCLI) bool { return c.Name == p.Name }) {
			out = append(out, p.Name+": not found any more")
		}
	}
	return out
}

func statusLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(line)
}

func boolp(b bool) *bool { return &b }

// detectCLIsFn is detectCLIs, swapped in tests.
var detectCLIsFn = detectCLIs

// detectCLIs looks for each agent CLI and asks it whether it is signed in
// (5 seconds each).
func detectCLIs(ctx context.Context) []runnerCLI {
	out := []runnerCLI{}
	for _, name := range cliOrder {
		bin := cliBinaries[name]
		path, err := exec.LookPath(bin)
		if err != nil {
			continue
		}
		c := runnerCLI{Name: name}
		if v, _ := cliProbe(ctx, path, "--version"); v != "" {
			c.Version = versionRE.FindString(statusLine(v))
		}
		switch name {
		case "claude":
			if helpOut, hcode := cliProbe(ctx, path, "--help"); hcode != probeKilled {
				c.excludeDynamic = helpListsFlag(helpOut, "--exclude-dynamic-system-prompt-sections")
				c.excludeDynamicKnown = true
			}
			o, code := cliProbe(ctx, path, "auth", "status")
			var st struct {
				LoggedIn   bool   `json:"loggedIn"`
				AuthMethod string `json:"authMethod"`
				Email      string `json:"email"`
			}
			if json.Unmarshal([]byte(o), &st) == nil && (st.AuthMethod != "" || st.LoggedIn) {
				c.SignedIn = boolp(st.LoggedIn)
				if st.LoggedIn {
					c.Detail = st.AuthMethod
				}
			} else if code == probeKilled {
				c.Detail = probeUnfinished
			} else {
				c.SignedIn, c.Detail = boolp(code == 0), statusLine(o)
			}
		case "codex":
			o, code := cliProbe(ctx, path, "login", "status")
			if code == probeKilled {
				c.Detail = probeUnfinished
				break
			}
			c.SignedIn, c.Detail = boolp(code == 0), statusLine(o)
		case "cursor":
			c.SignedIn, c.Detail = cursorStatus(ctx, path)
		case "opencode":
			o, _ := cliProbe(ctx, path, "auth", "list")
			if m := credsRE.FindStringSubmatch(o); m != nil && m[1] != "0" {
				c.SignedIn, c.Detail = boolp(true), m[1]+" credentials saved"
			} else {
				c.Detail = "no saved credentials (free models only)"
			}
		case "antigravity":
			if helpOut, hcode := cliProbe(ctx, path, "--help"); hcode != probeKilled {
				c.disableSlash = helpListsFlag(helpOut, "--disable-slash-commands")
				c.disableSlashKnown = true
			}
			c.SignedIn, c.Detail, c.Models = antigravityStatusModels(ctx, path)
		}
		out = append(out, c)
	}
	return out
}

// helpListsFlag reports whether CLI --help output lists flag as an option
// definition line (e.g. "  --disable-slash-commands   Disable ..."), avoiding
// false positives on prose deprecation/removal notes — even when a prose note
// or wrapped line starts with the flag name (Audit 7051.3, 7523.4).
func helpListsFlag(helpOut, flag string) bool {
	for raw := range strings.SplitSeq(helpOut, "\n") {
		line := strings.TrimRight(raw, "\r")
		s := strings.TrimLeft(line, " \t")
		// Allow optional short flag prefix like "-x, --flag".
		if len(s) >= 4 && s[0] == '-' && s[1] != '-' && s[2] == ',' {
			s = strings.TrimLeft(s[3:], " \t")
		}
		if !strings.HasPrefix(s, flag) {
			continue
		}
		if helpFlagTailIsOption(s[len(flag):]) {
			return true
		}
	}
	return false
}

// helpFlagTailIsOption checks what follows a candidate flag token on a --help
// line: EOL, 2+ spaces or tab before description, "=VALUE" / ", -x" alias, or a
// single-space metavar placeholder (<val>, [val], UPPERCASE, or Go flag type)
// followed by EOL/2+ spaces/tab. Plain English prose ("--flag is deprecated")
// is rejected.
func helpFlagTailIsOption(rest string) bool {
	for {
		if rest == "" || strings.HasPrefix(rest, "  ") || strings.HasPrefix(rest, "\t") {
			return true
		}
		switch rest[0] {
		case '=':
			// --flag=<val> or --flag=VALUE followed by EOL or column separator.
			val, after := cutHelpToken(rest[1:])
			return val != "" && (after == "" || strings.HasPrefix(after, "  ") || strings.HasPrefix(after, "\t"))
		case ',':
			// --flag, -x ... or --flag, --alias ...
			next := strings.TrimLeft(rest[1:], " \t")
			if !strings.HasPrefix(next, "-") {
				return false
			}
			_, after := cutHelpToken(next)
			rest = after
			continue
		case ' ':
			tok, after := cutHelpToken(rest[1:])
			if tok == "" {
				return false
			}
			if after != "" && !strings.HasPrefix(after, "  ") && !strings.HasPrefix(after, "\t") {
				return false
			}
			if tok[0] == '<' || tok[0] == '[' || isUpperHelpMetavar(tok) {
				return true
			}
			if after == "" && isGoFlagType(tok) {
				return true
			}
			return false
		default:
			return false
		}
	}
}

func cutHelpToken(s string) (tok, after string) {
	if i := strings.IndexAny(s, " \t"); i >= 0 {
		return s[:i], s[i:]
	}
	return s, ""
}

func isUpperHelpMetavar(tok string) bool {
	hasUpper := false
	for _, r := range tok {
		if unicode.IsLower(r) {
			return false
		}
		if unicode.IsUpper(r) {
			hasUpper = true
		}
	}
	return hasUpper
}

func isGoFlagType(tok string) bool {
	switch tok {
	case "string", "int", "uint", "float", "bool", "duration", "value":
		return true
	}
	return false
}

// agyModelIDRE is a model's id, the first column of a row of `agy models`
// ("gemini-4-neon-high", "gemini-pro-orchestrator"): lowercase words joined
// by - or .
var agyModelIDRE = lazyre.New(`^[a-z][a-z0-9]*(?:[-.][a-z0-9]+)+$`)

// agyModelRow says a line of `agy models` lists a model. After any bullet or
// table glyph its first word is a model id, and either the id has a version
// number in it or a display name follows ("gemini-pro-orchestrator\t
// Orchestrator (Carbon)"): error words joined by dashes ("not-signed-in")
// have neither.
func agyModelRow(line string) bool {
	_, _, ok := parseAgyModelRow(line)
	return ok
}

func parseAgyModelRow(line string) (id, label string, ok bool) {
	line = strings.TrimLeftFunc(line, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	words := strings.Fields(line)
	if len(words) == 0 || !agyModelIDRE.MatchString(words[0]) {
		return "", "", false
	}
	if !strings.ContainsAny(words[0], "0123456789") && (len(words) <= 1 || !unicode.IsUpper([]rune(words[1])[0])) {
		return "", "", false
	}
	id = words[0]
	if rest := strings.TrimSpace(strings.TrimPrefix(line, id)); rest != "" {
		// Tab- or multi-space-separated display label in `agy models` output.
		if tab := strings.IndexByte(rest, '\t'); tab >= 0 {
			rest = strings.TrimSpace(rest[:tab])
		} else if gap := strings.Index(rest, "  "); gap >= 0 {
			rest = strings.TrimSpace(rest[:gap])
		}
		label = rest
	}
	return id, label, true
}

// agySignedOutPhrases are what agy says when it has no sign-in; dashes and
// underscores are read as spaces ("not-signed-in").
var agySignedOutPhrases = []string{"not logged in", "not signed in", "please sign in", "sign in to", "not authenticated", "login required", "unauthenticated", "authentication required"}

// antigravityStatus asks agy for its available models: exit 0 with model rows
// proves the Google subscription is signed in; a non-zero exit or auth error
// means signed out, and anything else is unknown.
func antigravityStatus(ctx context.Context, path string) (*bool, string) {
	signedIn, detail, _ := antigravityStatusModels(ctx, path)
	return signedIn, detail
}

func antigravityStatusModels(ctx context.Context, path string) (*bool, string, []core.RunnerModel) {
	o, code := cliProbe(ctx, path, "models")
	if code == probeKilled {
		return nil, probeUnfinished, nil
	}
	low := strings.NewReplacer("-", " ", "_", " ").Replace(strings.ToLower(o))
	if code != 0 || slices.ContainsFunc(agySignedOutPhrases, func(p string) bool { return strings.Contains(low, p) }) {
		return boolp(false), cmpStr(statusLine(o), "Not signed in"), nil
	}
	var models []core.RunnerModel
	seen := map[string]bool{}
	for _, line := range strings.Split(o, "\n") {
		line = strings.TrimSpace(line)
		// Strip spinner fragments ("Fetching available models...") emitted before the table.
		if idx := strings.LastIndex(line, "\r"); idx >= 0 {
			line = strings.TrimSpace(line[idx+1:])
		}
		if id, label, ok := parseAgyModelRow(line); ok && !seen[id] {
			seen[id] = true
			models = append(models, core.RunnerModel{ID: id, Label: label})
		}
	}
	if len(models) > 0 {
		return boolp(true), fmt.Sprintf("%d models available", len(models)), models
	}
	return nil, statusLine(o), nil
}

// cursorStatus asks cursor-agent whether it is signed in and, when it is,
// which plan the account is on ("Pro+ plan, robin@example.com"): the plan
// decides how much Grok and the other Cursor models a month or week holds.
// Older versions print only text, which is read as before.
func cursorStatus(ctx context.Context, path string) (*bool, string) {
	o, jcode := cliProbe(ctx, path, "status", "--format", "json")
	if jcode == probeKilled {
		return nil, probeUnfinished
	}
	var st struct {
		Status          string `json:"status"`
		IsAuthenticated bool   `json:"isAuthenticated"`
		Message         string `json:"message"`
		UserInfo        struct {
			Email string `json:"email"`
		} `json:"userInfo"`
	}
	if json.Unmarshal([]byte(o), &st) != nil || st.Status == "" {
		o, code := cliProbe(ctx, path, "status")
		low := strings.ToLower(o)
		switch {
		case code == probeKilled:
			return nil, probeUnfinished
		case strings.Contains(low, "not logged in") || strings.Contains(low, "not authenticated") || strings.Contains(low, "login required"):
			return boolp(false), statusLine(o)
		case strings.Contains(low, "logged in") || strings.Contains(low, "authenticated"):
			return boolp(true), statusLine(o)
		case code != 0:
			return boolp(false), statusLine(o)
		}
		return nil, statusLine(o)
	}
	if !st.IsAuthenticated {
		return boolp(false), cmpStr(st.Message, "Not logged in")
	}
	detail := st.UserInfo.Email
	var about struct {
		Tier string `json:"subscriptionTier"`
	}
	if a, _ := cliProbe(ctx, path, "about", "--format", "json"); json.Unmarshal([]byte(a), &about) == nil && about.Tier != "" {
		detail = strings.TrimSuffix(strings.Join([]string{about.Tier + " plan", detail}, ", "), ", ")
	}
	return boolp(true), detail
}
