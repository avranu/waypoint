package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/strength"
	"git.jmann.me/claude/waypoint/internal/harness"
)

// harnessCall is one normalized model call (or compaction/error marker) emitted
// by a non-Claude harness reader so both wp report usage (window scan) and
// wp report usage --session (burn tree) share one canonical parser per harness.
type harnessCall struct {
	Key      string // per-call dedupe key
	Rewrite  bool   // true for Antigravity: later line for same Key replaces earlier
	Session  string
	AgentID  string // "main" or subagent conversation/session id
	Kind     string // "main" or subagent kind
	Desc     string // optional subagent title/description
	Depth    int    // subagent nesting depth (0 for main)
	Main     bool
	Harness  string // "antigravity", "codex", "opencode", "gemini-cli"
	File     string
	Cwd      string
	Prompt   string // first user prompt observed for the session
	TS       int64  // unix milliseconds
	Model    string
	Input    int64   // uncached input tokens
	Output   int64   // output + thinking/reasoning tokens
	CW5      int64   // 5m cache write tokens
	CW1      int64   // 1h cache write tokens
	CR       int64   // cache read tokens
	CostHint float64 // optional harness-recorded USD when model has no listed price
	Trigger  string
	Tools    []harnessToolCall
	Error    string
	Compact  bool
}

type harnessToolCall struct {
	CallID  string
	Name    string
	Input   json.RawMessage
	Outcome string // "ok", "error", or ""/"unknown"
}

// harnessTriggerState tracks the pending call trigger across turns for all
// non-Claude parsers (Antigravity, Codex, Gemini CLI, OpenCode) so user
// prompts, tool results, compactions, and zero-token/errored retries follow
// one consistent state machine.
type harnessTriggerState struct {
	trig     string
	lastTool string
	started  bool
}

func (s *harnessTriggerState) onUser(isMain, isNotif bool) {
	switch {
	case !isMain && !s.started:
		s.trig = "subagent task prompt"
	case isNotif:
		s.trig = "notification/peer message"
	default:
		s.trig = "typed prompt"
	}
	s.lastTool = ""
	s.started = true
}

func (s *harnessTriggerState) onCompact() {
	s.trig = "compaction/resume"
	s.lastTool = ""
}

func (s *harnessTriggerState) next(isMain bool) string {
	if s.trig != "" {
		return s.trig
	}
	if s.lastTool != "" {
		return "tool result: " + s.lastTool
	}
	if !isMain {
		return "subagent task prompt"
	}
	return "session start"
}

func (s *harnessTriggerState) afterCall(tools []harnessToolCall, errored bool) {
	if errored {
		s.afterNoUsage(tools)
		return
	}
	s.started = true
	if len(tools) > 0 {
		s.lastTool = tools[len(tools)-1].Name
		s.trig = ""
	} else {
		s.lastTool = ""
		s.trig = "continuation"
	}
}

// afterNoUsage preserves pending trigger state across empty/zero-token/failed
// turns unless the turn invoked a tool, in which case that tool becomes the
// next trigger.
func (s *harnessTriggerState) afterNoUsage(tools []harnessToolCall) {
	if len(tools) > 0 {
		s.lastTool = tools[len(tools)-1].Name
		s.trig = ""
		s.started = true
	}
}

// costHintParts distributes a harness-recorded scalar USD cost across whParts.
// When a family/vendor price row yields non-zero component costs, costHint is
// scaled proportionally across those components; if only one token bucket is
// non-zero, 100% belongs to that bucket; otherwise it is booked honestly under
// Unattributed so Input/Output/Read are never fabricated or misattributed.
func costHintParts(costHint float64, ref *burnPrice, model string, in, out, cw5, cw1, cr int64) whParts {
	if ref != nil {
		inUSD, outUSD, cw5USD, cw1USD, crUSD := ref.costParts(model, in, out, cw5, cw1, cr)
		if sum := inUSD + outUSD + cw5USD + cw1USD + crUSD; sum > 0 {
			scale := costHint / sum
			return whParts{
				Input:   inUSD * scale,
				Output:  outUSD * scale,
				Write5m: cw5USD * scale,
				Write1h: cw1USD * scale,
				Read:    crUSD * scale,
			}
		}
	}
	nonZero := 0
	if in > 0 {
		nonZero++
	}
	if out > 0 {
		nonZero++
	}
	if cw5 > 0 {
		nonZero++
	}
	if cw1 > 0 {
		nonZero++
	}
	if cr > 0 {
		nonZero++
	}
	if nonZero == 1 {
		switch {
		case in > 0:
			return whParts{Input: costHint}
		case out > 0:
			return whParts{Output: costHint}
		case cw5 > 0:
			return whParts{Write5m: costHint}
		case cw1 > 0:
			return whParts{Write1h: costHint}
		case cr > 0:
			return whParts{Read: costHint}
		}
	}
	return whParts{Unattributed: costHint}
}

// resolveHarnessCost computes list-price USD parts for a harness call using one
// shared policy across wp report usage (guardFallback=false) and --session
// (guardFallback=true). An exact listed model price (including an explicit $0
// row) always wins; CostHint beats guessed family/vendor fallbacks when present;
// family-inherited matches report assumedAs in --session (matching burnTree.price);
// unpriced non-free models (and deleted tombstones) return assumed=true with
// assumedAs="" so both reports surface them under unpriced_models instead of
// silently printing $0.
func resolveHarnessCost(prices []burnPrice, model string, in, out, cw5, cw1, cr int64, costHint float64, guardFallback bool) (parts whParts, assumed bool, assumedAs string) {
	p, exact, known, deleted := burnPriceLookup(prices, model)
	if exact && !deleted {
		inUSD, outUSD, cw5USD, cw1USD, crUSD := p.costParts(model, in, out, cw5, cw1, cr)
		return whParts{Input: inUSD, Output: outUSD, Write5m: cw5USD, Write1h: cw1USD, Read: crUSD}, false, ""
	}
	if !deleted && costHint > 0 {
		var ref *burnPrice
		if known {
			ref = &p
		} else if gp, basis := burnGuardPrice(prices, model); basis == burnFamily || basis == burnBlind {
			ref = &gp
		}
		return costHintParts(costHint, ref, model, in, out, cw5, cw1, cr), false, ""
	}
	if known {
		inUSD, outUSD, cw5USD, cw1USD, crUSD := p.costParts(model, in, out, cw5, cw1, cr)
		parts = whParts{Input: inUSD, Output: outUSD, Write5m: cw5USD, Write1h: cw1USD, Read: crUSD}
		if guardFallback {
			return parts, true, p.Model
		}
		return parts, false, ""
	}
	if guardFallback {
		gp, basis := burnGuardPrice(prices, model)
		inUSD, outUSD, cw5USD, cw1USD, crUSD := gp.costParts(model, in, out, cw5, cw1, cr)
		parts = whParts{Input: inUSD, Output: outUSD, Write5m: cw5USD, Write1h: cw1USD, Read: crUSD}
		if basis == burnFamily || basis == burnBlind {
			return parts, true, gp.Model
		}
		if !deleted && strength.IsFreeModel(model) {
			return parts, false, ""
		}
		return parts, true, ""
	}
	return whParts{}, true, ""
}

// discoverReportUsageFiles lists local transcript/usage sources for wp report usage.
// When dir is non-empty (--dir), only Claude Code transcripts under that directory
// are scanned (preserving isolated --dir semantics). When dir is empty, all local
// harnesses (Claude Code, Antigravity, Codex, OpenCode, Gemini CLI) are scanned.
func discoverReportUsageFiles(dir string, since time.Duration) ([]usageFile, error) {
	if strings.TrimSpace(dir) != "" {
		files, err := discoverTranscripts(claudeDir(dir), since, nil)
		for i := range files {
			files[i].Harness = "claude"
		}
		return files, err
	}
	var all []usageFile
	claudeFiles, claudeErr := discoverTranscripts(claudeDir(""), since, nil)
	if claudeErr == nil {
		for i := range claudeFiles {
			claudeFiles[i].Harness = "claude"
		}
		all = append(all, claudeFiles...)
	}

	home, _ := harnessHomeFn()
	otherFound := false
	if agy := discoverAntigravityUsageFiles(home, since); len(agy) > 0 {
		all = append(all, agy...)
		otherFound = true
	}
	if codex := discoverCodexUsageFiles(home, since); len(codex) > 0 {
		all = append(all, codex...)
		otherFound = true
	}
	if gem := discoverGeminiCLIUsageFiles(home, since); len(gem) > 0 {
		all = append(all, gem...)
		otherFound = true
	}
	if dbPath := openCodeDBPath(); dbPath != "" {
		if fi, err := os.Stat(dbPath); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 { // #nosec G703 -- local OpenCode DB path
			all = append(all, usageFile{
				Path:    dbPath,
				Session: "opencode",
				Kind:    "main",
				FileKey: "opencode/db",
				Harness: "opencode",
				Main:    true,
			})
			otherFound = true
		}
	}

	if claudeErr != nil && !otherFound && !hasNonClaudeHarnessRoot(home) {
		return nil, fmt.Errorf("no local transcripts found (checked Claude Code at %s, Antigravity, Codex, OpenCode, and Gemini CLI; use --dir for a custom Claude Code path)", filepath.Join(claudeDir(""), "projects"))
	}
	return all, nil
}

func hasNonClaudeHarnessRoot(home string) bool {
	for _, root := range antigravityBrainRoots(home) {
		if fi, err := os.Stat(root); err == nil && fi.IsDir() { // #nosec G703 -- local brain root
			return true
		}
	}
	if root := codexHomeDir(home); root != "" {
		for _, sub := range []string{"sessions", "archived_sessions"} {
			if fi, err := os.Stat(filepath.Join(root, sub)); err == nil && fi.IsDir() { // #nosec G703 -- local CODEX_HOME
				return true
			}
		}
	}
	if gdir := geminiCLIHomeDir(home); gdir != "" {
		if fi, err := os.Stat(filepath.Join(gdir, "tmp")); err == nil && fi.IsDir() { // #nosec G703 -- local Gemini CLI dir
			return true
		}
	}
	if p := openCodeDBPath(); p != "" {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() { // #nosec G703 -- local OpenCode DB
			return true
		}
	}
	return false
}

// ---- Gemini CLI paths and discovery ----

