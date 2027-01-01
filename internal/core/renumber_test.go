package core

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/numbering"
)

// renumberBase is what DirAt says the base's migrations directory holds, and
// how often it was asked, per fake forge.
var renumberBase sync.Map // *shipForge → *renumberDir

type renumberDir struct {
	mu      sync.Mutex
	files   []string            // on the base, and at any ref not in heads
	heads   map[string][]string // at a head
	failRef string              // listing at it fails
	asked   int
}

func (g *shipForge) DirAt(ctx context.Context, f *Forge, repo, path, ref string) ([]string, error) {
	if v, ok := renumberBase.Load(g); ok {
		d := v.(*renumberDir)
		d.mu.Lock()
		defer d.mu.Unlock()
		d.asked++
		if ref == d.failRef && ref != "" {
			return nil, errors.New("the listing failed")
		}
		if files, ok := d.heads[ref]; ok {
			return files, nil
		}
		return d.files, nil
	}
	return g.prForge.DirAt(ctx, f, repo, path, ref)
}

const (
	rnHead = "1111111aaaa"
	rnNew  = "2222222bbbb"
	rnMig  = "internal/db/migrations/0002_new_thing.sql"
	rnTest = "internal/db/migrate_test.go"
	rnDir  = "internal/db/migrations/"
	rnHd6  = "3333333cccc"
)

func rnDiff(mig string) string {
	return "diff --git a/" + mig + " b/" + mig + "\nnew file mode 100644\n--- /dev/null\n+++ b/" + mig + "\n@@ -0,0 +1 @@\n+CREATE TABLE thing (id INTEGER);\n" +
		"diff --git a/" + rnTest + " b/" + rnTest + "\n--- a/" + rnTest + "\n+++ b/" + rnTest + "\n@@ -1 +1,2 @@\n x\n+" + strings.TrimSuffix(strings.TrimPrefix(mig, rnDir), ".sql") + "\n" +
		"diff --git a/docs/other.md b/docs/other.md\n--- a/docs/other.md\n+++ b/docs/other.md\n@@ -1 +1,2 @@\n x\n+nothing here\n"
}

// addDiff is a diff that only adds the files.
func addDiff(paths ...string) string {
	var b strings.Builder
	for _, p := range paths {
		b.WriteString("diff --git a/" + p + " b/" + p + "\nnew file mode 100644\n--- /dev/null\n+++ b/" + p + "\n@@ -0,0 +1 @@\n+CREATE TABLE x (id INTEGER);\n")
	}
	return b.String()
}

// renumberEnv: pull request 5 adds migration 0002_new_thing.sql, which the
// base (0001, 0002) already has a number 2 of.
func renumberEnv(t *testing.T, headRepo string) *shipEnv {
	se := newShipEnv(t, "forgejo")
	se.noWaits()
	se.sg.union = unionFake{blobs: true, head: map[string]string{rnMig: "CREATE TABLE thing (id INTEGER);\n"}}
	se.sg.fileAt["tip-1:.gitattributes"] = "internal/db/migrations/*.sql waypoint-numbered\n"
	se.sg.fileAt[rnHead+":"+rnMig] = "CREATE TABLE thing (id INTEGER);\n"
	se.sg.fileAt[rnHead+":"+rnTest] = "x\n0002_new_thing\nbare 0002 stays\n"
	renumberBase.Store(se.sg, &renumberDir{files: []string{rnDir + "0001_a.sql", rnDir + "0002_b.sql", rnDir + "README.md"}})
	pr := testPR
	pr.HeadRepo, pr.BaseRef = headRepo, "main"
	se.pullHook("opened", pr)
	se.s.Wait()
	se.sg.mu.Lock()
	se.sg.diffs[rnHead] = rnDiff(rnMig)
	se.sg.mu.Unlock()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = ''`); err != nil {
		t.Fatal(err)
	}
	se.sg.tips = map[string]string{"fix-login": rnHead, "main": "tip-1"}
	renumberSeen.Delete(se.s.lineRunKey(rnRef(se)))
	return se
}

func rnRef(se *shipEnv) lineRef { return lineRef{forge: se.f.ID, repo: "me/app", base: "main"} }

func (se *shipEnv) rnDir() *renumberDir {
	d, _ := renumberBase.Load(se.sg)
	return d.(*renumberDir)
}

func (se *shipEnv) rnAsked() int {
	d := se.rnDir()
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.asked
}

func (se *shipEnv) renumber() {
	se.t.Helper()
	se.s.renumberPass(se.ctx, rnRef(se), "tip-1", nil)
	se.s.Wait()
}

// rnSecond opens pull request 6 on its own branch, adding files at its head.
func (se *shipEnv) rnSecond(files ...string) {
	se.t.Helper()
	pr := testPR
	pr.Number, pr.HeadRef, pr.HeadSHA, pr.HeadRepo, pr.Title, pr.BaseRef = 6, "other", rnHd6, "me/app", "Other", "main"
	// The hook's own event looks at the base: not before the files are set.
	se.sg.tipErr = errors.New("not yet")
	se.pullHook("opened", pr)
	se.s.Wait()
	se.sg.tipErr = nil
	se.sg.mu.Lock()
	se.sg.diffs[rnHd6] = addDiff(files...)
	se.sg.mu.Unlock()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = '' WHERE number = 6`); err != nil {
		se.t.Fatal(err)
	}
	se.sg.tips["other"] = rnHd6
	se.sg.fileAt[rnHd6+":"+files[0]] = "CREATE TABLE x (id INTEGER);\n"
	renumberSeen.Delete(se.s.lineRunKey(rnRef(se)))
}

func TestRenumberCommitsRename(t *testing.T) {
	se := renumberEnv(t, "me/app")
	se.renumber()
	want := "commit: Merge queue: renumber 0002_new_thing.sql to 0003_new_thing.sql (its number is not above the highest on main)"
	if got := se.sg.union.log; len(got) != 1 || got[0] != want {
		t.Fatalf("calls = %q", got)
	}
	h := se.sg.union.head
	if h[rnDir+"0003_new_thing.sql"] != "CREATE TABLE thing (id INTEGER);\n" {
		t.Errorf("new file = %q", h[rnDir+"0003_new_thing.sql"])
	}
	if _, ok := h[rnMig]; ok {
		t.Errorf("the old file is still on the branch")
	}
	if got := h[rnTest]; got != "x\n0003_new_thing\nbare 0002 stays\n" {
		t.Errorf("test file = %q", got)
	}
	if _, ok := h["docs/other.md"]; ok {
		t.Errorf("a file that doesn't mention it was committed")
	}
	// Blob ids are of the head the plan was made for, not the live branch.
	for _, ref := range se.sg.union.blobRefs {
		if ref != rnHead {
			t.Errorf("FileBlobSHA asked at %q, want the head %s", ref, rnHead)
		}
	}
	if len(se.sg.union.blobRefs) != 2 {
		t.Errorf("blob reads = %q", se.sg.union.blobRefs)
	}
	var kind, body, sha string
	if err := se.s.db.R.QueryRowContext(se.ctx, `SELECT kind, body, sha FROM pr_events WHERE kind = 'renumbered'`).Scan(&kind, &body, &sha); err != nil ||
		!strings.Contains(body, "0002_new_thing.sql to 0003_new_thing.sql") || sha != "c0ffee" {
		t.Errorf("history: %q %q %q %v", kind, body, sha, err)
	}

	// The same state is not looked at again.
	asked := se.rnAsked()
	se.renumber()
	if len(se.sg.union.log) != 1 || se.rnAsked() != asked {
		t.Errorf("looked again: calls %q, listings %d→%d", se.sg.union.log, asked, se.rnAsked())
	}

	// The branch with the rename on it (a new head) needs nothing more.
	pr := testPR
	pr.BaseRef, pr.HeadRepo = "main", "me/app"
	pr.HeadSHA = rnNew
	se.sg.mu.Lock()
	se.sg.diffs[rnNew] = rnDiff(rnDir + "0003_new_thing.sql")
	se.sg.mu.Unlock()
	se.sg.tips["fix-login"] = rnNew
	se.pullHook("synchronize", pr)
	se.s.Wait()
	se.sg.tips["fix-login"] = rnNew
	se.renumber()
	if len(se.sg.union.log) != 1 {
		t.Errorf("second pass committed: %q", se.sg.union.log)
	}
}

func TestRenumberSkipsForks(t *testing.T) {
	se := renumberEnv(t, "someone/app")
	se.renumber()
	if len(se.sg.union.log) != 0 {
		t.Fatalf("committed to a fork: %q", se.sg.union.log)
	}
	asked := se.rnAsked()
	se.renumber()
	if se.rnAsked() != asked {
		t.Errorf("a fork that can't be renamed is looked at again")
	}
}

func TestRenumberHeadMoved(t *testing.T) {
	se := renumberEnv(t, "me/app")
	se.sg.tips["fix-login"] = "9999999ffff"
	se.renumber()
	if len(se.sg.union.log) != 0 {
		t.Fatalf("committed on a moved head: %q", se.sg.union.log)
	}
	se.sg.tips["fix-login"] = rnHead
	se.renumber()
	if len(se.sg.union.log) != 0 {
		t.Fatalf("an unfinished pass was tried again at once: %q", se.sg.union.log)
	}
	later := se.s.now().Add(6 * time.Minute)
	se.s.SetClock(func() time.Time { return later })
	se.renumber()
	if len(se.sg.union.log) != 1 {
		t.Fatalf("calls after the head came back = %q", se.sg.union.log)
	}
}

