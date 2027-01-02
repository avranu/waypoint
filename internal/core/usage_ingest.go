package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/core/quota"
)

// UsageMessageRow counts assistant messages in one hour of one session.
// Counts may be negative: a message written again with more tokens (a
// stream's later line) is sent as the difference.
type UsageMessageRow struct {
	Hour    int64  `json:"h"` // ms
	Session string `json:"s"`
	Repo    string `json:"repo,omitempty"`
	Model   string `json:"model"`
	Kind    string `json:"kind,omitempty"` // main, or a subagent type
	Harness string `json:"harness,omitempty"`
	N       int64  `json:"n"`
	Input   int64  `json:"in"`
	Output  int64  `json:"out"`
	CW5     int64  `json:"cw5"`
	CW1     int64  `json:"cw1"`
	CR      int64  `json:"cr"`
}

// UsageLedgerRow holds the per-call measures of one hour of one session
// (WP-35): context per call, cold cache starts, how subagents began.
type UsageLedgerRow struct {
	Hour     int64  `json:"h"`
	Session  string `json:"s"`
	Repo     string `json:"repo,omitempty"`
	Model    string `json:"model"`
	Kind     string `json:"kind,omitempty"`
	Calls    int64  `json:"n"`
	Ctx      int64  `json:"ctx"`
	Over200  int64  `json:"o200"`
	Over300  int64  `json:"o300"`
	CR300    int64  `json:"cr300"`
	Cold     int64  `json:"cold"`
	ColdW5   int64  `json:"cold_w5,omitempty"`
	ColdW1   int64  `json:"cold_w1,omitempty"`
	Forks    int64  `json:"forks,omitempty"`
	ForkCtx  int64  `json:"fork_ctx,omitempty"`
	Fresh    int64  `json:"fresh,omitempty"`
	FreshCtx int64  `json:"fresh_ctx,omitempty"`
}

// UsageToolRow counts calls of one tool (or skill, command, bash head…).
type UsageToolRow struct {
	Hour     int64  `json:"h"`
	Session  string `json:"s"`
	Repo     string `json:"repo,omitempty"`
	Model    string `json:"model,omitempty"`
	Kind     string `json:"kind"` // builtin, mcp, skill, command, subagent, bash
	Tool     string `json:"tool,omitempty"`
	Detail   string `json:"detail,omitempty"`
	Calls    int64  `json:"calls"`
	Errors   int64  `json:"errors,omitempty"`
	Refusals int64  `json:"refusals,omitempty"`
	Prompts  int64  `json:"prompts,omitempty"`
	Bytes    int64  `json:"bytes,omitempty"`
}

// UsageSessionRow is what a transcript says about its session.
type UsageSessionRow struct {
	Session     string `json:"s"`
	Cwd         string `json:"cwd,omitempty"`
	Repo        string `json:"repo,omitempty"`
	Branch      string `json:"branch,omitempty"`
	Version     string `json:"version,omitempty"`
	Title       string `json:"title,omitempty"`
	Harness     string `json:"harness,omitempty"`
	First       int64  `json:"first,omitempty"` // ms
	Last        int64  `json:"last,omitempty"`
	Compactions int64  `json:"compactions,omitempty"`
}