func geminiCLIHomeDir(home string) string {
	if d := strings.TrimSpace(os.Getenv("GEMINI_CLI_HOME")); d != "" {
		return filepath.Join(filepath.Clean(d), ".gemini")
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini")
}

func geminiProjectRoot(projDir string) string {
	b, err := os.ReadFile(filepath.Join(projDir, ".project_root")) // #nosec G304 G703 -- local Gemini CLI metadata file
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func discoverGeminiCLIUsageFiles(home string, since time.Duration) []usageFile {
	gdir := geminiCLIHomeDir(home)
	if gdir == "" {
		return nil
	}
	tmpDir := filepath.Join(gdir, "tmp")
	projEnts, err := os.ReadDir(tmpDir) // #nosec G703 -- local Gemini CLI tmp directory
	if err != nil {
		return nil
	}
	cut := time.Time{}
	if since > 0 {
		cut = time.Now().Add(-since)
	}
	var out []usageFile
	for _, pe := range projEnts {
		if !pe.IsDir() {
			continue
		}
		projDir := filepath.Join(tmpDir, pe.Name())
		chatsDir := filepath.Join(projDir, "chats")
		chatEnts, err := os.ReadDir(chatsDir)
		if err != nil {
			continue
		}
		cwd := geminiProjectRoot(projDir)
		for _, ce := range chatEnts {
			if ce.IsDir() {
				continue
			}
			name := ce.Name()
			if !strings.HasSuffix(name, ".json") && !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			p := filepath.Join(chatsDir, name)
			fi, err := os.Lstat(p) // #nosec G703 -- local Gemini CLI chat file
			if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
				continue
			}
			if !cut.IsZero() && fi.ModTime().Before(cut) {
				continue
			}
			stem := strings.TrimSuffix(strings.TrimSuffix(name, ".jsonl"), ".json")
			out = append(out, usageFile{
				Path:    p,
				Session: sanitizeTranscriptSession(stem),
				Kind:    "main",
				Harness: "gemini-cli",
				Cwd:     cwd,
				Main:    true,
			})
		}
	}
	return out
}

// ---- Codex usage discovery ----

func codexSessionIDFromPath(p string) string {
	base := strings.TrimSuffix(filepath.Base(p), ".jsonl")
	return sanitizeTranscriptSession(base)
}

func discoverCodexUsageFiles(home string, since time.Duration) []usageFile {
	cut := time.Time{}
	if since > 0 {
		cut = time.Now().Add(-since)
	}
	type cand struct {
		f   usageFile
		mod time.Time
	}
	byKey := map[string]int{}
	var picked []cand
	for _, raw := range discoverCodexTranscripts(home) {
		fi, err := os.Lstat(raw.Path) // #nosec G703 -- local CODEX_HOME rollout file
		if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
			continue
		}
		if !cut.IsZero() && fi.ModTime().Before(cut) {
			continue
		}
		key := filepath.Base(raw.Path)
		f := usageFile{
			Path:    raw.Path,
			Session: codexSessionIDFromPath(raw.Path),
			Kind:    "main",
			Harness: "codex",
			Main:    true,
		}
		if idx, exists := byKey[key]; exists {
			if fi.ModTime().After(picked[idx].mod) {
				picked[idx] = cand{f: f, mod: fi.ModTime()}
			}
			continue
		}
		byKey[key] = len(picked)
		picked = append(picked, cand{f: f, mod: fi.ModTime()})
	}
	out := make([]usageFile, len(picked))
	for i, c := range picked {
		out[i] = c.f
	}
	return out
}

// ---- OpenCode session references & schema detection ----

const openCodeRefPrefix = "opencode-db:"

var sqliteHeader = []byte("SQLite format 3\x00")

func isSQLiteFile(p string) bool {
	fh, err := os.Open(p) // #nosec G304 G703 -- local harness DB file
	if err != nil {
		return false
	}
	defer func() { _ = fh.Close() }()
	var hdr [16]byte
	n, _ := io.ReadFull(fh, hdr[:])
	return n == len(sqliteHeader) && bytes.Equal(hdr[:], sqliteHeader)
}

func openCodeSessionRef(dbPath, sessionID string) string {
	return openCodeRefPrefix + dbPath + "#" + sessionID
}

func parseOpenCodeSessionRef(ref string) (dbPath, sessionID string, ok bool) {
	rest, hasPrefix := strings.CutPrefix(ref, openCodeRefPrefix)
	if !hasPrefix {
		// Also accept legacy <path>.db#<id> form if passed explicitly by a user.
		i := strings.LastIndex(ref, "#")
		if i <= 0 || i == len(ref)-1 {
			return "", "", false
		}
		p, sid := ref[:i], ref[i+1:]
		if !isSQLiteFile(p) {
			return "", "", false
		}
		return p, sid, true
	}
	i := strings.LastIndex(rest, "#")
	if i <= 0 || i == len(rest)-1 {
		return "", "", false
	}
	return rest[:i], rest[i+1:], true
}

func openCodeSessionExists(dbPath, id string) bool {
	if dbPath == "" || id == "" {
		return false
	}
	fi, err := os.Stat(dbPath) // #nosec G703 -- local OpenCode DB
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return false
	}
	db, err := sql.Open("sqlite", openCodeDSN(dbPath))
	if err != nil {
		return false
	}
	defer func() { _ = db.Close() }()
	var got string
	schema, err := detectOpenCodeSchema(context.Background(), db)
	if err != nil {
		return false
	}
	switch schema {
	case openCodeSchemaV2:
		return db.QueryRow(`SELECT id FROM session_v2 WHERE id = ? LIMIT 1`, id).Scan(&got) == nil && got == id
	case openCodeSchemaV1:
		return db.QueryRow(`SELECT id FROM session WHERE id = ? LIMIT 1`, id).Scan(&got) == nil && got == id
	default:
		return false
	}
}

// ---- Multi-harness session lookup & CWD auto-detection ----

func codexTranscriptOfAnyID(id string) string {
	candidates := []string{id}
	if trimmed, ok := strings.CutPrefix(id, "codex-"); ok && trimmed != "" {
		candidates = append(candidates, trimmed)
	}
	home, _ := harnessHomeFn()
	root := codexHomeDir(home)
	for _, cid := range candidates {
		if cid == "" || !reSafeID.MatchString(cid) || cid == "." || cid == ".." {
			continue
		}
		if p := codexTranscriptOfSession(cid); p != "" {
			return p
		}
		if root == "" {
			continue
		}
		exact := cid + ".jsonl"
		var found string
		for _, sub := range []string{"sessions", "archived_sessions"} {
			dir := filepath.Join(root, sub)
			if _, err := os.Stat(dir); err != nil { // #nosec G703 -- local CODEX_HOME
				continue
			}
			_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error { // #nosec G703 -- local CODEX_HOME
				if err != nil || d.IsDir() {
					return nil
				}
				if d.Name() == exact {
					found = p
					return fs.SkipAll
				}
				return nil
			})
			if found != "" {
				return found
			}
		}
	}
	return ""
}

func geminiCLITranscriptOfSession(id string) string {
	candidates := []string{id}
	if trimmed, ok := strings.CutPrefix(id, "gemini-cli-"); ok && trimmed != "" {
		candidates = append(candidates, trimmed)
	} else if trimmed, ok := strings.CutPrefix(id, "gemini-"); ok && trimmed != "" {
		candidates = append(candidates, trimmed)
	}
	valid := candidates[:0]
	for _, cid := range candidates {
		if cid != "" && reSafeID.MatchString(cid) && cid != "." && cid != ".." {
			valid = append(valid, cid)
		}
	}
	if len(valid) == 0 {
		return ""
	}
	home, _ := harnessHomeFn()
	files := discoverGeminiCLIUsageFiles(home, 0)
	// Pass 1: exact stem match.
	for _, cid := range valid {
		for _, f := range files {
			stem := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(f.Path), ".jsonl"), ".json")
			if stem == cid || stem == "session-"+cid {
				return f.Path
			}
		}
	}
	// Pass 2: exact sessionId inside JSON header.
	for _, f := range files {
		if sid := geminiCLISessionIDOfFile(f.Path); sid != "" {
			for _, cid := range valid {
				if sid == cid {
					return f.Path
				}
			}
		}
	}
	// Pass 3: filename suffix match (session-<ts>-<id>).
	for _, cid := range valid {
		for _, f := range files {
			stem := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(f.Path), ".jsonl"), ".json")
			if strings.HasSuffix(stem, "-"+cid) {
				return f.Path
			}
		}
	}
	return ""
}

func geminiCLISessionIDOfFile(p string) string {
	fh, err := os.Open(p) // #nosec G304 G703 -- local Gemini CLI chat file
	if err != nil {
		return ""
	}
	defer func() { _ = fh.Close() }()
	buf := make([]byte, 4096)
	n, _ := fh.Read(buf)
	if n == 0 {
		return ""
	}
	head := buf[:n]
	if i := bytes.Index(head, []byte(`"sessionId"`)); i >= 0 {
		rest := head[i+len(`"sessionId"`):]
		if colon := bytes.IndexByte(rest, ':'); colon >= 0 {
			rest = bytes.TrimSpace(rest[colon+1:])
			if len(rest) > 0 && rest[0] == '"' {
				if end := bytes.IndexByte(rest[1:], '"'); end >= 0 {
					return string(rest[1 : 1+end])
				}
			}
		}
	}
	return ""
}

// transcriptOfSession locates a local session across Claude Code, Antigravity,
// Codex, OpenCode, and Gemini CLI.
func transcriptOfSession(id string) string {
	if id == "" || id == "." || id == ".." {
		return ""
	}
	// 1. Claude Code
	if reSafeID.MatchString(id) {
		m, _ := filepath.Glob(filepath.Join(claudeConfigDir(), "projects", "*", id+".jsonl"))
		if len(m) > 0 {
			return m[0]
		}
		if m, _ = filepath.Glob(filepath.Join(claudeConfigDir(), "projects", "*", id+transcriptGzExt)); len(m) > 0 {
			return logicalTranscript(m[0])
		}
	}
	// 2. Antigravity (exact ID first, then agy- prefix stripped)
	if p := antigravityTranscriptOfSession(id); p != "" {
		return p
	}
	if agyID, ok := strings.CutPrefix(id, "agy-"); ok && agyID != "" {
		if p := antigravityTranscriptOfSession(agyID); p != "" {
			return p
		}
	}
	// 3. Codex (native thread ID, rollout stem, or codex-<id>)
	if p := codexTranscriptOfAnyID(id); p != "" {
		return p
	}
	// 4. OpenCode (exact ID first, then opencode- prefix stripped)
	if dbPath := openCodeDBPath(); dbPath != "" {
		if openCodeSessionExists(dbPath, id) {
			return openCodeSessionRef(dbPath, id)
		}
		if ocID, ok := strings.CutPrefix(id, "opencode-"); ok && ocID != "" {
			if openCodeSessionExists(dbPath, ocID) {
				return openCodeSessionRef(dbPath, ocID)
			}
		}
	}
	// 5. Gemini CLI (sessionId, filename stem, or gemini-<id>)
	if p := geminiCLITranscriptOfSession(id); p != "" {
		return p
	}
	return ""
}

