package core

// Renumbering numbered files an open pull request adds (WP-1815). A repo
// marks them in .gitattributes (`internal/db/migrations/*.sql waypoint-numbered`);
// numbering.Plan says which clash, and Waypoint renames them with one commit
// on the pull request's branch through the forge's contents API, as the union
// update does (forge_union.go).

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/numbering"
	"git.jmann.me/claude/waypoint/internal/core/udiff"
)

const numberedAttr = "waypoint-numbered"

// renumberReader is what a pass reads of a repo besides directories.
type renumberReader interface {
	BranchHead(ctx context.Context, f *Forge, repo, branch string) (string, error)
	FileAt(ctx context.Context, f *Forge, repo, path, ref string) (string, error)
}

// renumberTools are the forge and what it can do for a pass.
type renumberTools struct {
	f  *Forge
	cl ForgeUnion
	cm ForgeCommitter
	ls ForgeDirLister
	rd renumberReader
	pc ForgePRs
}

// renumberSeen: per line, the last pass's state, so the forge isn't asked
// again while nothing changed. A pass that couldn't finish, or that moved a
// branch, is looked at again after renumberRetry (the push's own event
// usually comes first), not on every step. A pass given no tip trusts the
// memo's for renumberRetry after it was read; then it reads the base's head
// again, so a push to the base whose webhook was lost, or that no line step
// carried, is seen (sweepRenumber asks on a timer).
var renumberSeen sync.Map

type renumberMemo struct {
	tip       string
	defBranch string // repo default branch when ref.base != default branch
	defTip    string // default branch head SHA when defBranch != ""
	rest      string // open heads, what keeps a commit off each, and line order
	until     int64  // ms; 0: finished, good until the state changes
	checked   int64  // ms; when tip (and defTip) was last read or given
	moved     bool   // the pass renamed files of a pull request in the line
}

const renumberRetry = 5 * 60 * 1000

// numberedPatterns are the marked patterns of the form dir/glob, whose
// directory can be listed; dropped are the marked ones that are not.
func numberedPatterns(attrs string) (pats, dropped []string) {
	for _, p := range attrPaths(attrs, numberedAttr) {
		if d := path.Dir(p); d != "." && !strings.ContainsAny(d, "*?[\\") {
			pats = append(pats, p)
		} else {
			dropped = append(dropped, p)
		}
	}
	return pats, dropped
}

// openPRsOn are the open and draft non-superseded pull requests into a base,
// plus any stacked descendants rooted at that base in topological order
// (parents before children) so migration renumbering propagates across stacked
// chains rather than colliding at merge time (WP-ADR179).
func (s *Service) openPRsOn(ctx context.Context, ref lineRef) ([]*PullRequest, error) {
	// #nosec G202 -- a fixed column list; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+prColsAs("p")+` FROM pull_requests p
		WHERE p.forge_id = ? AND p.repo = ? COLLATE NOCASE AND p.state IN ('open','draft') AND p.superseded_at IS NULL
		ORDER BY p.number`,
		ref.forge, ref.repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var direct []*PullRequest
	var others []*PullRequest
	for rows.Next() {
		p, err := scanPR(rows)
		if err != nil {
			return nil, err
		}
		if p.BaseRef == ref.base {
			direct = append(direct, p)
		} else if p.headRepo == "" || strings.EqualFold(p.headRepo, p.Repo) {
			others = append(others, p)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(direct) == 0 || len(others) == 0 {
		return direct, nil
	}
	// Expand stacked descendants rooted at direct PRs in topological order.
	byHead := make(map[string]*PullRequest, len(direct)+len(others))
	inTree := make(map[int64]bool, len(direct)+len(others))
	for _, p := range direct {
		inTree[p.ID] = true
		if p.HeadRef != "" && (p.headRepo == "" || strings.EqualFold(p.headRepo, p.Repo)) {
			byHead[p.HeadRef] = p
		}
	}
	out := slices.Clone(direct)
	for range 16 {
		progress := false
		for _, c := range others {
			if inTree[c.ID] {
				continue
			}
			if byHead[c.BaseRef] == nil {
				continue
			}
			if kept, err := s.branchKept(ctx, s.db.R, c.ForgeID, c.Repo, c.BaseRef); err != nil || kept {
				continue
			}
			inTree[c.ID] = true
			out = append(out, c)
			if c.HeadRef != "" {
				byHead[c.HeadRef] = c
			}
			progress = true
		}
		if !progress {
			break
		}
	}
	return out, nil
}

// renumberOnPR looks at a pull request's base after it was opened or pushed to.
// A base with a merge line is the line's to look at: it alone knows the line's
// order, and two orders would rename each other's files in turn.
func (s *Service) renumberOnPR(ctx context.Context, e *Event) {
	id, _ := e.Data["pr_id"].(int64)
	if id == 0 {
		return
	}
	s.goBG(func() {
		ctx := withoutLineLocks(ctx)
		pr, err := s.prByID(ctx, s.db.R, id)
		if err != nil || pr.BaseRef == "" || (pr.State != "open" && pr.State != "draft") || pr.SupersededAt != nil {
			return
		}
		ref := s.rootLineOf(ctx, pr)
		members, err := s.lineMembers(ctx, ref)
		if err != nil {
			return
		}
		if len(members) > 0 {
			s.lineChanged(ctx, ref)
			return
		}
		s.renumberPass(ctx, ref, "", nil)
	})
}

// sweepRenumber looks again at each base with open pull requests and no merge
// line, whose memo has run out: it is what retries an unfinished pass and sees
// a base that moved without a webhook, or a pull request a person approved,
// when no event comes. A line's own sweep (sweepLines) steps it, and the step
// runs the pass.
func (s *Service) sweepRenumber(ctx context.Context) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT p.forge_id, p.repo, p.base_ref FROM pull_requests p
		WHERE p.state IN ('open','draft') AND p.superseded_at IS NULL AND p.base_ref != '' AND EXISTS (SELECT 1 FROM project_repos r WHERE r.forge_id = p.forge_id AND r.repo = p.repo COLLATE NOCASE)
		ORDER BY p.forge_id, p.repo, p.base_ref`)
	if err != nil {
		return
	}
	var refs []lineRef
	for rows.Next() {
		var r lineRef
		if rows.Scan(&r.forge, &r.repo, &r.base) == nil {
			refs = append(refs, r)
		}
	}
	rows.Close()
	ctx = withoutLineLocks(ctx)
	for _, ref := range refs {
		if ctx.Err() != nil {
			return
		}
		if s.isEphemeralStackBranch(ctx, ref) {
			continue
		}
		if members, err := s.lineMembers(ctx, ref); err != nil || len(members) > 0 {
			continue
		}
		s.renumberPass(ctx, ref, "", nil)
	}
}