func TestRenumberNeedsTheAttribute(t *testing.T) {
	se := renumberEnv(t, "me/app")
	se.sg.fileAt["tip-1:.gitattributes"] = "e2e/weights.txt merge=union\n"
	se.renumber()
	if len(se.sg.union.log) != 0 {
		t.Fatalf("committed without the attribute: %q", se.sg.union.log)
	}
}

func TestNumberedAttr(t *testing.T) {
	attrs := "# c\ne2e/weights.txt merge=union\n/internal/db/migrations/*.sql waypoint-numbered\n*.sql text waypoint-numbered\nsrc/*/x_*.sql waypoint-numbered=false\n-waypoint-numbered other\nvendor/*.sql -waypoint-numbered\n[attr]x waypoint-numbered\nsrc/*/y.sql waypoint-numbered\n"
	if got, want := attrPaths(attrs, numberedAttr), []string{"internal/db/migrations/*.sql", "*.sql", "src/*/y.sql"}; !reflect.DeepEqual(got, want) {
		t.Errorf("attrPaths = %q", got)
	}
	pats, dropped := numberedPatterns(attrs)
	if !reflect.DeepEqual(pats, []string{"internal/db/migrations/*.sql"}) || !reflect.DeepEqual(dropped, []string{"*.sql", "src/*/y.sql"}) {
		t.Errorf("numberedPatterns = %q, dropped %q", pats, dropped)
	}
	if got := unionPaths(attrs); !reflect.DeepEqual(got, []string{"e2e/weights.txt"}) {
		t.Errorf("unionPaths = %q", got)
	}
}

// A pull request that edits a migration the base has is not renamed.
func TestRenumberLeavesEditsOfBaseFiles(t *testing.T) {
	se := renumberEnv(t, "me/app")
	se.sg.mu.Lock()
	se.sg.diffs[rnHead] = "diff --git a/" + rnDir + "0001_a.sql b/" + rnDir + "0001_a.sql\n--- a/" + rnDir + "0001_a.sql\n+++ b/" + rnDir + "0001_a.sql\n@@ -1 +1 @@\n-a\n+b\n"
	se.sg.mu.Unlock()
	se.renumber()
	if len(se.sg.union.log) != 0 {
		t.Fatalf("renamed an edit of a file the base has: %q", se.sg.union.log)
	}
}

func TestRenumberKeepsToFreeNames(t *testing.T) {
	se := renumberEnv(t, "me/app")
	se.sg.fileAt[rnHead+":"+rnDir+"0003_new_thing.sql"] = "something else\n"
	se.renumber()
	if len(se.sg.union.log) != 0 {
		t.Fatalf("committed over a file at the destination: %q", se.sg.union.log)
	}
}

// A pull request whose files can't be listed (too large) still has its
// numbers counted, from the directory at its head.
func TestRenumberCountsTooLargePullRequest(t *testing.T) {
	se := renumberEnv(t, "me/app")
	se.sg.diffErr = map[string]error{rnHd6: errDiffTooLarge}
	se.sg.union.mergeBase = "mb-1"
	se.rnSecond(rnDir + "0003_big.sql")
	se.rnDir().heads = map[string][]string{rnHd6: {rnDir + "0001_a.sql", rnDir + "0002_b.sql", rnDir + "0003_big.sql"}}
	se.renumber()
	want := "commit: Merge queue: renumber 0002_new_thing.sql to 0004_new_thing.sql (its number is not above the highest on main)"
	if got := se.sg.union.log; len(got) != 1 || got[0] != want {
		t.Fatalf("calls = %q", got)
	}
	asked := se.rnAsked()
	se.renumber()
	if len(se.sg.union.log) != 1 || se.rnAsked() != asked {
		t.Errorf("the pass did not finish: calls %q, listings %d→%d", se.sg.union.log, asked, se.rnAsked())
	}
}

// A file the base deleted since a too-large pull request's merge base is
// still at its head, but it isn't the pull request's: it is neither counted
// nor renamed.
func TestRenumberTooLargeLeavesFilesTheBaseDeleted(t *testing.T) {
	se := renumberEnv(t, "me/app")
	se.sg.diffErr = map[string]error{rnHd6: errDiffTooLarge}
	se.sg.union.mergeBase = "mb-1"
	old := rnDir + "0005_old.sql"
	se.rnSecond(old)
	se.rnDir().heads = map[string][]string{
		rnHd6:  {rnDir + "0001_a.sql", rnDir + "0002_b.sql", old},
		"mb-1": {rnDir + "0001_a.sql", rnDir + "0002_b.sql", old},
	}
	se.renumber()
	want := "commit: Merge queue: renumber 0002_new_thing.sql to 0003_new_thing.sql (its number is not above the highest on main)"
	if got := se.sg.union.log; len(got) != 1 || got[0] != want {
		t.Fatalf("calls = %q", got)
	}
}

func TestRenumberMovesNothingWhenAHeadCannotBeListed(t *testing.T) {
	se := renumberEnv(t, "me/app")
	se.sg.diffErr = map[string]error{rnHd6: errDiffTooLarge}
	se.sg.union.mergeBase = "mb-1"
	se.rnSecond(rnDir + "0003_big.sql")
	se.rnDir().failRef = rnHd6
	se.renumber()
	if len(se.sg.union.log) != 0 {
		t.Fatalf("committed without seeing every number: %q", se.sg.union.log)
	}
}

// A pull request from outside keeps its numbers in the plan but gets no commit.
func TestRenumberLeavesOutsidePullRequests(t *testing.T) {
	se := renumberEnv(t, "me/app")
	se.rnSecond(rnDir + "0002_out.sql")
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET outside = 1 WHERE number = 6`); err != nil {
		t.Fatal(err)
	}
	se.renumber()
	if got := se.sg.union.log; len(got) != 1 || !strings.Contains(got[0], "0003_new_thing.sql") {
		t.Fatalf("calls = %q", got)
	}
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET outside = 1 WHERE number = 5`); err != nil {
		t.Fatal(err)
	}
	renumberSeen.Delete(se.s.lineRunKey(rnRef(se)))
	se.renumber()
	if len(se.sg.union.log) != 1 {
		t.Errorf("committed to a pull request from outside: %q", se.sg.union.log)
	}
	// A person approves it: its head is as it was, and the pass looks again.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET outside = 0 WHERE number = 5`); err != nil {
		t.Fatal(err)
	}
	se.renumber()
	if len(se.sg.union.log) != 2 {
		t.Errorf("not renamed once approved: %q", se.sg.union.log)
	}
}

// A base that moves with no line to step and no event of a pull request: a
// push's webhook has the next pass read the new tip, and without one the
// sweep does within renumberRetry.
func TestRenumberSeesAMovedBase(t *testing.T) {
	for _, hook := range []bool{true, false} {
		se := renumberEnv(t, "me/app")
		se.rnDir().files = []string{rnDir + "0001_a.sql"}
		se.renumber()
		if len(se.sg.union.log) != 0 {
			t.Fatalf("calls before the base moved = %q", se.sg.union.log)
		}
		se.rnDir().files = []string{rnDir + "0001_a.sql", rnDir + "0002_b.sql"}
		se.sg.tips["main"] = "tip-2"
		se.sg.fileAt["tip-2:.gitattributes"] = se.sg.fileAt["tip-1:.gitattributes"]
		se.s.sweepRenumber(se.ctx)
		if len(se.sg.union.log) != 0 {
			t.Fatalf("the base was read again at once: %q", se.sg.union.log)
		}
		if hook {
			se.s.renumberBaseMoved(rnRef(se))
		} else {
			later := se.s.now().Add(6 * time.Minute)
			se.s.SetClock(func() time.Time { return later })
		}
		se.s.sweepRenumber(se.ctx)
		if got := se.sg.union.log; len(got) != 1 || !strings.Contains(got[0], "0003_new_thing.sql") {
			t.Fatalf("webhook %t: calls after the base moved = %q", hook, got)
		}
	}
}

// An armed pull request is told, and tried again, when the rename fails.
func TestRenumberFailureOnArmedPullRequest(t *testing.T) {
	se := renumberEnv(t, "me/app")
	se.arm(5)
	se.sg.union.commitErr = errors.New("forge said no")
	se.renumber()
	if n := se.pr(5).armedNote; !strings.Contains(n, "renumbering its files failed") || !strings.Contains(n, "forge said no") || !strings.Contains(n, "try again") {
		t.Fatalf("note = %q", n)
	}
	se.sg.union.commitErr = nil
	later := se.s.now().Add(6 * time.Minute)
	se.s.SetClock(func() time.Time { return later })
	se.renumber()
	if len(se.sg.union.log) != 1 {
		t.Fatalf("not tried again: %q", se.sg.union.log)
	}
	if n := se.pr(5).armedNote; !strings.Contains(n, "renumbered 0002_new_thing.sql to 0003_new_thing.sql") {
		t.Errorf("note after the rename = %q", n)
	}
}

