package core

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/testevidence"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	// evidenceReads is how many job logs a repo has read per history pass:
	// a full run has four backend shards.
	evidenceReads = 24
	// evidenceSettle: a job's log may still be uploading just after it ends.
	evidenceSettle = 2 * time.Minute
	// evidenceWindow is how far back unread jobs are read; older ones stay
	// unread.
	evidenceWindow = 48 * time.Hour
	// A kind of job whose last evidenceMisses logs carried none (or
	// evidenceMissesKept, if it once did) is skipped, and probed again an
	// hour later, then after twice as long each time it still has none, at
	// most a week (evidenceProbeAfter).
	evidenceMisses     = 3
	evidenceMissesKept = 20
	evidenceProbeFirst = time.Hour
	evidenceReprobe    = 7 * 24 * time.Hour
	// evidenceKeep is how long test results and coverage files are kept;
	// per package coverage and the suppression ledger stay.
	evidenceKeep = 30 * 24 * time.Hour
	// evidenceTestBatch bounds how many test results one keepTestRuns write
	// transaction inserts so large CI shards yield the single SQLite writer
	// between chunks instead of stalling concurrent API writes (WP-2247).
	// 90 rows × 10 parameters stays under SQLite's conservative 999-param bound.
	evidenceTestBatch = 90
	// evidenceCoverPkgBatch bounds rows per multi-row INSERT into ci_coverage_pkgs.
	evidenceCoverPkgBatch = 100
)

// Evidence verdicts in ci_jobs.evidence.
const (
	evidenceKept       = 1
	evidenceNone       = 0
	evidenceUnreadable = -1
	evidenceSkipped    = -2
)

var digitsRE = lazyre.New(`\d+`)

// evidenceKind is a job name with its numbers as N, so the shards of a
// matrix are one kind.
func evidenceKind(name string) string {
	return digitsRE.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "N")
}

// evidenceJob is what is kept of a job alongside its evidence.
type evidenceJob struct {
	task      int64
	sha, ref  string
	event     string
	tier      string
	at        int64
	pushed    int64
	onDefault bool
}

type evidenceKindState struct {
	kept, misses int
	readAt       int64
}

