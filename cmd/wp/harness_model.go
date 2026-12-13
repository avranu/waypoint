package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/strength"
)

const (
	harnessModelHeadMax = 4 << 20
	harnessModelTailMax = 1 << 20
)

var (
	markJSONModel       = []byte(`"model"`)
	markClaudeAssistant = []byte(`"assistant"`)
	markCodexContext    = []byte(`"turn_context"`)
	markCodexMeta       = []byte(`"session_meta"`)
)

// claudeTranscriptOfSession locates the Claude Code transcript JSONL file for
// session id under <claudeConfigDir>/projects/*/<id>.jsonl.
func claudeTranscriptOfSession(id string) string {
	if id == "" || !reSafeID.MatchString(id) || id == "." || id == ".." {
		return ""
	}
	if p := regularTranscriptFile(os.Getenv("WAYPOINT_TRANSCRIPT")); p != "" && filepath.Base(p) == id+".jsonl" {
		return p
	}
	m, _ := filepath.Glob(filepath.Join(claudeConfigDir(), "projects", "*", id+".jsonl"))
	for _, p := range m {
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 { // #nosec G703 -- id validated by reSafeID
			return p
		}
	}
	return ""
}

// antigravityTranscriptOfSession locates the active Antigravity transcript for
// conversation id without scanning Claude Code's projects directory.
func antigravityTranscriptOfSession(id string) string {
	if id == "" || !reSafeID.MatchString(id) || id == "." || id == ".." {
		return ""
	}
	home, _ := harnessHomeFn()
	for _, brainDir := range antigravityBrainRoots(home) {
		for _, name := range []string{"transcript.jsonl", "transcript_full.jsonl"} {
			p := filepath.Join(brainDir, id, ".system_generated", "logs", name)
			if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 { // #nosec G703 -- id validated by reSafeID
				return p
			}
		}
	}
	return ""
}

// codexTranscriptOfSession locates a Codex rollout JSONL file matching a native
// thread/session ID under $CODEX_HOME/sessions or archived_sessions.
func codexTranscriptOfSession(id string) string {
	if id == "" || !reSafeID.MatchString(id) || id == "." || id == ".." {
		return ""
	}
	home, _ := harnessHomeFn()
	root := codexHomeDir(home)
	if root == "" {
		return ""
	}
	suffix := "-" + id + ".jsonl" // rollout-<time>-<id>.jsonl; a bare suffix could match another session
	var found string
	for _, sub := range []string{"sessions", "archived_sessions"} {
		dir := filepath.Join(root, sub)
		if _, err := os.Stat(dir); err != nil { // #nosec G703 -- user's local CODEX_HOME directory
			continue
		}
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error { // #nosec G703 -- walking user's local CODEX_HOME
			if err != nil || d.IsDir() {
				return nil
			}
			if strings.HasSuffix(d.Name(), suffix) {
				found = p
				return fs.SkipAll
			}
			return nil
		})
		if found != "" {
			return found
		}
	}
	return ""
}

// pickWeakerModel chooses the weaker of cur and cand (matching core.weakerRejecter
// so a session that ran on a weaker model cannot upgrade its rejection authority
// by switching models mid-transcript).
func pickWeakerModel(cur, cand string) string {
	if cur == "" {
		return cand
	}
	if cand == "" || cand == cur {
		return cur
	}
	a := strength.Parse(cand, "")
	b := strength.Parse(cur, "")
	if !a.Known() {
		if b.Known() {
			return cand
		}
		return cur
	}
	if !b.Known() {
		return cur
	}
	if v, _ := strength.Compare(a, b); v == strength.Weaker {
		return cand
	}
	return cur
}

func pickWeakerEffort(cur, cand string) string {
	cand = strings.ToLower(strings.TrimSpace(cand))
	ci := slices.Index(strength.Efforts, cand)
	if ci < 0 {
		return cur
	}
	if cur == "" {
		return cand
	}
	if curIdx := slices.Index(strength.Efforts, cur); curIdx < 0 || ci < curIdx {
		return cand
	}
	return cur
}

// scanBoundedLines visits JSONL lines from path: up to harnessModelHeadMax bytes
// from the start, plus the trailing harnessModelTailMax bytes when the file is
// larger so mid-session model changes are still observed.
func scanBoundedLines(path string, fn func([]byte)) {
	f, err := os.Open(path) // #nosec G304 -- local harness transcript path
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return
	}
	readRange := func(r io.Reader, limit int64, skipFirst bool) {
		br := bufio.NewReaderSize(io.LimitReader(r, limit), 64<<10)
		first := true
		for {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				if !first || !skipFirst {
					fn(line)
				}
				first = false
			}
			if err != nil {
				break
			}
		}
	}
	readRange(f, harnessModelHeadMax, false)
	if fi.Size() > harnessModelHeadMax {
		tailOff := fi.Size() - harnessModelTailMax
		if tailOff < harnessModelHeadMax {
			tailOff = harnessModelHeadMax
		}
		if _, err := f.Seek(tailOff-1, io.SeekStart); err == nil {
			// Start one byte early: the first "line" is then either the
			// previous line's newline (boundary) or a partial line; skip it.
			readRange(f, harnessModelTailMax+1, true)
		}
	}
}