// Two files whose names start alike, and a renamed file the diff also shows
// as mentioning the other: each path is committed once.
func TestRenumberTwoFilesWithAlikeNames(t *testing.T) {
	se := renumberEnv(t, "me/app")
	p, pq := rnDir+"0002_p.sql", rnDir+"0002_p_q.sql"
	se.sg.mu.Lock()
	se.sg.diffs[rnHead] = addDiff(p, pq) +
		"diff --git a/" + rnTest + " b/" + rnTest + "\n--- a/" + rnTest + "\n+++ b/" + rnTest + "\n@@ -1 +1,2 @@\n x\n+0002_p 0002_p_q\n" +
		"diff --git a/docs/x.md b/docs/x.md\n--- a/docs/x.md\n+++ b/docs/x.md\n@@ -1 +1,2 @@\n x\n+see 0002_p_q.sql and 0002_p_q_r\n"
	se.sg.mu.Unlock()
	se.sg.fileAt[rnHead+":"+p] = "-- see 0002_p_q\nP;\n"
	se.sg.fileAt[rnHead+":"+pq] = "PQ;\n"
	se.sg.fileAt[rnHead+":"+rnTest] = "x\n0002_p 0002_p_q\n"
	se.sg.fileAt[rnHead+":docs/x.md"] = "x\nsee 0002_p_q.sql and 0002_p_q_r\n"
	se.renumber()
	if len(se.sg.union.commits) != 1 {
		t.Fatalf("calls = %q", se.sg.union.log)
	}
	seen := map[string]int{}
	for _, c := range se.sg.union.commits[0] {
		seen[c.Path]++
	}
	for p, n := range seen {
		if n != 1 {
			t.Errorf("%s changed %d times in one commit", p, n)
		}
	}
	h := se.sg.union.head
	if got := h[rnTest]; got != "x\n0003_p 0004_p_q\n" {
		t.Errorf("test file = %q", got)
	}
	if got := h["docs/x.md"]; got != "x\nsee 0004_p_q.sql and 0002_p_q_r\n" {
		t.Errorf("docs = %q", got)
	}
	if got := h[rnDir+"0003_p.sql"]; got != "-- see 0004_p_q\nP;\n" {
		t.Errorf("moved file = %q", got)
	}
}

func TestRenumberReasons(t *testing.T) {
	mv := func(why numbering.Reason, by int, from string) numbering.Move {
		return numbering.Move{From: rnDir + from, To: rnDir + "0009_" + from[5:], Why: why, By: by}
	}
	first := mv(numbering.WhyBase, 0, "0002_x.sql")
	for _, tc := range []struct {
		m    numbering.Move
		want string
	}{
		{first, "its number is not above the highest on main"},
		{mv(numbering.WhyPR, 7, "0003_y.sql"), "its number is taken by #7"},
		{mv(numbering.WhyLine, 8, "0003_y.sql"), "#8 is ahead of it in the merge line with a higher number"},
		{mv(numbering.WhyAfter, 0, "0004_z.sql"), "it follows 0002_x.sql, which moved"},
	} {
		if got := renumberReason(tc.m, "main", first); got != tc.want {
			t.Errorf("reason = %q, want %q", got, tc.want)
		}
	}
	msg, lines := renumberMessage(renumberBaseLabel("main", ""), []numbering.Move{first, mv(numbering.WhyAfter, 0, "0003_y.sql")})
	want := "Merge queue: renumber 2 files\n\n0002_x.sql to 0009_x.sql (its number is not above the highest on main)\n0003_y.sql to 0009_y.sql (it follows 0002_x.sql, which moved)"
	if msg != want || len(lines) != 2 {
		t.Errorf("message = %q", msg)
	}
	if got := renumberBaseLabel("feature-stack", "main"); got != "feature-stack or main" {
		t.Errorf("renumberBaseLabel = %q, want %q", got, "feature-stack or main")
	}
	if got := renumberBaseLabel("refs/heads/main", "main"); got != "main" {
		t.Errorf("renumberBaseLabel(refs/heads/main, main) = %q, want %q", got, "main")
	}
	if got := renumberBaseLabel("refs/heads/feature-stack", "refs/heads/main"); got != "feature-stack or main" {
		t.Errorf("renumberBaseLabel(refs/heads/feature-stack, refs/heads/main) = %q, want %q", got, "feature-stack or main")
	}
}

// renumberCarry marks the pull request in flight while its commit is pushed
// (from CommitToBranch until recordRenumber has run), so a push webhook in
// that window cancels no audit the renumber carries (WP-2153, 2662.21).
func TestRenumberCommitIsInFlightWhilePushed(t *testing.T) {
	se := renumberEnv(t, "me/app")
	prID := se.pr(testPR.Number).ID
	var during, recorded bool
	se.sg.union.onCommit = func() {
		during = se.s.renumbering(prID)
		recorded = se.s.isRenumberCommit(se.ctx, prID, "c0ffee")
	}
	se.renumber()
	if len(se.sg.union.log) != 1 {
		t.Fatalf("calls = %q", se.sg.union.log)
	}
	if !during {
		t.Error("the pull request was not in flight while its renumber commit was pushed")
	}
	if recorded {
		t.Error("the renumber was recorded before its commit: the window is not the one the guard covers")
	}
	if se.s.renumbering(prID) {
		t.Error("still in flight after the renumber was recorded")
	}
	if !se.s.isRenumberCommit(se.ctx, prID, "c0ffee") {
		t.Error("renumber commit not recorded")
	}
}

