package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// archiveOpenCodeState tracks the append-only archive state of one OpenCode
// session exported from opencode.db. Line 1 is an immutable opencode_session_init
// header (hashed as BaseFP); subsequent passes append only opencode_message and
// opencode_part rows updated past the watermark into the SAME server gen from Off.
type archiveOpenCodeState struct {
	Updated    int64           `json:"updated"`               // effective max time_updated (ms) across session/message/part
	MsgCursor  int64           `json:"msg_cursor,omitempty"`  // max message.time_updated already appended
	PartCursor int64           `json:"part_cursor,omitempty"` // max part.time_updated already appended
	MsgAtCur   map[string]bool `json:"msg_at_cur,omitempty"`  // message IDs already sent at exact MsgCursor ms
	PartAtCur  map[string]bool `json:"part_at_cur,omitempty"` // part IDs already sent at exact PartCursor ms
	BaseFP     string          `json:"base_fp,omitempty"`     // immutable hash of line 1 (opencode_session_init)
	MetaFP     string          `json:"meta_fp,omitempty"`     // hash of last emitted opencode_session_meta line (c12539)
	Off        int64           `json:"off,omitempty"`         // raw byte offset where server's copy of Gen ends
	Hash       string          `json:"hash,omitempty"`        // legacy snapshot hash (for pre-delta state migration)
	Gen        int             `json:"gen,omitempty"`         // server generation of the active stream
	SentAt     int64           `json:"sent_at,omitempty"`
	Held       string          `json:"held,omitempty"`
	HeldAt     int64           `json:"held_at,omitempty"`
}

// Overridable hooks for tests so harness discovery stays isolated from the
// developer's real home directory unless explicitly configured.
var (
	harnessHomeFn          = os.UserHomeDir
	archiveHarnessesForce  = false
	openCodeHookQuietDelay = 10 * time.Minute
)

func shouldArchiveHarnesses(o usageSyncOptions, root string) bool {
	if o.OnlyFiles {
		return false
	}
	if archiveHarnessesForce {
		return true
	}
	// When no explicit --dir was passed (including non-Claude hosts where
	// claudeDir("") is empty or ~/.claude does not exist), always include
	// non-Claude harnesses (WP-2845).
	if o.Dir == "" {
		return true
	}
	def := claudeDir("")
	return def != "" && root != "" && filepath.Clean(root) == filepath.Clean(def)
}

func isHarnessFile(f usageFile) bool {
	switch f.Kind {
	case "antigravity", "antigravity_compact", "antigravity_subagent", "codex", "codex_subagent", "opencode", "opencode_subagent":
		return true
	}
	return strings.HasPrefix(f.FileKey, "antigravity/") ||
		strings.HasPrefix(f.FileKey, "codex/") ||
		strings.HasPrefix(f.FileKey, "opencode/")
}

func hasHarnessTranscriptSources() bool {
	if len(discoverHarnessTranscripts(0)) > 0 {
		return true
	}
	p := openCodeDBPath()
	if p == "" {
		return false
	}
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular() && fi.Size() > 0
}

// sanitizeTranscriptSession normalizes an external harness session ID so it
// always satisfies the server's transcriptSessionRE (`^[A-Za-z0-9._-]{1,128}$`).
func sanitizeTranscriptSession(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	s := strings.Trim(b.String(), "._-")
	if s == "" {
		sum := sha256.Sum256([]byte(raw))
		return "s-" + hex.EncodeToString(sum[:8])
	}
	if len(s) > 128 {
		sum := sha256.Sum256([]byte(raw))
		s = s[:111] + "-" + hex.EncodeToString(sum[:8])
	}
	return s
}

// discoverHarnessTranscripts lists local JSONL transcripts for non-Claude
// harnesses (Antigravity and Codex). OpenCode uses SQLite and is handled by
// archiveOpenCode. Discovered files are deduplicated by (Session, FileKey) so
// Codex sessions/ vs archived_sessions/ or multi-root Antigravity copies never
// collide on the same server transcript key.
func discoverHarnessTranscripts(since time.Duration) []usageFile {
	home, _ := harnessHomeFn()
	// Do not return early when home == "": explicit env overrides
	// (ANTIGRAVITY_APP_DATA_DIR, ANTIGRAVITY_APPDATA_DIR, CODEX_HOME) work
	// independently of UserHomeDir.
	cut := time.Time{}
	if since > 0 {
		cut = archiveNow().Add(-since)
	}
	type cand struct {
		f   usageFile
		mod time.Time
	}
	byKey := map[[2]string]int{}
	var picked []cand
	seenPath := map[string]bool{}
	add := func(f usageFile) {
		if seenPath[f.Path] {
			return
		}
		fi, err := os.Lstat(f.Path)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
			return
		}
		if !cut.IsZero() && !fi.ModTime().After(cut) {
			return
		}
		seenPath[f.Path] = true
		k := [2]string{f.Session, archiveFileKey(f)}
		if idx, exists := byKey[k]; exists {
			if fi.ModTime().After(picked[idx].mod) {
				picked[idx] = cand{f: f, mod: fi.ModTime()}
			}
			return
		}
		byKey[k] = len(picked)
		picked = append(picked, cand{f: f, mod: fi.ModTime()})
	}
	for _, f := range discoverAntigravityTranscripts(home) {
		add(f)
	}
	for _, f := range discoverCodexTranscripts(home) {
		add(f)
	}
	out := make([]usageFile, len(picked))
	for i, c := range picked {
		out[i] = c.f
	}
	return out
}