// renumberBaseMoved forgets the last pass's tip after a push to ref's base,
// so the next pass reads the new one. When the moved branch is (or may be) the
// repository's default branch, cached passes for non-default stacked bases of
// the same repository are dropped too, since their passes read numbered files
// from both their base and the default branch (WP-3033).
func (s *Service) renumberBaseMoved(ref lineRef) {
	renumberSeen.Delete(s.lineRunKey(ref))
	def := strings.TrimPrefix(s.defaultBranchKnown(&PullRequest{ForgeID: ref.forge, Repo: ref.repo}), "refs/heads/")
	if def == "" || def == strings.TrimPrefix(ref.base, "refs/heads/") {
		prefix := s.lineRunKey(lineRef{forge: ref.forge, repo: ref.repo, base: ""})
		renumberSeen.Range(func(k, _ any) bool {
			if ks, ok := k.(string); ok && strings.HasPrefix(ks, prefix) {
				renumberSeen.Delete(k)
			}
			return true
		})
	}
}

// renumberToolsFor is the forge and capabilities a pass needs for ref's repo.
func (s *Service) renumberToolsFor(ctx context.Context, ref lineRef) (*renumberTools, bool) {
	cl, ok1 := s.Forges.(ForgeUnion)
	cm, ok2 := s.Forges.(ForgeCommitter)
	ls, ok3 := s.Forges.(ForgeDirLister)
	rd, ok4 := s.Forges.(renumberReader)
	pc, ok5 := s.Forges.(ForgePRs)
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || ref.base == "" {
		return nil, false
	}
	f, err := s.forgeByID(ctx, ref.forge)
	if err != nil || (f.Kind != "forgejo" && f.Kind != "gitea") || f.token == "" {
		return nil, false
	}
	if id, err := s.attachedProject(ctx, s.db.R, ref.forge, ref.repo); err != nil || id == 0 {
		return nil, false
	}
	return &renumberTools{f: f, cl: cl, cm: cm, ls: ls, rd: rd, pc: pc}, true
}

// renumberKey is the state a pass looks at: the line's order, each open
// head, and what of each pull request's own row keeps a commit off it
// (renumberSkip): a person approving one from outside changes the key.
func renumberKey(order, prs []*PullRequest) (string, map[int64]int) {
	place := map[int64]int{}
	var key strings.Builder
	for i, p := range order {
		place[p.ID] = i
		fmt.Fprintf(&key, "|o%d", p.ID)
	}
	for _, p := range prs {
		fmt.Fprintf(&key, "|%d@%s:%s:%s:%t", p.ID, p.HeadSHA, p.HeadRef, p.headRepo, p.Outside)
	}
	return key.String(), place
}

// renumberMemoStands: the last pass's memo m answers for a pass at tip ("":
// not read) with key, without asking the forge.
func (s *Service) renumberMemoStands(m renumberMemo, key, tip string) bool {
	now := s.nowMS()
	if m.rest != key {
		return false
	}
	if m.until != 0 {
		if now >= m.until {
			return false
		}
		return tip == "" || tip == m.tip
	}
	if m.defBranch != "" && now >= m.checked+renumberRetry {
		return false
	}
	return (tip != "" && tip == m.tip) || (tip == "" && m.tip != "" && now < m.checked+renumberRetry)
}

// resolveRenumberDefault resolves the repository's default branch and its head
// SHA when ref.base is not the default branch. When ref.base is the default
// branch, it returns ("", "", true). When fresh is false and a cached default
// branch's head cannot be read, it re-checks the default branch fresh once in
// case the default branch was renamed and the old branch deleted.
func (s *Service) resolveRenumberDefault(ctx context.Context, rt *renumberTools, ref lineRef, fresh bool) (defBranch, defTip string, ok bool) {
	def, ok := s.repoDefaultBranch(ctx, ref.forge, ref.repo, fresh)
	if !ok {
		s.log.WarnContext(ctx, "renumber: read the repository's default branch", "repo", ref.repo, "base", ref.base)
		return "", "", false
	}
	def = strings.TrimPrefix(def, "refs/heads/")
	base := strings.TrimPrefix(ref.base, "refs/heads/")
	if def == base {
		return "", "", true
	}
	defTip, err := rt.rd.BranchHead(ctx, rt.f, ref.repo, def)
	if err == nil && defTip != "" {
		return def, defTip, true
	}
	if !fresh {
		if freshDef, fok := s.repoDefaultBranch(ctx, ref.forge, ref.repo, true); fok {
			freshDef = strings.TrimPrefix(freshDef, "refs/heads/")
			if freshDef != def {
				if freshDef == base {
					return "", "", true
				}
				if defTip, err = rt.rd.BranchHead(ctx, rt.f, ref.repo, freshDef); err == nil && defTip != "" {
					return freshDef, defTip, true
				}
				def = freshDef
			}
		}
	}
	s.log.WarnContext(ctx, "renumber: read the default branch's head", "repo", ref.repo, "base", ref.base, "default", def, "err", err)
	return "", "", false
}