// WP-2512: two open PRs adding the same migration suffix must NOT be
// auto-renumbered; instead a duplicate-suffix clash is recorded and surfaced
// via armedNote and ci doctor, while a third PR with a distinct suffix at the
// same number still renumbers normally.
func TestRenumberSkipsIdenticalSuffixAcrossOpenPRs(t *testing.T) {
	se := renumberEnv(t, "me/app")
	dup := rnDir + "0003_periodic_reviews.sql"
	se.sg.mu.Lock()
	se.sg.diffs[rnHead] = addDiff(dup)
	se.sg.mu.Unlock()
	se.sg.fileAt[rnHead+":"+dup] = "CREATE TABLE pr (id INTEGER);\n"
	se.sg.union.head = map[string]string{dup: "CREATE TABLE pr (id INTEGER);\n"}

	// Second PR #6 adds the exact same suffix 0003_periodic_reviews.sql.
	se.rnSecond(dup)
	se.arm(6)
	se.renumber()

	if len(se.sg.union.log) != 0 {
		t.Fatalf("expected no renumber commit for identical suffix, got %q", se.sg.union.log)
	}
	if note := se.pr(6).armedNote; !strings.Contains(note, "0003_periodic_reviews.sql") || !strings.Contains(note, "#5") || !strings.Contains(note, "wp pr supersede 6 --by 5") {
		t.Errorf("PR #6 armedNote = %q", note)
	}
	// ci doctor surfaces the duplicate-suffix clash deterministically from DB.
	vis := func(int64, string) (string, bool) { return se.p.Key, true }
	findings, err := se.s.doctorRenumberClashes(se.ctx, vis)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Kind != "renumber_duplicate_suffix" || findings[0].PR != 6 || findings[0].Level != "problem" || !strings.Contains(findings[0].Next, "wp pr supersede 6 --by 5") {
		t.Fatalf("doctorRenumberClashes = %+v", findings)
	}

	// A third PR #7 adding a distinct suffix at the same number 0003_other.sql
	// must still renumber to 0004_other.sql.
	distinct := rnDir + "0003_other_feature.sql"
	pr7 := testPR
	pr7.Number, pr7.HeadRef, pr7.HeadSHA, pr7.HeadRepo, pr7.Title, pr7.BaseRef = 7, "distinct-branch", "7777777dddd", "me/app", "Distinct", "main"
	se.sg.tipErr = errors.New("not yet")
	se.pullHook("opened", pr7)
	se.s.Wait()
	se.sg.tipErr = nil
	se.sg.mu.Lock()
	se.sg.diffs["7777777dddd"] = addDiff(distinct)
	se.sg.mu.Unlock()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = '' WHERE number = 7`); err != nil {
		t.Fatal(err)
	}
	se.sg.tips["distinct-branch"] = "7777777dddd"
	se.sg.fileAt["7777777dddd:"+distinct] = "CREATE TABLE other (id INTEGER);\n"
	se.sg.union.head[distinct] = "CREATE TABLE other (id INTEGER);\n"
	renumberSeen.Delete(se.s.lineRunKey(rnRef(se)))

	se.renumber()
	if len(se.sg.union.log) != 1 || !strings.Contains(se.sg.union.log[0], "0003_other_feature.sql to 0004_other_feature.sql") {
		t.Fatalf("expected PR #7 distinct suffix to renumber to 0004_other_feature.sql, got %q", se.sg.union.log)
	}
}

// WP-2512: a PR adding a numbered file whose suffix already exists on the base
// branch is not auto-renumbered and is reported as a duplicate-suffix clash.
func TestRenumberSkipsIdenticalSuffixAgainstBase(t *testing.T) {
	se := renumberEnv(t, "me/app")
	// Base has 0001_a.sql and 0002_b.sql; PR #5 adds 0003_b.sql (same suffix as base).
	dupBase := rnDir + "0003_b.sql"
	se.sg.mu.Lock()
	se.sg.diffs[rnHead] = addDiff(dupBase)
	se.sg.mu.Unlock()
	se.sg.fileAt[rnHead+":"+dupBase] = "CREATE TABLE b (id INTEGER);\n"
	se.sg.union.head = map[string]string{dupBase: "CREATE TABLE b (id INTEGER);\n"}

	se.renumber()
	if len(se.sg.union.log) != 0 {
		t.Fatalf("expected no renumber commit against base suffix clash, got %q", se.sg.union.log)
	}
	vis := func(int64, string) (string, bool) { return se.p.Key, true }
	findings, err := se.s.doctorRenumberClashes(se.ctx, vis)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Kind != "renumber_duplicate_suffix" || findings[0].PR != 5 || !strings.Contains(findings[0].Detail, "main") {
		t.Fatalf("doctorRenumberClashes = %+v", findings)
	}
}

// WP-2512: superseded PRs (even when kept open on the forge) are excluded from
// renumbering passes so they neither get renumbered nor force/clash with active PRs.
func TestRenumberExcludesSupersededPRs(t *testing.T) {
	se := renumberEnv(t, "me/app")
	dup := rnDir + "0003_periodic_reviews.sql"
	se.sg.mu.Lock()
	se.sg.diffs[rnHead] = addDiff(dup)
	se.sg.mu.Unlock()
	se.sg.fileAt[rnHead+":"+dup] = "CREATE TABLE pr (id INTEGER);\n"
	se.sg.union.head = map[string]string{dup: "CREATE TABLE pr (id INTEGER);\n"}

	// Mark PR #5 as superseded (kept open) so PR #6 can use 0003 cleanly.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET superseded_at = ? WHERE number = 5`, se.s.nowMS()); err != nil {
		t.Fatal(err)
	}
	se.rnSecond(rnDir + "0003_other_work.sql")
	se.sg.union.head[rnDir+"0003_other_work.sql"] = "CREATE TABLE x (id INTEGER);\n"
	renumberSeen.Delete(se.s.lineRunKey(rnRef(se)))

	se.renumber()
	if len(se.sg.union.log) != 0 {
		t.Fatalf("superseded PR #5 should not force PR #6 to renumber; got %q", se.sg.union.log)
	}

	// Even with the exact same suffix as superseded PR #5, active PR #6 has no clash.
	se.sg.mu.Lock()
	se.sg.diffs[rnHd6] = addDiff(dup)
	se.sg.mu.Unlock()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = '' WHERE number = 6`); err != nil {
		t.Fatal(err)
	}
	se.sg.fileAt[rnHd6+":"+dup] = "CREATE TABLE pr (id INTEGER);\n"
	renumberSeen.Delete(se.s.lineRunKey(rnRef(se)))
	se.renumber()
	vis := func(int64, string) (string, bool) { return se.p.Key, true }
	findings, err := se.s.doctorRenumberClashes(se.ctx, vis)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("superseded PR #5 should not cause clash findings: %+v", findings)
	}
}

// Audit #4950.3: an exact-path duplicate migration added by a PR when that exact
// path also exists on the base tip must still be reported as a vs-base
// duplicate-suffix clash, whereas modifying an existing base migration is not.
func TestRenumberSkipsExactPathDuplicateAgainstBase(t *testing.T) {
	se := renumberEnv(t, "me/app")
	exact := rnDir + "0002_b.sql" // exact path already in base (0001_a.sql, 0002_b.sql)
	se.sg.mu.Lock()
	se.sg.diffs[rnHead] = addDiff(exact)
	se.sg.mu.Unlock()
	se.sg.fileAt[rnHead+":"+exact] = "CREATE TABLE b (id INTEGER);\n"
	se.sg.union.head = map[string]string{exact: "CREATE TABLE b (id INTEGER);\n"}

	se.renumber()
	if len(se.sg.union.log) != 0 {
		t.Fatalf("expected no renumber commit for exact-path base duplicate, got %q", se.sg.union.log)
	}
	vis := func(int64, string) (string, bool) { return se.p.Key, true }
	findings, err := se.s.doctorRenumberClashes(se.ctx, vis)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Kind != "renumber_duplicate_suffix" || findings[0].PR != 5 || !strings.Contains(findings[0].Detail, "0002_b.sql") {
		t.Fatalf("expected vs-base exact-path clash finding, got %+v", findings)
	}

	// Modifying an existing base migration (not adding a new file) must NOT
	// trigger a duplicate-suffix clash.
	se.sg.mu.Lock()
	se.sg.diffs[rnHead] = "diff --git a/" + exact + " b/" + exact + "\n--- a/" + exact + "\n+++ b/" + exact + "\n@@ -1 +1,2 @@\n SELECT 1;\n+-- tweak\n"
	se.sg.mu.Unlock()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = '' WHERE number = 5`); err != nil {
		t.Fatal(err)
	}
	renumberSeen.Delete(se.s.lineRunKey(rnRef(se)))
	se.renumber()
	findings, err = se.s.doctorRenumberClashes(se.ctx, vis)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("modifying existing base migration should not report clash: %+v", findings)
	}
}

// Audit #4950.8: when the conflicting sibling PR merges (landing its migration
// on base), doctorRenumberClashes must KEEP flagging the duplicate-suffix clash
// rather than treating it as resolved; only closing without merging or
// superseding resolves it.
func TestDoctorRenumberClashSurvivesMergedTarget(t *testing.T) {
	se := renumberEnv(t, "me/app")
	dup := rnDir + "0003_periodic_reviews.sql"
	se.sg.mu.Lock()
	se.sg.diffs[rnHead] = addDiff(dup)
	se.sg.mu.Unlock()
	se.sg.fileAt[rnHead+":"+dup] = "CREATE TABLE pr (id INTEGER);\n"
	se.sg.union.head = map[string]string{dup: "CREATE TABLE pr (id INTEGER);\n"}

	se.rnSecond(dup)
	se.arm(6)
	se.renumber()

	// Mark #5 as merged (its migration is now on base).
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'merged' WHERE number = 5`); err != nil {
		t.Fatal(err)
	}
	vis := func(int64, string) (string, bool) { return se.p.Key, true }
	findings, err := se.s.doctorRenumberClashes(se.ctx, vis)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].PR != 6 || !strings.Contains(findings[0].Next, "#5 already merged") {
		t.Fatalf("expected clash finding to survive merged target #5, got %+v", findings)
	}

	// Mark #5 as closed without merging -> clash is now resolved.
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET state = 'closed' WHERE number = 5`); err != nil {
		t.Fatal(err)
	}
	findings, err = se.s.doctorRenumberClashes(se.ctx, vis)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("expected clash finding cleared when target #5 closed without merging, got %+v", findings)
	}
}