func antigravityBrainRoots(home string) []string {
	var raw []string
	if dir := strings.TrimSpace(os.Getenv("ANTIGRAVITY_APPDATA_DIR")); dir != "" {
		raw = append(raw, filepath.Join(dir, "brain"))
	}
	if dir := strings.TrimSpace(os.Getenv("ANTIGRAVITY_APP_DATA_DIR")); dir != "" {
		raw = append(raw, filepath.Join(dir, "brain"))
	}
	if home != "" {
		if matches, err := filepath.Glob(filepath.Join(home, ".t3", "userdata", "providers", "antigravity", "*", "antigravity-acp", "brain")); err == nil {
			raw = append(raw, matches...)
		}
		for _, sub := range []string{"antigravity-cli", "antigravity", "antigravity-ide"} {
			raw = append(raw, filepath.Join(home, ".gemini", sub, "brain"))
		}
	}
	seen := map[string]bool{}
	var roots []string
	for _, r := range raw {
		c := filepath.Clean(r)
		if !seen[c] {
			seen[c] = true
			roots = append(roots, c)
		}
	}
	return roots
}

func discoverAntigravityTranscripts(home string) []usageFile {
	roots := antigravityBrainRoots(home)

	var out []usageFile
	for _, brainDir := range roots {
		entries, err := os.ReadDir(brainDir)
		if err != nil {
			continue
		}
		// Structural subagent detection via conversation_summaries.db:
		// conversations with a non-empty parent_conversation_id are archived
		// with kind="antigravity_subagent" (WP-2845).
		meta := loadAntigravityConvMeta(brainDir)
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			convID := ent.Name()
			isSub := meta[convID].ParentID != ""
			logsDir := filepath.Join(brainDir, convID, ".system_generated", "logs")
			for _, spec := range []struct {
				name, kind, fileKey string
			}{
				{"transcript_full.jsonl", "antigravity", "antigravity/transcript_full.jsonl"},
				{"transcript.jsonl", "antigravity_compact", "antigravity/transcript.jsonl"},
			} {
				kind := spec.kind
				if isSub {
					kind = "antigravity_subagent"
				}
				p := filepath.Join(logsDir, spec.name)
				out = append(out, usageFile{
					Path:    p,
					Session: sanitizeTranscriptSession("agy-" + convID),
					Kind:    kind,
					FileKey: spec.fileKey,
				})
			}
		}
	}
	return out
}

func codexHomeDir(home string) string {
	if codexRoot := strings.TrimSpace(os.Getenv("CODEX_HOME")); codexRoot != "" {
		return filepath.Clean(codexRoot)
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".codex")
}

func discoverCodexTranscripts(home string) []usageFile {
	codexRoot := codexHomeDir(home)
	if codexRoot == "" {
		return nil
	}
	var out []usageFile
	for _, sub := range []string{"sessions", "archived_sessions"} {
		dir := filepath.Join(codexRoot, sub)
		if _, err := os.Stat(dir); err != nil { // #nosec G703 -- user's local CODEX_HOME directory
			continue
		}
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error { // #nosec G703 -- walking user's local CODEX_HOME sessions directory
			if err != nil || d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".jsonl") {
				return nil
			}
			base := strings.TrimSuffix(d.Name(), ".jsonl")
			out = append(out, usageFile{
				Path:    p,
				Session: sanitizeTranscriptSession("codex-" + base),
				Kind:    "codex",
				FileKey: "codex/main.jsonl",
			})
			return nil
		})
	}
	return out
}

func validHarnessSessionID(id string) bool {
	if id == "" || id == "." || id == ".." {
		return false
	}
	if strings.ContainsAny(id, "/\\\x00") {
		return false
	}
	return filepath.Base(id) == id
}

// locateHarnessSessionFiles finds the local transcript file(s) belonging to a
// non-Claude runner job keyed by its driver session ID (not Claude's checkout
// directory slug).
func locateHarnessSessionFiles(cliName, sessionID string) []string {
	sessionID = strings.TrimSpace(sessionID)
	if !validHarnessSessionID(sessionID) {
		return nil
	}
	home, _ := harnessHomeFn()
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if seen[p] {
			return
		}
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
			seen[p] = true
			out = append(out, p)
		}
	}
	switch cliName {
	case "antigravity":
		for _, brainDir := range antigravityBrainRoots(home) {
			logsDir := filepath.Join(brainDir, sessionID, ".system_generated", "logs")
			rel, err := filepath.Rel(brainDir, logsDir)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
				continue
			}
			add(filepath.Join(logsDir, "transcript_full.jsonl"))
			add(filepath.Join(logsDir, "transcript.jsonl"))
		}
	case "codex":
		codexRoot := codexHomeDir(home)
		if codexRoot == "" {
			return nil
		}
		wantSuffix := sessionID + ".jsonl"
		for _, sub := range []string{"sessions", "archived_sessions"} {
			dir := filepath.Join(codexRoot, sub)
			_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error { // #nosec G703 -- walking user's local CODEX_HOME
				if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
					return nil
				}
				if d.Name() == wantSuffix || strings.HasSuffix(d.Name(), "-"+wantSuffix) {
					add(p)
				}
				return nil
			})
		}
	}
	return out
}

