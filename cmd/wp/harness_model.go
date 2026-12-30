package main

import (
	"bufio"
	"bytes"
	"database/sql"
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

// normalizeObservedModel strips context-window suffixes and whitespace and
// drops empty, "auto", or synthetic placeholder model strings.
func normalizeObservedModel(m string) string {
	m = cleanModel(m)
	if m == "" || strings.EqualFold(m, "auto") || strings.HasPrefix(m, "<") {
		return ""
	}
	return m
}

func readBoundedRange(r io.Reader, limit int64, skipFirst bool, fn func([]byte)) {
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

// scanBoundedLines visits JSONL lines from path: up to harnessModelHeadMax bytes
// from the start, plus the trailing harnessModelTailMax bytes when the file is
// larger so mid-session model changes are still observed.
func scanBoundedLines(path string, fn func([]byte)) {
	f, err := os.Open(path) // #nosec G304 G703 -- local harness transcript path
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return
	}
	readBoundedRange(f, harnessModelHeadMax, false, fn)
	if fi.Size() > harnessModelHeadMax {
		tailOff := fi.Size() - harnessModelTailMax
		if tailOff < harnessModelHeadMax {
			tailOff = harnessModelHeadMax
		}
		if _, err := f.Seek(tailOff-1, io.SeekStart); err == nil {
			// Start one byte early: the first "line" is then either the
			// previous line's newline (boundary) or a partial line; skip it.
			readBoundedRange(f, harnessModelTailMax+1, true, fn)
		}
	}
}

// scanTailOnly scans the trailing harnessModelTailMax bytes of path (or the
// entire file when smaller). Unlike scanBoundedLines, it never falls back to
// the start of the file: callers asking for the *latest* model must not mistake
// an early session model for the active one when recent tool output exceeds
// harnessModelTailMax.
func scanTailOnly(path string, fn func([]byte)) {
	f, err := os.Open(path) // #nosec G304 G703 -- local harness transcript path
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return
	}
	if fi.Size() <= harnessModelTailMax+1 {
		// When fi.Size() <= harnessModelTailMax+1, tailOff <= 1 so seeking to
		// tailOff-1 lands at byte 0 (a true line start, not a preceding byte).
		// Read from byte 0 with skipFirst=false so line 1 is never dropped.
		readBoundedRange(f, fi.Size(), false, fn)
		return
	}
	tailOff := fi.Size() - harnessModelTailMax
	if _, err := f.Seek(tailOff-1, io.SeekStart); err == nil {
		readBoundedRange(f, harnessModelTailMax+1, true, fn)
	}
}

func parseAntigravityModelLine(line []byte) string {
	if !bytes.Contains(line, markAgyPlannerResponse) || !bytes.Contains(line, markJSONModel) {
		return ""
	}
	var l struct {
		Type  string `json:"type"`
		Model string `json:"model"`
	}
	if json.Unmarshal(line, &l) != nil || l.Type != "PLANNER_RESPONSE" {
		return ""
	}
	return normalizeObservedModel(l.Model)
}

// antigravityTranscriptModel reads PLANNER_RESPONSE model names from an
// Antigravity transcript and returns the weakest model observed (which equals
// the active model whenever the session stayed on one model).
func antigravityTranscriptModel(path string) string {
	var weakest string
	scanBoundedLines(path, func(line []byte) {
		if m := parseAntigravityModelLine(line); m != "" {
			weakest = pickWeakerModel(weakest, m)
		}
	})
	return weakest
}

// antigravityTranscriptLatestModel reads the most recently recorded
// PLANNER_RESPONSE model name from the tail of an Antigravity transcript.
func antigravityTranscriptLatestModel(path string) string {
	var latest string
	scanTailOnly(path, func(line []byte) {
		if m := parseAntigravityModelLine(line); m != "" {
			latest = m
		}
	})
	return latest
}

func parseCodexModelLine(line []byte) (model, effort string, ok bool) {
	if !bytes.Contains(line, markJSONModel) {
		return "", "", false
	}
	if !bytes.Contains(line, markCodexContext) && !bytes.Contains(line, markCodexMeta) {
		return "", "", false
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
		return "", "", false
	}
	m := normalizeObservedModel(l.Model)
	e := strings.TrimSpace(l.Effort)
	if l.Payload != nil {
		if m == "" {
			m = normalizeObservedModel(l.Payload.Model)
		}
		if e == "" {
			e = strings.TrimSpace(cmpStr(l.Payload.Effort, l.Payload.ReasoningEffort))
		}
	}
	return m, e, m != "" || e != ""
}