// UsageRefusal is one tool call that was not run.
type UsageRefusal struct {
	At      int64  `json:"t"`
	Session string `json:"s"`
	Repo    string `json:"repo,omitempty"`
	Model   string `json:"model,omitempty"`
	Tool    string `json:"tool"`
	Detail  string `json:"detail,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Source  string `json:"source,omitempty"`
	Excerpt string `json:"excerpt,omitempty"`
}

// UsageChunk is what one range of one transcript file added. Its id names
// the range, so sending it twice counts it once.
type UsageChunk struct {
	ID       string            `json:"id"`
	Ledger   []UsageLedgerRow  `json:"ledger,omitempty"`
	Messages []UsageMessageRow `json:"messages,omitempty"`
	Tools    []UsageToolRow    `json:"tools,omitempty"`
	Sessions []UsageSessionRow `json:"sessions,omitempty"`
	Refusals []UsageRefusal    `json:"refusals,omitempty"`
	Risky    []UsageRisky      `json:"risky,omitempty"`
	CLI      []UsageCLIRow     `json:"cli,omitempty"`
	Traces   []UsageTrace      `json:"traces,omitempty"` // WP-250: sent again as a segment grows
}

// UsageInventoryItem is something configured on a machine, by name.
type UsageInventoryItem struct {
	Kind   string `json:"kind"` // mcp, skill, command, agent, plugin, hook
	Name   string `json:"name"`
	Scope  string `json:"scope,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// UsageIngest is one upload from one machine.
type UsageIngest struct {
	Machine string       `json:"machine"`
	Version string       `json:"version,omitempty"` // wp's
	Chunks  []UsageChunk `json:"chunks,omitempty"`
	// Inventory, when present, replaces what the machine reported before.
	Inventory *[]UsageInventoryItem `json:"inventory,omitempty"`
	// Parser health: lines understood, lines skipped, and skipped types.
	Parsed  int64            `json:"parsed,omitempty"`
	Skipped int64            `json:"skipped,omitempty"`
	Unknown map[string]int64 `json:"unknown,omitempty"`
}

// UsageIngestResult says what was new.
type UsageIngestResult struct {
	Accepted  int `json:"accepted"`  // chunks applied
	Duplicate int `json:"duplicate"` // chunks seen before
	// Traces stored or changed; TracesDropped: of a task that isn't there or
	// that the uploader can't read, or out of bounds (WP-250).
	Traces        int `json:"traces,omitempty"`
	TracesDropped int `json:"traces_dropped,omitempty"`
}

const (
	usageMaxChunks  = 2000
	usageMaxRows    = 60000
	usageChunkKeep  = 90 * 24 * time.Hour
	usageMinHour    = 1_700_000_000_000
	usageFutureSkew = 36 * time.Hour
)

// usageUser is the person the data belongs to; the system actor and
// anonymous callers have none.
func usageUser(actor *Actor) (int64, error) {
	if actor == nil || actor.User == nil {
		return 0, ErrUnauthorized
	}
	if actor.User.ID <= 0 {
		return 0, invalid("usage belongs to a person's account")
	}
	return actor.User.ID, nil
}

func clip(s string, n int) string {
	s = strings.ToValidUTF8(strings.TrimSpace(s), "")
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

func hourStart(ms int64) int64 { return ms - ms%3_600_000 }

// IngestUsage applies an upload. Agents may upload (the hooks run inside
// their sessions); read-only tokens may not.
func (s *Service) IngestUsage(ctx context.Context, actor *Actor, in UsageIngest) (*UsageIngestResult, error) {
	uid, err := usageUser(actor)
	if err != nil {
		return nil, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	in.Machine = clip(in.Machine, 100)
	if in.Machine == "" {
		return nil, invalid("machine is required")
	}
	if len(in.Chunks) > usageMaxChunks {
		return nil, invalid("at most %d chunks in one upload", usageMaxChunks)
	}
	rows := 0
	for _, c := range in.Chunks {
		rows += len(c.Messages) + len(c.Tools) + len(c.Sessions) + len(c.Refusals) + len(c.Ledger) + len(c.Risky) + len(c.CLI) + len(c.Traces)
		if c.ID == "" || len(c.ID) > 100 {
			return nil, invalid("each chunk needs an id")
		}
	}
	if inv := in.Inventory; inv != nil {
		rows += len(*inv)
	}
	if rows > usageMaxRows {
		return nil, invalid("at most %d rows in one upload", usageMaxRows)
	}
	now := s.nowMS()
	maxHour := now + usageFutureSkew.Milliseconds()
	res := &UsageIngestResult{}
	var landed []int64
	// One transaction per upload: the client advances its offsets only after
	// a successful POST and its chunk ids hash the byte range, so a partial
	// commit would let a retry over a grown range count rows twice. That
	// holds the writer for the whole upload, which usageMaxChunks and
	// usageMaxRows cap; cmd/wp sends far less (it flushes once a POST reaches
	// usageBatchRows or usageBatchChunks, so only a single large transcript
	// chunk overshoots). Work whose size the upload does not set, the
	// expired-marker prune, runs after the commit in its own short writes.
	var observed []UsageMessageRow
	err = s.write(ctx, actor, func(t *tx) error {
		res, landed, observed = &UsageIngestResult{}, nil, nil
		var notable []UsageRisky
		droppedOTLP := map[string]bool{}
		for _, c := range in.Chunks {
			r, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO usage_chunks(user_id, id, created_at) VALUES (?,?,?)`, uid, c.ID, now)
			if err != nil {
				return err
			}
			if n, _ := r.RowsAffected(); n == 0 {
				if err := t.backfillDuplicateChunkHarness(ctx, uid, in.Machine, c, maxHour); err != nil {
					return err
				}
				res.Duplicate++
				continue
			}
			res.Accepted++
			observed = append(observed, c.Messages...)
			if err := t.applyUsageChunk(ctx, uid, in.Machine, c, maxHour, droppedOTLP); err != nil {
				return err
			}
			if err := t.applyRisky(ctx, uid, in.Machine, c.Risky, maxHour, now, &notable); err != nil {
				return err
			}
			if err := t.applyCLI(ctx, uid, in.Machine, c.CLI, maxHour); err != nil {
				return err
			}
			if err := t.applyTraces(ctx, uid, in.Machine, c.Traces, maxHour, now, res, &landed); err != nil {
				return err
			}
		}
		t.emitRisky(uid, in.Machine, notable)
		if in.Inventory != nil {
			if err := t.replaceInventory(ctx, uid, in.Machine, *in.Inventory, now); err != nil {
				return err
			}
		}
		parsed := in
		if len(in.Chunks) > 0 && res.Accepted == 0 {
			parsed.Parsed, parsed.Skipped, parsed.Unknown = 0, 0, nil
		}
		return t.touchMachine(ctx, uid, parsed, now)
	})
	if err != nil {
		return nil, err
	}
	if actor.IsAdmin() {
		s.observeUsageModels(ctx, observed, maxHour)
	}
	if len(landed) > 0 {
		s.taskTracesLanded(ctx, landed)
	}
	s.pruneUsageChunks(ctx, uid, now-usageChunkKeep.Milliseconds())
	return res, nil
}

// observeUsageModels records the models of the rows an upload was accepted
// with, once each at its earliest hour.
func (s *Service) observeUsageModels(ctx context.Context, rows []UsageMessageRow, maxHour int64) {
	earliest := map[string]int64{}
	for _, m := range rows {
		if m.Model == "" || rowSkip(m.Hour, maxHour, m.Session, m.Model, "model") != "" {
			continue
		}
		if at, ok := earliest[m.Model]; !ok || m.Hour < at {
			earliest[m.Model] = m.Hour
		}
	}
	for _, model := range slices.Sorted(maps.Keys(earliest)) {
		s.observeModel(ctx, model, "usage", msTime(earliest[model]))
	}
}

// usagePruneBatch is how many expired dedup markers (usage_chunks,
// otlp_seen) one prune write deletes.
const usagePruneBatch = 500

// pruneUsageChunks deletes a user's chunk markers created before cut. It runs
// after the upload's transaction so a backlog (the first upload after a long
// absence) never rides on it; see pruneUserMarkers.
func (s *Service) pruneUsageChunks(ctx context.Context, uid, cut int64) {
	s.pruneUserMarkers(ctx, "usage chunks",
		`SELECT 1 FROM usage_chunks WHERE user_id = ? AND created_at < ? LIMIT 1`,
		`DELETE FROM usage_chunks WHERE rowid IN (SELECT rowid FROM usage_chunks WHERE user_id = ? AND created_at < ? LIMIT ?)`,
		uid, cut)
}

// pruneUserMarkers deletes one user's expired dedup markers in writes of
// usagePruneBatch rows until a short one, each its own transaction, so how
// many have piled up never sets how long one write holds the writer. probe
// (a read, no writer) skips the writes when nothing has expired; del takes
// uid, cut and the batch size. Best-effort: the markers only dedupe retries
// of recent uploads, and the next upload resumes an interrupted prune.
func (s *Service) pruneUserMarkers(ctx context.Context, what, probe, del string, uid, cut int64) {
	var one int
	err := s.db.R.QueryRowContext(ctx, probe, uid, cut).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil {
		s.log.WarnContext(ctx, "prune expired markers", "markers", what, "err", err)
		return
	}
	for ctx.Err() == nil {
		r, err := s.db.W.ExecContext(ctx, del, uid, cut, usagePruneBatch)
		if err != nil {
			s.log.WarnContext(ctx, "prune expired markers", "markers", what, "err", err)
			return
		}
		if n, _ := r.RowsAffected(); n < usagePruneBatch {
			return
		}
	}
}

// rowSkip says why an uploaded hour row cannot be kept ("" keeps it): an hour
// out of range, no session, or no model or kind. The skip is counted (WP-1470,
// WP-ADR145 point 5), not silent.
func rowSkip(hour, maxHour int64, session, what, whatName string) string {
	switch {
	case hour < usageMinHour || hour > maxHour:
		return "ingest_hour"
	case session == "":
		return "ingest_no_session"
	case what == "":
		return "ingest_no_" + whatName
	}
	return ""
}

// ingestSkips counts the rows one upload skipped, by reason and table.
type ingestSkips map[[2]string]int64

func (k ingestSkips) add(reason, table string) { k[[2]string{reason, table}]++ }

func (t *tx) backfillDuplicateChunkHarness(ctx context.Context, uid int64, machine string, c UsageChunk, maxHour int64) error {
	sessHarness := map[string]string{}
	for _, r := range c.Sessions {
		sess := clip(r.Session, 80)
		harness := clip(strings.ToLower(r.Harness), 40)
		if sess == "" || harness == "" {
			continue
		}
		sessHarness[sess] = harness
		if _, err := t.ExecContext(ctx, `INSERT INTO usage_sessions(user_id, machine, session, cwd, repo, branch, version, title, harness, first_at, last_at, compactions)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,0)
			ON CONFLICT(user_id, machine, session) DO UPDATE SET
				cwd = CASE WHEN usage_sessions.cwd = '' THEN excluded.cwd ELSE usage_sessions.cwd END,
				repo = CASE WHEN usage_sessions.repo = '' THEN excluded.repo ELSE usage_sessions.repo END,
				branch = CASE WHEN excluded.branch != '' THEN excluded.branch ELSE usage_sessions.branch END,
				version = CASE WHEN excluded.version != '' THEN excluded.version ELSE usage_sessions.version END,
				title = CASE WHEN excluded.title != '' THEN excluded.title ELSE usage_sessions.title END,
				harness = CASE WHEN excluded.harness != '' THEN excluded.harness ELSE usage_sessions.harness END,
				first_at = CASE WHEN usage_sessions.first_at IS NULL OR (excluded.first_at IS NOT NULL AND excluded.first_at < usage_sessions.first_at) THEN excluded.first_at ELSE usage_sessions.first_at END,
				last_at = CASE WHEN usage_sessions.last_at IS NULL OR (excluded.last_at IS NOT NULL AND excluded.last_at > usage_sessions.last_at) THEN excluded.last_at ELSE usage_sessions.last_at END`,
			uid, machine, sess, clip(r.Cwd, 400), clip(r.Repo, 200), clip(r.Branch, 200), clip(r.Version, 40), clip(r.Title, 300), harness,
			nullPositive(r.First), nullPositive(r.Last)); err != nil {
			return err
		}
	}
	for _, m := range c.Messages {
		if rowSkip(m.Hour, maxHour, m.Session, m.Model, "model") != "" {
			continue
		}
		sess := clip(m.Session, 80)
		harness := clip(strings.ToLower(m.Harness), 40)
		if harness == "" {
			harness = sessHarness[sess]
		}
		if harness == "" {
			continue
		}
		kind := clip(m.Kind, 80)
		if kind == "" {
			kind = "main"
		}
		if _, err := t.ExecContext(ctx, `UPDATE usage_hours SET harness = ?
			WHERE user_id = ? AND hour = ? AND machine = ? AND session = ? AND model = ? AND kind = ? AND via = 'transcript' AND harness = ''`,
			harness, uid, hourStart(m.Hour), machine, sess, clip(m.Model, 100), kind); err != nil {
			return err
		}
	}
	return nil
}

func (t *tx) applyUsageChunk(ctx context.Context, uid int64, machine string, c UsageChunk, maxHour int64, droppedOTLP map[string]bool) error {
	skips := ingestSkips{}
	if err := t.dropOTLPFor(ctx, uid, c, droppedOTLP); err != nil {
		return err
	}
	sessHarness := map[string]string{}
	for _, r := range c.Sessions {
		if s := clip(r.Session, 80); s != "" {
			if h := clip(strings.ToLower(r.Harness), 40); h != "" {
				sessHarness[s] = h
			}
		}
	}
	for _, m := range c.Messages {
		if why := rowSkip(m.Hour, maxHour, m.Session, m.Model, "model"); why != "" {
			skips.add(why, "usage_hours")
			continue
		}
		kind := clip(m.Kind, 80)
		if kind == "" {
			kind = "main"
		}
		sess := clip(m.Session, 80)
		harness := clip(strings.ToLower(m.Harness), 40)
		if harness == "" {
			harness = sessHarness[sess]
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO usage_hours(user_id, hour, machine, session, repo, model, kind, harness, messages, input, output, cache_write_5m, cache_write_1h, cache_read)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(user_id, hour, machine, session, repo, model, kind, via) DO UPDATE SET
				harness = CASE WHEN excluded.harness != '' THEN excluded.harness ELSE usage_hours.harness END,
				messages = messages + excluded.messages, input = input + excluded.input, output = output + excluded.output,
				cache_write_5m = cache_write_5m + excluded.cache_write_5m, cache_write_1h = cache_write_1h + excluded.cache_write_1h,
				cache_read = cache_read + excluded.cache_read`,
			uid, hourStart(m.Hour), machine, sess, clip(m.Repo, 200), clip(m.Model, 100), kind, harness,
			m.N, m.Input, m.Output, m.CW5, m.CW1, m.CR); err != nil {
			return err
		}
	}
	for _, r := range c.Ledger {
		if why := rowSkip(r.Hour, maxHour, r.Session, r.Model, "model"); why != "" {
			skips.add(why, "ledger_hours")
			continue
		}
		kind := clip(r.Kind, 80)
		if kind == "" {
			kind = "main"
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO ledger_hours(user_id, hour, machine, session, repo, model, kind, calls, ctx, over_200k, over_300k, cr_300k,
				cold, cold_w5, cold_w1, forks, fork_ctx, fresh, fresh_ctx)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(user_id, hour, machine, session, repo, model, kind) DO UPDATE SET
				calls = calls + excluded.calls, ctx = ctx + excluded.ctx, over_200k = over_200k + excluded.over_200k,
				over_300k = over_300k + excluded.over_300k, cr_300k = cr_300k + excluded.cr_300k, cold = cold + excluded.cold,
				cold_w5 = cold_w5 + excluded.cold_w5, cold_w1 = cold_w1 + excluded.cold_w1, forks = forks + excluded.forks,
				fork_ctx = fork_ctx + excluded.fork_ctx, fresh = fresh + excluded.fresh, fresh_ctx = fresh_ctx + excluded.fresh_ctx`,
			uid, hourStart(r.Hour), machine, clip(r.Session, 80), clip(r.Repo, 200), clip(r.Model, 100), kind,
			r.Calls, r.Ctx, r.Over200, r.Over300, r.CR300, r.Cold, r.ColdW5, r.ColdW1, r.Forks, r.ForkCtx, r.Fresh, r.FreshCtx); err != nil {
			return err
		}
	}
	for _, r := range c.Tools {
		if why := rowSkip(r.Hour, maxHour, r.Session, r.Kind, "kind"); why != "" {
			skips.add(why, "tool_hours")
			continue
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO tool_hours(user_id, hour, machine, session, repo, model, kind, tool, detail, calls, errors, refusals, prompts, result_bytes)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(user_id, hour, machine, session, repo, model, kind, tool, detail, via) DO UPDATE SET
				calls = calls + excluded.calls, errors = errors + excluded.errors, refusals = refusals + excluded.refusals,
				prompts = prompts + excluded.prompts, result_bytes = result_bytes + excluded.result_bytes`,
			uid, hourStart(r.Hour), machine, clip(r.Session, 80), clip(r.Repo, 200), clip(r.Model, 100), clip(r.Kind, 20),
			clip(r.Tool, 120), clip(r.Detail, 200), r.Calls, r.Errors, r.Refusals, r.Prompts, r.Bytes); err != nil {
			return err
		}
	}
	for _, r := range c.Refusals {
		if why := rowSkip(r.At, maxHour, r.Session, r.Tool, "tool"); why != "" {
			skips.add(why, "permission_events")
			continue
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO permission_events(user_id, at, machine, session, repo, model, tool, detail, reason, source, excerpt)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
			uid, r.At, machine, clip(r.Session, 80), clip(r.Repo, 200), clip(r.Model, 100), clip(r.Tool, 120), clip(r.Detail, 200),
			clip(r.Reason, 200), clip(r.Source, 40), clip(r.Excerpt, 300)); err != nil {
			return err
		}
	}
	for _, r := range c.Sessions {
		if r.Session == "" {
			skips.add("ingest_no_session", "usage_sessions")
			continue
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO usage_sessions(user_id, machine, session, cwd, repo, branch, version, title, harness, first_at, last_at, compactions)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(user_id, machine, session) DO UPDATE SET
				cwd = CASE WHEN usage_sessions.cwd = '' THEN excluded.cwd ELSE usage_sessions.cwd END,
				repo = CASE WHEN usage_sessions.repo = '' THEN excluded.repo ELSE usage_sessions.repo END,
				branch = CASE WHEN excluded.branch != '' THEN excluded.branch ELSE usage_sessions.branch END,
				version = CASE WHEN excluded.version != '' THEN excluded.version ELSE usage_sessions.version END,
				title = CASE WHEN excluded.title != '' THEN excluded.title ELSE usage_sessions.title END,
				harness = CASE WHEN excluded.harness != '' THEN excluded.harness ELSE usage_sessions.harness END,
				first_at = CASE WHEN usage_sessions.first_at IS NULL OR (excluded.first_at IS NOT NULL AND excluded.first_at < usage_sessions.first_at) THEN excluded.first_at ELSE usage_sessions.first_at END,
				last_at = CASE WHEN usage_sessions.last_at IS NULL OR (excluded.last_at IS NOT NULL AND excluded.last_at > usage_sessions.last_at) THEN excluded.last_at ELSE usage_sessions.last_at END,
				compactions = usage_sessions.compactions + excluded.compactions`,
			uid, machine, clip(r.Session, 80), clip(r.Cwd, 400), clip(r.Repo, 200), clip(r.Branch, 200), clip(r.Version, 40), clip(r.Title, 300), clip(strings.ToLower(r.Harness), 40),
			nullPositive(r.First), nullPositive(r.Last), r.Compactions); err != nil {
			return err
		}
	}
	now := t.s.nowMS()
	for k, n := range skips {
		if err := addDropRow(ctx, t, uid, cmp(machine, "unknown"), k[0], k[1], n, now); err != nil {
			return err
		}
	}
	return nil
}

func nullPositive(n int64) any {
	if n <= 0 {
		return nil
	}
	return n
}

func (t *tx) replaceInventory(ctx context.Context, uid int64, machine string, items []UsageInventoryItem, now int64) error {
	if _, err := t.ExecContext(ctx, `DELETE FROM usage_inventory WHERE user_id = ? AND machine = ?`, uid, machine); err != nil {
		return err
	}
	for _, it := range items {
		kind := clip(it.Kind, 20)
		name := clip(it.Name, 200)
		if name == "" || !validInventoryKind(kind) {
			continue
		}
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO usage_inventory(user_id, machine, kind, name, scope, detail, seen_at) VALUES (?,?,?,?,?,?,?)`,
			uid, machine, kind, name, clip(it.Scope, 200), clip(it.Detail, 300), now); err != nil {
			return err
		}
	}
	return nil
}

func validInventoryKind(k string) bool {
	switch k {
	case "mcp", "skill", "command", "agent", "plugin", "hook":
		return true
	}
	return false
}

func (t *tx) touchMachine(ctx context.Context, uid int64, in UsageIngest, now int64) error {
	unknown, _ := json.Marshal(in.Unknown)
	if len(in.Unknown) == 0 {
		unknown = []byte("{}")
	}
	var old string
	err := t.QueryRowContext(ctx, `SELECT unknown FROM usage_machines WHERE user_id = ? AND machine = ?`, uid, in.Machine).Scan(&old)
	switch {
	case err == sql.ErrNoRows:
	case err != nil:
		return err
	default:
		merged := map[string]int64{}
		_ = json.Unmarshal([]byte(old), &merged)
		for k, v := range in.Unknown {
			merged[clip(k, 60)] += v
		}
		if len(merged) > 100 {
			var all int64
			for _, v := range merged {
				all += v
			}
			merged = map[string]int64{"(many kinds)": all}
		}
		unknown, _ = json.Marshal(merged)
	}
	_, err = t.ExecContext(ctx, `INSERT INTO usage_machines(user_id, machine, last_sync_at, wp_version, parsed, skipped, unknown)
		VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(user_id, machine) DO UPDATE SET last_sync_at = excluded.last_sync_at,
			wp_version = CASE WHEN excluded.wp_version != '' THEN excluded.wp_version ELSE usage_machines.wp_version END,
			parsed = usage_machines.parsed + excluded.parsed, skipped = usage_machines.skipped + excluded.skipped, unknown = excluded.unknown`,
		uid, in.Machine, now, clip(in.Version, 40), in.Parsed, in.Skipped, string(unknown))
	return err
}

// QuotaWindow is one rate-limit window as the status line saw it.
type QuotaWindow struct {
	Percent  float64 `json:"percent"`
	ResetsAt int64   `json:"resets_at"` // ms
}

// UsageQuotaInput is one status line or CLI quota report.
type UsageQuotaInput struct {
	Machine    string       `json:"machine"`
	Pool       string       `json:"pool,omitempty"`    // claude (default), antigravity:gemini, antigravity:3p, cursor
	Account    string       `json:"account,omitempty"` // provider OAuth account key (e.g. Claude accountUuid)
	Session    string       `json:"session,omitempty"`
	Model      string       `json:"model,omitempty"`
	ContextPct float64      `json:"context_pct,omitempty"`
	FiveHour   *QuotaWindow `json:"five_hour,omitempty"`
	SevenDay   *QuotaWindow `json:"seven_day,omitempty"`
	Monthly    *QuotaWindow `json:"monthly,omitempty"`
	At         int64        `json:"at,omitempty"` // ms; the server's clock when absent
}

const quotaKeepEvery = 15 * time.Minute

// RecordQuota stores the subscription's quota windows. A sample that says
// what the session's last one did is dropped unless it is a quarter hour
// newer, so months of history stay small. Each session's is kept: what it was
// heard to say tells its old readings from new ones.
func (s *Service) RecordQuota(ctx context.Context, actor *Actor, in UsageQuotaInput) error {
	uid, err := usageUser(actor)
	if err != nil {
		return err
	}
	if err := actor.CanWrite(); err != nil {
		return err
	}
	in.Machine = clip(in.Machine, 100)
	if in.Machine == "" {
		return invalid("machine is required")
	}
	pool := normalizeQuotaPool(in.Pool)
	if !knownQuotaPool(pool) {
		return invalid("unknown quota pool %q", clip(in.Pool, 40))
	}
	account := clip(strings.TrimSpace(in.Account), 80)
	now := s.nowMS()
	at := now
	if in.At > 0 {
		switch {
		case in.At <= now+60_000 && in.At > now-quota.Fresh.Milliseconds():
			at = in.At
		case in.At <= now-quota.Fresh.Milliseconds():
			// Drop explicitly stale readings rather than silently re-stamping
			// them as fresh at server now (WP-2683).
			return nil
		}
	}
	inserted := false
	var insertedSpans []insertedQuotaSpan
	type exhaustedHit struct {
		span     string
		pct      float64
		resetsAt int64
		session  string
	}
	var hit *exhaustedHit
	err = s.write(ctx, actor, func(t *tx) error {
		hit = nil
		inserted = false
		insertedSpans = nil
		changed := false
		for _, item := range []struct {
			name string
			w    *QuotaWindow
		}{
			{QuotaSpanFiveHour, in.FiveHour},
			{QuotaSpanSevenDay, in.SevenDay},
			{QuotaSpanMonthly, in.Monthly},
		} {
			name, w := item.name, item.w
			if w == nil || w.Percent < 0 || w.Percent > 1000 || w.ResetsAt <= 0 {
				continue
			}
			session := clip(in.Session, 80)
			var lastReset int64
			var lastPct float64
			err := t.QueryRowContext(ctx, `SELECT resets_at, percent FROM quota_samples WHERE user_id = ? AND pool = ? AND span = ? AND at > ? AND at <= ? AND session = ? AND account = ?
				ORDER BY at DESC, id DESC LIMIT 1`, uid, pool, name, at-quotaKeepEvery.Milliseconds(), at, session, account).Scan(&lastReset, &lastPct)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			// An unchanged window is not sampled again, but it is still
			// exhausted: it counts toward the post's mid-turn hit once
			// another window of the post changed (audit 4123.6).
			if pool == QuotaPoolClaude && w.Percent >= quota.ExhaustedPct && w.ResetsAt > now && session != "" {
				if hit == nil {
					hit = &exhaustedHit{span: name, pct: w.Percent, resetsAt: w.ResetsAt, session: session}
				} else {
					if hit.span != name {
						hit.span = "both"
					}
					if w.Percent > hit.pct {
						hit.pct = w.Percent
					}
					if w.ResetsAt > hit.resetsAt {
						hit.resetsAt = w.ResetsAt
					}
				}
			}
			if err == nil && lastReset == w.ResetsAt && lastPct == w.Percent {
				continue
			}
			changed = true
			if _, err := t.ExecContext(ctx, `INSERT INTO quota_samples(user_id, at, pool, span, percent, resets_at, machine, session, model, account) VALUES (?,?,?,?,?,?,?,?,?,?)`,
				uid, at, pool, name, w.Percent, w.ResetsAt, in.Machine, session, clip(in.Model, 100), account); err != nil {
				return err
			}
			inserted = true
			if w.ResetsAt > now {
				insertedSpans = append(insertedSpans, insertedQuotaSpan{span: name, resetsAt: w.ResetsAt})
			}
			if name == "seven_day" && pool == QuotaPoolClaude {
				if err := s.checkQuotaJump(ctx, t, uid, account, at, w.ResetsAt); err != nil {
					return err
				}
			}
		}
		// A post that changed nothing records nothing new: no hit to note.
		if !changed {
			hit = nil
		}
		_, err := t.ExecContext(ctx, `INSERT INTO usage_machines(user_id, machine, last_status_at) VALUES (?,?,?)
			ON CONFLICT(user_id, machine) DO UPDATE SET last_status_at = excluded.last_status_at`, uid, in.Machine, now)
		return err
	})
	if err != nil {
		return err
	}
	if hit != nil {
		h := *hit
		machine := in.Machine
		bg := context.WithoutCancel(ctx)
		s.goBG(func() {
			s.noteSessionMidTurnQuotaExhaustion(bg, uid, h.span, h.pct, h.resetsAt, at, machine, h.session)
		})
	}
	if inserted {
		resetWake := s.reconcileQuotaResets(ctx, uid, pool, account, insertedSpans, at, now)
		if s.reconcileAuditSpentPool(ctx, uid, pool, msTime(now)) {
			resetWake = true
		}
		s.wakeQuotaPausedSteps(ctx, uid, pool)
		if pool == QuotaPoolClaude || resetWake {
			s.wakeQuotaHeldBabysits(ctx, uid)
			if resetWake {
				s.wakeLimitWaitingBabysits(ctx, uid)
			}
			s.kickRunners()
		}
	}
	return nil
}

// wakeQuotaPausedSteps re-evaluates quota-paused autopilot steps for uid when a
// fresh quota reading arrives for pool, so an early reset or lower reading wakes
// paused steps promptly without polling every 15 minutes (WP-1380).
func (s *Service) wakeQuotaPausedSteps(ctx context.Context, uid int64, pool string) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT st.id, st.project_id, coalesce(st.session_id, 0), coalesce(st.review_id, 0), coalesce(w.state, ''), st.asked, st.owned, st.due_at, st.created_at
		FROM autopilot_steps st
		LEFT JOIN work_log w ON w.id = st.review_id
		WHERE st.user_id = ? AND st.state = ? AND st.reason IN (?, ?, ?)`,
		uid, StepWaiting, PauseWeek, PauseWeekMax, PauseFiveHour)
	if err != nil {
		s.log.WarnContext(ctx, "quota wake: read waiting steps", "user", uid, "err", err)
		return
	}
	type waitingStep struct {
		id, projectID, sessionID, reviewID, dueAt, createdAt int64
		reviewState                                          string
		asked                                                bool
		owned                                                sql.NullInt64
	}
	var list []waitingStep
	for rows.Next() {
		var w waitingStep
		if err := rows.Scan(&w.id, &w.projectID, &w.sessionID, &w.reviewID, &w.reviewState, &w.asked, &w.owned, &w.dueAt, &w.createdAt); err != nil {
			s.log.WarnContext(ctx, "quota wake: scan waiting step", "user", uid, "err", err)
			continue
		}
		list = append(list, w)
	}
	if err := rows.Err(); err != nil {
		s.log.WarnContext(ctx, "quota wake: iterate waiting steps", "user", uid, "err", err)
	}
	_ = rows.Close()
	if len(list) == 0 {
		return
	}
	now := s.now()
	nowMS := now.UnixMilli()
	m, err := s.autopilotMeterForPool(ctx, uid, pool)
	if err != nil {
		s.log.WarnContext(ctx, "quota wake: read pool meter", "user", uid, "pool", pool, "err", err)
		return
	}
	for _, w := range list {
		var sx *AgentSession
		var stepPool string
		if w.sessionID != 0 {
			loaded, serr := scanSession(s.db.R.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, w.sessionID), nowMS)
			if serr != nil {
				if !errors.Is(serr, sql.ErrNoRows) {
					s.log.WarnContext(ctx, "quota wake: read session", "step", w.id, "session", w.sessionID, "err", serr)
				}
				continue
			}
			sx = loaded
			stepPool = sessionQuotaPool(sx)
		} else {
			_, lim, lerr := s.autopilotFor(ctx, s.db.R, uid, w.projectID)
			if lerr != nil {
				continue
			}
			stepPool = lim.autopilotModelSpec().QuotaPool
		}
		if stepPool != pool {
			continue
		}
		on, lim, err := s.autopilotFor(ctx, s.db.R, uid, w.projectID)
		if err != nil {
			continue
		}
		var why string
		var recheck time.Time
		if w.reviewID != 0 && w.reviewState == RoundPending {
			st := &stepRow{id: w.id, userID: uid, projectID: w.projectID, sessionID: w.sessionID, asked: w.asked, owned: w.owned, createdAt: w.createdAt}
			// Timed by what blocks the prompt, as the step itself is (WP-2850).
			why, recheck, _ = s.reviewAutopilotPause(ctx, st, sx, on, m, lim, now)
			hold := s.reviewQuotaHold(ctx, st, sx, on, m, why, recheck)
			why, recheck = hold.why, hold.until
		} else {
			why, recheck = autopilotPaused(m, lim, now)
		}
		target := nowMS
		if why != "" {
			if recheck.IsZero() {
				continue
			}
			target = recheck.UnixMilli()
			if target >= w.dueAt-time.Minute.Milliseconds() {
				continue
			}
		}
		s.writeLogged(ctx, "quota wake: reschedule paused step",
			`UPDATE autopilot_steps SET due_at = ?, updated_at = ? WHERE id = ? AND state = ? AND reason IN (?, ?, ?)`,
			target, nowMS, w.id, StepWaiting, PauseWeek, PauseWeekMax, PauseFiveHour)
	}
}