// antigravityConvOfPath splits an Antigravity transcript path,
// <brain>/<conversation>/.system_generated/logs/<file>, into its brain
// directory and conversation id. It counts back from the last
// .system_generated/logs, so a directory named brain higher up (a home or
// app-data directory) isn't taken for the brain.
func antigravityConvOfPath(p string) (brainDir, convID string, ok bool) {
	const logs = "/.system_generated/logs/"
	slash := filepath.ToSlash(p)
	i := strings.LastIndex(slash, logs)
	if i < 0 || strings.Contains(slash[i+len(logs):], "/") {
		return "", "", false
	}
	conv := slash[:i]
	j := strings.LastIndex(conv, "/")
	if j < 0 || j == len(conv)-1 || path.Base(conv[:j]) != "brain" {
		return "", "", false
	}
	convID = conv[j+1:]
	if convID == "." || convID == ".." {
		return "", "", false
	}
	return filepath.FromSlash(conv[:j]), convID, true
}

// harnessFileOfPath reconstructs a non-Claude usageFile from a path stored in
// usage-archive.json when saved metadata is absent (legacy state files) or for
// OnlyFiles uploads.
func harnessFileOfPath(p string) (usageFile, bool) {
	slash := filepath.ToSlash(p)
	if brainDir, convID, ok := antigravityConvOfPath(p); ok {
		isSub := loadAntigravityConvMeta(brainDir)[convID].ParentID != ""
		switch filepath.Base(p) {
		case "transcript_full.jsonl":
			kind := "antigravity"
			if isSub {
				kind = "antigravity_subagent"
			}
			return usageFile{Path: p, Session: sanitizeTranscriptSession("agy-" + convID), Kind: kind, FileKey: "antigravity/transcript_full.jsonl"}, true
		case "transcript.jsonl":
			kind := "antigravity_compact"
			if isSub {
				kind = "antigravity_subagent"
			}
			return usageFile{Path: p, Session: sanitizeTranscriptSession("agy-" + convID), Kind: kind, FileKey: "antigravity/transcript.jsonl"}, true
		}
	}
	if strings.HasSuffix(slash, ".jsonl") {
		isCodex := strings.Contains(slash, "/.codex/sessions/") || strings.Contains(slash, "/.codex/archived_sessions/")
		if !isCodex {
			if codexRoot := strings.TrimSpace(os.Getenv("CODEX_HOME")); codexRoot != "" {
				rootSlash := strings.TrimRight(filepath.ToSlash(filepath.Clean(codexRoot)), "/")
				isCodex = strings.HasPrefix(slash, rootSlash+"/sessions/") || strings.HasPrefix(slash, rootSlash+"/archived_sessions/")
			}
		}
		if isCodex {
			base := strings.TrimSuffix(filepath.Base(p), ".jsonl")
			return usageFile{Path: p, Session: sanitizeTranscriptSession("codex-" + base), Kind: "codex", FileKey: "codex/main.jsonl"}, true
		}
	}
	return usageFile{}, false
}

func openCodeDBPath() string {
	if p := strings.TrimSpace(os.Getenv("WP_OPENCODE_DB")); p != "" {
		return p
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "opencode", "opencode.db")
	}
	home, err := harnessHomeFn()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "share", "opencode", "opencode.db")
}

func openCodeDSN(dbPath string) string {
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(filepath.ToSlash(dbPath))
	return "file:" + esc + "?mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)"
}

type ocSession struct {
	ID              string
	ProjectID       string
	ParentID        string
	Slug            string
	Directory       string
	Title           string
	Version         string
	Agent           string
	Model           string
	Cost            float64
	TokensInput     int64
	TokensOutput    int64
	TokensReasoning int64
	TokensCacheRead int64
	TokensCacheW    int64
	TimeCreated     int64
	TimeUpdated     int64
	EffUpdated      int64
	EstBytes        int64
}

func (s ocSession) hasRichMeta() bool {
	return s.ProjectID != "" || s.Slug != "" || s.Title != "" || s.Version != "" ||
		s.Agent != "" || s.Model != "" || s.Cost != 0 ||
		s.TokensInput != 0 || s.TokensOutput != 0 || s.TokensReasoning != 0 ||
		s.TokensCacheRead != 0 || s.TokensCacheW != 0
}