// codexTranscriptModel extracts the weakest model and effort recorded in a
// Codex rollout JSONL transcript (turn_context / session_meta lines).
func codexTranscriptModel(path string) (model, effort string) {
	scanBoundedLines(path, func(line []byte) {
		m, e, ok := parseCodexModelLine(line)
		if !ok {
			return
		}
		if m != "" {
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
		m := normalizeObservedModel(l.Message.Model)
		if m == "" {
			return
		}
		model = pickWeakerModel(model, m)
		if e := cmpStr(strings.TrimSpace(l.PerTurnEffort), strings.TrimSpace(l.Effort)); e != "" {
			effort = pickWeakerEffort(effort, e)
		}
	})
	return model, effort
}

// codexTranscriptLatestModel extracts the most recently recorded model and
// effort from the tail of a Codex rollout JSONL transcript.
func codexTranscriptLatestModel(path string) (model, effort string) {
	scanTailOnly(path, func(line []byte) {
		m, e, ok := parseCodexModelLine(line)
		if !ok {
			return
		}
		if m != "" {
			if m != model {
				model, effort = m, e
			} else if e != "" {
				effort = e
			}
		} else if e != "" && model != "" {
			effort = e
		}
	})
	return model, effort
}

func harnessTranscriptPath(cliName, sessionID, transcriptPath string) string {
	switch cliName {
	case "claude":
		p := strings.TrimSpace(transcriptPath)
		if p == "" {
			p = claudeTranscriptOfSession(sessionID)
		}
		return p
	case "antigravity":
		p := strings.TrimSpace(transcriptPath)
		if p != "" {
			return canonicalAntigravityUsagePath(p)
		}
		return antigravityTranscriptOfSession(sessionID)
	case "codex":
		p := strings.TrimSpace(transcriptPath)
		if p != "" {
			return p
		}
		return codexTranscriptOfSession(sessionID)
	}
	return ""
}

func isPlaceholderModelSegment(s string) bool {
	s = strings.TrimSpace(s)
	return s == "" ||
		strings.EqualFold(s, "auto") ||
		strings.EqualFold(s, "inherit") ||
		strings.EqualFold(s, "default") ||
		strings.EqualFold(s, "none") ||
		strings.EqualFold(s, "unknown") ||
		strings.HasPrefix(s, "<")
}

func hasPlaceholderModel(s string) bool {
	s = strings.TrimSpace(s)
	if isPlaceholderModelSegment(s) {
		return true
	}
	for _, seg := range strings.Split(s, "/") {
		if isPlaceholderModelSegment(seg) {
			return true
		}
	}
	return false
}

// parseOpenCodeStoredModel normalizes a model value stored in opencode.db,
// which may be either a JSON object ({"providerID":"opencode-go","id":"muse-ember-1.1","variant":"high"})
// or a plain "provider/model" string.
func parseOpenCodeStoredModel(raw string) (model, effort string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if strings.HasPrefix(raw, "{") {
		var obj struct {
			ID         string `json:"id"`
			ModelID    string `json:"modelID"`
			ProviderID string `json:"providerID"`
			Variant    string `json:"variant"`
		}
		if json.Unmarshal([]byte(raw), &obj) == nil {
			id := strings.TrimSpace(cmpStr(obj.ID, obj.ModelID))
			if hasPlaceholderModel(id) {
				return "", ""
			}
			prov := strings.TrimSpace(obj.ProviderID)
			if prov != "" && !strings.HasPrefix(id, prov+"/") {
				model = prov + "/" + id
			} else {
				model = id
			}
			norm := normalizeObservedModel(model)
			if hasPlaceholderModel(norm) {
				return "", ""
			}
			v := strings.ToLower(strings.TrimSpace(obj.Variant))
			if slices.Contains(strength.Efforts, v) {
				effort = v
			}
			return norm, effort
		}
	}
	norm := normalizeObservedModel(raw)
	if hasPlaceholderModel(norm) {
		return "", ""
	}
	return norm, ""
}

// parseOpenCodeMessageData extracts the assistant model/effort from either
// OpenCode v2's `session_message.data` or v1's `message.data` JSON payload.
func parseOpenCodeMessageData(raw string, requireAssistantRole bool) (model, effort string) {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "{") {
		return "", ""
	}
	var msg struct {
		Role       string          `json:"role"`
		Model      json.RawMessage `json:"model"`
		ModelID    string          `json:"modelID"`
		ProviderID string          `json:"providerID"`
		Variant    string          `json:"variant"`
	}
	if json.Unmarshal([]byte(raw), &msg) != nil {
		return "", ""
	}
	if requireAssistantRole && !strings.EqualFold(strings.TrimSpace(msg.Role), "assistant") {
		return "", ""
	}
	if len(msg.Model) > 0 {
		var s string
		if json.Unmarshal(msg.Model, &s) == nil {
			if m, e := parseOpenCodeStoredModel(s); m != "" {
				return m, e
			}
		} else if m, e := parseOpenCodeStoredModel(string(msg.Model)); m != "" {
			return m, e
		}
	}
	if id := strings.TrimSpace(msg.ModelID); id != "" && !hasPlaceholderModel(id) {
		cand := id
		if prov := strings.TrimSpace(msg.ProviderID); prov != "" && !strings.HasPrefix(id, prov+"/") {
			cand = prov + "/" + id
		}
		norm := normalizeObservedModel(cand)
		if norm != "" && !hasPlaceholderModel(norm) {
			eff := ""
			v := strings.ToLower(strings.TrimSpace(msg.Variant))
			if slices.Contains(strength.Efforts, v) {
				eff = v
			}
			return norm, eff
		}
	}
	return "", ""
}