// WP-3033: a stacked PR onto a lagging non-default base branch that merged
// already-merged migrations from main alongside its own new migration must
// never rename the main migrations (nor flag them as duplicate-suffix clashes),
// and must place its own new migration above the max of both base and main.
func TestRenumberStackedPRLeavesDefaultBranchMigrationsUntouched(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.noWaits()

	const (
		stackBase = "wp-2710-trust-boundary-p3"
		baseTip   = "base-tip-1"
		mainTip   = "main-tip-1"
	)
	m402 := rnDir + "0402_model_registry.sql"
	m420 := rnDir + "0420_agent_sessions_checkout_escape_indexes.sql"
	m421Base := rnDir + "0421_stack_base.sql"
	m421PR := rnDir + "0421_stacked_new.sql"

	se.sg.union = unionFake{
		blobs: true,
		head: map[string]string{
			m402:   "CREATE TABLE model_registry (id INTEGER);\n",
			m420:   "CREATE INDEX idx_escape ON agent_sessions(id);\n",
			m421PR: "CREATE TABLE stacked_new (id INTEGER);\n",
		},
	}
	se.sg.fileAt[baseTip+":.gitattributes"] = "internal/db/migrations/*.sql waypoint-numbered\n"
	se.sg.fileAt[rnHead+":"+m402] = se.sg.union.head[m402]
	se.sg.fileAt[rnHead+":"+m420] = se.sg.union.head[m420]
	se.sg.fileAt[rnHead+":"+m421PR] = se.sg.union.head[m421PR]

	// Base lags main (lacks 0402 and 0420) while carrying 0421_stack_base.sql;
	// main already has 0402 and 0420 merged.
	renumberBase.Store(se.sg, &renumberDir{
		heads: map[string][]string{
			baseTip: {rnDir + "0001_a.sql", rnDir + "0002_b.sql", m421Base},
			mainTip: {rnDir + "0001_a.sql", rnDir + "0002_b.sql", m402, m420},
		},
	})
	se.sg.tips = map[string]string{
		"fix-login": rnHead,
		stackBase:   baseTip,
		"main":      mainTip,
	}

	pr := testPR
	pr.HeadRepo, pr.BaseRef = "me/app", stackBase
	se.sg.tipErr = errors.New("not yet")
	se.pullHook("opened", pr)
	se.s.Wait()
	se.sg.tipErr = nil
	se.sg.mu.Lock()
	se.sg.diffs[rnHead] = addDiff(m402, m420, m421PR)
	se.sg.mu.Unlock()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = ''`); err != nil {
		t.Fatal(err)
	}

	ref := lineRef{forge: se.f.ID, repo: "me/app", base: stackBase}
	renumberSeen.Delete(se.s.lineRunKey(ref))

	se.s.renumberPass(se.ctx, ref, baseTip, nil)
	se.s.Wait()

	if len(se.sg.union.log) != 1 {
		t.Fatalf("expected exactly 1 commit, got %q", se.sg.union.log)
	}
	if !strings.Contains(se.sg.union.log[0], "0421_stacked_new.sql to 0422_stacked_new.sql (its number is not above the highest on "+stackBase+" or main)") {
		t.Fatalf("unexpected commit message: %q", se.sg.union.log[0])
	}
	if strings.Contains(se.sg.union.log[0], "0402_model_registry") || strings.Contains(se.sg.union.log[0], "0420_agent_sessions") {
		t.Fatalf("already-merged main migrations were renamed: %q", se.sg.union.log[0])
	}
	h := se.sg.union.head
	if _, ok := h[m402]; !ok {
		t.Errorf("already-merged %s was deleted from branch", m402)
	}
	if _, ok := h[m420]; !ok {
		t.Errorf("already-merged %s was deleted from branch", m420)
	}
	if _, ok := h[m421PR]; ok {
		t.Errorf("old PR migration %s was not removed", m421PR)
	}
	if h[rnDir+"0422_stacked_new.sql"] != "CREATE TABLE stacked_new (id INTEGER);\n" {
		t.Errorf("renamed PR migration missing or altered: %q", h[rnDir+"0422_stacked_new.sql"])
	}
	// No bogus duplicate-suffix clashes recorded for merged main migrations.
	vis := func(int64, string) (string, bool) { return se.p.Key, true }
	findings, err := se.s.doctorRenumberClashes(se.ctx, vis)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("expected no duplicate-suffix clashes for merged main migrations, got %+v", findings)
	}
}

// WP-3033: when main has higher migration numbers than a lagging stacked base,
// a new PR migration is placed above the max of both base and main, main's
// migrations stay untouched across sibling stacked PRs without false clashes,
// and a push to main invalidates the stacked base's memo.
func TestRenumberStackedPRPlacesNewAboveMainAndBase(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.noWaits()

	const (
		stackBase = "t3/multi-harness-transcript-facts"
		baseTip   = "base-tip-1"
		mainTip1  = "main-tip-1"
		mainTip2  = "main-tip-2"
	)
	m420 := rnDir + "0420_agent_sessions_checkout_escape_indexes.sql"
	m425Main := rnDir + "0425_newer_on_main.sql"
	m421PR5 := rnDir + "0421_pr5_work.sql"
	m426PR6 := rnDir + "0426_pr6_work.sql"

	se.sg.union = unionFake{
		blobs: true,
		head: map[string]string{
			m420:    "CREATE INDEX idx_escape ON agent_sessions(id);\n",
			m421PR5: "CREATE TABLE pr5_work (id INTEGER);\n",
			m426PR6: "CREATE TABLE pr6_work (id INTEGER);\n",
		},
	}
	se.sg.fileAt[baseTip+":.gitattributes"] = "internal/db/migrations/*.sql waypoint-numbered\n"
	se.sg.fileAt[rnHead+":"+m420] = se.sg.union.head[m420]
	se.sg.fileAt[rnHead+":"+m421PR5] = se.sg.union.head[m421PR5]
	se.sg.fileAt[rnHd6+":"+m420] = se.sg.union.head[m420]
	se.sg.fileAt[rnHd6+":"+m426PR6] = se.sg.union.head[m426PR6]

	// Base only goes up to 0002; main goes up to 0425.
	renumberBase.Store(se.sg, &renumberDir{
		heads: map[string][]string{
			baseTip:  {rnDir + "0001_a.sql", rnDir + "0002_b.sql"},
			mainTip1: {rnDir + "0001_a.sql", rnDir + "0002_b.sql", m420, m425Main},
			mainTip2: {rnDir + "0001_a.sql", rnDir + "0002_b.sql", m420, m425Main, rnDir + "0426_landed_on_main.sql"},
		},
	})
	se.sg.tips = map[string]string{
		"fix-login": rnHead,
		"other":     rnHd6,
		stackBase:   baseTip,
		"main":      mainTip1,
	}

	pr5 := testPR
	pr5.HeadRepo, pr5.BaseRef = "me/app", stackBase
	pr6 := testPR
	pr6.Number, pr6.HeadRef, pr6.HeadSHA, pr6.HeadRepo, pr6.Title, pr6.BaseRef = 6, "other", rnHd6, "me/app", "Other", stackBase
	se.sg.tipErr = errors.New("not yet")
	se.pullHook("opened", pr5)
	se.pullHook("opened", pr6)
	se.s.Wait()
	se.sg.tipErr = nil
	se.sg.mu.Lock()
	se.sg.diffs[rnHead] = addDiff(m420, m421PR5)
	se.sg.diffs[rnHd6] = addDiff(m420, m426PR6)
	se.sg.mu.Unlock()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = ''`); err != nil {
		t.Fatal(err)
	}

	ref := lineRef{forge: se.f.ID, repo: "me/app", base: stackBase}
	renumberSeen.Delete(se.s.lineRunKey(ref))

	// Fail closed when main's directory cannot be listed: no commits made.
	se.rnDir().failRef = mainTip1
	se.s.renumberPass(se.ctx, ref, baseTip, nil)
	se.s.Wait()
	if len(se.sg.union.log) != 0 {
		t.Fatalf("committed when default branch could not be listed: %q", se.sg.union.log)
	}
	se.rnDir().failRef = ""
	renumberSeen.Delete(se.s.lineRunKey(ref))

	// Now pass succeeds: PR #5's 0421_pr5_work.sql is <= main's 0425 and PR #6
	// already holds 0426, so PR #5 moves to 0427 while 0420 stays untouched on
	// both PRs and PR #6 stays untouched (and no bogus duplicate clash).
	se.s.renumberPass(se.ctx, ref, baseTip, nil)
	se.s.Wait()
	if len(se.sg.union.log) != 1 || !strings.Contains(se.sg.union.log[0], "0421_pr5_work.sql to 0427_pr5_work.sql") {
		t.Fatalf("calls = %q", se.sg.union.log)
	}
	if _, ok := se.sg.union.head[m420]; !ok {
		t.Errorf("already-merged %s was removed", m420)
	}
	vis := func(int64, string) (string, bool) { return se.p.Key, true }
	findings, err := se.s.doctorRenumberClashes(se.ctx, vis)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("expected no duplicate-suffix clashes between sibling stacked PRs, got %+v", findings)
	}

	// Update PR #5 head to reflect its rename to 0427, then advance main to
	// mainTip2 (which adds 0426_landed_on_main.sql) and notify renumberBaseMoved
	// on main: stacked base's memo must be invalidated so PR #6's 0426 moves to 0428.
	pr5.HeadSHA = rnNew
	se.sg.tips["fix-login"] = rnNew
	se.sg.tipErr = errors.New("not yet")
	se.pullHook("synchronize", pr5)
	se.s.Wait()
	se.sg.tipErr = nil
	se.sg.mu.Lock()
	se.sg.diffs[rnNew] = addDiff(m420, rnDir+"0427_pr5_work.sql")
	se.sg.mu.Unlock()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = '' WHERE number = 5`); err != nil {
		t.Fatal(err)
	}
	renumberSeen.Delete(se.s.lineRunKey(ref))
	se.s.renumberPass(se.ctx, ref, baseTip, nil)
	se.s.Wait()
	if len(se.sg.union.log) != 1 {
		t.Fatalf("expected no extra commit before main moved, got %q", se.sg.union.log)
	}

	se.sg.tips["main"] = mainTip2
	se.s.renumberBaseMoved(lineRef{forge: se.f.ID, repo: "me/app", base: "main"})
	se.s.renumberPass(se.ctx, ref, baseTip, nil)
	se.s.Wait()
	if len(se.sg.union.log) != 2 || !strings.Contains(se.sg.union.log[1], "0426_pr6_work.sql to 0428_pr6_work.sql") {
		t.Fatalf("expected PR #6 to renumber after main moved, got %q", se.sg.union.log)
	}
}

// WP-3033: a new migration on a stacked PR whose suffix duplicates a migration
// already on main (with a different number) is still flagged as a duplicate
// against main (not auto-renumbered), while exact-path main migrations on a
// too-large stacked PR are ignored.
func TestRenumberStackedPRDuplicateSuffixAgainstMainAndTooLarge(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.noWaits()

	const (
		stackBase = "feature-stack"
		baseTip   = "base-tip-1"
		mainTip   = "main-tip-1"
	)
	m402Main := rnDir + "0402_model_registry.sql"
	m430Dup := rnDir + "0430_model_registry.sql"
	m431Large := rnDir + "0431_large_only.sql"

	se.sg.union = unionFake{
		blobs: true,
		head: map[string]string{
			m402Main: "CREATE TABLE model_registry (id INTEGER);\n",
			m430Dup:  "CREATE TABLE model_registry_dup (id INTEGER);\n",
		},
		mergeBase: "mb-stack",
	}
	se.sg.fileAt[baseTip+":.gitattributes"] = "internal/db/migrations/*.sql waypoint-numbered\n"
	se.sg.fileAt[rnHead+":"+m402Main] = se.sg.union.head[m402Main]
	se.sg.fileAt[rnHead+":"+m430Dup] = se.sg.union.head[m430Dup]

	renumberBase.Store(se.sg, &renumberDir{
		heads: map[string][]string{
			baseTip:    {rnDir + "0001_a.sql"},
			mainTip:    {rnDir + "0001_a.sql", m402Main},
			"mb-stack": {rnDir + "0001_a.sql"},
			rnHd6:      {rnDir + "0001_a.sql", m402Main, m431Large},
		},
	})
	se.sg.tips = map[string]string{
		"fix-login": rnHead,
		"other":     rnHd6,
		stackBase:   baseTip,
		"main":      mainTip,
	}

	pr5 := testPR
	pr5.HeadRepo, pr5.BaseRef = "me/app", stackBase
	pr6 := testPR
	pr6.Number, pr6.HeadRef, pr6.HeadSHA, pr6.HeadRepo, pr6.Title, pr6.BaseRef = 6, "other", rnHd6, "me/app", "Large", stackBase
	se.sg.diffErr = map[string]error{rnHd6: errDiffTooLarge}
	se.sg.tipErr = errors.New("not yet")
	se.pullHook("opened", pr5)
	se.pullHook("opened", pr6)
	se.s.Wait()
	se.sg.tipErr = nil
	se.sg.mu.Lock()
	se.sg.diffs[rnHead] = addDiff(m402Main, m430Dup)
	se.sg.mu.Unlock()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = ''`); err != nil {
		t.Fatal(err)
	}

	ref := lineRef{forge: se.f.ID, repo: "me/app", base: stackBase}
	renumberSeen.Delete(se.s.lineRunKey(ref))

	se.s.renumberPass(se.ctx, ref, baseTip, nil)
	se.s.Wait()

	if len(se.sg.union.log) != 0 {
		t.Fatalf("expected no renumber commits, got %q", se.sg.union.log)
	}
	vis := func(int64, string) (string, bool) { return se.p.Key, true }
	findings, err := se.s.doctorRenumberClashes(se.ctx, vis)
	if err != nil {
		t.Fatal(err)
	}
	// Only PR #5's 0430_model_registry.sql should be flagged (naming main);
	// PR #6 (too-large) must NOT be flagged for exact-path m402Main.
	if len(findings) != 1 || findings[0].PR != 5 || !strings.Contains(findings[0].Detail, "0430_model_registry.sql duplicates 0402_model_registry.sql already on main") {
		t.Fatalf("unexpected clash findings: %+v", findings)
	}
}