// antigravitySubagentFiles lists all descendant Antigravity subagent transcripts
// for a main conversation, using conversation_summaries.db parent links.
func antigravitySubagentFiles(mainPath string) []burnFile {
	brainDir, convID, ok := antigravityConvOfPath(mainPath)
	if !ok {
		return nil
	}
	meta := loadAntigravityConvMeta(brainDir)
	if len(meta) == 0 {
		return nil
	}
	children := map[string][]string{}
	for id, cm := range meta {
		if cm.ParentID != "" && cm.ParentID != id {
			children[cm.ParentID] = append(children[cm.ParentID], id)
		}
	}
	for k := range children {
		sort.Strings(children[k])
	}
	type item struct {
		id    string
		depth int
	}
	queue := []item{{id: convID, depth: 0}}
	visited := map[string]bool{convID: true}
	var out []burnFile
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, childID := range children[cur.id] {
			if visited[childID] {
				continue
			}
			visited[childID] = true
			if !reSafeID.MatchString(childID) || childID == "." || childID == ".." {
				continue
			}
			depth := cur.depth + 1
			queue = append(queue, item{id: childID, depth: depth})
			logsDir := filepath.Join(brainDir, childID, ".system_generated", "logs")
			for _, name := range []string{"transcript.jsonl", "transcript_full.jsonl"} {
				p := filepath.Join(logsDir, name)
				if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 { // #nosec G703 -- childID validated by reSafeID
					cm := meta[childID]
					out = append(out, burnFile{
						path:  p,
						id:    childID,
						kind:  cmpStr(cm.AgentName, "subagent"),
						desc:  cm.Title,
						depth: depth,
					})
					break
				}
			}
		}
	}
	return out
}

// newestHarnessSessionAtCwd finds the most recently modified local session for
// cwd across Claude Code, Antigravity, Codex, OpenCode, and Gemini CLI.
func newestHarnessSessionAtCwd(cwd string) string {
	cleanCwd := filepath.Clean(cwd)
	best := ""
	var bestTime time.Time
	consider := func(ref string, mod time.Time) {
		if ref != "" && (best == "" || mod.After(bestTime)) {
			best, bestTime = ref, mod
		}
	}

	// 1. Claude Code
	dir := filepath.Join(claudeConfigDir(), "projects", projectDirName(cwd))
	if ents, err := os.ReadDir(dir); err == nil {
		for _, e := range ents {
			stem, _, ok := transcriptName(e.Name())
			if fi, err := e.Info(); err == nil && ok {
				consider(filepath.Join(dir, stem+transcriptExt), fi.ModTime())
			}
		}
	}

	home, _ := harnessHomeFn()

	// 2. Antigravity
	for _, f := range discoverAntigravityUsageFiles(home, 0) {
		if !f.Main || f.Cwd == "" || filepath.Clean(f.Cwd) != cleanCwd {
			continue
		}
		if fi, err := os.Lstat(f.Path); err == nil { // #nosec G703 -- local Antigravity transcript
			consider(f.Path, fi.ModTime())
		}
	}

	// 3. OpenCode
	if dbPath := openCodeDBPath(); dbPath != "" {
		if id, mod := newestOpenCodeSessionAtCwd(dbPath, cleanCwd); id != "" {
			consider(openCodeSessionRef(dbPath, id), mod)
		}
	}

	// 4. Codex (inspect recent rollouts for session_meta.payload.cwd == cleanCwd)
	codexFiles := discoverCodexUsageFiles(home, 0)
	type codexMod struct {
		path string
		mod  time.Time
	}
	var cmods []codexMod
	for _, f := range codexFiles {
		if fi, err := os.Lstat(f.Path); err == nil { // #nosec G703 -- local Codex rollout
			cmods = append(cmods, codexMod{path: f.Path, mod: fi.ModTime()})
		}
	}
	sort.Slice(cmods, func(i, j int) bool { return cmods[i].mod.After(cmods[j].mod) })
	for i, cm := range cmods {
		if i >= 64 {
			break
		}
		if !cm.mod.After(bestTime) && best != "" {
			break
		}
		if cCwd := codexCwdOfFile(cm.path); cCwd != "" && filepath.Clean(cCwd) == cleanCwd {
			consider(cm.path, cm.mod)
			break
		}
	}

	// 5. Gemini CLI
	if gdir := geminiCLIHomeDir(home); gdir != "" {
		sum := sha256.Sum256([]byte(cleanCwd))
		wantHash := hex.EncodeToString(sum[:])
		for _, f := range discoverGeminiCLIUsageFiles(home, 0) {
			projDir := filepath.Base(filepath.Dir(filepath.Dir(f.Path)))
			match := projDir == wantHash || (f.Cwd != "" && filepath.Clean(f.Cwd) == cleanCwd)
			if !match {
				continue
			}
			if fi, err := os.Lstat(f.Path); err == nil { // #nosec G703 -- local Gemini CLI chat file
				consider(f.Path, fi.ModTime())
			}
		}
	}
	return best
}

func newestOpenCodeSessionAtCwd(dbPath, cleanCwd string) (string, time.Time) {
	fi, err := os.Stat(dbPath) // #nosec G703 -- local OpenCode DB
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return "", time.Time{}
	}
	db, err := sql.Open("sqlite", openCodeDSN(dbPath))
	if err != nil {
		return "", time.Time{}
	}
	defer func() { _ = db.Close() }()
	// Filter by directory in SQL (matching both exact and trailing-slash forms)
	// and pick the root session whose subtree (parent + descendants) has the
	// freshest effective update timestamp across session + messages + parts.
	schema, err := detectOpenCodeSchema(context.Background(), db)
	if err != nil {
		return "", time.Time{}
	}
	var rows *sql.Rows
	switch schema {
	case openCodeSchemaV2:
		rows, err = db.Query(`SELECT s.id, coalesce(s.parent_id,''),
				MAX(coalesce(s.time_updated,0), coalesce(s.time_created,0), coalesce(m.max_u,0), coalesce(p.max_u,0)) AS eff_updated
			FROM session_v2 s
			LEFT JOIN (SELECT session_id, MAX(time_updated) AS max_u FROM session_message GROUP BY session_id) m ON m.session_id = s.id
			LEFT JOIN (SELECT session_id, MAX(time_updated) AS max_u FROM session_part GROUP BY session_id) p ON p.session_id = s.id
			WHERE rtrim(coalesce(s.directory,''), '/') = rtrim(?, '/')`, cleanCwd)
	case openCodeSchemaV1:
		rows, err = db.Query(`SELECT s.id, coalesce(s.parent_id,''),
				MAX(coalesce(s.time_updated,0), coalesce(s.time_created,0), coalesce(m.max_u,0), coalesce(p.max_u,0)) AS eff_updated
			FROM session s
			LEFT JOIN (SELECT session_id, MAX(time_updated) AS max_u FROM message GROUP BY session_id) m ON m.session_id = s.id
			LEFT JOIN (SELECT session_id, MAX(time_updated) AS max_u FROM part GROUP BY session_id) p ON p.session_id = s.id
			WHERE rtrim(coalesce(s.directory,''), '/') = rtrim(?, '/')`, cleanCwd)
	default:
		return "", time.Time{}
	}
	if err != nil {
		return "", time.Time{}
	}
	defer func() { _ = rows.Close() }()
	type cwdRow struct {
		parent string
		ts     int64
	}
	byID := map[string]cwdRow{}
	for rows.Next() {
		var id, parent string
		var ts int64
		if rows.Scan(&id, &parent, &ts) == nil && id != "" {
			byID[id] = cwdRow{parent: parent, ts: ts}
		}
	}
	if len(byID) == 0 {
		return "", time.Time{}
	}
	rootOf := func(id string) string {
		cur := id
		seen := map[string]bool{id: true}
		for {
			r, ok := byID[cur]
			if !ok || r.parent == "" || seen[r.parent] {
				return cur
			}
			if _, exists := byID[r.parent]; !exists {
				return cur
			}
			seen[r.parent] = true
			cur = r.parent
		}
	}
	bestID := ""
	var bestTS int64
	for id, r := range byID {
		root := rootOf(id)
		if bestID == "" || r.ts > bestTS || (r.ts == bestTS && root < bestID) {
			bestID, bestTS = root, r.ts
		}
	}
	if bestID != "" {
		return bestID, time.UnixMilli(bestTS)
	}
	return "", time.Time{}
}