// openOpenCodeReadOnlyDB opens the local opencode.db strictly read-only with a
// short busy timeout. Shared by opencodeSessionModel and
// opencodeSessionModelsAndTime (Audit 7144.20).
func openOpenCodeReadOnlyDB() (*sql.DB, bool) {
	dbPath := openCodeDBPath()
	if dbPath == "" {
		return nil, false
	}
	fi, err := os.Lstat(dbPath)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return nil, false
	}
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(filepath.ToSlash(dbPath))
	dsn := "file:" + esc + "?mode=ro&_pragma=busy_timeout(200)&_pragma=query_only(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, false
	}
	return db, true
}

// opencodeSessionModel reads the model recorded for sessionID in opencode.db
// (strictly read-only), checking v2's session_v2/session_message tables and
// v1's session/message tables. When latest is false, it scans all recorded
// session and assistant message models and returns the weakest (preserving
// WP-2228 audit rejection anti-spoofing); when latest is true, it returns the
// most recent model (for WP-2283 mid-session switch detection).
func opencodeSessionModel(sessionID string, latest bool) (model, effort string) {
	if sessionID == "" || !reSafeID.MatchString(sessionID) {
		return "", ""
	}
	db, ok := openOpenCodeReadOnlyDB()
	if !ok {
		return "", ""
	}
	defer func() { _ = db.Close() }()

	if latest {
		for _, table := range []string{"session_v2", "session"} {
			var raw string
			// #nosec G202 -- table name is from a fixed allowlist above
			if err := db.QueryRow(`SELECT coalesce(model, '') FROM `+table+` WHERE id = ? LIMIT 1`, sessionID).Scan(&raw); err == nil {
				if m, e := parseOpenCodeStoredModel(raw); m != "" {
					return m, e
				}
			}
		}
		if rows, err := db.Query(`SELECT coalesce(data, '') FROM session_message WHERE session_id = ? AND type = 'assistant' ORDER BY time_created DESC LIMIT 200`, sessionID); err == nil {
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var d string
				if rows.Scan(&d) == nil {
					if m, e := parseOpenCodeMessageData(d, false); m != "" {
						return m, e
					}
				}
			}
		}
		if rows, err := db.Query(`SELECT coalesce(data, '') FROM message WHERE session_id = ? ORDER BY time_created DESC LIMIT 200`, sessionID); err == nil {
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				var d string
				if rows.Scan(&d) == nil {
					if m, e := parseOpenCodeMessageData(d, true); m != "" {
						return m, e
					}
				}
			}
		}
		return "", ""
	}

	var weakModel, weakEffort string
	consider := func(m, eff string) {
		if m == "" {
			return
		}
		next := pickWeakerModel(weakModel, m)
		if next != weakModel {
			weakModel = next
			weakEffort = eff
		} else if m == weakModel {
			weakEffort = pickWeakerEffort(weakEffort, eff)
		}
	}
	for _, table := range []string{"session_v2", "session"} {
		var raw string
		// #nosec G202 -- table name is from a fixed allowlist above
		if err := db.QueryRow(`SELECT coalesce(model, '') FROM `+table+` WHERE id = ? LIMIT 1`, sessionID).Scan(&raw); err == nil {
			if m, e := parseOpenCodeStoredModel(raw); m != "" {
				consider(m, e)
			}
		}
	}
	// Scan all assistant message rows for the session so long sessions (>2000
	// messages) cannot hide a mid-session downgrade (WP-2228 / Audit 7144.8).
	for _, q := range []struct {
		sql               string
		requireAssistRole bool
	}{
		{`SELECT coalesce(data, '') FROM session_message WHERE session_id = ? AND type = 'assistant'`, false},
		{`SELECT coalesce(data, '') FROM message WHERE session_id = ?`, true},
	} {
		if rows, err := db.Query(q.sql, sessionID); err == nil {
			for rows.Next() {
				var d string
				if rows.Scan(&d) == nil {
					if m, e := parseOpenCodeMessageData(d, q.requireAssistRole); m != "" {
						consider(m, e)
					}
				}
			}
			_ = rows.Close()
		}
	}
	return weakModel, weakEffort
}