func openCodeSessionInitLine(s ocSession) ([]byte, error) {
	line, err := json.Marshal(struct {
		Type        string `json:"type"`
		ID          string `json:"id"`
		Directory   string `json:"directory"`
		ParentID    string `json:"parent_id,omitempty"`
		TimeCreated int64  `json:"time_created"`
	}{
		Type:        "opencode_session_init",
		ID:          s.ID,
		Directory:   s.Directory,
		ParentID:    s.ParentID,
		TimeCreated: s.TimeCreated,
	})
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

// openCodeSessionMetaLine encodes the mutable session metadata record appended
// after opencode_session_init (and re-appended whenever session fields change)
// so title, slug, version, agent, model, cost, token totals, and project_id
// are never lost while line 1 / BaseFP remains immutable (c12539).
func openCodeSessionMetaLine(s ocSession) ([]byte, error) {
	line, err := json.Marshal(struct {
		Type            string  `json:"type"`
		ID              string  `json:"id"`
		ProjectID       string  `json:"project_id,omitempty"`
		ParentID        string  `json:"parent_id,omitempty"`
		Slug            string  `json:"slug,omitempty"`
		Directory       string  `json:"directory,omitempty"`
		Title           string  `json:"title,omitempty"`
		Version         string  `json:"version,omitempty"`
		Agent           string  `json:"agent,omitempty"`
		Model           string  `json:"model,omitempty"`
		Cost            float64 `json:"cost,omitempty"`
		TokensInput     int64   `json:"tokens_input,omitempty"`
		TokensOutput    int64   `json:"tokens_output,omitempty"`
		TokensReasoning int64   `json:"tokens_reasoning,omitempty"`
		TokensCacheRead int64   `json:"tokens_cache_read,omitempty"`
		TokensCacheW    int64   `json:"tokens_cache_write,omitempty"`
		TimeCreated     int64   `json:"time_created,omitempty"`
		TimeUpdated     int64   `json:"time_updated,omitempty"`
	}{
		Type:            "opencode_session_meta",
		ID:              s.ID,
		ProjectID:       s.ProjectID,
		ParentID:        s.ParentID,
		Slug:            s.Slug,
		Directory:       s.Directory,
		Title:           s.Title,
		Version:         s.Version,
		Agent:           s.Agent,
		Model:           s.Model,
		Cost:            s.Cost,
		TokensInput:     s.TokensInput,
		TokensOutput:    s.TokensOutput,
		TokensReasoning: s.TokensReasoning,
		TokensCacheRead: s.TokensCacheRead,
		TokensCacheW:    s.TokensCacheW,
		TimeCreated:     s.TimeCreated,
		TimeUpdated:     s.TimeUpdated,
	})
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

func openCodeMetaFP(metaLine []byte) string {
	b := bytes.TrimSuffix(metaLine, []byte("\n"))
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func openCodeTableColumns(ctx context.Context, q sqlQueryer, table string) (map[string]bool, error) {
	// #nosec G202 -- table is a fixed constant ("session" or "session_v2")
	rows, err := q.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[strings.ToLower(name)] = true
	}
	return cols, rows.Err()
}

func openCodeBaseFP(initLine []byte) string {
	b := bytes.TrimSuffix(initLine, []byte("\n"))
	if len(b) > 256 {
		b = b[:256]
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

type ocExportedDelta struct {
	raw        []byte
	msgCursor  int64
	partCursor int64
	msgAtCur   map[string]bool
	partAtCur  map[string]bool
}

type openCodeSchema int

const (
	openCodeSchemaNone openCodeSchema = iota
	openCodeSchemaV1                  // session, message, part
	openCodeSchemaV2                  // session_v2, session_message, session_part (OpenCode v2.6+)
)

type sqlQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func detectOpenCodeSchema(ctx context.Context, q sqlQueryer) (openCodeSchema, error) {
	var name string
	err := q.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'session_v2' LIMIT 1`).Scan(&name)
	if err == nil && name == "session_v2" {
		return openCodeSchemaV2, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return openCodeSchemaNone, err
	}
	err = q.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'session' LIMIT 1`).Scan(&name)
	if err == nil && name == "session" {
		return openCodeSchemaV1, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return openCodeSchemaNone, err
	}
	return openCodeSchemaNone, nil
}

// exportOpenCodeDelta exports either a full append-only initial stream
// (includeInit=true: immutable line-1 opencode_session_init + all existing
// messages and parts) or an incremental delta (includeInit=false: ONLY message
// and part rows updated past the persisted cursors). Supports both OpenCode v1
// (session/message/part) and v2 (session_v2/session_message/session_part).
func exportOpenCodeDelta(ctx context.Context, q sqlQueryer, schema openCodeSchema, s ocSession, includeInit bool, msgCur, partCur int64, msgAtCur, partAtCur map[string]bool) (ocExportedDelta, error) {
	var buf bytes.Buffer
	writeLine := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		buf.Write(b)
		buf.WriteByte('\n')
		return nil
	}
	if includeInit {
		initLine, err := openCodeSessionInitLine(s)
		if err != nil {
			return ocExportedDelta{}, err
		}
		buf.Write(initLine)
		if s.hasRichMeta() {
			metaLine, err := openCodeSessionMetaLine(s)
			if err != nil {
				return ocExportedDelta{}, err
			}
			buf.Write(metaLine)
		}
		msgCur, partCur = -1, -1
		msgAtCur, partAtCur = nil, nil
	}

	nextMsgCur := msgCur
	nextMsgAt := map[string]bool{}
	for k := range msgAtCur {
		nextMsgAt[k] = true
	}
	var mrows *sql.Rows
	var err error
	if schema == openCodeSchemaV2 {
		mrows, err = q.QueryContext(ctx, `SELECT id, coalesce(type, ''), coalesce(time_created, 0), coalesce(time_updated, 0), coalesce(data, '')
			FROM session_message WHERE session_id = ? AND coalesce(time_updated, 0) >= ?
			ORDER BY time_created, seq, id`, s.ID, max(msgCur, 0))
	} else {
		mrows, err = q.QueryContext(ctx, `SELECT id, '', coalesce(time_created, 0), coalesce(time_updated, 0), coalesce(data, '')
			FROM message WHERE session_id = ? AND coalesce(time_updated, 0) >= ?
			ORDER BY time_created, time_updated, id`, s.ID, max(msgCur, 0))
	}
	if err != nil {
		return ocExportedDelta{}, err
	}
	for mrows.Next() {
		var id, msgType, data string
		var created, updated int64
		if err := mrows.Scan(&id, &msgType, &created, &updated, &data); err != nil {
			_ = mrows.Close()
			return ocExportedDelta{}, err
		}
		if !includeInit && updated == msgCur && msgAtCur[id] {
			continue
		}
		msgLine := map[string]any{
			"type": "opencode_message", "id": id, "session_id": s.ID,
			"time_created": created, "time_updated": updated,
		}
		if msgType != "" {
			msgLine["role"] = msgType
			msgLine["msg_type"] = msgType
		}
		if json.Valid([]byte(data)) {
			msgLine["data"] = json.RawMessage(data)
		} else {
			msgLine["data"] = data
		}
		if err := writeLine(msgLine); err != nil {
			_ = mrows.Close()
			return ocExportedDelta{}, err
		}
		if updated > nextMsgCur {
			nextMsgCur = updated
			nextMsgAt = map[string]bool{id: true}
		} else if updated == nextMsgCur {
			nextMsgAt[id] = true
		}
	}
	if err := mrows.Err(); err != nil {
		_ = mrows.Close()
		return ocExportedDelta{}, err
	}
	_ = mrows.Close()

	nextPartCur := partCur
	nextPartAt := map[string]bool{}
	for k := range partAtCur {
		nextPartAt[k] = true
	}
	var prows *sql.Rows
	if schema == openCodeSchemaV2 {
		prows, err = q.QueryContext(ctx, `SELECT message_id, ordinal, coalesce(type, ''), coalesce(call_id, ''), coalesce(time_created, 0), coalesce(time_updated, 0), coalesce(data, '')
			FROM session_part WHERE session_id = ? AND coalesce(time_updated, 0) >= ?
			ORDER BY time_created, message_id, ordinal`, s.ID, max(partCur, 0))
	} else {
		prows, err = q.QueryContext(ctx, `SELECT id, message_id, coalesce(time_created, 0), coalesce(time_updated, 0), coalesce(data, '')
			FROM part WHERE session_id = ? AND coalesce(time_updated, 0) >= ?
			ORDER BY time_created, time_updated, id`, s.ID, max(partCur, 0))
	}
	if err != nil {
		return ocExportedDelta{}, err
	}
	for prows.Next() {
		var pid, mid, ptype, callID, pdata string
		var ordinal int
		var hasOrd bool
		var pcreated, pupdated int64
		if schema == openCodeSchemaV2 {
			if err := prows.Scan(&mid, &ordinal, &ptype, &callID, &pcreated, &pupdated, &pdata); err != nil {
				_ = prows.Close()
				return ocExportedDelta{}, err
			}
			pid = fmt.Sprintf("%s:%d", mid, ordinal)
			hasOrd = true
		} else {
			if err := prows.Scan(&pid, &mid, &pcreated, &pupdated, &pdata); err != nil {
				_ = prows.Close()
				return ocExportedDelta{}, err
			}
		}
		if !includeInit && pupdated == partCur && partAtCur[pid] {
			continue
		}
		partLine := map[string]any{
			"type": "opencode_part", "id": pid, "message_id": mid, "session_id": s.ID,
			"time_created": pcreated, "time_updated": pupdated,
		}
		if hasOrd {
			partLine["ordinal"] = ordinal
		}
		if ptype != "" {
			partLine["part_type"] = ptype
		}
		if callID != "" {
			partLine["call_id"] = callID
		}
		if json.Valid([]byte(pdata)) {
			partLine["data"] = json.RawMessage(pdata)
		} else {
			partLine["data"] = pdata
		}
		if err := writeLine(partLine); err != nil {
			_ = prows.Close()
			return ocExportedDelta{}, err
		}
		if pupdated > nextPartCur {
			nextPartCur = pupdated
			nextPartAt = map[string]bool{pid: true}
		} else if pupdated == nextPartCur {
			nextPartAt[pid] = true
		}
	}
	if err := prows.Err(); err != nil {
		_ = prows.Close()
		return ocExportedDelta{}, err
	}
	_ = prows.Close()

	return ocExportedDelta{
		raw:        buf.Bytes(),
		msgCursor:  max(nextMsgCur, 0),
		partCursor: max(nextPartCur, 0),
		msgAtCur:   nextMsgAt,
		partAtCur:  nextPartAt,
	}, nil
}

// archiveOpenCode reads OpenCode sessions from opencode.db (strictly read-only)
// and appends new or updated message/part rows into transcript_pieces in the
// same generation from persisted BaseFP/Off (WP-2845).
func (a *archiver) archiveOpenCode(o usageSyncOptions, since time.Duration) {
	if a.stop != "" && !a.dry {
		return
	}
	dbPath := openCodeDBPath()
	if dbPath == "" {
		return
	}
	fi, err := os.Stat(dbPath)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
		return
	}
	if !a.dry && (time.Now().After(a.deadline) || a.bound().Err() != nil) {
		a.stop = "time limit; the rest goes next time"
		return
	}
	db, err := sql.Open("sqlite", openCodeDSN(dbPath))
	if err != nil {
		a.drop("unreadable_file")
		return
	}
	db.SetMaxOpenConns(1)
	defer func() { _ = db.Close() }()

	rem := time.Until(a.deadline)
	if a.dry || rem < time.Second {
		rem = max(rem, time.Second)
	}
	ctx, cancel := context.WithTimeout(a.bound(), rem)
	defer cancel()

	var cutoffMS int64
	if since > 0 && o.OpenCodeSession == "" {
		cutoffMS = archiveNow().Add(-since).UnixMilli()
	}

	// Read schema + session list inside a consistent read-only snapshot transaction.
	listTx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		if ctx.Err() != nil {
			a.stop = "time limit; the rest goes next time"
		} else {
			a.drop("unreadable_file")
		}
		return
	}
	schema, err := detectOpenCodeSchema(ctx, listTx)
	if err != nil {
		_ = listTx.Rollback()
		if ctx.Err() != nil {
			a.stop = "time limit; the rest goes next time"
		} else {
			a.drop("unreadable_file")
		}
		return
	}
	if schema == openCodeSchemaNone {
		_ = listTx.Rollback()
		return
	}
	sessTbl, msgTbl, partTbl := "session", "message", "part"
	if schema == openCodeSchemaV2 {
		sessTbl, msgTbl, partTbl = "session_v2", "session_message", "session_part"
	}
	sessCols, err := openCodeTableColumns(ctx, listTx, sessTbl)
	if err != nil {
		_ = listTx.Rollback()
		if ctx.Err() != nil {
			a.stop = "time limit; the rest goes next time"
		} else {
			a.drop("unreadable_file")
		}
		return
	}
	optStr := func(col string) string {
		if sessCols[col] {
			return "coalesce(s." + col + ", '')"
		}
		return "''"
	}
	optNum := func(col string) string {
		if sessCols[col] {
			return "coalesce(s." + col + ", 0)"
		}
		return "0"
	}
	// #nosec G202 -- table and column names are fixed constants selected by schema version
	query := `SELECT s.id, ` + optStr("project_id") + `, ` + optStr("parent_id") + `, ` + optStr("slug") + `,
			` + optStr("directory") + `, ` + optStr("title") + `, ` + optStr("version") + `,
			` + optStr("agent") + `, ` + optStr("model") + `,
			` + optNum("cost") + `, ` + optNum("tokens_input") + `, ` + optNum("tokens_output") + `,
			` + optNum("tokens_reasoning") + `, ` + optNum("tokens_cache_read") + `, ` + optNum("tokens_cache_write") + `,
			` + optNum("time_created") + `, ` + optNum("time_updated") + `,
			MAX(` + optNum("time_updated") + `, coalesce(m.max_u, 0), coalesce(p.max_u, 0)) AS eff_updated,
			coalesce(m.bytes, 0) + coalesce(p.bytes, 0) AS est_bytes
		FROM ` + sessTbl + ` s
		LEFT JOIN (SELECT session_id, MAX(time_updated) AS max_u, SUM(length(data)) AS bytes FROM ` + msgTbl + ` GROUP BY session_id) m ON m.session_id = s.id
		LEFT JOIN (SELECT session_id, MAX(time_updated) AS max_u, SUM(length(data)) AS bytes FROM ` + partTbl + ` GROUP BY session_id) p ON p.session_id = s.id
		WHERE `
	var qargs []any
	if o.OpenCodeSession != "" {
		query += `s.id = ?`
		qargs = append(qargs, o.OpenCodeSession)
	} else {
		query += `MAX(` + optNum("time_updated") + `, coalesce(m.max_u, 0), coalesce(p.max_u, 0)) >= ?`
		qargs = append(qargs, cutoffMS)
	}
	query += ` ORDER BY eff_updated DESC`
	rows, err := listTx.QueryContext(ctx, query, qargs...)
	if err != nil {
		_ = listTx.Rollback()
		if ctx.Err() != nil {
			a.stop = "time limit; the rest goes next time"
		} else {
			a.drop("unreadable_file")
		}
		return
	}
	var sessions []ocSession
	for rows.Next() {
		var s ocSession
		if err := rows.Scan(&s.ID, &s.ProjectID, &s.ParentID, &s.Slug, &s.Directory, &s.Title, &s.Version,
			&s.Agent, &s.Model, &s.Cost, &s.TokensInput, &s.TokensOutput, &s.TokensReasoning,
			&s.TokensCacheRead, &s.TokensCacheW, &s.TimeCreated, &s.TimeUpdated, &s.EffUpdated, &s.EstBytes); err != nil {
			_ = rows.Close()
			_ = listTx.Rollback()
			a.drop("unreadable_file")
			return
		}
		sessions = append(sessions, s)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		_ = listTx.Rollback()
		if ctx.Err() != nil {
			a.stop = "time limit; the rest goes next time"
		} else {
			a.drop("unreadable_file")
		}
		return
	}
	_ = rows.Close()
	_ = listTx.Rollback()

	exportInReadTx := func(s ocSession, includeInit bool, msgCur, partCur int64, msgAt, partAt map[string]bool) (ocExportedDelta, error) {
		rtx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return ocExportedDelta{}, err
		}
		defer func() { _ = rtx.Rollback() }()
		return exportOpenCodeDelta(ctx, rtx, schema, s, includeInit, msgCur, partCur, msgAt, partAt)
	}

	now := archiveNow()
	quietBefore := now.Add(-openCodeHookQuietDelay).UnixMilli()
	for _, s := range sessions {
		est := max(s.EstBytes, 1)
		st := a.st.OpenCode[s.ID]
		if st != nil && st.Updated >= s.EffUpdated && st.BaseFP != "" && st.Off > 0 {
			continue
		}
		if st != nil && st.Held != "" && now.Sub(time.UnixMilli(st.HeldAt)) < archiveRetryHeld {
			a.res.Files++
			a.res.PendingFiles++
			a.res.PendingBytes += est
			continue
		}
		if a.hook && o.OpenCodeSession == "" && s.EffUpdated > quietBefore {
			continue
		}
		a.res.Files++
		if a.stop != "" {
			a.res.PendingFiles++
			a.res.PendingBytes += est
			continue
		}
		if a.dry {
			a.res.PendingFiles++
			a.res.PendingBytes += est
			continue
		}
		if time.Now().After(a.deadline) || a.bound().Err() != nil {
			a.stop = "time limit; the rest goes next time"
			a.res.PendingFiles++
			a.res.PendingBytes += est
			continue
		}
		initLine, err := openCodeSessionInitLine(s)
		if err != nil {
			a.drop("unreadable_file")
			continue
		}
		baseFP := openCodeBaseFP(initLine)
		var metaLine []byte
		var metaFP string
		if s.hasRichMeta() {
			metaLine, err = openCodeSessionMetaLine(s)
			if err != nil {
				a.drop("unreadable_file")
				continue
			}
			metaFP = openCodeMetaFP(metaLine)
		}
		if st == nil {
			st = &archiveOpenCodeState{}
		}
		// Structural subagent tagging: OpenCode child sessions carry parent_id.
		kind := "opencode"
		if strings.TrimSpace(s.ParentID) != "" {
			kind = "opencode_subagent"
		}
		sessKey := sanitizeTranscriptSession("opencode-" + s.ID)

		// Append-only mode when we already established this BaseFP and Off;
		// otherwise start a fresh append-only stream (bumping gen if migrating
		// from a pre-delta snapshot state).
		isAppend := st.BaseFP == baseFP && st.Off > 0
		gen := st.Gen
		startOff := st.Off
		if !isAppend {
			if st.Updated > 0 {
				gen++
			}
			startOff = 0
		}

		delta, err := exportInReadTx(s, !isAppend, st.MsgCursor, st.PartCursor, st.MsgAtCur, st.PartAtCur)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) || ctx.Err() != nil {
				a.stop = "time limit; the rest goes next time"
				a.res.PendingFiles++
				a.res.PendingBytes += est
			} else {
				a.drop("unreadable_file")
			}
			continue
		}
		// On incremental appends, also emit an updated opencode_session_meta
		// record whenever session-level metadata (title, model, cost, tokens,
		// etc.) changed since the last upload (c12539).
		if isAppend && metaFP != st.MetaFP && len(metaLine) > 0 {
			delta.raw = append(append([]byte(nil), metaLine...), delta.raw...)
		}
		if len(delta.raw) == 0 {
			st.Updated = s.EffUpdated
			a.st.OpenCode[s.ID] = st
			_ = a.save()
			continue
		}

		ok, newOff, actualGen, needFull := a.uploadOpenCodeChunk(sessKey, "opencode/session.jsonl", kind, baseFP, gen, startOff, delta.raw, st)
		if needFull && isAppend {
			// Server disagreed with our append offset (e.g. state lost or
			// purged): rebuild full stream cleanly into a new generation.
			fullDelta, ferr := exportInReadTx(s, true, -1, -1, nil, nil)
			if ferr != nil {
				a.drop("unreadable_file")
				continue
			}
			a.res.Rewritten++
			ok, newOff, actualGen, _ = a.uploadOpenCodeChunk(sessKey, "opencode/session.jsonl", kind, baseFP, max(gen, actualGen)+1, 0, fullDelta.raw, st)
			if ok {
				delta = fullDelta
			}
		}
		if ok {
			st.Updated = s.EffUpdated
			st.BaseFP = baseFP
			st.MetaFP = metaFP
			st.Off = newOff
			st.Gen = actualGen
			st.MsgCursor = delta.msgCursor
			st.PartCursor = delta.partCursor
			st.MsgAtCur = delta.msgAtCur
			st.PartAtCur = delta.partAtCur
			st.SentAt = archiveNow().UnixMilli()
			st.Held, st.HeldAt = "", 0
			a.st.OpenCode[s.ID] = st
			_ = a.save()
		} else {
			a.st.OpenCode[s.ID] = st
			a.res.PendingFiles++
			a.res.PendingBytes += int64(len(delta.raw))
		}
	}
}