// readCIEvidence reads the evidence of a repo's finished jobs that haven't
// been read, oldest first, at most evidenceReads logs.
func (s *Service) readCIEvidence(ctx context.Context, f *Forge, repo string) error {
	cl, ok := s.Forges.(ForgeActionLogs)
	if !ok || f.token == "" {
		return nil
	}
	now := s.now()
	rows, err := s.db.R.QueryContext(ctx, `SELECT j.task_id, j.run_number, j.workflow, j.name, j.event, j.ref, j.sha, j.tier, j.ended_at, coalesce(r.created_at, 0)
		FROM ci_jobs j LEFT JOIN ci_runs r ON r.forge_id = j.forge_id AND r.repo = j.repo AND r.number = j.run_number
		WHERE j.forge_id = ? AND j.repo = ? AND j.evidence IS NULL AND j.status IN ('success', 'failure') AND j.ended_at >= ? AND j.ended_at < ?
		ORDER BY j.ended_at, j.task_id LIMIT 500`,
		f.ID, repo, now.Add(-evidenceWindow).UnixMilli(), now.Add(-evidenceSettle).UnixMilli())
	if err != nil {
		return err
	}
	type unread struct {
		evidenceJob
		run            int64
		workflow, name string
	}
	var list []unread
	for rows.Next() {
		var u unread
		if rows.Scan(&u.task, &u.run, &u.workflow, &u.name, &u.event, &u.ref, &u.sha, &u.tier, &u.at, &u.pushed) == nil {
			list = append(list, u)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(list) == 0 {
		return err
	}
	kinds, err := s.evidenceKinds(ctx, f.ID, repo)
	if err != nil {
		return err
	}
	def := ""
	defKnown := false
	jobs := newRunJobs(cl, f, repo)
	reads := 0
	for _, u := range list {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		kk := u.workflow + "\x00" + evidenceKind(u.name)
		st := kinds[kk]
		limit := evidenceMisses
		if st.kept > 0 {
			limit = evidenceMissesKept
		}
		skipping := st.misses >= limit
		if skipping && now.UnixMilli()-st.readAt < evidenceProbeAfter(st.misses, limit).Milliseconds() {
			if err := s.setJobEvidence(ctx, f.ID, repo, u.task, evidenceSkipped); err != nil {
				return err
			}
			continue
		}
		if reads >= evidenceReads {
			break
		}
		reads++
		verdict := evidenceUnreadable
		j, ok, err := jobs.job(ctx, u.run, u.task, u.name)
		if err != nil {
			return err
		}
		if ok {
			if u.event == "push" && !defKnown {
				defKnown = true
				def = s.defaultBranchOf(ctx, f, repo)
			}
			u.onDefault = u.event == "push" && onDefaultBranch(u.ref, def)
			verdict, err = s.keepJobEvidence(ctx, cl, f, repo, j.ID, u.evidenceJob)
			if err != nil {
				return err
			}
			reopen := false
			switch verdict {
			case evidenceKept:
				reopen = skipping
				st.kept++
				st.misses = 0
			case evidenceNone:
				st.misses++
			}
			st.readAt = now.UnixMilli()
			kinds[kk] = st
			if _, err := s.db.W.ExecContext(ctx, `INSERT INTO ci_evidence_kinds(forge_id, repo, workflow, kind, kept, misses, read_at) VALUES (?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(forge_id, repo, workflow, kind) DO UPDATE SET kept = excluded.kept, misses = excluded.misses, read_at = excluded.read_at`,
				f.ID, repo, u.workflow, evidenceKind(u.name), st.kept, st.misses, st.readAt); err != nil {
				return err
			}
			if reopen {
				if err := s.reopenSkippedEvidence(ctx, f.ID, repo, u.workflow, evidenceKind(u.name), now); err != nil {
					return err
				}
			}
		}
		if err := s.setJobEvidence(ctx, f.ID, repo, u.task, verdict); err != nil {
			return err
		}
	}
	return nil
}

// evidenceProbeAfter is how long a skipped kind waits after its last read
// before the next: evidenceProbeFirst once it reaches limit misses, twice as
// long for each probe since that found none, at most evidenceReprobe. A kind
// that starts carrying evidence (a deploy, a branch that merges the change)
// is found again within hours, not a week.
func evidenceProbeAfter(misses, limit int) time.Duration {
	d := evidenceProbeFirst
	for i := limit; i < misses && d < evidenceReprobe; i++ {
		d *= 2
	}
	return min(d, evidenceReprobe)
}

// reopenSkippedEvidence marks the jobs of a kind that were skipped while it
// seemed to carry no evidence as unread again, once one of its logs had
// some: the skip was a guess, and those logs may have it too. Only jobs in
// the reading window; older ones would not be read anyway.
func (s *Service) reopenSkippedEvidence(ctx context.Context, forgeID int64, repo, workflow, kind string, now time.Time) error {
	rows, err := s.db.R.QueryContext(ctx, `SELECT task_id, name FROM ci_jobs WHERE forge_id = ? AND repo = ? AND workflow = ? AND evidence = ? AND ended_at >= ?`,
		forgeID, repo, workflow, evidenceSkipped, now.Add(-evidenceWindow).UnixMilli())
	if err != nil {
		return err
	}
	var tasks []int64
	for rows.Next() {
		var task int64
		var name string
		if err := rows.Scan(&task, &name); err != nil {
			rows.Close()
			return err
		}
		if evidenceKind(name) == kind {
			tasks = append(tasks, task)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, task := range tasks {
		if _, err := s.db.W.ExecContext(ctx, `UPDATE ci_jobs SET evidence = NULL WHERE forge_id = ? AND repo = ? AND task_id = ? AND evidence = ?`,
			forgeID, repo, task, evidenceSkipped); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) evidenceKinds(ctx context.Context, forgeID int64, repo string) (map[string]evidenceKindState, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT workflow, kind, kept, misses, read_at FROM ci_evidence_kinds WHERE forge_id = ? AND repo = ?`, forgeID, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]evidenceKindState{}
	for rows.Next() {
		var w, k string
		var st evidenceKindState
		if err := rows.Scan(&w, &k, &st.kept, &st.misses, &st.readAt); err != nil {
			return nil, err
		}
		out[w+"\x00"+k] = st
	}
	return out, rows.Err()
}

func (s *Service) setJobEvidence(ctx context.Context, forgeID int64, repo string, task int64, verdict int) error {
	_, err := s.db.W.ExecContext(ctx, `UPDATE ci_jobs SET evidence = ? WHERE forge_id = ? AND repo = ? AND task_id = ?`, verdict, forgeID, repo, task)
	return err
}

// defaultBranchOf is repo's default branch as the forge says, or "" (main
// or master) when it can't say.
func (s *Service) defaultBranchOf(ctx context.Context, f *Forge, repo string) string {
	if dc, ok := s.Forges.(branchDefaulter); ok {
		if d, err := dc.DefaultBranch(ctx, f, repo); err == nil {
			return d
		}
	}
	return ""
}

// keepJobEvidence reads one job's log and keeps the evidence in it; the
// verdict says what it found. err is the forge or the database failing.
func (s *Service) keepJobEvidence(ctx context.Context, cl ForgeActionLogs, f *Forge, repo string, jobID int64, j evidenceJob) (int, error) {
	log, err := cl.ActionJobLog(ctx, f, repo, jobID)
	if errors.Is(err, ErrNotFound) {
		return evidenceUnreadable, nil
	}
	if err != nil {
		return 0, err
	}
	lines := cleanLog(log)
	p, err := testevidence.Decode(lines)
	var known []string
	if err == nil {
		for _, t := range p.Tests {
			if !slices.Contains(known, t.Package) {
				known = append(known, t.Package)
			}
		}
	}
	if err := s.keepJobPackages(ctx, f.ID, repo, j, goPackages(lines, known)); err != nil {
		s.log.WarnContext(ctx, "CI evidence: keep package times", "repo", repo, "job", jobID, "err", err)
	}
	if errors.Is(err, testevidence.ErrNone) {
		return evidenceNone, nil
	}
	if err != nil {
		s.log.Debug("CI evidence: unreadable", "repo", repo, "job", jobID, "err", err)
		return evidenceUnreadable, nil
	}
	if err := s.keepEvidence(ctx, f.ID, repo, j, p); err != nil {
		return 0, err
	}
	return evidenceKept, nil
}

// keepFailedEvidence reads the evidence of a commit's failed jobs before
// they are re-run (which replaces their logs): a flaky test's failure is
// the half of its score the re-run would otherwise erase. It reads the runs
// the re-run picks (rerunnableRuns, from the same newest runs when a commit
// has more than are read), so a run whose logs go is a run read here. Best
// effort.
func (s *Service) keepFailedEvidence(ctx context.Context, f *Forge, repo, sha string) {
	cl, ok := s.Forges.(ForgeActionLogs)
	if !ok || f.token == "" {
		return
	}
	runs, err := cl.ActionRunsAt(ctx, f, repo, sha)
	if errors.Is(err, ErrNotFound) {
		return // GitHub and GitLab: no runs to read this way
	}
	if err != nil {
		s.log.WarnContext(ctx, "CI evidence before a re-run: list runs", "repo", repo, "sha", short(sha), "err", err)
		if !errors.Is(err, errTooManyRuns) {
			return
		}
	}
	def := ""
	defKnown := false
	redo, pending := rerunnableRuns(runs)
	for _, run := range slices.Concat(redo, pending) {
		jobs, err := cl.ActionJobs(ctx, f, repo, run.ID)
		if err != nil {
			s.log.WarnContext(ctx, "CI evidence before a re-run: list jobs", "repo", repo, "run", run.Index, "err", err)
			continue
		}
		if run.Status != "failure" && run.Status != "cancelled" && !runTerminalFailed(jobs) {
			continue
		}
		for _, j := range jobs {
			if j.Status != "failure" || j.TaskID == 0 {
				continue
			}
			at := run.Stopped
			if at.IsZero() {
				at = s.now()
			}
			ej := evidenceJob{task: j.TaskID, sha: run.CommitSHA, ref: run.PrettyRef, event: run.Event, tier: run.tier(), at: at.UnixMilli()}
			if !run.Created.IsZero() {
				ej.pushed = run.Created.UnixMilli()
			}
			if ej.sha == "" {
				ej.sha = sha
			}
			if ej.event == "push" {
				if !defKnown {
					defKnown = true
					def = s.defaultBranchOf(ctx, f, repo)
				}
				ej.onDefault = onDefaultBranch(ej.ref, def)
			}
			verdict, err := s.keepJobEvidence(ctx, cl, f, repo, j.ID, ej)
			if err != nil {
				s.log.Debug("CI evidence before a re-run", "repo", repo, "job", j.ID, "err", err)
				continue
			}
			if verdict == evidenceKept {
				if err := s.setJobEvidence(ctx, f.ID, repo, j.TaskID, evidenceKept); err != nil {
					s.log.Debug("CI evidence before a re-run: mark", "err", err)
				}
			}
		}
	}
}

// keepEvidence stores one job's evidence: its tests' results, its coverage
// merged into the commit's, and (a scan of the default branch) the
// suppression ledger. Each part is idempotent and keeps its SQLite write
// transactions short with CPU-heavy work off-lock so concurrent writers
// are never starved (WP-2247).
func (s *Service) keepEvidence(ctx context.Context, forgeID int64, repo string, j evidenceJob, p *testevidence.Payload) error {
	if err := s.keepTestRuns(ctx, forgeID, repo, j, p.Tests); err != nil {
		return err
	}
	if p.Cover != nil {
		if err := s.mergeCoverage(ctx, forgeID, repo, j, p); err != nil {
			return err
		}
	}
	if p.ScannedSuppressions && j.onDefault {
		if err := s.keepSuppressions(ctx, forgeID, repo, j, p.Suppressions); err != nil {
			return err
		}
	}
	return nil
}

type testKey struct{ pkg, name string }

// filterValidTests drops malformed entries and keeps the last result for any
// duplicate (package, name) in the same job, matching ON CONFLICT(test_id, task_id)
// DO UPDATE semantics without redundant writes.
func filterValidTests(tests []testevidence.Test) []testevidence.Test {
	if len(tests) == 0 {
		return nil
	}
	valid := make([]testevidence.Test, 0, len(tests))
	seen := make(map[testKey]int, len(tests))
	for _, t := range tests {
		if t.Name == "" || (t.Outcome != testevidence.Pass && t.Outcome != testevidence.Fail && t.Outcome != testevidence.Skip) {
			continue
		}
		k := testKey{pkg: t.Package, name: t.Name}
		if idx, ok := seen[k]; ok {
			valid[idx] = t
			continue
		}
		seen[k] = len(valid)
		valid = append(valid, t)
	}
	return valid
}

func (s *Service) keepTestRuns(ctx context.Context, forgeID int64, repo string, j evidenceJob, tests []testevidence.Test) error {
	valid := filterValidTests(tests)
	if len(valid) == 0 {
		return nil
	}
	for start := 0; start < len(valid); start += evidenceTestBatch {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch := valid[start:min(start+evidenceTestBatch, len(valid))]
		if err := s.keepTestRunsBatch(ctx, forgeID, repo, j, batch); err != nil {
			return err
		}
	}
	return nil
}

// keepTestRunsBatch resolves ci_tests IDs and upserts one bounded chunk of
// ci_test_runs inside a single short write transaction. Resolving IDs inside
// the chunk transaction prevents stale-ID/rowid-reuse races with pruneCIEvidence.
func (s *Service) keepTestRunsBatch(ctx context.Context, forgeID int64, repo string, j evidenceJob, batch []testevidence.Test) error {
	tx, err := s.db.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	findStmt, err := tx.PrepareContext(ctx, `SELECT id FROM ci_tests WHERE forge_id = ? AND repo = ? AND package = ? AND name = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = findStmt.Close() }()

	var insStmt *sql.Stmt
	defer func() {
		if insStmt != nil {
			_ = insStmt.Close()
		}
	}()

	ids := make([]int64, len(batch))
	for i, t := range batch {
		var id int64
		err := findStmt.QueryRowContext(ctx, forgeID, repo, t.Package, t.Name).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			if insStmt == nil {
				insStmt, err = tx.PrepareContext(ctx, `INSERT INTO ci_tests(forge_id, repo, package, name) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`)
				if err != nil {
					return err
				}
			}
			res, err := insStmt.ExecContext(ctx, forgeID, repo, t.Package, t.Name)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 1 {
				id, err = res.LastInsertId()
			} else {
				err = findStmt.QueryRowContext(ctx, forgeID, repo, t.Package, t.Name).Scan(&id)
			}
			if err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		ids[i] = id
	}

	type testRunRow struct {
		id   int64
		test testevidence.Test
	}
	ordered := make([]testRunRow, len(batch))
	for i, t := range batch {
		ordered[i] = testRunRow{id: ids[i], test: t}
	}
	slices.SortFunc(ordered, func(a, b testRunRow) int {
		if a.id < b.id {
			return -1
		}
		if a.id > b.id {
			return 1
		}
		return 0
	})
	sortedIDs := make([]int64, len(ordered))
	sortedBatch := make([]testevidence.Test, len(ordered))
	for i, r := range ordered {
		sortedIDs[i] = r.id
		sortedBatch[i] = r.test
	}

	if err := insertTestRunsBatch(ctx, tx, sortedIDs, j, sortedBatch); err != nil {
		return err
	}
	return tx.Commit()
}

func insertTestRunsBatch(ctx context.Context, tx *sql.Tx, ids []int64, j evidenceJob, batch []testevidence.Test) error {
	var b strings.Builder
	b.Grow(160 + len(batch)*24)
	b.WriteString(`INSERT INTO ci_test_runs(test_id, task_id, sha, ref, event, tier, on_default, outcome, ms, at) VALUES `)
	args := make([]any, 0, len(batch)*10)
	for i, t := range batch {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`(?,?,?,?,?,?,?,?,?,?)`)
		args = append(args, ids[i], j.task, j.sha, j.ref, j.event, j.tier, j.onDefault, t.Outcome, max(t.Ms, 0), j.at)
	}
	b.WriteString(` ON CONFLICT(test_id, task_id) DO UPDATE SET outcome = excluded.outcome, ms = excluded.ms WHERE ci_test_runs.outcome != excluded.outcome OR ci_test_runs.ms != excluded.ms`)
	_, err := tx.ExecContext(ctx, b.String(), args...)
	return err
}

type coverageSnapshot struct {
	existed bool
	blob    []byte
	shards  string
}

type coveragePkgRow struct {
	pkg     string
	stmts   int
	covered int
}

type mergedCoverage struct {
	blob     []byte
	shards   string
	complete bool
	stmts    int
	covered  int
	pkgs     []coveragePkgRow
}

func readCoverageSnapshot(ctx context.Context, q rowQuerier, forgeID int64, repo, sha string) (coverageSnapshot, error) {
	var blob []byte
	var shards string
	err := q.QueryRowContext(ctx, `SELECT files, shards FROM ci_coverage WHERE forge_id = ? AND repo = ? AND sha = ?`, forgeID, repo, sha).Scan(&blob, &shards)
	if errors.Is(err, sql.ErrNoRows) {
		return coverageSnapshot{}, nil
	}
	if err != nil {
		return coverageSnapshot{}, err
	}
	return coverageSnapshot{existed: true, blob: blob, shards: shards}, nil
}

// computeMergedCoverage performs all CPU-heavy coverage work (gunzip, bitmap
// OR merge, sorting, gzip recompression, and per-package totals) off-lock.
func computeMergedCoverage(snap coverageSnapshot, p *testevidence.Payload) (mergedCoverage, error) {
	byPath := map[string]testevidence.File{}
	if len(snap.blob) > 0 {
		old, err := unzipFiles(snap.blob)
		if err != nil {
			return mergedCoverage{}, err
		}
		for _, f := range old {
			byPath[f.Path] = f
		}
	}
	for _, f := range p.Cover {
		if o, ok := byPath[f.Path]; ok && slices.Equal(o.Stmts, f.Stmts) && len(o.Hit) == len(f.Hit) {
			hit := slices.Clone(o.Hit)
			for i := range hit {
				hit[i] |= f.Hit[i]
			}
			f.Hit = hit
		}
		byPath[f.Path] = f
	}
	files := make([]testevidence.File, 0, len(byPath))
	for _, f := range byPath {
		files = append(files, f)
	}
	slices.SortFunc(files, func(a, b testevidence.File) int { return strings.Compare(a.Path, b.Path) })
	blob, err := zipFiles(files)
	if err != nil {
		return mergedCoverage{}, err
	}
	shard := p.Shard
	if shard == "" {
		shard = "?"
	}
	set := strings.FieldsFunc(snap.shards, func(r rune) bool { return r == ',' })
	if !slices.Contains(set, shard) {
		set = append(set, shard)
	}
	slices.Sort(set)
	pkgsMap := map[string][2]int{}
	var stmts, covered int
	for _, f := range files {
		t, c := f.Statements()
		stmts += t
		covered += c
		d := path.Dir(f.Path)
		n := pkgsMap[d]
		pkgsMap[d] = [2]int{n[0] + t, n[1] + c}
	}
	pkgs := make([]coveragePkgRow, 0, len(pkgsMap))
	for d, n := range pkgsMap {
		pkgs = append(pkgs, coveragePkgRow{pkg: d, stmts: n[0], covered: n[1]})
	}
	slices.SortFunc(pkgs, func(a, b coveragePkgRow) int { return strings.Compare(a.pkg, b.pkg) })
	return mergedCoverage{
		blob:     blob,
		shards:   strings.Join(set, ","),
		complete: shardsComplete(set),
		stmts:    stmts,
		covered:  covered,
		pkgs:     pkgs,
	}, nil
}

// mergeCoverage adds a shard's coverage to its commit's: a block ran if any
// shard ran it. The shards test the same tree, so a file's blocks are the
// same in each; a file whose blocks differ takes the newer.
//
// Decompression, merging, and recompression happen outside the SQLite write
// transaction using optimistic concurrency control: if another shard commits
// while we compute off-lock, we re-merge against the fresh snapshot and retry.
func (s *Service) mergeCoverage(ctx context.Context, forgeID int64, repo string, j evidenceJob, p *testevidence.Payload) error {
	snap, err := readCoverageSnapshot(ctx, s.db.R, forgeID, repo, j.sha)
	if err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if snap.existed && len(snap.blob) == 0 {
			return nil
		}
		merged, err := computeMergedCoverage(snap, p)
		if err != nil {
			return err
		}
		next, committed, err := s.commitMergedCoverage(ctx, forgeID, repo, j, snap, merged)
		if err != nil {
			return err
		}
		if committed {
			return nil
		}
		snap = next
	}
}

func (s *Service) commitMergedCoverage(ctx context.Context, forgeID int64, repo string, j evidenceJob, expected coverageSnapshot, merged mergedCoverage) (coverageSnapshot, bool, error) {
	tx, err := s.db.W.BeginTx(ctx, nil)
	if err != nil {
		return coverageSnapshot{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	cur, err := readCoverageSnapshot(ctx, tx, forgeID, repo, j.sha)
	if err != nil {
		return coverageSnapshot{}, false, err
	}
	if cur.existed && len(cur.blob) == 0 {
		// Pruned while we computed off-lock; keep files NULL.
		return cur, true, nil
	}
	if cur.existed != expected.existed || cur.shards != expected.shards || !bytes.Equal(cur.blob, expected.blob) {
		return cur, false, nil
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO ci_coverage(forge_id, repo, sha, ref, event, on_default, shards, complete, files, stmts, covered, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(forge_id, repo, sha) DO UPDATE SET ref = CASE WHEN ci_coverage.on_default THEN ci_coverage.ref ELSE excluded.ref END,
			event = CASE WHEN ci_coverage.on_default THEN ci_coverage.event ELSE excluded.event END,
			on_default = max(ci_coverage.on_default, excluded.on_default), shards = excluded.shards, complete = excluded.complete,
			files = excluded.files, stmts = excluded.stmts, covered = excluded.covered, updated_at = max(ci_coverage.updated_at, excluded.updated_at)`,
		forgeID, repo, j.sha, j.ref, j.event, j.onDefault, merged.shards, merged.complete, merged.blob, merged.stmts, merged.covered, j.at); err != nil {
		return coverageSnapshot{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM ci_coverage_pkgs WHERE forge_id = ? AND repo = ? AND sha = ?`, forgeID, repo, j.sha); err != nil {
		return coverageSnapshot{}, false, err
	}
	if err := insertCoveragePkgsBatch(ctx, tx, forgeID, repo, j.sha, merged.pkgs); err != nil {
		return coverageSnapshot{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return coverageSnapshot{}, false, err
	}
	return coverageSnapshot{}, true, nil
}

func insertCoveragePkgsBatch(ctx context.Context, tx *sql.Tx, forgeID int64, repo, sha string, pkgs []coveragePkgRow) error {
	for start := 0; start < len(pkgs); start += evidenceCoverPkgBatch {
		chunk := pkgs[start:min(start+evidenceCoverPkgBatch, len(pkgs))]
		var b strings.Builder
		b.Grow(100 + len(chunk)*16)
		b.WriteString(`INSERT INTO ci_coverage_pkgs(forge_id, repo, sha, package, stmts, covered) VALUES `)
		args := make([]any, 0, len(chunk)*6)
		for i, p := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`(?,?,?,?,?,?)`)
			args = append(args, forgeID, repo, sha, p.pkg, p.stmts, p.covered)
		}
		if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

// shardsComplete says whether shards ("I/N") hold every shard of some N.
func shardsComplete(shards []string) bool {
	have := map[int]map[int]bool{}
	for _, sh := range shards {
		i, n, ok := testevidence.ShardOf(sh)
		if !ok {
			continue
		}
		if have[n] == nil {
			have[n] = map[int]bool{}
		}
		have[n][i] = true
		if len(have[n]) == n {
			return true
		}
	}
	return false
}

func zipFiles(files []testevidence.File) ([]byte, error) {
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	if err := json.NewEncoder(z).Encode(files); err != nil {
		return nil, err
	}
	if err := z.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func unzipFiles(blob []byte) ([]testevidence.File, error) {
	z, err := gzip.NewReader(bytes.NewReader(blob))
	if err != nil {
		return nil, err
	}
	defer func() { _ = z.Close() }()
	var files []testevidence.File
	if err := json.NewDecoder(io.LimitReader(z, 256<<20)).Decode(&files); err != nil {
		return nil, fmt.Errorf("kept coverage: %w", err)
	}
	return files, nil
}

type preparedSuppression struct {
	fp, kind, rules, path string
	line                  int
	code, reason          string
}

// keepSuppressions updates the ledger from a scan of the default branch:
// what the scan has is current (and new if unseen), what it lacks is gone.
// A scan is dated by its run's creation, the push, not by when its job
// ended: an older commit's job (or its re-run) that ends after a newer
// commit's has the older tree, and is only counted.
func (s *Service) keepSuppressions(ctx context.Context, forgeID int64, repo string, j evidenceJob, sups []testevidence.Suppression) error {
	if j.pushed > 0 {
		j.at = j.pushed
	}
	prepared := make([]preparedSuppression, len(sups))
	seen := make(map[string]int, len(sups))
	for i, sp := range sups {
		fp := suppressionFingerprint(sp)
		seen[fp]++
		if n := seen[fp]; n > 1 {
			fp += "-" + strconv.Itoa(n)
		}
		prepared[i] = preparedSuppression{
			fp:     fp,
			kind:   sp.Kind,
			rules:  strings.Join(sp.Rules, ","),
			path:   sp.Path,
			line:   sp.Line,
			code:   truncateBytes(sp.Code, 300),
			reason: truncateBytes(sp.Reason, 500),
		}
	}

	tx, err := s.db.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var newest sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT max(at) FROM ci_suppression_scans WHERE forge_id = ? AND repo = ?`, forgeID, repo).Scan(&newest); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO ci_suppression_scans(forge_id, repo, sha, at, count) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(forge_id, repo, sha) DO UPDATE SET at = excluded.at, count = excluded.count`, forgeID, repo, j.sha, j.at, len(sups)); err != nil {
		return err
	}
	if newest.Valid && j.at < newest.Int64 {
		return tx.Commit()
	}
	if len(prepared) > 0 {
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO ci_suppressions(forge_id, repo, fingerprint, kind, rules, path, line, code, reason, first_sha, first_at, last_sha, last_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(forge_id, repo, fingerprint) DO UPDATE SET line = excluded.line, reason = excluded.reason,
				last_sha = excluded.last_sha, last_at = excluded.last_at, gone_at = NULL`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for _, sp := range prepared {
			if _, err := stmt.ExecContext(ctx, forgeID, repo, sp.fp, sp.kind, sp.rules, sp.path, sp.line, sp.code, sp.reason,
				j.sha, j.at, j.sha, j.at); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE ci_suppressions SET gone_at = ? WHERE forge_id = ? AND repo = ? AND gone_at IS NULL AND last_at < ?`,
		j.at, forgeID, repo, j.at); err != nil {
		return err
	}
	return tx.Commit()
}

// suppressionFingerprint names a suppression by what it suppresses, not
// where the file has it: kind, rules, file and squeezed code line.
func suppressionFingerprint(sp testevidence.Suppression) string {
	h := sha256.Sum256([]byte(sp.Kind + "\x00" + strings.Join(sp.Rules, ",") + "\x00" + sp.Path + "\x00" + sp.Code))
	return hex.EncodeToString(h[:8])
}

// pruneCIEvidence forgets test results and coverage files older than
// evidenceKeep; per package coverage and the suppression ledger stay.
func (s *Service) pruneCIEvidence(ctx context.Context) {
	cut := s.nowMS() - evidenceKeep.Milliseconds()
	const batch = 500
	runBatched := func(q string, args ...any) {
		for ctx.Err() == nil {
			res, err := s.db.W.ExecContext(ctx, q, args...)
			if err != nil {
				s.log.WarnContext(ctx, "best-effort write failed", "err", err)
				return
			}
			n, _ := res.RowsAffected()
			if n < batch {
				return
			}
		}
	}
	for _, q := range []string{
		`DELETE FROM ci_test_runs WHERE rowid IN (SELECT rowid FROM ci_test_runs WHERE at < ? LIMIT 500)`,
		`DELETE FROM ci_job_packages WHERE rowid IN (SELECT rowid FROM ci_job_packages WHERE at < ? LIMIT 500)`,
		`UPDATE ci_coverage SET files = NULL WHERE rowid IN (SELECT rowid FROM ci_coverage WHERE files IS NOT NULL AND updated_at < ? LIMIT 500)`,
	} {
		runBatched(q, cut)
	}
	if ctx.Err() != nil {
		return
	}
	if _, err := s.db.W.ExecContext(ctx, `DELETE FROM server_settings WHERE key LIKE ? AND NOT EXISTS
		(SELECT 1 FROM babysits b WHERE b.ended_at IS NULL AND ? || b.id = server_settings.key)`, sharedTimeoutPrefix+"%", sharedTimeoutPrefix); err != nil {
		s.log.WarnContext(ctx, "best-effort write failed", "err", err)
	}
	runBatched(`DELETE FROM ci_tests WHERE id IN (SELECT id FROM ci_tests WHERE NOT EXISTS (SELECT 1 FROM ci_test_runs r WHERE r.test_id = ci_tests.id) LIMIT 500)`)
}