// resolveHarnessTranscriptModel reads a harness transcript and returns
// (model, effort), filling effort from the model suffix when the
// transcript did not carry a separate effort field. When latest is false, it
// scans head+tail for the weakest model (for server/header anti-spoofing,
// WP-2228); when latest is true, it scans only the tail for the most recent
// model (for mid-session switch detection, WP-2283).
func resolveHarnessTranscriptModel(cliName, sessionID, transcriptPath string, latest bool) (model, effort string) {
	if cliName == "opencode" {
		model, effort = opencodeSessionModel(sessionID, latest)
		if effort == "" && model != "" {
			effort = strength.Parse(model, "").Effort
		}
		return model, effort
	}
	if p := harnessTranscriptPath(cliName, sessionID, transcriptPath); p != "" {
		switch cliName {
		case "claude":
			if !latest { // Claude Code reports a switch itself (PostModelSwitch)
				model, effort = claudeTranscriptModel(p)
			}
		case "antigravity":
			if latest {
				model = antigravityTranscriptLatestModel(p)
			} else {
				model = antigravityTranscriptModel(p)
			}
		case "codex":
			if latest {
				model, effort = codexTranscriptLatestModel(p)
			} else {
				model, effort = codexTranscriptModel(p)
			}
		default:
			return "", ""
		}
	}
	if effort == "" && model != "" {
		effort = strength.Parse(model, "").Effort
	}
	return model, effort
}

// harnessSessionModel extracts the active session's weakest model and effort
// from the local harness transcript when the harness did not pass them directly
// (preserving WP-2228 audit rejection authority hardening).
func harnessSessionModel(cliName, sessionID, transcriptPath string) (model, effort string) {
	return resolveHarnessTranscriptModel(cliName, sessionID, transcriptPath, false)
}

// harnessLatestModel extracts the most recently observed model and effort from
// the local harness transcript for mid-session model switch detection (WP-2283).
func harnessLatestModel(cliName, sessionID, transcriptPath string) (model, effort string) {
	return resolveHarnessTranscriptModel(cliName, sessionID, transcriptPath, true)
}

// harnessModelEffort returns the cached local model and effort for a harness
// session, reading the local transcript at most once per wp invocation.
func (c *cli) harnessModelEffort(cliName, sessionID string) (model, effort string) {
	if cliName == "" || sessionID == "" {
		return "", ""
	}
	key := cliName + "|" + sessionID
	c.harnessModelMu.Lock()
	if c.harnessModelKey == key {
		m, eff := c.harnessModelVal, c.harnessEffortVal
		c.harnessModelMu.Unlock()
		return m, eff
	}
	c.harnessModelMu.Unlock()
	m, eff := harnessSessionModel(cliName, sessionID, "")
	c.harnessModelMu.Lock()
	c.harnessModelKey, c.harnessModelVal, c.harnessEffortVal = key, m, eff
	c.harnessModelMu.Unlock()
	return m, eff
}