// uploadOpenCodeChunk redacts, chunks, gzips, and appends raw bytes starting at
// startOff under the stable fingerprint baseFP#gen. On an offset/gen mismatch
// when startOff > 0, it signals needFull=true so the caller can cleanly rebuild
// a fresh generation from byte 0.
func (a *archiver) uploadOpenCodeChunk(session, fileKey, kind, baseFP string, gen int, startOff int64, raw []byte, st *archiveOpenCodeState) (ok bool, endOff int64, actualGen int, needFull bool) {
	pos := int64(0)
	size := int64(len(raw))
	maxLines, shrunk, restarted := 0, false, false
	for attempts := 0; pos < size; attempts++ {
		if attempts >= archiveMaxPieces {
			a.stop = "a file with more pieces than one pass sends; the rest goes next time"
			return false, startOff + pos, gen, false
		}
		if err := a.bound().Err(); err != nil && !errors.Is(err, context.DeadlineExceeded) && !time.Now().After(a.deadline) {
			a.stop = "stopped before the end; the rest goes next time"
			return false, startOff + pos, gen, false
		}
		if time.Now().After(a.deadline) || a.bound().Err() != nil {
			a.stop = "time limit; the rest goes next time"
			return false, startOff + pos, gen, false
		}
		var piece archivePiece
		cur := pos
		for cur < size && len(piece.data) < archivePieceSize {
			if maxLines > 0 && len(piece.lines) >= maxLines {
				break
			}
			nl := bytes.IndexByte(raw[cur:], '\n')
			if nl < 0 {
				break
			}
			line := raw[cur : cur+int64(nl)+1]
			n := int64(len(line))
			over := n > int64(archiveMaxLine)
			var out []byte
			var rok bool
			var rc redactCount
			if !over {
				out, rok, rc = archiveRedact(line, a.known)
				over = len(out) > archiveMaxLine
			}
			if over {
				if len(piece.lines) > 0 {
					break
				}
				piece.add(lineTooLargeStub(n), startOff+cur+n, "line_too_large", n, redactCount{})
				cur += n
				continue
			}
			reason := ""
			if !rok {
				reason = "redaction_failed"
			}
			if a.pieceCap > 0 && len(piece.lines) > 0 && len(piece.data)+len(out) > a.pieceCap {
				break
			}
			piece.add(out, startOff+cur+n, reason, n, rc)
			cur += n
		}
		if len(piece.lines) == 0 {
			break
		}
		fp := fmt.Sprintf("%s#%d", baseFP, gen)
		fromOff := startOff + pos
		ans, to, act := a.postTranscriptPiece(session, fileKey, kind, fp, fromOff, &piece, shrunk, func(msg string) {
			st.Held, st.HeldAt = msg, archiveNow().UnixMilli()
		})
		switch act {
		case pieceUploadRetry413:
			continue
		case pieceUploadRetryShrink:
			shrunk, maxLines = true, (len(piece.lines)+1)/2
			continue
		case pieceUploadStop:
			return false, fromOff, gen, false
		}
		if ans.Status == "stored" {
			gen = max(gen, ans.Gen)
			pos = to - startOff
			shrunk, maxLines = false, 0
			continue
		}
		// Only advance on "duplicate" (server verified exact SHA-256 match of
		// this piece in the same gen) and only to a verified newline boundary.
		// Never blindly jump pos = ans.Have - startOff on "behind" — a mutable
		// SQLite re-export or 413 shrink could land mid-line or skip rows, so
		// "behind" must trigger a clean gen+1 snapshot from byte 0.
		if ans.Status == "duplicate" && ans.Gen == gen && to > fromOff && to <= startOff+size && raw[to-startOff-1] == '\n' && (ans.Have == 0 || ans.Have >= to) {
			if ans.Have == startOff+size && raw[size-1] == '\n' && to == startOff+size {
				pos = size
			} else {
				pos = to - startOff
			}
			shrunk, maxLines = false, 0
			continue
		}
		if startOff > 0 {
			// Append-mode mismatch (including "behind"): ask caller to rebuild
			// a clean gen+1 snapshot from byte 0.
			return false, fromOff, max(gen, ans.Gen), true
		}
		switch {
		case !restarted && (ans.Status == "behind" || ans.Have > size || ans.Gen > gen || ans.Status == "gap" || ans.Have == 0):
			gen = max(gen, ans.Gen) + 1
			pos = 0
			restarted = true
			shrunk, maxLines = false, 0
			a.res.Rewritten++
		default:
			a.drop("out_of_sync")
			return false, startOff + pos, gen, false
		}
	}
	return true, startOff + pos, gen, false
}