// renumberPass renames what clashes among the open pull requests into a base.
// tip is the base's tip, "" to ask the forge; order is the merge line's
// order, only ever given by the line's step. Nothing is asked of the forge
// while the tip, the open heads and the order are as they were when a pass
// last finished. It reports whether it renamed files of a pull request in
// order: that branch is about to move, so the line must not start anything on
// its head.
func (s *Service) renumberPass(ctx context.Context, ref lineRef, tip string, order []*PullRequest) (moved bool) {
	rt, ok := s.renumberToolsFor(ctx, ref)
	if !ok {
		return false
	}
	defer forgeLocks.lock("renumber:" + s.lineRunKey(ref))()
	prs, err := s.openPRsOn(ctx, ref)
	if err != nil || len(prs) == 0 {
		return false
	}
	key, place := renumberKey(order, prs)
	seenKey := s.lineRunKey(ref)
	var last *renumberMemo
	if v, ok := renumberSeen.Load(seenKey); ok {
		m := v.(renumberMemo)
		if s.renumberMemoStands(m, key, tip) {
			return m.moved
		}
		last = &m
	}
	// Every forge-calling exit records a memo: clean passes stand until state
	// changes; incomplete or moved passes back off for renumberRetry.
	complete := false
	var defBranch, defTip string
	defer func() {
		now := s.nowMS()
		m := renumberMemo{tip: tip, rest: key, moved: moved, checked: now}
		if complete {
			m.defBranch, m.defTip = defBranch, defTip
		}
		if !complete || moved {
			m.until = now + renumberRetry
		}
		renumberSeen.Store(seenKey, m)
	}()
	if tip == "" {
		if tip, err = rt.rd.BranchHead(ctx, rt.f, ref.repo, ref.base); err != nil || tip == "" {
			s.log.WarnContext(ctx, "renumber: read the base's head", "repo", ref.repo, "base", ref.base, "err", err)
			return false
		}
	}
	// Revalidate a finished clean memo without re-reading the repo tree.
	var resolvedDefault bool
	if last != nil && last.until == 0 && last.rest == key && tip == last.tip {
		if last.defBranch == "" {
			complete, moved = true, last.moved
			return moved
		}
		defBranch, defTip, ok = s.resolveRenumberDefault(ctx, rt, ref, true)
		if !ok {
			return false
		}
		resolvedDefault = true
		if defBranch == last.defBranch && defTip == last.defTip {
			complete, moved = true, last.moved
			return moved
		}
	}
	defBranch, defTip, complete, moved = s.renumberRun(ctx, rt, ref, tip, resolvedDefault, defBranch, defTip, prs, place)
	return moved
}

// renumberRun is a pass's work on a base at tip: when ref.base is not the
// repository's default branch, it also reads numbered files on the default
// branch so already-merged migrations are never renamed and newly numbered
// files land above both (WP-3033). It reports the non-default pass's default
// branch and tip (empty when ref.base is the default branch or there are no
// numbered patterns), whether it read everything it needed, and whether it
// renamed files of a pull request in the line.
func (s *Service) renumberRun(ctx context.Context, rt *renumberTools, ref lineRef, tip string, resolvedDefault bool, defBranch, defTip string, prs []*PullRequest, place map[int64]int) (string, string, bool, bool) {
	attrs, err := rt.rd.FileAt(ctx, rt.f, ref.repo, ".gitattributes", tip)
	if errors.Is(err, ErrNotFound) {
		return "", "", true, false
	} else if err != nil {
		s.log.WarnContext(ctx, "renumber: read .gitattributes", "repo", ref.repo, "base", ref.base, "err", err)
		return "", "", false, false
	}
	pats, dropped := numberedPatterns(attrs)
	for _, p := range dropped {
		s.log.WarnContext(ctx, "renumber: a marked pattern needs a literal directory, as literal/dir/glob; it is ignored", "repo", ref.repo, "pattern", p)
	}
	if len(pats) == 0 {
		return "", "", true, false
	}
	if !resolvedDefault {
		var ok bool
		defBranch, defTip, ok = s.resolveRenumberDefault(ctx, rt, ref, false)
		if !ok {
			return "", "", false, false
		}
	}
	baseFiles, onBase, onDefault, err := s.renumberBase(ctx, rt, ref, tip, defBranch, defTip, pats)
	if err != nil {
		return "", "", false, false
	}
	in, byID, sure := s.renumberInputs(ctx, rt, ref, pats, onBase, onDefault, place, prs)
	if !sure {
		// A plan that can't see a pull request's numbers may land on them.
		return "", "", false, false
	}
	moves, stuck, dups := numbering.Plan(baseFiles, in)
	if len(stuck) > 0 {
		s.log.WarnContext(ctx, "renumber: files whose next number is wider than theirs were not renamed", "repo", ref.repo, "base", ref.base, "files", stuck)
	}
	s.reportRenumberDuplicates(ctx, ref, defBranch, onBase, onDefault, prs, byID, dups)
	complete, moved := s.renumberCarryAll(ctx, rt, cmp(defBranch, ref.base), byID, in, moves)
	return defBranch, defTip, complete, moved
}