// WP-3033: fail-closed when default branch lookup or head read fails, memo
// re-checks default branch head after renumberRetry without a webhook, and
// renumberBaseMoved on a non-default base leaves sibling stacked memos intact.
func TestRenumberStackedPRFailClosedAndMemoRefresh(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.noWaits()

	const (
		stackBase = "stack-a"
		baseTip   = "base-tip-1"
		mainTip1  = "main-tip-1"
		mainTip2  = "main-tip-2"
	)
	m420 := rnDir + "0420_main_existing.sql"
	m421 := rnDir + "0421_pr_new.sql"

	se.sg.union = unionFake{
		blobs: true,
		head: map[string]string{
			m420: "CREATE TABLE existing (id INTEGER);\n",
			m421: "CREATE TABLE pr_new (id INTEGER);\n",
		},
	}
	se.sg.fileAt[baseTip+":.gitattributes"] = "internal/db/migrations/*.sql waypoint-numbered\n"
	se.sg.fileAt[rnHead+":"+m420] = se.sg.union.head[m420]
	se.sg.fileAt[rnHead+":"+m421] = se.sg.union.head[m421]

	renumberBase.Store(se.sg, &renumberDir{
		heads: map[string][]string{
			baseTip:  {rnDir + "0001_a.sql"},
			mainTip1: {rnDir + "0001_a.sql", m420},
			mainTip2: {rnDir + "0001_a.sql", m420, rnDir + "0421_landed_on_main.sql"},
		},
	})
	se.sg.tips = map[string]string{
		"fix-login": rnHead,
		stackBase:   baseTip,
		"main":      mainTip1,
	}

	pr := testPR
	pr.HeadRepo, pr.BaseRef = "me/app", stackBase
	se.sg.tipErr = errors.New("not yet")
	se.pullHook("opened", pr)
	se.s.Wait()
	se.sg.tipErr = nil
	se.sg.mu.Lock()
	se.sg.diffs[rnHead] = addDiff(m420, m421)
	se.sg.mu.Unlock()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = ''`); err != nil {
		t.Fatal(err)
	}

	ref := lineRef{forge: se.f.ID, repo: "me/app", base: stackBase}

	// 1. DefaultBranch failure fails closed without committing.
	se.sg.defaultBranch = "-"
	renumberSeen.Delete(se.s.lineRunKey(ref))
	se.s.renumberPass(se.ctx, ref, baseTip, nil)
	se.s.Wait()
	if len(se.sg.union.log) != 0 {
		t.Fatalf("committed when DefaultBranch failed: %q", se.sg.union.log)
	}
	se.sg.defaultBranch = ""

	// 2. Missing default-branch head fails closed without committing.
	delete(se.sg.tips, "main")
	renumberSeen.Delete(se.s.lineRunKey(ref))
	se.s.renumberPass(se.ctx, ref, baseTip, nil)
	se.s.Wait()
	if len(se.sg.union.log) != 0 {
		t.Fatalf("committed when default branch head read failed: %q", se.sg.union.log)
	}
	se.sg.tips["main"] = mainTip1

	// 3. Clean pass establishes a memo with defBranch="main", defTip=mainTip1.
	renumberSeen.Delete(se.s.lineRunKey(ref))
	se.s.renumberPass(se.ctx, ref, baseTip, nil)
	se.s.Wait()
	if len(se.sg.union.log) != 0 {
		t.Fatalf("unexpected commit when PR migration is above main: %q", se.sg.union.log)
	}

	// Pushing to an unrelated non-default base must NOT drop stack-a's memo.
	se.s.renumberBaseMoved(lineRef{forge: se.f.ID, repo: "me/app", base: "stack-other"})
	if _, ok := renumberSeen.Load(se.s.lineRunKey(ref)); !ok {
		t.Fatalf("renumberBaseMoved on non-default sibling base dropped %s's memo", stackBase)
	}

	// 4. Advance clock past renumberRetry with main unchanged: defTip matches,
	// so DirAt is NOT called again.
	asked := se.rnAsked()
	later := se.s.now().Add(6 * time.Minute)
	se.s.SetClock(func() time.Time { return later })
	se.s.renumberPass(se.ctx, ref, baseTip, nil)
	se.s.Wait()
	if se.rnAsked() != asked {
		t.Errorf("re-listed directories when main tip was unchanged: %d -> %d", asked, se.rnAsked())
	}

	// 5. Advance main without a push webhook (no renumberBaseMoved) and advance
	// clock past renumberRetry again: cached defTip mismatch triggers re-run and
	// renumbers 0421_pr_new.sql -> 0422_pr_new.sql while leaving 0420 untouched.
	se.sg.tips["main"] = mainTip2
	evenLater := later.Add(6 * time.Minute)
	se.s.SetClock(func() time.Time { return evenLater })
	se.s.renumberPass(se.ctx, ref, baseTip, nil)
	se.s.Wait()
	if len(se.sg.union.log) != 1 || !strings.Contains(se.sg.union.log[0], "0421_pr_new.sql to 0422_pr_new.sql") {
		t.Fatalf("expected renumber after main moved without webhook, got %q", se.sg.union.log)
	}
	if _, ok := se.sg.union.head[m420]; !ok {
		t.Errorf("already-merged %s was deleted", m420)
	}
}

// WP-3033 (c12753, c12757): when a repository's default branch is renamed
// (e.g. main -> trunk), a stacked-base memo must re-resolve the default branch
// fresh instead of sticking on the old default branch forever — both when the
// old branch remains at an unchanged tip and when the old branch is deleted.
func TestRenumberStackedPRDefaultBranchRename(t *testing.T) {
	t.Run("old default branch still exists unchanged", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		se.noWaits()

		const (
			stackBase = "stack-rename-a"
			baseTip   = "base-tip-1"
			mainTip   = "main-tip-1"
			trunkTip  = "trunk-tip-1"
		)
		m420 := rnDir + "0420_shared.sql"
		m421PR := rnDir + "0421_pr_new.sql"
		m421Trunk := rnDir + "0421_trunk_landed.sql"

		se.sg.union = unionFake{
			blobs: true,
			head: map[string]string{
				m420:   "CREATE TABLE shared (id INTEGER);\n",
				m421PR: "CREATE TABLE pr_new (id INTEGER);\n",
			},
		}
		se.sg.fileAt[baseTip+":.gitattributes"] = "internal/db/migrations/*.sql waypoint-numbered\n"
		se.sg.fileAt[rnHead+":"+m420] = se.sg.union.head[m420]
		se.sg.fileAt[rnHead+":"+m421PR] = se.sg.union.head[m421PR]
		renumberBase.Store(se.sg, &renumberDir{
			heads: map[string][]string{
				baseTip:  {rnDir + "0001_a.sql"},
				mainTip:  {rnDir + "0001_a.sql", m420},
				trunkTip: {rnDir + "0001_a.sql", m420, m421Trunk},
			},
		})
		se.sg.tips = map[string]string{
			"fix-login": rnHead,
			stackBase:   baseTip,
			"main":      mainTip,
			"trunk":     trunkTip,
		}

		pr := testPR
		pr.HeadRepo, pr.BaseRef = "me/app", stackBase
		se.sg.tipErr = errors.New("not yet")
		se.pullHook("opened", pr)
		se.s.Wait()
		se.sg.tipErr = nil
		se.sg.mu.Lock()
		se.sg.diffs[rnHead] = addDiff(m420, m421PR)
		se.sg.mu.Unlock()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = ''`); err != nil {
			t.Fatal(err)
		}

		ref := lineRef{forge: se.f.ID, repo: "me/app", base: stackBase}
		renumberSeen.Delete(se.s.lineRunKey(ref))

		// Establish memo with defBranch="main", defTip=mainTip (no renumber yet).
		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.Wait()
		if len(se.sg.union.log) != 0 {
			t.Fatalf("unexpected initial commit: %q", se.sg.union.log)
		}

		// Rename repo default branch to trunk while main stays at unchanged mainTip.
		se.sg.defaultBranch = "trunk"
		later := se.s.now().Add(6 * time.Minute)
		se.s.SetClock(func() time.Time { return later })

		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.Wait()
		if len(se.sg.union.log) != 1 || !strings.Contains(se.sg.union.log[0], "0421_pr_new.sql to 0422_pr_new.sql (its number is not above the highest on "+stackBase+" or trunk)") {
			t.Fatalf("expected renumber against new default branch trunk, got %q", se.sg.union.log)
		}
		if _, ok := se.sg.union.head[m420]; !ok {
			t.Errorf("already-merged %s was deleted", m420)
		}
	})

	t.Run("old default branch deleted after rename", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		se.noWaits()

		const (
			stackBase = "stack-rename-b"
			baseTip   = "base-tip-1"
			mainTip   = "main-tip-1"
			trunkTip  = "trunk-tip-1"
		)
		m420 := rnDir + "0420_shared.sql"
		m421PR := rnDir + "0421_pr_new.sql"
		m421Trunk := rnDir + "0421_trunk_landed.sql"

		se.sg.union = unionFake{
			blobs: true,
			head: map[string]string{
				m420:   "CREATE TABLE shared (id INTEGER);\n",
				m421PR: "CREATE TABLE pr_new (id INTEGER);\n",
			},
		}
		se.sg.fileAt[baseTip+":.gitattributes"] = "internal/db/migrations/*.sql waypoint-numbered\n"
		se.sg.fileAt[rnHead+":"+m420] = se.sg.union.head[m420]
		se.sg.fileAt[rnHead+":"+m421PR] = se.sg.union.head[m421PR]
		se.sg.fileAt[rnNew+":"+m420] = se.sg.union.head[m420]
		se.sg.fileAt[rnNew+":"+m421PR] = se.sg.union.head[m421PR]
		renumberBase.Store(se.sg, &renumberDir{
			heads: map[string][]string{
				baseTip:  {rnDir + "0001_a.sql"},
				mainTip:  {rnDir + "0001_a.sql", m420},
				trunkTip: {rnDir + "0001_a.sql", m420, m421Trunk},
			},
		})
		se.sg.tips = map[string]string{
			"fix-login": rnHead,
			stackBase:   baseTip,
			"main":      mainTip,
			"trunk":     trunkTip,
		}

		pr := testPR
		pr.HeadRepo, pr.BaseRef = "me/app", stackBase
		se.sg.tipErr = errors.New("not yet")
		se.pullHook("opened", pr)
		se.s.Wait()
		se.sg.tipErr = nil
		se.sg.mu.Lock()
		se.sg.diffs[rnHead] = addDiff(m420, m421PR)
		se.sg.mu.Unlock()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = ''`); err != nil {
			t.Fatal(err)
		}

		ref := lineRef{forge: se.f.ID, repo: "me/app", base: stackBase}
		renumberSeen.Delete(se.s.lineRunKey(ref))

		// Establish memo with defBranch="main".
		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.Wait()
		if len(se.sg.union.log) != 0 {
			t.Fatalf("unexpected initial commit: %q", se.sg.union.log)
		}

		// Rename default branch to trunk, delete main, and push a new PR commit
		// (before defaultBranchTTL expires): renumberPass must not wedge on deleted main.
		se.sg.defaultBranch = "trunk"
		delete(se.sg.tips, "main")
		pr.HeadSHA = rnNew
		se.sg.tips["fix-login"] = rnNew
		se.sg.tipErr = errors.New("not yet")
		se.pullHook("synchronize", pr)
		se.s.Wait()
		se.sg.tipErr = nil
		se.sg.mu.Lock()
		se.sg.diffs[rnNew] = addDiff(m420, m421PR)
		se.sg.mu.Unlock()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = ''`); err != nil {
			t.Fatal(err)
		}

		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.Wait()
		if len(se.sg.union.log) != 1 || !strings.Contains(se.sg.union.log[0], "0421_pr_new.sql to 0422_pr_new.sql") {
			t.Fatalf("expected renumber to recover after main deleted and renamed to trunk, got %q", se.sg.union.log)
		}
	})
}