func codexCwdOfFile(p string) string {
	fh, err := os.Open(p) // #nosec G304 G703 -- local Codex rollout file
	if err != nil {
		return ""
	}
	defer func() { _ = fh.Close() }()
	br := bufio.NewReaderSize(io.LimitReader(fh, 256<<10), 32<<10)
	for range 20 {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 && (bytes.Contains(line, markCodexMeta) || bytes.Contains(line, markCodexContext)) {
			var env struct {
				Type    string `json:"type"`
				Payload struct {
					Cwd string `json:"cwd"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &env) == nil && env.Payload.Cwd != "" {
				return env.Payload.Cwd
			}
		}
		if err != nil {
			break
		}
	}
	return ""
}

// harnessOfTranscriptPath classifies a local transcript path for --session
// using path conventions first, then structural JSON envelope parsing (never
// bare substring matching, so prompts mentioning "token_count" or "session_meta"
// in a Claude Code transcript are never misclassified).
func harnessOfTranscriptPath(p string) string {
	if _, _, ok := parseOpenCodeSessionRef(p); ok {
		return "opencode"
	}
	if _, _, ok := antigravityConvOfPath(p); ok {
		return "antigravity"
	}
	if strings.HasSuffix(p, ".json") {
		return "gemini-cli"
	}
	if hf, ok := harnessFileOfPath(p); ok {
		switch hf.Kind {
		case "antigravity", "antigravity_compact", "antigravity_subagent":
			return "antigravity"
		case "codex", "codex_subagent":
			return "codex"
		case "opencode", "opencode_subagent":
			return "opencode"
		}
	}
	slash := filepath.ToSlash(p)
	if strings.Contains(slash, "/.gemini/tmp/") && strings.Contains(slash, "/chats/") {
		return "gemini-cli"
	}
	// Structural JSON envelope peek for custom-path transcripts.
	fh, err := openTranscriptFile(p)
	if err != nil {
		return "claude"
	}
	defer func() { _ = fh.Close() }()
	br := bufio.NewReaderSize(io.LimitReader(fh.Reader(), 256<<10), 32<<10)
	for range 12 {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			var env struct {
				Type      string           `json:"type"`
				Role      string           `json:"role"`
				StepIndex *int             `json:"step_index"`
				Message   json.RawMessage  `json:"message"`
				Payload   json.RawMessage  `json:"payload"`
				SessionID string           `json:"sessionId"`
				Messages  json.RawMessage  `json:"messages"`
				Tokens    *geminiCLITokens `json:"tokens"`
				UUID      string           `json:"uuid"`
			}
			if json.Unmarshal(line, &env) == nil {
				switch {
				case (env.Type == "assistant" || env.Type == "user" || env.Type == "system") && len(env.Message) > 0:
					return "claude"
				case env.StepIndex != nil && (env.Type == "PLANNER_RESPONSE" || env.Type == "USER_INPUT" || env.Type == "GENERIC" || env.Type == "SYSTEM_MESSAGE" || env.Type == "ERROR_MESSAGE" || env.Type == "CHECKPOINT"):
					return "antigravity"
				case (env.Type == "session_meta" || env.Type == "turn_context" || env.Type == "response_item" || env.Type == "event_msg") && len(env.Payload) > 0:
					return "codex"
				case env.Type == "opencode_session" || env.Type == "opencode_session_init" || env.Type == "opencode_session_meta" || env.Type == "opencode_message" || env.Type == "opencode_part":
					return "opencode"
				case env.Type == "gemini" || env.Tokens != nil || (env.SessionID != "" && len(env.Messages) > 0):
					return "gemini-cli"
				case env.Type == "summary" || env.Type == "progress" || env.Type == "file-history-snapshot" || env.UUID != "":
					return "claude"
				}
			}
		}
		if err != nil {
			break
		}
	}
	return "claude"
}

// ---- Antigravity canonical reader ----

// unwrapAntigravityPrompt extracts the user's real request from T3 Code's
// <USER_REQUEST><t3_code_instructions>...</t3_code_instructions><user_request>...</user_request></USER_REQUEST>
// envelope so top-session prompts and autopilot launch detection see the real prompt.
func unwrapAntigravityPrompt(text string) string {
	s := strings.TrimSpace(text)
	if s == "" {
		return ""
	}
	if i := strings.Index(s, "<user_request>"); i >= 0 {
		inner := s[i+len("<user_request>"):]
		if j := strings.Index(inner, "</user_request>"); j >= 0 {
			inner = inner[:j]
		}
		s = strings.TrimSpace(inner)
	} else {
		s = strings.TrimPrefix(s, "<USER_REQUEST>")
		s = strings.TrimSuffix(s, "</USER_REQUEST>")
		s = strings.TrimSpace(s)
		// Compact transcript.jsonl often truncates USER_INPUT inside the T3
		// instructions wrapper before </t3_code_instructions> appears; return ""
		// so the session falls back to conversation_summaries.db's clean title.
		if strings.HasPrefix(s, "<t3_code_instructions>") {
			if j := strings.Index(s, "</t3_code_instructions>"); j >= 0 {
				s = strings.TrimSpace(s[j+len("</t3_code_instructions>"):])
			} else {
				return ""
			}
		}
	}
	return s
}

func parseAntigravityHarnessFile(f usageFile, emit func(harnessCall)) error {
	fh, err := openTranscriptFile(f.Path)
	if err != nil {
		return err
	}
	defer func() { _ = fh.Close() }()
	br := bufio.NewReaderSize(fh.Reader(), transcriptReadBuf)
	var long []byte
	var at int64
	var trigs harnessTriggerState
	prompt := ""
	agentID := "main"
	if !f.Main {
		if _, cid, ok := antigravityConvOfPath(f.Path); ok {
			agentID = cid
		} else {
			agentID = filepath.Base(f.Path)
		}
	}

	// Collect calls and step outcomes so Antigravity step rewrites and tool
	// exit codes (GENERIC / COMMAND_STATUS lines at step_index = S+1+i) settle
	// accurately before emitting.
	type agyRecorded struct {
		stepIndex int
		call      harnessCall
	}
	byStep := map[int]int{}
	var calls []agyRecorded
	stepOutcome := map[int]string{}
	var errorsOut []harnessCall

	for {
		line, rerr := br.ReadSlice('\n')
		if errors.Is(rerr, bufio.ErrBufferFull) {
			long = append(long, line...)
			continue
		}
		if len(long) > 0 {
			line, long = append(long, line...), nil
		}
		if len(line) > 0 {
			var agy struct {
				agyTranscriptLine
				Content  json.RawMessage `json:"content"`
				ExitCode *int            `json:"exit_code"`
			}
			if json.Unmarshal(line, &agy) == nil {
				ts := parseTS(agy.CreatedAt)
				if ts == 0 {
					ts = at
				}
				at = ts
				switch agy.Type {
				case "USER_INPUT":
					text := unwrapAntigravityPrompt(whText(agy.Content))
					if f.Main && prompt == "" && text != "" {
						prompt = text
					}
					trigs.onUser(f.Main, cmpPromptKind(text) == 'n')
				case "GENERIC", "COMMAND_STATUS":
					if agy.ExitCode != nil {
						if *agy.ExitCode == 0 {
							stepOutcome[agy.StepIndex] = "ok"
						} else {
							stepOutcome[agy.StepIndex] = "error"
						}
					} else if strings.EqualFold(agy.Status, "ERROR") || strings.EqualFold(agy.Status, "FAILED") {
						stepOutcome[agy.StepIndex] = "error"
					}
				case "PLANNER_RESPONSE":
					model := cleanModel(agy.Model)
					outTok := agy.out()
					hasUsage := model != "" && !strings.HasPrefix(model, "<") && agy.InputTokens+outTok+agy.CacheReadTokens > 0
					if !hasUsage {
						if agy.Error != "" {
							if idx, exists := byStep[agy.StepIndex]; exists {
								calls[idx].call.Error = agy.Error
							} else {
								errorsOut = append(errorsOut, harnessCall{
									Session: f.Session, AgentID: agentID, Kind: f.Kind, Main: f.Main,
									Harness: "antigravity", File: f.Path, Cwd: f.Cwd, Prompt: cmpStr(prompt, f.Title),
									TS: ts, Error: agy.Error,
								})
							}
						}
						trigs.afterNoUsage(nil)
					} else {
						tools := make([]harnessToolCall, 0, len(agy.ToolCalls))
						for _, tc := range agy.ToolCalls {
							if tc.Name == "" {
								continue
							}
							cn, rawIn := normalizeAntigravityTool(tc.Name, tc.Args)
							tools = append(tools, harnessToolCall{Name: cn, Input: rawIn})
						}
						callTrig := ""
						if idx, exists := byStep[agy.StepIndex]; exists {
							// Rewrite of the same step keeps the trigger that woke the step.
							callTrig = calls[idx].call.Trigger
						} else {
							callTrig = trigs.next(f.Main)
						}
						hc := harnessCall{
							Key:     fmt.Sprintf("%s\x00agy-step-%d", f.Path, agy.StepIndex),
							Rewrite: true,
							Session: f.Session,
							AgentID: agentID,
							Kind:    f.Kind,
							Desc:    f.Title,
							Main:    f.Main,
							Harness: "antigravity",
							File:    f.Path,
							Cwd:     f.Cwd,
							Prompt:  cmpStr(prompt, f.Title),
							TS:      ts,
							Model:   model,
							Input:   agy.InputTokens,
							Output:  outTok,
							CR:      agy.CacheReadTokens,
							Trigger: callTrig,
							Tools:   tools,
							Error:   agy.Error,
						}
						if idx, exists := byStep[agy.StepIndex]; exists {
							calls[idx].call = hc
						} else {
							byStep[agy.StepIndex] = len(calls)
							calls = append(calls, agyRecorded{stepIndex: agy.StepIndex, call: hc})
						}
						trigs.afterCall(tools, agy.Error != "")
					}
				case "ERROR_MESSAGE":
					if text := strings.TrimSpace(whText(agy.Content)); text != "" {
						errorsOut = append(errorsOut, harnessCall{
							Session: f.Session, AgentID: agentID, Kind: f.Kind, Main: f.Main,
							Harness: "antigravity", File: f.Path, Cwd: f.Cwd, TS: ts, Error: text,
						})
					}
				}
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return rerr
		}
	}

	for i := range calls {
		rec := &calls[i]
		for ti := range rec.call.Tools {
			if out, ok := stepOutcome[rec.stepIndex+1+ti]; ok {
				rec.call.Tools[ti].Outcome = out
			}
		}
		if rec.call.Prompt == "" {
			rec.call.Prompt = cmpStr(prompt, f.Title)
		}
		emit(rec.call)
	}
	for _, ev := range errorsOut {
		emit(ev)
	}
	return nil
}

// ---- Codex canonical reader ----

type codexTokenUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
	ReasoningOutputTokens int64 `json:"reasoning_output_tokens"`
	TotalTokens           int64 `json:"total_tokens"`
}

func (u codexTokenUsage) empty() bool {
	return u.InputTokens == 0 && u.CachedInputTokens == 0 && u.OutputTokens == 0 && u.ReasoningOutputTokens == 0 && u.TotalTokens == 0
}

// codexOutputTokens computes billable output tokens. In OpenAI Responses API /
// Codex rollouts, output_tokens already includes reasoning_output_tokens
// (total_tokens == input_tokens + output_tokens). Only add reasoning when
// total_tokens proves reasoning was excluded, or output_tokens is 0.
func codexOutputTokens(u codexTokenUsage) int64 {
	if u.OutputTokens == 0 && u.ReasoningOutputTokens > 0 {
		return u.ReasoningOutputTokens
	}
	if u.ReasoningOutputTokens > 0 && u.TotalTokens > 0 && u.TotalTokens == u.InputTokens+u.OutputTokens+u.ReasoningOutputTokens {
		return u.OutputTokens + u.ReasoningOutputTokens
	}
	return u.OutputTokens
}

func normalizeCodexToolCall(callID, name, argsRaw string) harnessToolCall {
	raw := json.RawMessage(argsRaw)
	if !json.Valid(raw) {
		// Custom tool calls (e.g. apply_patch) often pass raw non-JSON patch text in input.
		raw, _ = json.Marshal(map[string]any{"input": argsRaw})
	}
	cn, normIn := harness.NormalizeTool("codex", name, raw)
	return harnessToolCall{CallID: callID, Name: cn, Input: normIn}
}

func codexOutputOutcome(out string) string {
	s := strings.TrimSpace(out)
	if s == "" {
		return "unknown"
	}
	if strings.HasPrefix(s, "Process running with session ID ") {
		return "unknown"
	}
	for _, line := range strings.Split(s, "\n") {
		l := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(l, "Process exited with code "); ok {
			if strings.TrimSpace(rest) == "0" {
				return "ok"
			}
			return "error"
		}
		if rest, ok := strings.CutPrefix(l, "Exit code:"); ok {
			if strings.TrimSpace(rest) == "0" {
				return "ok"
			}
			return "error"
		}
	}
	// JSON-structured output (e.g. {"output":"...","metadata":{"exit_code":0}})
	var obj struct {
		Metadata *struct {
			ExitCode *int `json:"exit_code"`
		} `json:"metadata"`
		ExitCode *int `json:"exit_code"`
	}
	if json.Unmarshal([]byte(s), &obj) == nil {
		if obj.Metadata != nil && obj.Metadata.ExitCode != nil {
			if *obj.Metadata.ExitCode == 0 {
				return "ok"
			}
			return "error"
		}
		if obj.ExitCode != nil {
			if *obj.ExitCode == 0 {
				return "ok"
			}
			return "error"
		}
	}
	return "ok"
}

func parseCodexHarnessFile(f usageFile, emit func(harnessCall)) error {
	fh, err := openTranscriptFile(f.Path)
	if err != nil {
		return err
	}
	defer func() { _ = fh.Close() }()

	br := bufio.NewReaderSize(fh.Reader(), transcriptReadBuf)
	var long []byte
	sessID := f.Session
	if sessID == "" {
		sessID = codexSessionIDFromPath(f.Path)
	}
	cwd := f.Cwd
	model := ""
	prompt := ""
	var trigs harnessTriggerState
	var at int64
	var prevTotal codexTokenUsage
	hasPrevTotal := false
	var pendingTools []harnessToolCall
	var emittedCalls []harnessCall
	var emittedErrors []harnessCall
	outcomes := map[string]string{}
	lineNo := 0

	for {
		line, rerr := br.ReadSlice('\n')
		if errors.Is(rerr, bufio.ErrBufferFull) {
			long = append(long, line...)
			continue
		}
		if len(long) > 0 {
			line, long = append(long, line...), nil
		}
		lineNo++
		if len(line) > 0 {
			if m, _, ok := parseCodexModelLine(line); ok && m != "" {
				model = m
			}
			var env struct {
				Timestamp string          `json:"timestamp"`
				Type      string          `json:"type"`
				Payload   json.RawMessage `json:"payload"`
			}
			if json.Unmarshal(line, &env) == nil {
				ts := parseTS(env.Timestamp)
				if ts == 0 {
					ts = at
				}
				at = ts
				switch env.Type {
				case "session_meta":
					var pl struct {
						ID  string `json:"id"`
						Cwd string `json:"cwd"`
					}
					if json.Unmarshal(env.Payload, &pl) == nil {
						if pl.ID != "" {
							sessID = sanitizeTranscriptSession(pl.ID)
						}
						if pl.Cwd != "" {
							cwd = pl.Cwd
						}
					}
				case "turn_context":
					var pl struct {
						Cwd string `json:"cwd"`
					}
					if json.Unmarshal(env.Payload, &pl) == nil && pl.Cwd != "" {
						cwd = pl.Cwd
					}
				case "response_item":
					var pl struct {
						Type      string          `json:"type"`
						Role      string          `json:"role"`
						CallID    string          `json:"call_id"`
						Name      string          `json:"name"`
						Arguments string          `json:"arguments"`
						Input     string          `json:"input"`
						Output    string          `json:"output"`
						Content   json.RawMessage `json:"content"`
					}
					if json.Unmarshal(env.Payload, &pl) == nil {
						switch pl.Type {
						case "message":
							if pl.Role == "user" {
								text := strings.TrimSpace(codexContentText(pl.Content))
								if prompt == "" && text != "" {
									prompt = text
								}
								trigs.onUser(true, false)
							}
						case "function_call", "custom_tool_call":
							if pl.Name != "" && pl.Name != "write_stdin" {
								tc := normalizeCodexToolCall(pl.CallID, pl.Name, cmpStr(pl.Arguments, pl.Input))
								pendingTools = append(pendingTools, tc)
							}
						case "function_call_output", "custom_tool_call_output":
							if pl.CallID != "" {
								outcomes[pl.CallID] = codexOutputOutcome(pl.Output)
							}
						}
					}
				case "event_msg":
					var pl struct {
						Type    string `json:"type"`
						Message string `json:"message"`
						Info    *struct {
							Model           string           `json:"model"`
							LastTokenUsage  *codexTokenUsage `json:"last_token_usage"`
							TotalTokenUsage *codexTokenUsage `json:"total_token_usage"`
						} `json:"info"`
					}
					if json.Unmarshal(env.Payload, &pl) == nil {
						switch pl.Type {
						case "user_message":
							if text := strings.TrimSpace(pl.Message); text != "" {
								if prompt == "" {
									prompt = text
								}
								trigs.onUser(true, false)
							}
						case "error":
							if text := strings.TrimSpace(pl.Message); text != "" {
								emittedErrors = append(emittedErrors, harnessCall{
									Session: sessID, AgentID: "main", Kind: "main", Main: true,
									Harness: "codex", File: f.Path, Cwd: cwd, TS: ts, Error: text,
								})
							}
						case "token_count":
							if pl.Info == nil {
								break
							}
							if m := normalizeObservedModel(pl.Info.Model); m != "" {
								model = m
							}
							// Codex frequently re-emits identical token_count events on UI/rate-limit refreshes.
							// Skip any event whose cumulative total_token_usage is unchanged.
							if pl.Info.TotalTokenUsage != nil && !pl.Info.TotalTokenUsage.empty() {
								cur := *pl.Info.TotalTokenUsage
								if hasPrevTotal && cur == prevTotal {
									break
								}
								var u codexTokenUsage
								if pl.Info.LastTokenUsage != nil && !pl.Info.LastTokenUsage.empty() {
									u = *pl.Info.LastTokenUsage
								} else if hasPrevTotal && cur.InputTokens >= prevTotal.InputTokens && cur.OutputTokens >= prevTotal.OutputTokens {
									u = codexTokenUsage{
										InputTokens:           cur.InputTokens - prevTotal.InputTokens,
										CachedInputTokens:     max(cur.CachedInputTokens-prevTotal.CachedInputTokens, 0),
										OutputTokens:          cur.OutputTokens - prevTotal.OutputTokens,
										ReasoningOutputTokens: max(cur.ReasoningOutputTokens-prevTotal.ReasoningOutputTokens, 0),
										TotalTokens:           max(cur.TotalTokens-prevTotal.TotalTokens, 0),
									}
								} else {
									u = cur
								}
								prevTotal = cur
								hasPrevTotal = true
								if hc, ok := buildCodexCall(f, sessID, cwd, prompt, model, ts, lineNo, u, trigs.next(true), pendingTools); ok {
									emittedCalls = append(emittedCalls, hc)
									trigs.afterCall(pendingTools, false)
									pendingTools = nil
								}
							} else if pl.Info.LastTokenUsage != nil && !pl.Info.LastTokenUsage.empty() {
								u := *pl.Info.LastTokenUsage
								// Advance running baseline so a later total-only event computes the delta cleanly.
								prevTotal.InputTokens += u.InputTokens
								prevTotal.CachedInputTokens += u.CachedInputTokens
								prevTotal.OutputTokens += u.OutputTokens
								prevTotal.ReasoningOutputTokens += u.ReasoningOutputTokens
								prevTotal.TotalTokens += u.TotalTokens
								hasPrevTotal = true
								if hc, ok := buildCodexCall(f, sessID, cwd, prompt, model, ts, lineNo, u, trigs.next(true), pendingTools); ok {
									emittedCalls = append(emittedCalls, hc)
									trigs.afterCall(pendingTools, false)
									pendingTools = nil
								}
							}
						}
					}
				}
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return rerr
		}
	}

	for i := range emittedCalls {
		c := &emittedCalls[i]
		for ti := range c.Tools {
			if c.Tools[ti].CallID != "" {
				if out, ok := outcomes[c.Tools[ti].CallID]; ok {
					c.Tools[ti].Outcome = out
				}
			}
		}
		emit(*c)
	}
	for _, ev := range emittedErrors {
		emit(ev)
	}
	return nil
}

func buildCodexCall(f usageFile, sessID, cwd, prompt, model string, ts int64, lineNo int, u codexTokenUsage, callTrig string, tools []harnessToolCall) (harnessCall, bool) {
	if u.empty() {
		return harnessCall{}, false
	}
	cached := min(max(u.CachedInputTokens, 0), max(u.InputTokens, 0))
	uncachedIn := max(u.InputTokens-cached, 0)
	outTok := codexOutputTokens(u)
	if uncachedIn+cached+outTok == 0 {
		return harnessCall{}, false
	}
	if model == "" {
		model = "unknown"
	}
	return harnessCall{
		Key:     fmt.Sprintf("%s\x00codex-line-%d", f.Path, lineNo),
		Session: sessID,
		AgentID: "main",
		Kind:    "main",
		Main:    true,
		Harness: "codex",
		File:    f.Path,
		Cwd:     cwd,
		Prompt:  prompt,
		TS:      ts,
		Model:   model,
		Input:   uncachedIn,
		Output:  outTok,
		CR:      cached,
		Trigger: callTrig,
		Tools:   tools,
	}, true
}

func codexContentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var b strings.Builder
	for _, k := range blocks {
		if k.Text != "" {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(k.Text)
		}
	}
	return b.String()
}

// ---- Gemini CLI canonical reader ----

type geminiCLITokens struct {
	Input    int64 `json:"input"`
	Output   int64 `json:"output"`
	Cached   int64 `json:"cached"`
	Thoughts int64 `json:"thoughts"`
	Tool     int64 `json:"tool"`
	Total    int64 `json:"total"`
}

func geminiOutputTokens(t geminiCLITokens) int64 {
	if t.Thoughts > 0 && t.Total > 0 {
		without := t.Input + t.Output + t.Tool
		with := without + t.Thoughts
		if t.Total == without && t.Total != with {
			return t.Output
		}
	}
	return t.Output + t.Thoughts
}

type geminiCLIMsg struct {
	ID        string           `json:"id"`
	Timestamp string           `json:"timestamp"`
	Type      string           `json:"type"`
	Role      string           `json:"role"`
	Model     string           `json:"model"`
	Content   json.RawMessage  `json:"content"`
	Tokens    *geminiCLITokens `json:"tokens"`
	ToolCalls []struct {
		ID     string          `json:"id"`
		Name   string          `json:"name"`
		Args   json.RawMessage `json:"args"`
		Status string          `json:"status"`
	} `json:"toolCalls"`
}

func normalizeGeminiToolCall(callID, name string, args json.RawMessage, status string) harnessToolCall {
	cn, normIn := harness.NormalizeTool("gemini-cli", name, args)
	out := "unknown"
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "success", "completed", "ok":
		out = "ok"
	case "error", "failed", "cancelled", "canceled":
		out = "error"
	}
	return harnessToolCall{CallID: callID, Name: cn, Input: normIn, Outcome: out}
}

var maxGeminiJSONBytes int64 = 128 << 20

func parseGeminiCLIHarnessFile(f usageFile, emit func(harnessCall)) error {
	sessID := f.Session
	cwd := f.Cwd
	if cwd == "" {
		cwd = geminiProjectRoot(filepath.Dir(filepath.Dir(f.Path)))
	}

	var topTokens *geminiCLITokens
	var topModel, topTS string

	prompt := ""
	var trigs harnessTriggerState
	var at int64
	emitted := 0
	msgIdx := 0
	processMsg := func(m geminiCLIMsg) {
		i := msgIdx
		msgIdx++
		ts := parseTS(m.Timestamp)
		if ts == 0 {
			ts = at
		}
		at = ts
		role := strings.ToLower(cmpStr(m.Type, m.Role))
		if role == "user" {
			if text := strings.TrimSpace(codexContentText(m.Content)); text != "" && prompt == "" {
				prompt = text
			}
			trigs.onUser(true, false)
			return
		}
		tools := make([]harnessToolCall, 0, len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			if tc.Name != "" {
				tools = append(tools, normalizeGeminiToolCall(tc.ID, tc.Name, tc.Args, tc.Status))
			}
		}
		errText := ""
		if role == "error" {
			errText = strings.TrimSpace(codexContentText(m.Content))
		}
		var uncachedIn, cached, outTok int64
		if m.Tokens != nil {
			tok := *m.Tokens
			cached = min(max(tok.Cached, 0), max(tok.Input, 0))
			uncachedIn = max(tok.Input-cached, 0) + max(tok.Tool, 0)
			outTok = geminiOutputTokens(tok)
		}
		if uncachedIn+cached+outTok == 0 {
			if errText != "" {
				emit(harnessCall{
					Session: sessID, AgentID: "main", Kind: "main", Main: true,
					Harness: "gemini-cli", File: f.Path, Cwd: cwd, TS: ts, Error: errText,
				})
			}
			trigs.afterNoUsage(tools)
			return
		}
		model := cleanModel(cmpStr(m.Model, topModel))
		if model == "" {
			// Avoid "gemini" / "gemini-*", which burnFallbackAliases/burnVendors map to Gemini pricing.
			model = "unknown"
		}
		msgKey := m.ID
		if msgKey == "" {
			msgKey = fmt.Sprintf("msg-%d", i)
		}
		if sessID == "" {
			stem := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(f.Path), ".jsonl"), ".json")
			sessID = sanitizeTranscriptSession(stem)
		}
		emit(harnessCall{
			Key:     fmt.Sprintf("%s\x00gemini-%s", f.Path, msgKey),
			Session: sessID,
			AgentID: "main",
			Kind:    "main",
			Main:    true,
			Harness: "gemini-cli",
			File:    f.Path,
			Cwd:     cwd,
			Prompt:  prompt,
			TS:      ts,
			Model:   model,
			Input:   uncachedIn,
			Output:  outTok,
			CR:      cached,
			Trigger: trigs.next(true),
			Tools:   tools,
			Error:   errText,
		})
		emitted++
		trigs.afterCall(tools, errText != "")
	}

	if strings.HasSuffix(f.Path, ".jsonl") {
		// Stream JSONL line by line in O(1) memory without buffering the whole file.
		fh, err := openTranscriptFile(f.Path)
		if err != nil {
			return err
		}
		defer func() { _ = fh.Close() }()
		br := bufio.NewReaderSize(fh.Reader(), transcriptReadBuf)
		var long []byte
		for {
			line, rerr := br.ReadSlice('\n')
			if errors.Is(rerr, bufio.ErrBufferFull) {
				long = append(long, line...)
				continue
			}
			if len(long) > 0 {
				line, long = append(long, line...), nil
			}
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var hdr struct {
					SessionID   string `json:"sessionId"`
					ProjectRoot string `json:"projectRoot"`
					Cwd         string `json:"cwd"`
					Model       string `json:"model"`
				}
				if json.Unmarshal(trimmed, &hdr) == nil {
					if hdr.SessionID != "" && sessID == f.Session {
						sessID = sanitizeTranscriptSession(hdr.SessionID)
					}
					if c := cmpStr(hdr.ProjectRoot, hdr.Cwd); c != "" && cwd == "" {
						cwd = c
					}
					if hdr.Model != "" && topModel == "" {
						topModel = hdr.Model
					}
				}
				var m geminiCLIMsg
				if json.Unmarshal(trimmed, &m) == nil && (m.Type != "" || m.Role != "" || m.Tokens != nil) {
					processMsg(m)
				}
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				return rerr
			}
		}
	} else {
		fh, err := os.Open(f.Path) // #nosec G304 G703 -- local Gemini CLI chat file
		if err != nil {
			return err
		}
		defer func() { _ = fh.Close() }()
		b, err := io.ReadAll(io.LimitReader(fh, maxGeminiJSONBytes+1))
		if err != nil {
			return err
		}
		if int64(len(b)) > maxGeminiJSONBytes {
			return fmt.Errorf("gemini transcript %s exceeds %d bytes", f.Path, maxGeminiJSONBytes)
		}
		trimmed := bytes.TrimSpace(b)
		if len(trimmed) == 0 {
			return nil
		}
		var doc struct {
			SessionID   string           `json:"sessionId"`
			ProjectRoot string           `json:"projectRoot"`
			Cwd         string           `json:"cwd"`
			StartTime   string           `json:"startTime"`
			LastUpdated string           `json:"lastUpdated"`
			Model       string           `json:"model"`
			Tokens      *geminiCLITokens `json:"tokens"`
			Messages    []geminiCLIMsg   `json:"messages"`
		}
		if err := json.Unmarshal(trimmed, &doc); err != nil {
			return err
		}
		if doc.SessionID != "" {
			sessID = sanitizeTranscriptSession(doc.SessionID)
		}
		if c := cmpStr(doc.ProjectRoot, doc.Cwd); c != "" {
			cwd = c
		}
		topTokens = doc.Tokens
		topModel = doc.Model
		topTS = cmpStr(doc.LastUpdated, doc.StartTime)
		for _, m := range doc.Messages {
			processMsg(m)
		}
	}

	if sessID == "" {
		stem := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(f.Path), ".jsonl"), ".json")
		sessID = sanitizeTranscriptSession(stem)
	}

	// Fallback for summary-only headless JSON with top-level tokens.
	if emitted == 0 && topTokens != nil {
		tok := *topTokens
		cached := min(max(tok.Cached, 0), max(tok.Input, 0))
		uncachedIn := max(tok.Input-cached, 0) + max(tok.Tool, 0)
		outTok := geminiOutputTokens(tok)
		if uncachedIn+cached+outTok > 0 {
			ts := parseTS(topTS)
			if ts == 0 {
				if fi, err := os.Lstat(f.Path); err == nil { // #nosec G703 -- local Gemini CLI chat file
					ts = fi.ModTime().UnixMilli()
				}
			}
			model := cleanModel(topModel)
			if model == "" {
				model = "unknown"
			}
			emit(harnessCall{
				Key:     fmt.Sprintf("%s\x00gemini-summary", f.Path),
				Session: sessID,
				AgentID: "main",
				Kind:    "main",
				Main:    true,
				Harness: "gemini-cli",
				File:    f.Path,
				Cwd:     cwd,
				Prompt:  prompt,
				TS:      ts,
				Model:   model,
				Input:   uncachedIn,
				Output:  outTok,
				CR:      cached,
				Trigger: "session start",
			})
		}
	}
	return nil
}

// ---- OpenCode canonical reader (SQLite v2 & legacy + exported JSONL) ----

type ocModelRef struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
}

func parseOpenCodeModel(raw json.RawMessage, modelID, providerID string) string {
	var mID, pID string
	if len(raw) > 0 {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && trimmed[0] == '{' {
			var obj ocModelRef
			if json.Unmarshal(trimmed, &obj) == nil {
				mID, pID = obj.ID, obj.ProviderID
			}
		} else if len(trimmed) > 0 && trimmed[0] == '"' {
			var s string
			if json.Unmarshal(trimmed, &s) == nil {
				s = strings.TrimSpace(s)
				if strings.HasPrefix(s, "{") {
					var obj ocModelRef
					if json.Unmarshal([]byte(s), &obj) == nil {
						mID, pID = obj.ID, obj.ProviderID
					}
				} else {
					mID = s
				}
			}
		}
	}
	if mID == "" {
		mID = modelID
	}
	if pID == "" {
		pID = providerID
	}
	mID = cleanModel(mID)
	pID = strings.TrimSpace(pID)
	if mID == "" {
		return ""
	}
	if pID != "" && !strings.Contains(mID, "/") {
		return pID + "/" + mID
	}
	return mID
}

func normalizeOpenCodeTool(name string, input json.RawMessage, outcome string) harnessToolCall {
	var m map[string]any
	_ = json.Unmarshal(input, &m)
	str := func(keys ...string) string {
		for _, k := range keys {
			if s, ok := m[k].(string); ok && s != "" {
				return s
			}
		}
		return ""
	}
	marshal := func(v map[string]any) json.RawMessage {
		b, _ := json.Marshal(v)
		return b
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bash", "shell":
		return harnessToolCall{Name: "Bash", Input: marshal(map[string]any{"command": str("command", "cmd")}), Outcome: outcome}
	case "read", "read_file":
		return harnessToolCall{Name: "Read", Input: marshal(map[string]any{"file_path": str("path", "filePath", "file_path")}), Outcome: outcome}
	case "edit", "edit_file":
		return harnessToolCall{Name: "Edit", Input: marshal(map[string]any{"file_path": str("path", "filePath", "file_path")}), Outcome: outcome}
	case "write", "write_file":
		return harnessToolCall{Name: "Write", Input: marshal(map[string]any{"file_path": str("path", "filePath", "file_path")}), Outcome: outcome}
	case "grep":
		return harnessToolCall{Name: "Grep", Input: marshal(map[string]any{"pattern": str("pattern", "query")}), Outcome: outcome}
	case "glob", "list":
		return harnessToolCall{Name: "Glob", Input: marshal(map[string]any{"pattern": str("pattern", "path")}), Outcome: outcome}
	case "task":
		return harnessToolCall{Name: "Agent", Input: marshal(map[string]any{"description": str("description", "prompt")}), Outcome: outcome}
	}
	if !json.Valid(input) {
		input = json.RawMessage(`{}`)
	}
	return harnessToolCall{Name: name, Input: input, Outcome: outcome}
}

type ocMsgData struct {
	Role       string          `json:"role"`
	Model      json.RawMessage `json:"model"`
	ModelID    string          `json:"modelID"`
	ProviderID string          `json:"providerID"`
	Text       string          `json:"text"`
	Error      json.RawMessage `json:"error"`
	Cost       float64         `json:"cost"`
	Tokens     *struct {
		Input     int64 `json:"input"`
		Output    int64 `json:"output"`
		Reasoning int64 `json:"reasoning"`
		Cache     struct {
			Read  int64 `json:"read"`
			Write int64 `json:"write"`
		} `json:"cache"`
	} `json:"tokens"`
	Time struct {
		Created   int64 `json:"created"`
		Completed int64 `json:"completed"`
	} `json:"time"`
}

func ocErrorText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			return strings.TrimSpace(s)
		}
	}
	var obj struct {
		Name    string `json:"name"`
		Message string `json:"message"`
		Data    *struct {
			Message string `json:"message"`
		} `json:"data"`
	}
	if json.Unmarshal(trimmed, &obj) == nil {
		if obj.Data != nil && strings.TrimSpace(obj.Data.Message) != "" {
			return strings.TrimSpace(obj.Data.Message)
		}
		if strings.TrimSpace(obj.Message) != "" {
			return strings.TrimSpace(obj.Message)
		}
		if strings.TrimSpace(obj.Name) != "" {
			return strings.TrimSpace(obj.Name)
		}
	}
	return strings.TrimSpace(string(trimmed))
}

type ocPartData struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	Tool  string `json:"tool"`
	Text  string `json:"text"`
	State *struct {
		Status   string          `json:"status"`
		Input    json.RawMessage `json:"input"`
		Error    json.RawMessage `json:"error"`
		Metadata *struct {
			Exit *int `json:"exit"`
		} `json:"metadata"`
	} `json:"state"`
}

func ocPartOutcome(pd ocPartData) string {
	if pd.State == nil {
		return "unknown"
	}
	st := strings.ToLower(strings.TrimSpace(pd.State.Status))
	if st == "pending" || st == "running" || st == "" {
		return "unknown"
	}
	if st == "error" || st == "failed" || ocErrorText(pd.State.Error) != "" {
		return "error"
	}
	if pd.State.Metadata != nil && pd.State.Metadata.Exit != nil && *pd.State.Metadata.Exit != 0 {
		return "error"
	}
	if st == "completed" || st == "success" {
		return "ok"
	}
	return "unknown"
}

func parseOpenCodeDB(dbPath, onlySession string, sinceMS int64, emit func(harnessCall)) error {
	if !isSQLiteFile(dbPath) {
		return fmt.Errorf("opencode database %s is not a valid SQLite file", dbPath)
	}
	db, err := sql.Open("sqlite", openCodeDSN(dbPath))
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()

	schema, err := detectOpenCodeSchema(context.Background(), db)
	if err != nil {
		return err
	}
	if schema == openCodeSchemaNone {
		return nil
	}

	type sessMeta struct {
		id, parentID, dir, title, agent, model string
		cost                                   float64
		in, out, reas, cr, cw                  int64
		created, updated, effUpdated           int64
	}
	// Compute eff_updated across session + message + part so sessions that
	// receive new messages without bumping session.time_updated are never missed.
	var srows *sql.Rows
	switch schema {
	case openCodeSchemaV2:
		srows, err = db.Query(`SELECT s.id, coalesce(s.parent_id,''), coalesce(s.directory,''), coalesce(s.title,''),
			coalesce(s.agent,''), coalesce(s.model,''), coalesce(s.cost,0),
			coalesce(s.tokens_input,0), coalesce(s.tokens_output,0), coalesce(s.tokens_reasoning,0),
			coalesce(s.tokens_cache_read,0), coalesce(s.tokens_cache_write,0),
			coalesce(s.time_created,0), coalesce(s.time_updated,0),
			MAX(coalesce(s.time_updated,0), coalesce(s.time_created,0), coalesce(m.max_u,0), coalesce(p.max_u,0)) AS eff_updated
			FROM session_v2 s
			LEFT JOIN (SELECT session_id, MAX(time_updated) AS max_u FROM session_message GROUP BY session_id) m ON m.session_id = s.id
			LEFT JOIN (SELECT session_id, MAX(time_updated) AS max_u FROM session_part GROUP BY session_id) p ON p.session_id = s.id`)
	case openCodeSchemaV1:
		srows, err = db.Query(`SELECT s.id, coalesce(s.parent_id,''), coalesce(s.directory,''), coalesce(s.title,''),
			coalesce(s.agent,''), coalesce(s.model,''), coalesce(s.cost,0),
			coalesce(s.tokens_input,0), coalesce(s.tokens_output,0), coalesce(s.tokens_reasoning,0),
			coalesce(s.tokens_cache_read,0), coalesce(s.tokens_cache_write,0),
			coalesce(s.time_created,0), coalesce(s.time_updated,0),
			MAX(coalesce(s.time_updated,0), coalesce(s.time_created,0), coalesce(m.max_u,0), coalesce(p.max_u,0)) AS eff_updated
			FROM session s
			LEFT JOIN (SELECT session_id, MAX(time_updated) AS max_u FROM message GROUP BY session_id) m ON m.session_id = s.id
			LEFT JOIN (SELECT session_id, MAX(time_updated) AS max_u FROM part GROUP BY session_id) p ON p.session_id = s.id`)
	}
	if err != nil {
		return err
	}
	allSess := map[string]sessMeta{}
	children := map[string][]string{}
	for srows.Next() {
		var s sessMeta
		if err := srows.Scan(&s.id, &s.parentID, &s.dir, &s.title, &s.agent, &s.model, &s.cost,
			&s.in, &s.out, &s.reas, &s.cr, &s.cw, &s.created, &s.updated, &s.effUpdated); err != nil {
			_ = srows.Close()
			return err
		}
		if s.id == "" {
			continue
		}
		allSess[s.id] = s
		if s.parentID != "" && s.parentID != s.id {
			children[s.parentID] = append(children[s.parentID], s.id)
		}
	}
	if err := srows.Err(); err != nil {
		_ = srows.Close()
		return err
	}
	_ = srows.Close()

	// Resolve root session and nesting depth for each session (with cycle guard).
	rootAndDepth := func(id string) (string, int) {
		if onlySession != "" && id == onlySession {
			return onlySession, 0
		}
		cur := id
		depth := 0
		seen := map[string]bool{id: true}
		for {
			s, ok := allSess[cur]
			if !ok || s.parentID == "" || seen[s.parentID] {
				return cur, depth
			}
			if _, exists := allSess[s.parentID]; !exists {
				return cur, depth
			}
			seen[s.parentID] = true
			cur = s.parentID
			depth++
			if onlySession != "" && cur == onlySession {
				return onlySession, depth
			}
		}
	}

	selected := map[string]bool{}
	var order []string
	if onlySession != "" {
		if _, ok := allSess[onlySession]; !ok {
			return nil
		}
		queue := []string{onlySession}
		selected[onlySession] = true
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			order = append(order, cur)
			kids := append([]string(nil), children[cur]...)
			sort.Strings(kids)
			for _, kid := range kids {
				if !selected[kid] {
					selected[kid] = true
					queue = append(queue, kid)
				}
			}
		}
	} else {
		for id, s := range allSess {
			if sinceMS > 0 && s.effUpdated > 0 && s.effUpdated < sinceMS {
				continue
			}
			selected[id] = true
			order = append(order, id)
		}
		sort.Slice(order, func(i, j int) bool {
			return allSess[order[i]].created < allSess[order[j]].created
		})
	}

	for _, sid := range order {
		s := allSess[sid]
		rootID, depth := rootAndDepth(sid)
		isMain := sid == rootID
		agentID := "main"
		kind := "main"
		if !isMain {
			agentID = sid
			kind = cmpStr(s.agent, "subagent")
		}
		defaultModel := parseOpenCodeModel(json.RawMessage(fmt.Sprintf("%q", s.model)), "", "")
		fileRef := openCodeSessionRef(dbPath, sid)

		// Load tool parts AND text parts (for legacy user prompts) per message.
		toolsByMsg := map[string][]harnessToolCall{}
		textByMsg := map[string]string{}
		var prows *sql.Rows
		if schema == openCodeSchemaV2 {
			prows, err = db.Query(`SELECT message_id, coalesce(type,''), coalesce(data,'') FROM session_part WHERE session_id = ? AND type IN ('tool','text') ORDER BY ordinal`, sid)
		} else {
			prows, err = db.Query(`SELECT message_id, '', coalesce(data,'') FROM part WHERE session_id = ? ORDER BY time_created, id`, sid)
		}
		if err != nil {
			return err
		}
		for prows.Next() {
			var mid, ptype, data string
			if err := prows.Scan(&mid, &ptype, &data); err != nil {
				_ = prows.Close()
				return err
			}
			var pd ocPartData
			if json.Unmarshal([]byte(data), &pd) != nil {
				continue
			}
			kindPart := cmpStr(ptype, pd.Type)
			switch kindPart {
			case "tool":
				name := cmpStr(pd.Name, pd.Tool)
				if name == "" {
					continue
				}
				var in json.RawMessage
				if pd.State != nil {
					in = pd.State.Input
				}
				toolsByMsg[mid] = append(toolsByMsg[mid], normalizeOpenCodeTool(name, in, ocPartOutcome(pd)))
			case "text":
				if txt := strings.TrimSpace(pd.Text); txt != "" && textByMsg[mid] == "" {
					textByMsg[mid] = txt
				}
			}
		}
		if err := prows.Err(); err != nil {
			_ = prows.Close()
			return err
		}
		_ = prows.Close()

		// Load messages for this session.
		var mrows *sql.Rows
		if schema == openCodeSchemaV2 {
			mrows, err = db.Query(`SELECT id, coalesce(type,''), coalesce(time_created,0), coalesce(time_updated,0), coalesce(data,'') FROM session_message WHERE session_id = ? ORDER BY seq, time_created, id`, sid)
		} else {
			mrows, err = db.Query(`SELECT id, '', coalesce(time_created,0), coalesce(time_updated,0), coalesce(data,'') FROM message WHERE session_id = ? ORDER BY time_created, id`, sid)
		}
		if err != nil {
			return err
		}

		var msgs []ocMessageRecord
		for mrows.Next() {
			var rec ocMessageRecord
			var data string
			if err := mrows.Scan(&rec.id, &rec.mtype, &rec.created, &rec.updated, &data); err != nil {
				_ = mrows.Close()
				return err
			}
			_ = json.Unmarshal([]byte(data), &rec.data)
			msgs = append(msgs, rec)
		}
		if err := mrows.Err(); err != nil {
			_ = mrows.Close()
			return err
		}
		_ = mrows.Close()

		prompt, emitted := emitOpenCodeMessages(ocSessionContext{
			keyPrefix:    dbPath + "\x00oc-msg-",
			rootID:       rootID,
			agentID:      agentID,
			kind:         kind,
			title:        s.title,
			depth:        depth,
			isMain:       isMain,
			fileRef:      fileRef,
			cwd:          s.dir,
			defaultModel: defaultModel,
		}, msgs, toolsByMsg, textByMsg, emit)

		// Summary fallback if messages carried no token breakdowns but session row did.
		if emitted == 0 && s.in+s.out+s.reas+s.cr+s.cw > 0 {
			ts := s.effUpdated
			if ts == 0 {
				ts = s.updated
			}
			if ts == 0 {
				ts = s.created
			}
			model := defaultModel
			if model == "" {
				model = "unknown"
			}
			emit(harnessCall{
				Key:      fmt.Sprintf("%s\x00oc-sess-%s", dbPath, sid),
				Session:  rootID,
				AgentID:  agentID,
				Kind:     kind,
				Desc:     s.title,
				Depth:    depth,
				Main:     isMain,
				Harness:  "opencode",
				File:     fileRef,
				Cwd:      s.dir,
				Prompt:   cmpStr(prompt, s.title),
				TS:       ts,
				Model:    model,
				Input:    max(s.in, 0),
				Output:   max(s.out, 0) + max(s.reas, 0),
				CW5:      max(s.cw, 0),
				CR:       max(s.cr, 0),
				CostHint: s.cost,
				Trigger:  "session start",
			})
		}
	}
	return nil
}

type ocSessionContext struct {
	keyPrefix    string
	rootID       string
	agentID      string
	kind         string
	title        string
	depth        int
	isMain       bool
	fileRef      string
	cwd          string
	defaultModel string
}

type ocMessageRecord struct {
	id      string
	mtype   string
	created int64
	updated int64
	data    ocMsgData
}

// emitOpenCodeMessages normalizes one OpenCode session's ordered message list
// into harnessCalls. Shared by both parseOpenCodeDB and parseOpenCodeJSONLFile
// so error reporting, trigger tracking, and token extraction stay identical.
func emitOpenCodeMessages(ctx ocSessionContext, msgs []ocMessageRecord, toolsByMsg map[string][]harnessToolCall, textByMsg map[string]string, emit func(harnessCall)) (prompt string, emitted int) {
	var trigs harnessTriggerState
	for i, m := range msgs {
		md := m.data
		role := strings.ToLower(cmpStr(m.mtype, md.Role))
		ts := md.Time.Completed
		if ts == 0 {
			ts = md.Time.Created
		}
		if ts == 0 {
			ts = m.updated
		}
		if ts == 0 {
			ts = m.created
		}
		switch role {
		case "compaction":
			emit(harnessCall{
				Session: ctx.rootID, AgentID: ctx.agentID, Kind: ctx.kind, Desc: ctx.title, Depth: ctx.depth, Main: ctx.isMain,
				Harness: "opencode", File: ctx.fileRef, Cwd: ctx.cwd, TS: ts, Compact: true,
			})
			trigs.onCompact()
		case "error", "idle":
			if errText := ocErrorText(md.Error); errText != "" {
				emit(harnessCall{
					Session: ctx.rootID, AgentID: ctx.agentID, Kind: ctx.kind, Desc: ctx.title, Depth: ctx.depth, Main: ctx.isMain,
					Harness: "opencode", File: ctx.fileRef, Cwd: ctx.cwd, TS: ts, Error: errText,
				})
			}
		case "user":
			if text := strings.TrimSpace(cmpStr(md.Text, textByMsg[m.id])); text != "" && prompt == "" {
				prompt = text
			}
			trigs.onUser(ctx.isMain, false)
		case "assistant":
			errText := ocErrorText(md.Error)
			tools := toolsByMsg[m.id]
			var inTok, outTok, crTok, cwTok int64
			if md.Tokens != nil {
				inTok = max(md.Tokens.Input, 0)
				// Verified against live opencode.db: session_v2.tokens_output excludes
				// tokens_reasoning (e.g. output=94, reasoning=2744 on a single turn).
				outTok = max(md.Tokens.Output, 0) + max(md.Tokens.Reasoning, 0)
				crTok = max(md.Tokens.Cache.Read, 0)
				cwTok = max(md.Tokens.Cache.Write, 0)
			}
			if inTok+outTok+crTok+cwTok == 0 {
				if errText != "" {
					emit(harnessCall{
						Session: ctx.rootID, AgentID: ctx.agentID, Kind: ctx.kind, Desc: ctx.title, Depth: ctx.depth, Main: ctx.isMain,
						Harness: "opencode", File: ctx.fileRef, Cwd: ctx.cwd, TS: ts, Error: errText,
					})
				}
				trigs.afterNoUsage(tools)
				continue
			}
			model := parseOpenCodeModel(md.Model, md.ModelID, md.ProviderID)
			if model == "" {
				model = cmpStr(ctx.defaultModel, "unknown")
			}
			keyID := m.id
			if keyID == "" {
				keyID = fmt.Sprintf("msg-%d", i)
			}
			emit(harnessCall{
				Key:      ctx.keyPrefix + keyID,
				Session:  ctx.rootID,
				AgentID:  ctx.agentID,
				Kind:     ctx.kind,
				Desc:     ctx.title,
				Depth:    ctx.depth,
				Main:     ctx.isMain,
				Harness:  "opencode",
				File:     ctx.fileRef,
				Cwd:      ctx.cwd,
				Prompt:   cmpStr(prompt, ctx.title),
				TS:       ts,
				Model:    model,
				Input:    inTok,
				Output:   outTok,
				CW5:      cwTok,
				CR:       crTok,
				CostHint: md.Cost,
				Trigger:  trigs.next(ctx.isMain),
				Tools:    tools,
				Error:    errText,
			})
			emitted++
			trigs.afterCall(tools, errText != "")
		}
	}
	return prompt, emitted
}

// parseOpenCodeJSONLFile parses an exported OpenCode JSONL transcript (as
// written by archiveOpenCode / wp transcript), supporting both legacy
// opencode_session snapshots and append-only opencode_session_init v2 delta
// streams via last-wins-by-ID semantics.
func parseOpenCodeJSONLFile(f usageFile, emit func(harnessCall)) error {
	fh, err := openTranscriptFile(f.Path)
	if err != nil {
		return err
	}
	defer func() { _ = fh.Close() }()
	type partItem struct {
		messageID string
		partType  string
		data      ocPartData
	}
	var msgOrder []string
	msgsByID := map[string]ocMessageRecord{}
	var partOrder []string
	partsByID := map[string]partItem{}
	sessID := f.Session
	cwd := f.Cwd
	title := f.Title
	defaultModel := ""
	br := bufio.NewReaderSize(fh.Reader(), transcriptReadBuf)
	var long []byte
	lineSeq := 0
	for {
		line, rerr := br.ReadSlice('\n')
		if errors.Is(rerr, bufio.ErrBufferFull) {
			long = append(long, line...)
			continue
		}
		if len(long) > 0 {
			line, long = append(long, line...), nil
		}
		lineSeq++
		if len(line) > 0 {
			var env struct {
				Type        string          `json:"type"`
				ID          string          `json:"id"`
				MessageID   string          `json:"message_id"`
				Role        string          `json:"role"`
				MsgType     string          `json:"msg_type"`
				PartType    string          `json:"part_type"`
				Ordinal     *int            `json:"ordinal"`
				Directory   string          `json:"directory"`
				Title       string          `json:"title"`
				Model       json.RawMessage `json:"model"`
				TimeCreated int64           `json:"time_created"`
				TimeUpdated int64           `json:"time_updated"`
				Data        json.RawMessage `json:"data"`
			}
			if json.Unmarshal(line, &env) == nil {
				switch env.Type {
				case "opencode_session", "opencode_session_init", "opencode_session_meta":
					if env.ID != "" {
						sessID = sanitizeTranscriptSession(env.ID)
					}
					if env.Directory != "" {
						cwd = env.Directory
					}
					if env.Title != "" {
						title = env.Title
					}
					if m := parseOpenCodeModel(env.Model, "", ""); m != "" {
						defaultModel = m
					}
				case "opencode_message":
					var md ocMsgData
					_ = json.Unmarshal(env.Data, &md)
					id := env.ID
					if id == "" {
						id = fmt.Sprintf("oc-msg-%d", lineSeq)
					}
					if _, exists := msgsByID[id]; !exists {
						msgOrder = append(msgOrder, id)
					}
					msgsByID[id] = ocMessageRecord{
						id:      id,
						mtype:   strings.ToLower(strings.TrimSpace(cmpStr(env.Role, env.MsgType))),
						created: env.TimeCreated,
						updated: env.TimeUpdated,
						data:    md,
					}
				case "opencode_part":
					var pd ocPartData
					if json.Unmarshal(env.Data, &pd) == nil {
						pid := env.ID
						if pid == "" {
							if env.MessageID != "" && env.Ordinal != nil {
								pid = fmt.Sprintf("%s:%d", env.MessageID, *env.Ordinal)
							} else {
								pid = fmt.Sprintf("oc-part-%d", lineSeq)
							}
						}
						if _, exists := partsByID[pid]; !exists {
							partOrder = append(partOrder, pid)
						}
						partsByID[pid] = partItem{
							messageID: env.MessageID,
							partType:  strings.ToLower(strings.TrimSpace(env.PartType)),
							data:      pd,
						}
					}
				}
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	toolsByMsg := map[string][]harnessToolCall{}
	textByMsg := map[string]string{}
	for _, pid := range partOrder {
		p := partsByID[pid]
		kindPart := strings.ToLower(strings.TrimSpace(cmpStr(p.partType, p.data.Type)))
		switch kindPart {
		case "tool":
			if name := cmpStr(p.data.Name, p.data.Tool); name != "" {
				var in json.RawMessage
				if p.data.State != nil {
					in = p.data.State.Input
				}
				toolsByMsg[p.messageID] = append(toolsByMsg[p.messageID], normalizeOpenCodeTool(name, in, ocPartOutcome(p.data)))
			}
		case "text":
			if txt := strings.TrimSpace(p.data.Text); txt != "" && textByMsg[p.messageID] == "" {
				textByMsg[p.messageID] = txt
			}
		}
	}

	msgs := make([]ocMessageRecord, 0, len(msgOrder))
	for _, mid := range msgOrder {
		msgs = append(msgs, msgsByID[mid])
	}
	emitOpenCodeMessages(ocSessionContext{
		keyPrefix:    f.Path + "\x00oc-jsonl-",
		rootID:       sessID,
		agentID:      "main",
		kind:         "main",
		title:        title,
		depth:        0,
		isMain:       true,
		fileRef:      f.Path,
		cwd:          cwd,
		defaultModel: defaultModel,
	}, msgs, toolsByMsg, textByMsg, emit)
	return nil
}

// ---- burnTree integration for non-Claude/non-Antigravity harnesses ----

func (t *burnTree) recordHarnessCall(hc harnessCall, prices []burnPrice) {
	if hc.Compact {
		return
	}
	if hc.Model == "" || strings.HasPrefix(hc.Model, "<") {
		return
	}
	if hc.Input+hc.Output+hc.CW5+hc.CW1+hc.CR == 0 {
		return
	}
	if hc.Key != "" && !hc.Rewrite && t.Seen[hc.Key] {
		return
	}
	agentID := hc.AgentID
	if agentID == "" {
		agentID = "main"
	}
	a := t.Agents[agentID]
	if a == nil {
		kind := hc.Kind
		if kind == "" {
			kind = "main"
		}
		a = &burnAgent{Kind: kind, Desc: hc.Desc, Depth: hc.Depth, metaSet: true}
		t.Agents[agentID] = a
	}
	parts, assumed, asModel := resolveHarnessCost(prices, hc.Model, hc.Input, hc.Output, hc.CW5, hc.CW1, hc.CR, hc.CostHint, true)
	if assumed {
		if asModel != "" {
			if t.Assumed == nil {
				t.Assumed = map[string]string{}
			}
			t.Assumed[hc.Model] = asModel
		} else {
			if t.Unpriced == nil {
				t.Unpriced = map[string]bool{}
			}
			t.Unpriced[hc.Model] = true
		}
	}
	cost := parts.total()
	ctx := hc.Input + hc.CR + hc.CW5 + hc.CW1
	if hc.Rewrite && hc.Key != "" {
		if t.AgySteps == nil {
			t.AgySteps = map[string]burnStep{}
		}
		if prev, ok := t.AgySteps[hc.Key]; ok {
			a.Calls--
			a.CtxSum -= prev.Ctx
			a.Cost -= prev.Cost
			a.CostCR -= prev.CR
			if prev.TS > 0 {
				t.Minutes[prev.TS/60000] -= prev.Cost
			}
		} else if t.Seen[hc.Key] {
			return
		}
		t.AgySteps[hc.Key] = burnStep{Ctx: ctx, Cost: cost, CR: parts.Read, TS: hc.TS}
	}
	if hc.Key != "" {
		t.Seen[hc.Key] = true
	}
	t.recordBurn(a, hc.Model, ctx, cost, parts.Read, hc.TS)
}

func (t *burnTree) readOpenCodeSession(dbPath, sessionID string, prices []burnPrice) error {
	return parseOpenCodeDB(dbPath, sessionID, 0, func(hc harnessCall) {
		t.recordHarnessCall(hc, prices)
	})
}

func (t *burnTree) readHarnessSessionFile(path, harnessName string, prices []burnPrice) error {
	f := usageFile{Path: path, Harness: harnessName, Kind: "main", Main: true}
	emit := func(hc harnessCall) { t.recordHarnessCall(hc, prices) }
	switch harnessName {
	case "codex":
		return parseCodexHarnessFile(f, emit)
	case "gemini-cli":
		return parseGeminiCLIHarnessFile(f, emit)
	case "opencode":
		return parseOpenCodeJSONLFile(f, emit)
	}
	return nil
}