// antigravityTranscriptModel reads PLANNER_RESPONSE model names from an
// Antigravity transcript and returns the weakest model observed (which equals
// the active model whenever the session stayed on one model).
func antigravityTranscriptModel(path string) string {
	var weakest string
	scanBoundedLines(path, func(line []byte) {
		if !bytes.Contains(line, markAgyPlannerResponse) || !bytes.Contains(line, markJSONModel) {
			return
		}
		var l struct {
			Type  string `json:"type"`
			Model string `json:"model"`
		}
		if json.Unmarshal(line, &l) != nil || l.Type != "PLANNER_RESPONSE" {
			return
		}
		m := cleanModel(l.Model)
		if m == "" || strings.EqualFold(m, "auto") || strings.HasPrefix(m, "<") {
			return
		}
		weakest = pickWeakerModel(weakest, m)
	})
	return weakest
}

// codexTranscriptModel extracts the weakest model and effort recorded in a
// Codex rollout JSONL transcript (turn_context / session_meta lines).
func codexTranscriptModel(path string) (model, effort string) {
	scanBoundedLines(path, func(line []byte) {
		if !bytes.Contains(line, markJSONModel) {
			return
		}
		if !bytes.Contains(line, markCodexContext) && !bytes.Contains(line, markCodexMeta) {
			return
		}
		var l struct {
			Type    string `json:"type"`
			Model   string `json:"model"`
			Effort  string `json:"effort"`
			Payload *struct {
				Model           string `json:"model"`
				Effort          string `json:"effort"`
				ReasoningEffort string `json:"reasoning_effort"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &l) != nil || (l.Type != "turn_context" && l.Type != "session_meta") {
			return
		}
		m := cleanModel(l.Model)
		e := l.Effort
		if l.Payload != nil {
			if m == "" {
				m = cleanModel(l.Payload.Model)
			}
			if e == "" {
				e = cmpStr(l.Payload.Effort, l.Payload.ReasoningEffort)
			}
		}
		if m != "" && !strings.EqualFold(m, "auto") && !strings.HasPrefix(m, "<") {
			model = pickWeakerModel(model, m)
		}
		if e != "" {
			effort = pickWeakerEffort(effort, e)
		}
	})
	return model, effort
}

// claudeTranscriptModel extracts the weakest main-thread model and effort
// recorded on assistant messages in a Claude Code JSONL transcript, skipping
// sidechain (subagent) and synthetic ("<...>") records.
func claudeTranscriptModel(path string) (model, effort string) {
	scanBoundedLines(path, func(line []byte) {
		if !bytes.Contains(line, markClaudeAssistant) || !bytes.Contains(line, markJSONModel) {
			return
		}
		var l struct {
			Type          string `json:"type"`
			Sidechain     bool   `json:"isSidechain"`
			Effort        string `json:"effort"`
			PerTurnEffort string `json:"perTurnEffort"`
			Message       *struct {
				Model string `json:"model"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &l) != nil || l.Type != "assistant" || l.Sidechain || l.Message == nil {
			return
		}
		m := cleanModel(l.Message.Model)
		if m == "" || strings.EqualFold(m, "auto") || strings.HasPrefix(m, "<") {
			return
		}
		model = pickWeakerModel(model, m)
		if e := cmpStr(strings.TrimSpace(l.PerTurnEffort), strings.TrimSpace(l.Effort)); e != "" {
			effort = pickWeakerEffort(effort, e)
		}
	})
	return model, effort
}

// harnessSessionModel extracts the active session's model and effort from the
// local harness transcript when the harness did not pass them directly.
func harnessSessionModel(cliName, sessionID, transcriptPath string) (model, effort string) {
	switch cliName {
	case "claude":
		p := strings.TrimSpace(transcriptPath)
		if p == "" {
			p = claudeTranscriptOfSession(sessionID)
		}
		if p != "" {
			model, effort = claudeTranscriptModel(p)
		}
	case "antigravity":
		p := strings.TrimSpace(transcriptPath)
		if p != "" {
			p = canonicalAntigravityUsagePath(p)
		} else {
			p = antigravityTranscriptOfSession(sessionID)
		}
		if p != "" {
			model = antigravityTranscriptModel(p)
		}
	case "codex":
		p := strings.TrimSpace(transcriptPath)
		if p == "" {
			p = codexTranscriptOfSession(sessionID)
		}
		if p != "" {
			model, effort = codexTranscriptModel(p)
		}
	}
	if effort == "" && model != "" {
		effort = strength.Parse(model, "").Effort
	}
	return model, effort
}

// harnessModelEffort returns the cached local model and effort for a harness
// session, reading the local transcript at most once per wp invocation.
func (c *cli) harnessModelEffort(cliName, sessionID string) (model, effort string) {
	if cliName == "" || sessionID == "" {
		return "", ""
	}
	key := cliName + "|" + sessionID
	if c.harnessModelKey == key {
		return c.harnessModelVal, c.harnessEffortVal
	}
	m, eff := harnessSessionModel(cliName, sessionID, "")
	c.harnessModelKey, c.harnessModelVal, c.harnessEffortVal = key, m, eff
	return m, eff
}