// WP-3033 + PR #963 root-line stacking: when an open stacked child PR (targeting
// an open parent PR into main) merges main while its parent lags main, the
// child's diff against its parent lists main's already-merged migrations as added.
// Running renumberPass on the root line (main) must leave those already-merged
// migrations untouched without reporting false duplicate-suffix clashes, while
// renumbering the child's own new migration and still catching real suffix clashes.
func TestRenumberRootLineStackedChildMergingMainNoFalseClash(t *testing.T) {
	se := newShipEnv(t, "forgejo")
	se.noWaits()

	const mainTip = "main-tip-1"
	m402Main := rnDir + "0402_model_registry.sql"
	m421Main := rnDir + "0421_main_landed.sql"
	m421Child := rnDir + "0421_child_new.sql"
	m430Dup := rnDir + "0430_model_registry.sql"

	se.sg.union = unionFake{
		blobs: true,
		head: map[string]string{
			m402Main:  "CREATE TABLE model_registry (id INTEGER);\n",
			m421Child: "CREATE TABLE child_new (id INTEGER);\n",
			m430Dup:   "CREATE TABLE model_registry_dup (id INTEGER);\n",
		},
	}
	se.sg.fileAt[mainTip+":.gitattributes"] = "internal/db/migrations/*.sql waypoint-numbered\n"
	se.sg.fileAt[rnHd6+":"+m402Main] = se.sg.union.head[m402Main]
	se.sg.fileAt[rnHd6+":"+m421Child] = se.sg.union.head[m421Child]
	se.sg.fileAt["7777777dddd:"+m402Main] = se.sg.union.head[m402Main]
	se.sg.fileAt["7777777dddd:"+m430Dup] = se.sg.union.head[m430Dup]

	renumberBase.Store(se.sg, &renumberDir{
		heads: map[string][]string{
			mainTip: {rnDir + "0001_a.sql", m402Main, m421Main},
		},
	})
	se.sg.tips = map[string]string{
		"feat-parent":  rnHead,
		"feat-child":   rnHd6,
		"feat-child-2": "7777777dddd",
		"main":         mainTip,
	}

	parent := testPR
	parent.HeadRef, parent.HeadRepo, parent.BaseRef = "feat-parent", "me/app", "main"
	child := testPR
	child.Number, child.HeadRef, child.HeadSHA, child.HeadRepo, child.Title, child.BaseRef = 6, "feat-child", rnHd6, "me/app", "Child", "feat-parent"
	childDup := testPR
	childDup.Number, childDup.HeadRef, childDup.HeadSHA, childDup.HeadRepo, childDup.Title, childDup.BaseRef = 7, "feat-child-2", "7777777dddd", "me/app", "Child Dup", "feat-parent"

	se.sg.tipErr = errors.New("not yet")
	se.pullHook("opened", parent)
	se.pullHook("opened", child)
	se.pullHook("opened", childDup)
	se.s.Wait()
	se.sg.tipErr = nil

	se.sg.mu.Lock()
	se.sg.diffs[rnHead] = "diff --git a/README.md b/README.md\n--- a/README.md\n+++ b/README.md\n@@ -1 +1,2 @@\n x\n+y\n"
	// Child merged main while parent lags main, so child's diff lists m402Main as added.
	se.sg.diffs[rnHd6] = addDiff(m402Main, m421Child)
	// Child 2 also merged main AND genuinely added a duplicate-suffix migration 0430_model_registry.sql.
	se.sg.diffs["7777777dddd"] = addDiff(m402Main, m430Dup)
	se.sg.mu.Unlock()
	if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = ''`); err != nil {
		t.Fatal(err)
	}

	ref := rnRef(se)
	renumberSeen.Delete(se.s.lineRunKey(ref))

	se.s.renumberPass(se.ctx, ref, mainTip, nil)
	se.s.Wait()

	if len(se.sg.union.log) != 1 || !strings.Contains(se.sg.union.log[0], "0421_child_new.sql to 0431_child_new.sql (its number is not above the highest on feat-parent or main)") {
		t.Fatalf("expected child's 0421_child_new.sql to renumber to 0431_child_new.sql, got %q", se.sg.union.log)
	}
	if _, ok := se.sg.union.head[m402Main]; !ok {
		t.Errorf("already-merged %s was deleted", m402Main)
	}
	vis := func(int64, string) (string, bool) { return se.p.Key, true }
	findings, err := se.s.doctorRenumberClashes(se.ctx, vis)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].PR != 7 || !strings.Contains(findings[0].Detail, "0430_model_registry.sql duplicates 0402_model_registry.sql already on main") {
		t.Fatalf("expected only PR #7's real duplicate-suffix clash (not PR #6's merged 0402), got %+v", findings)
	}
}

type countingRenumberForge struct {
	*shipForge
	branchHeadCalls    atomic.Int64
	defaultBranchCalls atomic.Int64
}

func (g *countingRenumberForge) BranchHead(ctx context.Context, f *Forge, repo, branch string) (string, error) {
	g.branchHeadCalls.Add(1)
	return g.shipForge.BranchHead(ctx, f, repo, branch)
}

func (g *countingRenumberForge) DefaultBranch(ctx context.Context, f *Forge, repo string) (string, error) {
	g.defaultBranchCalls.Add(1)
	return g.shipForge.DefaultBranch(ctx, f, repo)
}

// Audit #7336.1, #7336.2, #7505.1, c12751: transient BranchHead or DefaultBranch
// read failures (for base or default branch, initial or cached-memo revalidation)
// must back off for renumberRetry instead of hammering the forge on every step,
// must never cache defBranch with an empty defTip, and must retry cleanly once
// renumberRetry elapses without clearing renumberSeen.
func TestRenumberTransientHeadReadFailureRetries(t *testing.T) {
	t.Run("base head read failure backs off and retries without clearing memo", func(t *testing.T) {
		se := renumberEnv(t, "me/app")
		cf := &countingRenumberForge{shipForge: se.sg}
		se.s.Forges = cf
		delete(se.sg.tips, "main")

		// First call with tip="" fails to read base head.
		se.s.renumberPass(se.ctx, rnRef(se), "", nil)
		se.s.Wait()
		if len(se.sg.union.log) != 0 {
			t.Fatalf("committed despite missing base head: %q", se.sg.union.log)
		}
		callsAfterFirst := cf.branchHeadCalls.Load()
		if callsAfterFirst == 0 {
			t.Fatalf("expected BranchHead call on initial failure")
		}

		// Repeated calls at the same clock time must back off with zero extra forge calls.
		se.s.renumberPass(se.ctx, rnRef(se), "", nil)
		se.s.renumberPass(se.ctx, rnRef(se), "", nil)
		se.s.Wait()
		if got := cf.branchHeadCalls.Load(); got != callsAfterFirst {
			t.Fatalf("base head failure did not back off: BranchHead calls grew %d -> %d", callsAfterFirst, got)
		}

		// After renumberRetry elapses, restore base head and retry WITHOUT clearing renumberSeen.
		later := se.s.now().Add(6 * time.Minute)
		se.s.SetClock(func() time.Time { return later })
		se.sg.tips["main"] = "tip-1"
		se.s.renumberPass(se.ctx, rnRef(se), "", nil)
		se.s.Wait()
		if len(se.sg.union.log) != 1 || !strings.Contains(se.sg.union.log[0], "0002_new_thing.sql to 0003_new_thing.sql") {
			t.Fatalf("pass did not retry after base head failure backoff expired: %q", se.sg.union.log)
		}
	})

	t.Run("default branch lookup and head read failures back off and retry without clearing memo", func(t *testing.T) {
		se := newShipEnv(t, "forgejo")
		se.noWaits()
		cf := &countingRenumberForge{shipForge: se.sg}
		se.s.Forges = cf

		const (
			stackBase = "stack-retry"
			baseTip   = "base-tip-1"
			mainTip1  = "main-tip-1"
			mainTip2  = "main-tip-2"
		)
		m420 := rnDir + "0420_main_existing.sql"
		m421 := rnDir + "0421_pr_new.sql"
		se.sg.union = unionFake{
			blobs: true,
			head: map[string]string{
				m420: "CREATE TABLE existing (id INTEGER);\n",
				m421: "CREATE TABLE pr_new (id INTEGER);\n",
			},
		}
		se.sg.fileAt[baseTip+":.gitattributes"] = "internal/db/migrations/*.sql waypoint-numbered\n"
		se.sg.fileAt[rnHead+":"+m420] = se.sg.union.head[m420]
		se.sg.fileAt[rnHead+":"+m421] = se.sg.union.head[m421]
		renumberBase.Store(se.sg, &renumberDir{
			heads: map[string][]string{
				baseTip:  {rnDir + "0001_a.sql"},
				mainTip1: {rnDir + "0001_a.sql", m420},
				mainTip2: {rnDir + "0001_a.sql", m420, rnDir + "0421_landed_on_main.sql"},
			},
		})
		se.sg.tips = map[string]string{
			"fix-login": rnHead,
			stackBase:   baseTip,
			"main":      mainTip1,
		}
		pr := testPR
		pr.HeadRepo, pr.BaseRef = "me/app", stackBase
		se.sg.tipErr = errors.New("not yet")
		se.pullHook("opened", pr)
		se.s.Wait()
		se.sg.tipErr = nil
		se.sg.mu.Lock()
		se.sg.diffs[rnHead] = addDiff(m420, m421)
		se.sg.mu.Unlock()
		if _, err := se.s.db.W.ExecContext(se.ctx, `UPDATE pull_requests SET files = '', files_sha = ''`); err != nil {
			t.Fatal(err)
		}
		ref := lineRef{forge: se.f.ID, repo: "me/app", base: stackBase}

		// 1. Initial failure inside renumberRun must store a retry memo without
		// defBranch/empty defTip (c12751) and back off on repeated calls.
		delete(se.sg.tips, "main")
		renumberSeen.Delete(se.s.lineRunKey(ref))
		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.Wait()
		if v, ok := renumberSeen.Load(se.s.lineRunKey(ref)); !ok {
			t.Fatalf("expected retry memo after renumberRun failure")
		} else if m := v.(renumberMemo); m.defBranch != "" && m.defTip == "" {
			t.Fatalf("memo stored defBranch=%q with empty defTip: %+v", m.defBranch, m)
		}
		bh1, db1 := cf.branchHeadCalls.Load(), cf.defaultBranchCalls.Load()
		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.Wait()
		if cf.branchHeadCalls.Load() != bh1 || cf.defaultBranchCalls.Load() != db1 {
			t.Fatalf("initial default head failure did not back off: BranchHead %d->%d, DefaultBranch %d->%d",
				bh1, cf.branchHeadCalls.Load(), db1, cf.defaultBranchCalls.Load())
		}

		// 2. After retry window, restore mainTip1 and establish clean memo.
		t1 := se.s.now().Add(6 * time.Minute)
		se.s.SetClock(func() time.Time { return t1 })
		se.sg.tips["main"] = mainTip1
		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.Wait()
		if len(se.sg.union.log) != 0 {
			t.Fatalf("unexpected commit: %q", se.sg.union.log)
		}

		// 3. Expire checked window, fail DefaultBranch lookup in cached-memo path:
		// repeated calls at the same clock time must back off with zero extra forge calls.
		t2 := t1.Add(6 * time.Minute)
		se.s.SetClock(func() time.Time { return t2 })
		se.sg.defaultBranch = "-"
		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.Wait()
		bh2, db2 := cf.branchHeadCalls.Load(), cf.defaultBranchCalls.Load()
		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.Wait()
		if cf.branchHeadCalls.Load() != bh2 || cf.defaultBranchCalls.Load() != db2 {
			t.Fatalf("cached-memo DefaultBranch failure did not back off: BranchHead %d->%d, DefaultBranch %d->%d",
				bh2, cf.branchHeadCalls.Load(), db2, cf.defaultBranchCalls.Load())
		}

		// Recover DefaultBranch after backoff and re-establish clean memo.
		t3 := t2.Add(6 * time.Minute)
		se.s.SetClock(func() time.Time { return t3 })
		se.sg.defaultBranch = ""
		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.Wait()
		if len(se.sg.union.log) != 0 {
			t.Fatalf("unexpected commit after DefaultBranch recovery: %q", se.sg.union.log)
		}

		// 4. Expire checked window, fail BranchHead(main) in cached-memo path (7505.1):
		// repeated calls at the same clock time must back off with zero extra forge calls.
		t4 := t3.Add(6 * time.Minute)
		se.s.SetClock(func() time.Time { return t4 })
		delete(se.sg.tips, "main")
		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.Wait()
		if len(se.sg.union.log) != 0 {
			t.Fatalf("committed despite missing default branch head: %q", se.sg.union.log)
		}
		bh3, db3 := cf.branchHeadCalls.Load(), cf.defaultBranchCalls.Load()
		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.Wait()
		if cf.branchHeadCalls.Load() != bh3 || cf.defaultBranchCalls.Load() != db3 {
			t.Fatalf("cached-memo BranchHead(default) failure did not back off (7505.1): BranchHead %d->%d, DefaultBranch %d->%d",
				bh3, cf.branchHeadCalls.Load(), db3, cf.defaultBranchCalls.Load())
		}

		// 5. After backoff expires, restore mainTip2 and call renumberPass WITHOUT
		// clearing renumberSeen: must retry and renumber (7336.2).
		t5 := t4.Add(6 * time.Minute)
		se.s.SetClock(func() time.Time { return t5 })
		se.sg.tips["main"] = mainTip2
		se.s.renumberPass(se.ctx, ref, baseTip, nil)
		se.s.Wait()
		if len(se.sg.union.log) != 1 || !strings.Contains(se.sg.union.log[0], "0421_pr_new.sql to 0422_pr_new.sql") {
			t.Fatalf("pass did not retry after cached-memo default head failure backoff expired: %q", se.sg.union.log)
		}
	})
}