// reportRenumberDuplicates logs and records duplicate-suffix numbered file
// clashes (WP-2512) without renumbering them, and clears stale clash records
// for PRs in prs that no longer clash.
func (s *Service) reportRenumberDuplicates(ctx context.Context, ref lineRef, defBranch string, onBase, onDefault map[string]bool, prs []*PullRequest, byID map[int64]*PullRequest, dups []numbering.Duplicate) {
	byPR := map[int64][]numbering.Duplicate{}
	var dupPRIDs []int64
	for _, d := range dups {
		if byPR[d.PR] == nil {
			dupPRIDs = append(dupPRIDs, d.PR)
		}
		byPR[d.PR] = append(byPR[d.PR], d)
	}

	// Clear any stale renumber_clash events on PRs in this pass that no longer
	// have duplicate-suffix clashes. Read first so the normal no-clash case
	// takes zero write transactions.
	var clearIDs []int64
	if len(prs) > 0 {
		ids := make([]any, 0, len(prs))
		for _, p := range prs {
			if byPR[p.ID] == nil {
				ids = append(ids, p.ID)
			}
		}
		if len(ids) > 0 {
			// #nosec G202 -- idList builds placeholder list; values are bound
			if rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT pr_id FROM pr_events WHERE pr_id IN (`+idList(len(ids))+`) AND kind = 'renumber_clash' AND own = 1`, ids...); err == nil {
				for rows.Next() {
					var id int64
					if rows.Scan(&id) == nil {
						clearIDs = append(clearIDs, id)
					}
				}
				_ = rows.Close()
			}
		}
	}
	if len(clearIDs) > 0 {
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			for _, id := range clearIDs {
				if _, err := t.ExecContext(ctx, `DELETE FROM pr_events WHERE pr_id = ? AND kind = 'renumber_clash' AND own = 1`, id); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			s.log.WarnContext(ctx, "clear stale renumber duplicate-suffix clashes", "repo", ref.repo, "base", ref.base, "err", err)
		}
	}
	if len(dupPRIDs) == 0 {
		return
	}

	project, perr := s.attachedProject(ctx, s.db.R, ref.forge, ref.repo)
	if perr != nil {
		s.log.WarnContext(ctx, "renumber: read project for duplicate-suffix clash", "repo", ref.repo, "err", perr)
	}
	for _, id := range dupPRIDs {
		pr := byID[id]
		if pr == nil {
			continue
		}
		ds := byPR[id]
		var lines []string
		var extParts []string
		var firstBy int
		for _, d := range ds {
			switch d.Why {
			case numbering.WhyPR:
				if firstBy == 0 {
					firstBy = d.By
				}
				lines = append(lines, fmt.Sprintf("%s duplicates #%d's %s", path.Base(d.File), d.By, path.Base(d.Existing)))
				extParts = append(extParts, fmt.Sprintf("%s:#%d", d.File, d.By))
			default:
				where := cmp(ref.base, "base")
				if defBranch != "" && onDefault[d.Existing] && !onBase[d.Existing] {
					where = defBranch
				}
				lines = append(lines, fmt.Sprintf("%s duplicates %s already on %s", path.Base(d.File), path.Base(d.Existing), where))
				extParts = append(extParts, d.File+":base")
			}
		}
		body := strings.Join(lines, "; ")
		s.log.WarnContext(ctx, "renumber: skipped identically-suffixed numbered files (possible duplicate PR)",
			"repo", ref.repo, "base", ref.base, "number", pr.Number, "clashes", body)
		note := "skipped renumbering duplicate-suffix file(s): " + body
		if firstBy > 0 {
			note += fmt.Sprintf(" (possible duplicate PR; check or run `wp pr supersede %d --by %d`)", pr.Number, firstBy)
		}
		if pr.ArmedAt != nil {
			s.armNote(ctx, pr.ID, note)
		}
		extID := fmt.Sprintf("renumber_clash:%s:%s", pr.HeadSHA, strings.Join(extParts, ","))
		row := prEventRow{kind: "renumber_clash", actor: "Waypoint", bot: true, own: true, sha: pr.HeadSHA, body: body, extID: extID, at: s.nowMS()}
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			// Replace any prior head's or older set's clash row on this PR so only the current clash stands.
			if _, err := t.ExecContext(ctx, `DELETE FROM pr_events WHERE pr_id = ? AND kind = 'renumber_clash' AND own = 1 AND ext_id != ?`, pr.ID, extID); err != nil {
				return err
			}
			return s.savePREvents(ctx, t, pr, []prEventRow{row}, project, false)
		}); err != nil {
			s.log.WarnContext(ctx, "record a renumber duplicate-suffix clash", "pr", pr.ID, "err", err)
		}
	}
}

// renumberBase lists the numbered files on the base at tip and, when defTip
// is non-empty (ref.base is not the repository's default branch), also on the
// default branch at defTip (WP-3033). files is the union of both so
// numbering.Plan places newly numbered files above the max of both; onBase
// tracks files on ref.base and onDefault tracks files on the default branch.
func (s *Service) renumberBase(ctx context.Context, rt *renumberTools, ref lineRef, tip, defBranch, defTip string, pats []string) (files []string, onBase, onDefault map[string]bool, err error) {
	onBase = map[string]bool{}
	dirs := uniqueDirs(pats)
	for _, d := range dirs {
		listed, err := rt.ls.DirAt(ctx, rt.f, ref.repo, d, tip)
		if err != nil {
			s.log.WarnContext(ctx, "renumber: list a directory on the base", "repo", ref.repo, "dir", d, "err", err)
			return nil, nil, nil, err
		}
		for _, p := range listed {
			if matchesAny(pats, p) && !onBase[p] {
				onBase[p] = true
				files = append(files, p)
			}
		}
	}
	if defTip == "" {
		return files, onBase, nil, nil
	}
	onDefault = map[string]bool{}
	for _, d := range dirs {
		listed, err := rt.ls.DirAt(ctx, rt.f, ref.repo, d, defTip)
		if err != nil {
			s.log.WarnContext(ctx, "renumber: list a directory on the default branch", "repo", ref.repo, "default", defBranch, "dir", d, "err", err)
			return nil, nil, nil, err
		}
		for _, p := range listed {
			if matchesAny(pats, p) && !onDefault[p] {
				onDefault[p] = true
				if !onBase[p] {
					files = append(files, p)
				}
			}
		}
	}
	return files, onBase, onDefault, nil
}

// renumberInputs are the pull requests as the rule sees them. sure is false
// when some pull request's numbers could not be read.
func (s *Service) renumberInputs(ctx context.Context, rt *renumberTools, ref lineRef, pats []string, onBase, onDefault map[string]bool, place map[int64]int, prs []*PullRequest) (in []numbering.PR, byID map[int64]*PullRequest, sure bool) {
	byID = map[int64]*PullRequest{}
	// openPRsOn returns parents before stacked children; track numbered files
	// introduced by each open branch (including inherited ancestor adds) so a
	// stacked child modifying its parent's migration is not misclassified as a
	// duplicate add against main (7262.10).
	addedByHead := map[string]map[string]bool{}
	for _, p := range prs {
		byID[p.ID] = p
		s.loadPRFiles(ctx, p)
		adds, ok := p.files, true
		fromHead := !p.filesKnown
		if fromHead { // a diff too large to list, or one that couldn't be read
			adds, ok = s.renumberHeadFiles(ctx, rt, ref, pats, p)
		}
		if !ok {
			return nil, nil, false
		}
		rp := numbering.PR{ID: p.ID, Number: p.Number, Place: -1, Fixed: renumberSkip(p) != ""}
		if i, ok := place[p.ID]; ok {
			rp.Place = i
		}
		var parentAdds map[string]bool
		if p.BaseRef != ref.base {
			parentAdds = addedByHead[p.BaseRef]
		}
		var diffLoaded bool
		var addedInDiff map[string]bool
		for _, fp := range adds {
			if !matchesAny(pats, fp) {
				continue
			}
			// Already-merged files present on the repository's default branch
			// are immutable: never renumbered or treated as PR additions, even
			// on a stacked PR whose base lags the default branch (WP-3033).
			// When ref.base is the default branch (onDefault == nil), stacked
			// children (p.BaseRef != ref.base) inherit the same protection for
			// files already on ref.base brought in by merging the root base.
			if onDefault[fp] || (strings.TrimPrefix(p.BaseRef, "refs/heads/") != strings.TrimPrefix(ref.base, "refs/heads/") && onBase[fp]) {
				continue
			}
			if parentAdds[fp] {
				// File was introduced by an open stack ancestor (not by p);
				// modifying it in the child is not a duplicate-number add.
				continue
			}
			if !onBase[fp] || fromHead {
				rp.Adds = append(rp.Adds, fp)
				continue
			}
			// Exact-path file also exists on base: include it when the PR
			// added it (not merely modified an existing migration), so
			// numbering.Plan surfaces the vs-base duplicate-suffix clash
			// instead of silently dropping it (WP-2512).
			if !diffLoaded {
				diffLoaded = true
				addedInDiff = s.prAddedFiles(ctx, rt, p)
			}
			if addedInDiff[fp] {
				rp.Adds = append(rp.Adds, fp)
			}
		}
		if p.HeadRef != "" && (len(parentAdds) > 0 || len(rp.Adds) > 0) {
			own := make(map[string]bool, len(parentAdds)+len(rp.Adds))
			for fp := range parentAdds {
				own[fp] = true
			}
			for _, fp := range rp.Adds {
				own[fp] = true
			}
			addedByHead[p.HeadRef] = own
		}
		in = append(in, rp)
	}
	return in, byID, true
}

// prAddedFiles returns the set of file paths added (new file mode / --- /dev/null)
// by pr's diff, falling back to a merge-base directory check if the diff cannot
// be read. Used only when a numbered file in pr also exists on the base tip.
func (s *Service) prAddedFiles(ctx context.Context, rt *renumberTools, p *PullRequest) map[string]bool {
	out := map[string]bool{}
	diff, err := rt.pc.PRDiff(ctx, rt.f, p.Repo, &ForgePR{Number: p.Number, HeadSHA: p.HeadSHA, BaseRef: p.BaseRef, HeadRef: p.HeadRef})
	if err == nil && diff != "" {
		for _, fd := range splitDiff(diff) {
			if strings.Contains(fd.text, "\nnew file mode ") || strings.Contains(fd.text, "\n--- /dev/null\n") {
				out[fd.path] = true
			}
		}
		return out
	}
	mb, err := rt.cl.MergeBase(ctx, rt.f, p.Repo, p.Number)
	if err != nil || mb == "" {
		return out
	}
	for _, fp := range p.files {
		if _, ferr := rt.rd.FileAt(ctx, rt.f, p.Repo, fp, mb); errors.Is(ferr, ErrNotFound) {
			out[fp] = true
		}
	}
	return out
}

// renumberHeadFiles lists the files p adds to the marked directories, for a
// pull request whose changed files are not known: those at its head that its
// merge base doesn't have. A file the base deleted since is at both, so it is
// not counted as the pull request's.
func (s *Service) renumberHeadFiles(ctx context.Context, rt *renumberTools, ref lineRef, pats []string, p *PullRequest) ([]string, bool) {
	mb, err := rt.cl.MergeBase(ctx, rt.f, ref.repo, p.Number)
	if err != nil || mb == "" {
		s.log.WarnContext(ctx, "renumber: read a pull request's merge base", "repo", ref.repo, "number", p.Number, "err", err)
		return nil, false
	}
	var out []string
	for _, d := range uniqueDirs(pats) {
		files, err := rt.ls.DirAt(ctx, rt.f, ref.repo, d, p.HeadSHA)
		if err != nil {
			s.log.WarnContext(ctx, "renumber: list a directory at a pull request's head", "repo", ref.repo, "number", p.Number, "dir", d, "err", err)
			return nil, false
		}
		had, err := rt.ls.DirAt(ctx, rt.f, ref.repo, d, mb)
		if err != nil {
			s.log.WarnContext(ctx, "renumber: list a directory at a pull request's merge base", "repo", ref.repo, "number", p.Number, "dir", d, "err", err)
			return nil, false
		}
		for _, f := range files {
			if !slices.Contains(had, f) {
				out = append(out, f)
			}
		}
	}
	return out, true
}

// renumberCarryAll commits each pull request's moves. complete is false when
// one is to be tried again.
func (s *Service) renumberCarryAll(ctx context.Context, rt *renumberTools, defBranch string, byID map[int64]*PullRequest, in []numbering.PR, moves []numbering.Move) (complete, moved bool) {
	byPR := map[int64][]numbering.Move{}
	var ids []int64
	for _, m := range moves {
		if byPR[m.PR] == nil {
			ids = append(ids, m.PR)
		}
		byPR[m.PR] = append(byPR[m.PR], m)
	}
	complete = true
	for _, id := range ids {
		if ctx.Err() != nil {
			return false, moved
		}
		committed, retry := s.renumberCarry(ctx, rt, defBranch, byID[id], byPR[id])
		if retry {
			complete = false
		}
		if committed && slices.ContainsFunc(in, func(p numbering.PR) bool { return p.ID == id && p.Place >= 0 && p.Place < batchMaxDepth }) {
			moved = true
		}
	}
	return complete, moved
}

func uniqueDirs(pats []string) []string {
	var out []string
	for _, p := range pats {
		if d := path.Dir(p); !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out
}

func renumberReason(m numbering.Move, base string, prev numbering.Move) string {
	switch m.Why {
	case numbering.WhyBase:
		return "its number is not above the highest on " + cmp(base, "the base")
	case numbering.WhyPR:
		return fmt.Sprintf("its number is taken by #%d", m.By)
	case numbering.WhyLine:
		return fmt.Sprintf("#%d is ahead of it in the merge line with a higher number", m.By)
	}
	return "it follows " + path.Base(prev.From) + ", which moved"
}

// renumberSkip says why no commit goes on pr's branch, or "". An unknown head
// repo is treated as a fork's, as the merge policy does (autoArmSkip).
func renumberSkip(pr *PullRequest) string {
	switch {
	case pr == nil:
		return "the pull request is not among the open ones"
	case pr.HeadRef == "" || pr.headRepo == "":
		return "its source repository isn't known (it may be a fork)"
	case !strings.EqualFold(pr.headRepo, pr.Repo):
		return "from a fork (" + forkName(pr.headRepo) + ")"
	case pr.Outside:
		return "from outside: kept from automation until a person approves it"
	case pr.tooLarge:
		return "its diff is too large to find the files that mention the renamed ones"
	}
	return ""
}

// renumberCarry puts one commit on pr's branch that renames moves and the
// files' names where the pull request's other changed files mention them.
// committed says a commit was made; retry that a later pass should try again:
// a fork, or a forge that can't commit, is not.
func (s *Service) renumberCarry(ctx context.Context, rt *renumberTools, defBranch string, pr *PullRequest, moves []numbering.Move) (committed, retry bool) {
	if why := renumberSkip(pr); why != "" {
		if pr != nil {
			s.log.InfoContext(ctx, "renumber: left a pull request alone", "repo", pr.Repo, "number", pr.Number, "why", why)
		}
		return false, false
	}
	// Never push onto a branch riding a live merge-line candidate (WP-ADR152)
	// or while a babysit round is active on it.
	if s.inCandidate(ctx, pr.ID) {
		return false, true
	}
	if running, err := s.roundRunning(ctx, pr.ID); err != nil || running {
		return false, true
	}
	fail := func(what string, err error) (bool, bool) {
		if err == nil {
			err = errors.New("the forge has no such file")
		}
		s.log.WarnContext(ctx, "renumber: a step failed", "step", what, "repo", pr.Repo, "number", pr.Number, "err", err)
		if pr.ArmedAt != nil {
			s.armNote(ctx, pr.ID, fmt.Sprintf("renumbering its files failed (%s: %v); Waypoint will try again", what, err))
		}
		return false, true
	}
	head, err := rt.rd.BranchHead(ctx, rt.f, pr.Repo, pr.HeadRef)
	if err != nil {
		return fail("read the branch", err)
	}
	if !sameSHA(head, pr.HeadSHA) {
		return false, true // pushed to since the plan: the next pass reads the new head
	}
	files, what, err := s.renumberEdits(ctx, rt, pr, moves)
	if err != nil {
		return fail(what, err)
	}
	msg, lines := renumberMessage(renumberBaseLabel(pr.BaseRef, defBranch), moves)
	s.renumberBegin(pr.ID)
	defer s.renumberEnd(pr.ID)
	sha, err := rt.cl.CommitToBranch(ctx, rt.f, pr.Repo, pr.HeadRef, msg, files)
	if err != nil {
		return fail("commit", err)
	}
	s.log.InfoContext(ctx, "renumbered a pull request's files", "repo", pr.Repo, "number", pr.Number, "files", len(moves), "commit", short(sha))
	s.recordRenumber(ctx, pr, sha, strings.Join(lines, "\n"))
	return true, false
}

// renumberBegin, renumberEnd and renumbering track pull requests with an
// in-flight Waypoint renumber commit (from CommitToBranch through
// recordRenumber) so a push webhook beating recordRenumber does not cancel
// audits that the renumber carries (WP-2153).
func (s *Service) renumberBegin(prID int64) {
	s.renumberMu.Lock()
	if s.renumberingPR == nil {
		s.renumberingPR = map[int64]int{}
	}
	s.renumberingPR[prID]++
	s.renumberMu.Unlock()
}

func (s *Service) renumberEnd(prID int64) {
	s.renumberMu.Lock()
	if n := s.renumberingPR[prID] - 1; n <= 0 {
		delete(s.renumberingPR, prID)
	} else {
		s.renumberingPR[prID] = n
	}
	s.renumberMu.Unlock()
}

func (s *Service) renumbering(prID int64) bool {
	s.renumberMu.Lock()
	n := s.renumberingPR[prID]
	s.renumberMu.Unlock()
	return n > 0
}

// renumberEdits are the file changes of the commit: each move, its content
// with the moved names in it replaced, and the other files the pull request
// changed that mention a moved file's name. what names
// the read that failed. Blob ids are read at the planned head, not the
// branch: a push since makes the forge refuse the commit.
func (s *Service) renumberEdits(ctx context.Context, rt *renumberTools, pr *PullRequest, moves []numbering.Move) (files []FileChange, what string, err error) {
	diff, err := rt.pc.PRDiff(ctx, rt.f, pr.Repo, &ForgePR{Number: pr.Number, HeadSHA: pr.HeadSHA, BaseRef: pr.BaseRef, HeadRef: pr.HeadRef})
	if err != nil {
		return nil, "read the diff", err
	}
	touched := map[string]bool{}
	var names []numbering.Rename
	for _, m := range moves {
		names = append(names, numbering.NameChange(m.From, m.To))
	}
	for _, m := range moves {
		touched[m.From], touched[m.To] = true, true
		content, err := rt.rd.FileAt(ctx, rt.f, pr.Repo, m.From, pr.HeadSHA)
		if err != nil {
			return nil, "read " + m.From, err
		}
		blob, err := rt.cm.FileBlobSHA(ctx, rt.f, pr.Repo, m.From, pr.HeadSHA)
		if err != nil || blob == "" {
			return nil, "find " + m.From, err
		}
		if _, err := rt.rd.FileAt(ctx, rt.f, pr.Repo, m.To, pr.HeadSHA); !errors.Is(err, ErrNotFound) {
			return nil, m.To + " is free", errors.Join(errors.New("it exists or couldn't be read"), err)
		}
		files = append(files, FileChange{Path: m.From, BaseSHA: blob, Delete: true}, FileChange{Path: m.To, Content: numbering.ReplaceNames(content, names)})
	}
	for _, fd := range splitDiff(diff) {
		if touched[fd.path] || !slices.ContainsFunc(names, func(r numbering.Rename) bool { return addedMentions(fd.text, r.From) }) {
			continue
		}
		text, err := rt.rd.FileAt(ctx, rt.f, pr.Repo, fd.path, pr.HeadSHA)
		if errors.Is(err, ErrNotFound) {
			continue // deleted by the pull request
		} else if err != nil {
			return nil, "read " + fd.path, err
		}
		if now := numbering.ReplaceNames(text, names); now != text {
			blob, err := rt.cm.FileBlobSHA(ctx, rt.f, pr.Repo, fd.path, pr.HeadSHA)
			if err != nil || blob == "" {
				return nil, "find " + fd.path, err
			}
			files = append(files, FileChange{Path: fd.path, BaseSHA: blob, Content: now})
		}
	}
	return files, "", nil
}

// renumberBaseLabel names the base branch(es) checked by a pass.
func renumberBaseLabel(base, defBranch string) string {
	b := cmp(strings.TrimPrefix(base, "refs/heads/"), "the base")
	d := strings.TrimPrefix(defBranch, "refs/heads/")
	if d != "" && d != b {
		return b + " or " + d
	}
	return b
}

// renumberMessage is the commit message and the history's lines for moves.
func renumberMessage(base string, moves []numbering.Move) (msg string, lines []string) {
	for i, m := range moves {
		prev := m
		if i > 0 {
			prev = moves[i-1]
		}
		lines = append(lines, fmt.Sprintf("%s to %s (%s)", path.Base(m.From), path.Base(m.To), renumberReason(m, base, prev)))
	}
	if len(lines) == 1 {
		return "Merge queue: renumber " + lines[0], lines
	}
	return fmt.Sprintf("Merge queue: renumber %d files\n\n%s", len(lines), strings.Join(lines, "\n")), lines
}

// addedMentions: a line the diff adds names name.
func addedMentions(diff, name string) bool {
	for l := range strings.SplitSeq(diff, "\n") {
		if strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++") && numbering.Mentions(l, name) {
			return true
		}
	}
	return false
}

// recordRenumber says in the pull request's history why its branch moved, and
// carries reviews/audits if the forge's push webhook already arrived before
// this row was written (WP-2088). The pr_events row is written before armNote
// to minimize the webhook race window; if the webhook still won, the
// retroactive branch writes both pull_requests.carried_* and carried
// reviewed_heads rows so queued review runs still carry without re-running.
func (s *Service) recordRenumber(ctx context.Context, pr *PullRequest, sha, body string) {
	project, err := s.attachedProject(ctx, s.db.R, pr.ForgeID, pr.Repo)
	if err != nil {
		if pr.ArmedAt != nil {
			s.armNote(ctx, pr.ID, "renumbered "+strings.ReplaceAll(body, "\n", "; ")+"; waiting for checks")
		}
		return
	}
	// Whether the transaction below finds the push webhook already recorded
	// sha is only known inside it, so the renumbered diff's hash is read after
	// it, for the heads it carried (c7836, c7918).
	retro := false
	row := prEventRow{kind: "renumbered", actor: "Waypoint", bot: true, own: true, sha: sha, body: body, extID: "renumber:" + sha, at: s.nowMS()}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		if err := s.savePREvents(ctx, t, pr, []prEventRow{row}, project, false); err != nil {
			return err
		}
		// If the push webhook beat recordRenumber, carry contentHeadSHA/contentSince
		// and reviewed_heads retroactively so queued reviews and audits don't re-run.
		var h, carried string
		if err := t.QueryRowContext(ctx, `SELECT head_sha, carried_sha FROM pull_requests WHERE id = ?`, pr.ID).Scan(&h, &carried); err == nil && sameSHA(h, sha) && carried == "" {
			_, _, copied, err := s.applyRenumberCarryTx(ctx, t, pr, sha)
			if err != nil {
				return err
			}
			retro = copied
		}
		t.emit(&Event{Kind: EvPRActivity, ProjectID: project, New: row.kind, Data: map[string]any{"pr_id": pr.ID}})
		return nil
	}); err != nil {
		s.log.WarnContext(ctx, "record a renumber in a pull request's history", "pr", pr.ID, "err", err)
	} else if retro {
		s.renumberedHash(ctx, pr, sha)
	}
	if pr.ArmedAt != nil {
		s.armNote(ctx, pr.ID, "renumbered "+strings.ReplaceAll(body, "\n", "; ")+"; waiting for checks")
	}
}

// isRenumberCommitTx reports whether sha is recorded as a Waypoint-authored
// merge-queue renumber commit for prID on queryer q (transaction or read DB).
func isRenumberCommitTx(ctx context.Context, q queryer, prID int64, sha string) bool {
	if prID == 0 || sha == "" {
		return false
	}
	var n int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM pr_events WHERE pr_id = ? AND kind = 'renumbered' AND ext_id = ? AND own = 1`,
		prID, "renumber:"+sha).Scan(&n); err != nil {
		return false
	}
	return n > 0
}

// applyRenumberCarryTx writes pull_requests.carried_* and copies
// reviewed_heads rows from prev.HeadSHA onto sha with an empty diff_hash
// (filled afterward by renumberedHash). Shared between recordRenumber's
// retroactive branch and recordPR's in-transaction guard against the
// carryDecision/recordRenumber interleaving (WP-2153).
func (s *Service) applyRenumberCarryTx(ctx context.Context, t *tx, prev *PullRequest, sha string) (contentSHA string, contentAt int64, copied bool, err error) {
	contentSHA = prev.contentHeadSHA()
	contentAt = prev.UpdatedAt.UnixMilli()
	if ct := prev.contentSince(); ct != nil {
		contentAt = ct.UnixMilli()
	}
	if _, err = t.ExecContext(ctx, `UPDATE pull_requests SET carried_sha = ?, carried_from_sha = ?, carried_at = ? WHERE id = ?`,
		sha, contentSHA, contentAt, prev.ID); err != nil {
		return "", 0, false, err
	}
	rows, err := t.QueryContext(ctx, `SELECT automation_id, diff_hash, summary, content_sha, content_at FROM reviewed_heads WHERE pr_id = ? AND head_sha = ?`,
		prev.ID, prev.HeadSHA)
	if err != nil {
		return "", 0, false, err
	}
	type rh struct {
		aid       int64
		hash, sum string
		csha      string
		cat       int64
	}
	var list []rh
	for rows.Next() {
		var it rh
		if err = rows.Scan(&it.aid, &it.hash, &it.sum, &it.csha, &it.cat); err != nil {
			_ = rows.Close()
			return "", 0, false, err
		}
		list = append(list, it)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return "", 0, false, err
	}
	_ = rows.Close()
	for _, it := range list {
		// No diff hash yet, never the pre-renumber one: renumberedHash
		// fills it in once the transaction is done.
		if _, err = t.ExecContext(ctx, `INSERT OR REPLACE INTO reviewed_heads(pr_id, automation_id, head_sha, diff_hash, summary, content_sha, content_at, carried, from_sha, created_at)
			VALUES (?,?,?,'',?,?,?,1,?,?)`, prev.ID, it.aid, sha, it.sum, cmp(it.csha, contentSHA), it.cat, prev.HeadSHA, s.nowMS()); err != nil {
			return "", 0, false, err
		}
	}
	return contentSHA, contentAt, len(list) > 0, nil
}

// renumberedHash records the renumbered diff's hash on the heads
// recordRenumber carried to sha after the push webhook beat it, so a later
// clean base merge carries too, as it does after carryDecision's renumber
// carry. The diff is read by pull request, so only while the forge has the
// pull request and its diff ref at sha; otherwise the hash stays empty and
// that merge reviews.
func (s *Service) renumberedHash(ctx context.Context, pr *PullRequest, sha string) {
	cl, ok := s.Forges.(ForgePRs)
	if !ok {
		return
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	atSHA := func() bool {
		return s.prDiffAtHead(rctx, cl, f, pr.Repo, pr.Number, pr.BaseRef, sha, true)
	}
	if !atSHA() {
		return
	}
	diff, err := cl.PRDiff(rctx, f, pr.Repo, &ForgePR{Number: pr.Number, HeadSHA: sha, BaseRef: pr.BaseRef, HeadRef: pr.HeadRef})
	if err == nil && !atSHA() {
		err = errors.New("the pull request's head or diff ref moved")
	}
	if err != nil {
		s.log.InfoContext(ctx, "a renumbered head carries without its diff hash", "pr", pr.ID, "head", short(sha), "err", err)
		return
	}
	hash := udiff.ChangeHash(diff)
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE reviewed_heads SET diff_hash = ? WHERE pr_id = ? AND head_sha = ? AND carried = 1 AND from_sha = ? AND diff_hash = ''`,
			hash, pr.ID, sha, pr.HeadSHA)
		return err
	}); err != nil {
		s.log.WarnContext(ctx, "record a renumbered head's diff hash", "pr", pr.ID, "head", short(sha), "err", err)
	}
}
