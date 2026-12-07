package core

import (
	"context"
	"database/sql"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/searchquery"
	"git.jmann.me/claude/waypoint/internal/wql"
)

// SuggestRequest describes a generalized, context-aware suggestion query
// across Waypoint's pickers and dropdowns (WP-840).
type SuggestRequest struct {
	Query   string         `json:"q"`
	Kinds   []string       `json:"kinds,omitempty"` // default ["issue"]; also "design", "glossary", "page"
	Context SuggestContext `json:"context,omitempty"`
	Options SuggestOptions `json:"options,omitempty"`
}

// SuggestContext captures where the user is and what they are linking/picking.
type SuggestContext struct {
	// Project is the current project key. By default this acts as a soft scope:
	// suggestions stay within the project unless the user explicitly searches a
	// different project's key, matches another project's title exactly, or has
	// no in-project matches. Set HardProject to restrict strictly to Project.
	Project            string `json:"project,omitempty"`
	HardProject        bool   `json:"hard_project,omitempty"`
	IncludeSubprojects bool   `json:"include_subprojects,omitempty"`

	// SourceIssue is the issue being edited or linked from (key, e.g. "WP-840").
	SourceIssue string `json:"source_issue,omitempty"`
	// SourceType / SourceID name a non-issue knowledge source (page, design, glossary).
	SourceType string `json:"source_type,omitempty"`
	SourceID   int64  `json:"source_id,omitempty"`

	// Mode selects sensible context defaults for a screen while still honoring
	// explicit options:
	//   "" / "general" — general task/item picker
	//   "relation"     — relating tasks to SourceIssue (excludes already-related,
	//                    demotes 2-hop / children-of-related, suggests similar tasks)
	//   "parent"       — choosing a parent task (hard project, open, excludes self
	//                    and all descendants, prefers epics/stories when empty)
	//   "link"         — knowledge links from SourceType/SourceID (excludes self &
	//                    already-linked for RelationKind, prefers current project)
	//   "time"         — logging time (prefers assigned-to-me & recently updated)
	//   "queue"        — adding work to agent queue (open, not already agent-assigned)
	Mode string `json:"mode,omitempty"`

	// RelationKind / RelationSubkind specify the link/relation being added.
	RelationKind    string `json:"relation_kind,omitempty"`
	RelationSubkind string `json:"relation_subkind,omitempty"`
}

// SuggestOptions tailor filtering and ranking for a specific picker.
type SuggestOptions struct {
	Limit             int      `json:"limit,omitempty"`
	IncludeClosed     bool     `json:"include_closed,omitempty"`
	PreferTypes       []string `json:"prefer_types,omitempty"`
	ExcludeKeys       []string `json:"exclude_keys,omitempty"`
	ExcludeIDs        []int64  `json:"exclude_ids,omitempty"`
	ExcludeAgent      bool     `json:"exclude_agent,omitempty"`
	AllowCrossProject *bool    `json:"allow_cross_project,omitempty"`
	PreferMine        bool     `json:"prefer_mine,omitempty"`
}

// SuggestItem is one ranked suggestion returned by Service.Suggest.
type SuggestItem struct {
	Kind       string  `json:"kind"` // "issue", "design", "glossary", "page"
	ID         int64   `json:"id"`
	Key        string  `json:"key,omitempty"`
	Title      string  `json:"title"`
	ProjectKey string  `json:"project_key,omitempty"`
	State      string  `json:"state,omitempty"`
	Sub        string  `json:"sub,omitempty"`
	Score      float64 `json:"score"`
	Match      string  `json:"match,omitempty"`     // exact_key, key_prefix, exact_title, exact_phrase, exact_word, text, similar, recent
	Reason     string  `json:"reason,omitempty"`    // human-readable context hint
	Proximity  string  `json:"proximity,omitempty"` // "" (novel) or "indirect" (2-hop / child of related)
	Issue      *Issue  `json:"issue,omitempty"`     // populated for Kind == "issue"
}

// SuggestResult is Service.Suggest's response.
type SuggestResult struct {
	Query   string        `json:"query"`
	Items   []SuggestItem `json:"items"`
	Matched int           `json:"matched"`
}

// issueNeighborhood holds the 1-hop excluded set and 2-hop / hierarchy-close
// demoted set for a source issue when suggesting relations or links.
type issueNeighborhood struct {
	directExcluded  map[int64]bool
	indirectDemoted map[int64]string // issue ID -> why it is already closely linked
	descendants     map[int64]bool   // all descendants of source (for cycle prevention)
	ancestors       map[int64]bool   // all ancestors of source
}

// computeIssueNeighborhood loads 1-hop relations, hierarchy, and 2-hop /
// children-of-related neighbors for sourceID using compact indexed SQL queries,
// filtering every anchor through actor visibility so hidden issues never leak
// keys or graph shape.
func (s *Service) computeIssueNeighborhood(ctx context.Context, actor *Actor, sourceID int64, relKind, relSubkind string, includeHierarchyInExclude bool) (*issueNeighborhood, error) {
	nb := &issueNeighborhood{
		directExcluded:  map[int64]bool{sourceID: true},
		indirectDemoted: map[int64]string{},
		descendants:     map[int64]bool{},
		ancestors:       map[int64]bool{},
	}
	if sourceID == 0 {
		return nb, nil
	}

	// 1. Ancestors & descendants of sourceID.
	ancRows, err := s.db.R.QueryContext(ctx, `WITH RECURSIVE anc(id, pid, depth) AS (
		SELECT id, parent_id, 0 FROM issues WHERE id = ?
		UNION ALL SELECT i.id, i.parent_id, a.depth + 1 FROM issues i JOIN anc a ON i.id = a.pid WHERE a.pid IS NOT NULL AND a.depth < 30
	) SELECT id, depth FROM anc WHERE id != ?`, sourceID, sourceID)
	if err != nil {
		return nil, err
	}
	var directParent int64
	if err := scanIDPairs(ancRows, func(id, depth int64) {
		nb.ancestors[id] = true
		if depth == 1 {
			directParent = id
		}
	}); err != nil {
		return nil, err
	}

	descRows, err := s.db.R.QueryContext(ctx, `WITH RECURSIVE desc_tree(id, depth) AS (
		SELECT id, 1 FROM issues WHERE parent_id = ?
		UNION ALL SELECT i.id, d.depth + 1 FROM issues i JOIN desc_tree d ON i.parent_id = d.id WHERE d.depth < 30
	) SELECT id, depth FROM desc_tree`, sourceID)
	if err != nil {
		return nil, err
	}
	var directChildren []int64
	if err := scanIDPairs(descRows, func(id, depth int64) {
		nb.descendants[id] = true
		if depth == 1 {
			directChildren = append(directChildren, id)
		}
	}); err != nil {
		return nil, err
	}

	if includeHierarchyInExclude {
		if directParent != 0 {
			nb.directExcluded[directParent] = true
		}
		for _, cid := range directChildren {
			nb.directExcluded[cid] = true
		}
	}

	// 2. Direct issue_relations (both directions), visibility-filtered per actor.
	// anchors tracks every visible 1-hop neighbor (related issue, parent, child)
	// so we can find 2-hop neighbors and children/ancestors of already-related
	// tasks without ever leaking hidden issue keys into Reason strings.
	anchors := map[int64]string{} // id -> key
	relRows, err := s.db.R.QueryContext(ctx, `
		SELECT r.target_id, i.project_id, p.key || '-' || i.number, r.kind, r.subkind, 0 AS rev
		FROM issue_relations r JOIN issues i ON i.id = r.target_id JOIN projects p ON p.id = i.project_id
		WHERE r.source_id = ?
		UNION ALL
		SELECT r.source_id, i.project_id, p.key || '-' || i.number, r.kind, r.subkind, 1 AS rev
		FROM issue_relations r JOIN issues i ON i.id = r.source_id JOIN projects p ON p.id = i.project_id
		WHERE r.target_id = ?`, sourceID, sourceID)
	if err != nil {
		return nil, err
	}
	type relRec struct {
		oid, pid        int64
		okey, kind, sub string
		rev             int
	}
	var rels []relRec
	for relRows.Next() {
		var r relRec
		if err := relRows.Scan(&r.oid, &r.pid, &r.okey, &r.kind, &r.sub, &r.rev); err != nil {
			relRows.Close()
			return nil, err
		}
		rels = append(rels, r)
	}
	relRows.Close()
	if err := relRows.Err(); err != nil {
		return nil, err
	}
	for _, r := range rels {
		if !s.canSee(ctx, s.db.R, actor, r.oid, r.pid) {
			continue
		}
		anchors[r.oid] = r.okey
		// Compute effective relation kind from source's perspective.
		effKind := r.kind
		if r.rev == 1 {
			switch r.kind {
			case "blocks":
				effKind = "blocked_by"
			case "duplicates":
				effKind = "duplicated_by"
			case "follows":
				effKind = "followed_by"
			case "supersedes":
				effKind = "superseded_by"
			}
		}
		if relKind == "" || relKind == "relates" {
			nb.directExcluded[r.oid] = true
		} else if effKind == relKind && (relSubkind == "" || r.sub == relSubkind) {
			nb.directExcluded[r.oid] = true
		} else {
			// Already linked with a different relation kind: de-prioritize rather
			// than hard-exclude so a person can still upgrade e.g. relates -> blocks.
			nb.indirectDemoted[r.oid] = "Already linked (" + strings.ReplaceAll(effKind, "_", " ") + ")"
		}
	}

	// Also include visible issue<->issue knowledge_links as 1-hop anchors (3072.5).
	klRows, err := s.db.R.QueryContext(ctx, `
		SELECT kl.dst_id, i.project_id, p.key || '-' || i.number, kl.rel
		FROM knowledge_links kl JOIN issues i ON i.id = kl.dst_id JOIN projects p ON p.id = i.project_id
		WHERE kl.src_type = 'issue' AND kl.src_id = ? AND kl.dst_type = 'issue'
		UNION ALL
		SELECT kl.src_id, i.project_id, p.key || '-' || i.number, kl.rel
		FROM knowledge_links kl JOIN issues i ON i.id = kl.src_id JOIN projects p ON p.id = i.project_id
		WHERE kl.dst_type = 'issue' AND kl.dst_id = ? AND kl.src_type = 'issue'`, sourceID, sourceID)
	if err != nil {
		return nil, err
	}
	type klRec struct {
		oid, pid  int64
		okey, rel string
	}
	var kls []klRec
	for klRows.Next() {
		var r klRec
		if err := klRows.Scan(&r.oid, &r.pid, &r.okey, &r.rel); err != nil {
			klRows.Close()
			return nil, err
		}
		kls = append(kls, r)
	}
	klRows.Close()
	if err := klRows.Err(); err != nil {
		return nil, err
	}
	for _, r := range kls {
		if !s.canSee(ctx, s.db.R, actor, r.oid, r.pid) {
			continue
		}
		anchors[r.oid] = r.okey
		if relKind == "" || relKind == "relates" || relKind == r.rel {
			nb.directExcluded[r.oid] = true
		}
	}

	// Add visible direct parent & children to anchor lookup for sibling / grandchild demotion.
	var hierIDs []int64
	if directParent != 0 {
		hierIDs = append(hierIDs, directParent)
	}
	hierIDs = append(hierIDs, directChildren...)
	if len(hierIDs) > 0 {
		hRows, err := s.db.R.QueryContext(ctx, `SELECT i.id, i.project_id, p.key || '-' || i.number FROM issues i JOIN projects p ON p.id = i.project_id WHERE i.id IN `+jsonIDSet, jsonIDs(hierIDs))
		if err != nil {
			return nil, err
		}
		type hRec struct {
			id, pid int64
			key     string
		}
		var hrs []hRec
		for hRows.Next() {
			var r hRec
			if err := hRows.Scan(&r.id, &r.pid, &r.key); err != nil {
				hRows.Close()
				return nil, err
			}
			hrs = append(hrs, r)
		}
		hRows.Close()
		if err := hRows.Err(); err != nil {
			return nil, err
		}
		for _, r := range hrs {
			if !s.canSee(ctx, s.db.R, actor, r.id, r.pid) {
				continue
			}
			if _, exists := anchors[r.id]; !exists {
				anchors[r.id] = r.key
			}
		}
	}

	if len(anchors) == 0 {
		return nb, nil
	}
	anchorIDs := make([]int64, 0, len(anchors))
	for id := range anchors {
		anchorIDs = append(anchorIDs, id)
	}

	markIndirect := func(id int64, reason string) {
		if id == sourceID || nb.directExcluded[id] {
			return
		}
		if _, already := nb.indirectDemoted[id]; !already {
			nb.indirectDemoted[id] = reason
		}
	}

	// Higher ancestors & deeper descendants of sourceID itself.
	for id := range nb.ancestors {
		markIndirect(id, "Ancestor task")
	}
	for id := range nb.descendants {
		markIndirect(id, "Descendant task")
	}

	// 3. Children (up to 2 levels deep) and parents of every anchor. Id lists
	// are bound as one JSON array, so a heavily linked issue never runs into
	// SQLite's bind-variable limit, and a failed query is an error rather than
	// silently dropped demotions (3091.5).
	anchorSet := jsonIDs(anchorIDs)
	childRows, err := s.db.R.QueryContext(ctx, `SELECT id, parent_id FROM issues WHERE parent_id IN `+jsonIDSet, anchorSet)
	if err != nil {
		return nil, err
	}
	var lvl1 []int64
	lvl1Anchor := map[int64]int64{}
	if err := scanIDPairs(childRows, func(cid, pid int64) {
		if cid == sourceID {
			return
		}
		if pid == directParent {
			markIndirect(cid, "Sibling under "+anchors[pid])
		} else {
			markIndirect(cid, "Subtask of "+anchors[pid])
		}
		lvl1 = append(lvl1, cid)
		lvl1Anchor[cid] = pid
	}); err != nil {
		return nil, err
	}
	// Grandchildren of already-related epics/stories.
	if len(lvl1) > 0 {
		gcRows, err := s.db.R.QueryContext(ctx, `SELECT id, parent_id FROM issues WHERE parent_id IN `+jsonIDSet, jsonIDs(lvl1))
		if err != nil {
			return nil, err
		}
		if err := scanIDPairs(gcRows, func(gcid, pid int64) {
			if aid, ok := lvl1Anchor[pid]; ok {
				markIndirect(gcid, "Under "+anchors[aid])
			}
		}); err != nil {
			return nil, err
		}
	}

	// Parents of already-related tasks (e.g. epic of a related subtask).
	parRows, err := s.db.R.QueryContext(ctx, `SELECT id, parent_id FROM issues WHERE id IN `+jsonIDSet+` AND parent_id IS NOT NULL`, anchorSet)
	if err != nil {
		return nil, err
	}
	if err := scanIDPairs(parRows, func(aid, pid int64) {
		markIndirect(pid, "Parent of "+anchors[aid])
	}); err != nil {
		return nil, err
	}

	// 4. 2-hop related issues: issues directly related to any anchor via
	//    issue_relations OR issue<->issue knowledge_links (3033.15).
	hopRows, err := s.db.R.QueryContext(ctx, `
		SELECT target_id, source_id FROM issue_relations WHERE source_id IN `+jsonIDSet+`
		UNION ALL
		SELECT source_id, target_id FROM issue_relations WHERE target_id IN `+jsonIDSet+`
		UNION ALL
		SELECT dst_id, src_id FROM knowledge_links WHERE src_type = 'issue' AND dst_type = 'issue' AND dst_id IS NOT NULL AND src_id IN `+jsonIDSet+`
		UNION ALL
		SELECT src_id, dst_id FROM knowledge_links WHERE src_type = 'issue' AND dst_type = 'issue' AND src_id IS NOT NULL AND dst_id IN `+jsonIDSet, anchorSet, anchorSet, anchorSet, anchorSet)
	if err != nil {
		return nil, err
	}
	if err := scanIDPairs(hopRows, func(otherID, viaID int64) {
		if key, ok := anchors[viaID]; ok {
			markIndirect(otherID, "Related to "+key)
		}
	}); err != nil {
		return nil, err
	}

	return nb, nil
}

// Suggest returns context-ranked suggestions across one or more entity kinds
// using the unified searchquery engine, project affinity, and graph-proximity
// exclusions/demotions (WP-840).
func (s *Service) Suggest(ctx context.Context, actor *Actor, req SuggestRequest) (*SuggestResult, error) {
	if actor == nil || actor.User == nil {
		return nil, ErrUnauthorized
	}
	req.Query = strings.TrimSpace(req.Query)
	mode := strings.ToLower(strings.TrimSpace(req.Context.Mode))
	limit := req.Options.Limit
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 100)

	// Normalize requested kinds (default: issue).
	var kinds []string
	if len(req.Kinds) == 0 {
		if mode == "link" {
			kinds = []string{KIssue, KDesign, KGlossary, KPage}
		} else {
			kinds = []string{KIssue}
		}
	} else {
		for _, raw := range req.Kinds {
			for _, part := range strings.Split(raw, ",") {
				k := strings.ToLower(strings.TrimSpace(part))
				switch k {
				case "", "all":
					continue
				case "issues", "task", "tasks", "issue":
					k = KIssue
				case "designs", "notes", "note", "decisions", "design":
					k = KDesign
				case "terms", "term", "glossary":
					k = KGlossary
				case "pages", "page":
					k = KPage
				default:
					return nil, invalid("suggest kind must be issue, design, glossary or page")
				}
				if !slices.Contains(kinds, k) {
					kinds = append(kinds, k)
				}
			}
		}
		if len(kinds) == 0 {
			kinds = []string{KIssue}
		}
	}

	// Apply mode defaults without clobbering explicit caller overrides.
	if mode == "parent" {
		req.Context.HardProject = true
		if len(req.Options.PreferTypes) == 0 {
			req.Options.PreferTypes = []string{"epic", "story"}
		}
	}
	if mode == "queue" {
		req.Options.ExcludeAgent = true
		if req.Context.Project != "" {
			req.Context.HardProject = true
		}
	}
	if mode == "time" {
		req.Options.PreferMine = true
	}

	// Resolve source issue (if given) WITH viewer access check so hidden issues
	// can never be probed via source_issue, and infer Project when omitted.
	var sourceIssue *Issue
	if req.Context.SourceIssue != "" {
		iss, _, err := s.getIssueFor(ctx, s.db.R, actor, req.Context.SourceIssue, RoleViewer, true)
		if err != nil {
			return nil, err
		}
		sourceIssue = iss
		if req.Context.Project == "" {
			req.Context.Project = iss.ProjectKey
		}
	}

	// Resolve project scope (soft by default, hard if HardProject or AllowCrossProject=false).
	allowCross := !req.Context.HardProject
	if req.Options.AllowCrossProject != nil {
		allowCross = *req.Options.AllowCrossProject && !req.Context.HardProject
	}
	inProject := map[int64]bool{}
	if req.Context.Project != "" {
		if p, err := s.projectByRef(ctx, s.db.R, req.Context.Project); err == nil {
			if req.Context.IncludeSubprojects {
				if sub, err := s.projectSubtree(ctx, p.ID); err == nil {
					for _, id := range sub {
						inProject[id] = true
					}
				}
			}
			inProject[p.ID] = true
		} else if !allowCross {
			return nil, err
		}
	} else if !allowCross {
		// Caller explicitly disallowed cross-project suggestions without naming
		// a project to scope to; fail closed with empty results (3073.3).
		return &SuggestResult{Query: req.Query, Items: []SuggestItem{}}, nil
	}

	var allItems []SuggestItem
	totalMatched := 0

	// Compute existing knowledge links once up front so both issue suggestions
	// (when the source is a page/design/glossary entry, 3033.1) and non-issue
	// knowledge kinds exclude already-linked targets consistently.
	var alreadyLinked map[string]bool
	if mode == "link" || (req.Context.SourceType != "" && req.Context.SourceID > 0) || len(kinds) > 1 || !slices.Contains(kinds, KIssue) {
		var err error
		alreadyLinked, err = s.existingKnowledgeTargets(ctx, actor, req.Context, sourceIssue)
		if err != nil {
			return nil, err
		}
	}

	// Parse as WQL once for the whole Suggest call if req.Query contains valid
	// WQL filters (e.g. "type:bug A/B test"); fall back cleanly to pure
	// searchquery text if WQL rejects an unknown key like "err:timeout" so
	// interactive pickers never error on colons. Both issue and non-issue kinds
	// share textQuery so WQL filter tokens are never sent to design, glossary,
	// or page matchers as literal text (c8577).
	var wqlQ wql.Query
	var useWQL bool
	if req.Query != "" {
		if parsed, err := wql.Parse(req.Query); err == nil && len(parsed.Terms) > 0 {
			// Verify all filter keys compile cleanly before committing to WQL mode.
			if _, cerr := s.compileQuery(ctx, actor, parsed, 0); cerr == nil {
				wqlQ = parsed
				useWQL = true
			}
		}
	}
	textQuery := req.Query
	if useWQL {
		textQuery = wqlQ.RawText
	}

	if slices.Contains(kinds, KIssue) {
		issueLimit := limit
		if len(kinds) > 1 {
			issueLimit = max(limit, 12)
		}
		items, matched, err := s.suggestIssues(ctx, actor, req, wqlQ, useWQL, textQuery, mode, sourceIssue, inProject, allowCross, alreadyLinked, issueLimit)
		if err != nil {
			return nil, err
		}
		allItems = append(allItems, items...)
		totalMatched += matched
	}

	// Non-issue knowledge kinds (used by LinkPicker / multi-kind pickers).
	// When the query is pure WQL issue filters with no free text (e.g.
	// "type:bug"), skip non-issue kinds rather than returning unrelated recent
	// notes; otherwise filter and score them on the same WQL-stripped textQuery
	// as the issue path (c8577).
	otherLimit := max(limit/max(len(kinds), 1), 6)
	if (len(kinds) > 1 || !slices.Contains(kinds, KIssue)) && (!useWQL || textQuery != "") {
		nonIssueReq := req
		nonIssueReq.Query = textQuery
		plan := searchquery.Parse(textQuery)
		for _, k := range kinds {
			if k == KIssue {
				continue
			}
			var items []SuggestItem
			var matched int
			var err error
			switch k {
			case KDesign:
				items, matched, err = s.suggestDesign(ctx, actor, nonIssueReq, plan, inProject, allowCross, alreadyLinked, otherLimit)
			case KGlossary:
				items, matched, err = s.suggestGlossary(ctx, actor, nonIssueReq, plan, inProject, allowCross, alreadyLinked, otherLimit)
			case KPage:
				items, matched, err = s.suggestPages(ctx, actor, nonIssueReq, plan, inProject, allowCross, alreadyLinked, otherLimit)
			}
			if err != nil {
				return nil, err
			}
			allItems = append(allItems, items...)
			totalMatched += matched
		}
	}

	if len(kinds) > 1 {
		sort.SliceStable(allItems, func(a, b int) bool {
			return allItems[a].Score > allItems[b].Score
		})
	}
	if len(allItems) > limit {
		allItems = allItems[:limit]
	}
	if allItems == nil {
		allItems = []SuggestItem{}
	}
	return &SuggestResult{
		Query:   req.Query,
		Items:   allItems,
		Matched: totalMatched,
	}, nil
}

func (s *Service) suggestIssues(
	ctx context.Context,
	actor *Actor,
	req SuggestRequest,
	wqlQ wql.Query,
	useWQL bool,
	textQuery string,
	mode string,
	sourceIssue *Issue,
	inProject map[int64]bool,
	allowCross bool,
	alreadyLinked map[string]bool,
	limit int,
) ([]SuggestItem, int, error) {
	plan := searchquery.Parse(textQuery)

	// Build exclusion & demotion sets from source issue + explicit options.
	excludeIDs := map[int64]bool{}
	for _, id := range req.Options.ExcludeIDs {
		excludeIDs[id] = true
	}
	for _, k := range req.Options.ExcludeKeys {
		if id, err := s.resolveIssueID(ctx, s.db.R, strings.TrimSpace(k)); err == nil {
			excludeIDs[id] = true
		}
	}
	// Exclude issues already linked to a non-issue (or issue) link source (3033.1).
	for k := range alreadyLinked {
		if idStr, ok := strings.CutPrefix(k, KIssue+":"); ok {
			if id, err := strconv.ParseInt(idStr, 10, 64); err == nil && id > 0 {
				excludeIDs[id] = true
			}
		}
	}
	var nb *issueNeighborhood
	if sourceIssue != nil {
		excludeIDs[sourceIssue.ID] = true
		includeHier := mode == "relation" && (req.Context.RelationKind == "" || req.Context.RelationKind == "relates")
		if mode == "relation" || mode == "link" || mode == "parent" {
			var err error
			nb, err = s.computeIssueNeighborhood(ctx, actor, sourceIssue.ID, req.Context.RelationKind, req.Context.RelationSubkind, includeHier)
			if err != nil {
				return nil, 0, err
			}
			switch mode {
			case "parent":
				// Prevent cycles: exclude self and all descendants, but do NOT
				// apply relation-style indirect demotion (ancestors, siblings,
				// and related epics are natural parent choices).
				for id := range nb.descendants {
					excludeIDs[id] = true
				}
				nb.indirectDemoted = nil
			case "relation", "link":
				for id := range nb.directExcluded {
					excludeIDs[id] = true
				}
			}
		}
	}

	// Build base visibility & filter SQL.
	c := &compiled{}
	c.with = `WITH RECURSIVE shared(id, depth) AS (
		SELECT issue_id, 0 FROM issue_shares WHERE user_id = ?
		UNION ALL SELECT x.id, sh.depth + 1 FROM issues x JOIN shared sh ON x.parent_id = sh.id WHERE sh.depth < 50)`
	c.jargs = append(c.jargs, actor.ID())
	switch member, margs := actor.MemberProjects(RoleViewer); {
	case actor.Scope != nil:
		c.add(`i.project_id IN `+member, margs...)
	case !actor.IsAdmin():
		c.add(`(i.project_id IN `+member+` OR i.id IN (SELECT id FROM shared))`, margs...)
	}
	if actor.HidesDrafts() {
		c.add(`i.draft = 0`)
	}
	if len(excludeIDs) > 0 {
		// Every exclusion goes into SQL, however many there are (one JSON bind
		// argument), so excluded rows never take candidate-window slots
		// (3084.1, c8383, 3091.4).
		ex := make([]int64, 0, len(excludeIDs))
		for id := range excludeIDs {
			ex = append(ex, id)
		}
		c.add(`i.id NOT IN `+jsonIDSet, jsonIDs(ex))
	}

	// Status filter: open only unless IncludeClosed, or user typed a query in
	// relation/link/general mode (where closed issues are still findable with a
	// slight open-preference, unless WQL already sets status/is/category).
	strictOpen := !req.Options.IncludeClosed && (req.Query == "" || mode == "parent" || mode == "queue")
	if useWQL && (wqlQ.Has("is") || wqlQ.Has("status") || wqlQ.Has("category") || wqlQ.Has("cat") || wqlQ.Has("resolved")) {
		strictOpen = false
	}
	if strictOpen {
		c.add(`st.category NOT IN ('done', 'canceled')`)
	}
	if req.Options.ExcludeAgent {
		c.add(`NOT (` + sqlDelegated + `)`)
	}

	// Hard project scope, or empty-query soft scope (stay inside project when
	// browsing proactively, except relation mode where high-similarity cross-project
	// candidates are considered via simIndex).
	explicitCrossProject := (plan.Key.Project != "" && req.Context.Project != "" && !strings.EqualFold(plan.Key.Project, req.Context.Project)) ||
		(useWQL && wqlQ.Has("project"))
	if len(inProject) > 0 && (!allowCross || (req.Query == "" && mode != "relation")) {
		pids := make([]int64, 0, len(inProject))
		for id := range inProject {
			pids = append(pids, id)
		}
		c.add(`i.project_id IN (`+idList(len(pids))+`)`, anyIDs(pids)...)
	}

	// Apply WQL boolean expression tree (identical to Service.Search) when
	// WQL filter terms are present, extracting top-level pure-text subtrees
	// into plan for key/prefix/FTS scoring while compiling OR/NOT/term subtrees
	// via compileExpr.
	applyTextFilter := textQuery != ""
	if useWQL && wqlQ.Expr != nil {
		loc := s.actorLocation(actor)
		now := s.now().In(loc)
		today := now.Format(dateLayout)
		parts := []wql.Expr{wqlQ.Expr}
		if and, ok := wqlQ.Expr.(*wql.AndExpr); ok {
			parts = and.Children
		}
		var pureTextNodes []searchquery.Node
		for _, part := range parts {
			if sqNode, ok := s.wqlToPureTextNode(part); ok {
				pureTextNodes = append(pureTextNodes, sqNode)
				continue
			}
			cond, args, err := s.compileExpr(ctx, actor, part, now, today, loc)
			if err != nil {
				return nil, 0, err
			}
			if cond != "" {
				c.add(cond, args...)
			}
		}
		if len(pureTextNodes) > 0 {
			var root searchquery.Node
			if len(pureTextNodes) == 1 {
				root = pureTextNodes[0]
			} else {
				root = &searchquery.And{Children: pureTextNodes}
			}
			plan = searchquery.FromExpr(wqlQ.RawText, root)
			applyTextFilter = true
		} else {
			// All text (if any) was inside a compound OR/NOT expression already
			// compiled by compileExpr (e.g. `type:bug OR login`).
			applyTextFilter = false
		}
	}

	// Apply text / key / prefix / number / FTS matching.
	var exactKeyID int64
	bmExpr := "0.0"
	if applyTextFilter {
		if plan.Key.FullKey != "" {
			if id, err := s.resolveIssueID(ctx, s.db.R, plan.Key.FullKey); err == nil {
				var resolvedPID int64
				if s.db.R.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE id = ?`, id).Scan(&resolvedPID) == nil &&
					s.canSee(ctx, s.db.R, actor, id, resolvedPID) {
					exactKeyID = id
					// Only mark explicitCrossProject if the resolved visible issue is
					// actually outside the current project (e.g. OTHER-42 or a moved
					// alias, 3010.13, c8397).
					if len(inProject) > 0 && !inProject[resolvedPID] {
						explicitCrossProject = true
					}
				}
			}
		}
		var matchOr []string
		var matchArgs []any
		if exactKeyID != 0 {
			matchOr = append(matchOr, `i.id = ?`)
			matchArgs = append(matchArgs, exactKeyID)
		}
		if plan.Key.PrefixKey != "" {
			esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(plan.Key.PrefixKey)
			matchOr = append(matchOr, `(p.key || '-' || i.number) LIKE ? ESCAPE '\' COLLATE NOCASE`)
			matchArgs = append(matchArgs, esc+"%")
		}
		if plan.Key.Number > 0 && plan.Key.Project == "" {
			matchOr = append(matchOr, `i.number = ?`, `CAST(i.number AS TEXT) LIKE ?`)
			matchArgs = append(matchArgs, plan.Key.Number, strconv.Itoa(plan.Key.Number)+"%")
		}
		switch {
		case plan.FTSMatch != "":
			c.joins += ` LEFT JOIN (SELECT rowid AS rid, bm25(issue_search, 10.0, 5.0, 1.0) AS score FROM issue_search WHERE issue_search MATCH ?) f ON f.rid = i.id`
			c.jargs = append(c.jargs, plan.FTSMatch)
			bmExpr = `coalesce(f.score, 0.0)`
			matchOr = append(matchOr, `f.rid IS NOT NULL`)
		case plan.ExcludeFTS != "":
			c.add(`i.id NOT IN (SELECT rowid FROM issue_search WHERE issue_search MATCH ?)`, plan.ExcludeFTS)
		case plan.NeedsSQLFilter:
			if cond, fa := plan.SQLFilterWithLiteral("issue_search", "i.id", issueLiteralCond); cond != "" {
				matchOr = append(matchOr, cond)
				matchArgs = append(matchArgs, fa...)
				if plan.PositiveFTS != "" {
					c.joins += ` LEFT JOIN (SELECT rowid AS rid, bm25(issue_search, 10.0, 5.0, 1.0) AS score FROM issue_search WHERE issue_search MATCH ?) f ON f.rid = i.id`
					c.jargs = append(c.jargs, plan.PositiveFTS)
					bmExpr = `coalesce(f.score, 0.0)`
				}
			}
		}
		for _, lit := range plan.LiteralRequired {
			c.add(issueLiteralMatchSQL, lit, lit, lit)
		}
		if len(matchOr) > 0 {
			c.add(`(`+strings.Join(matchOr, " OR ")+`)`, matchArgs...)
		} else if plan.ExcludeFTS == "" && len(plan.LiteralRequired) == 0 {
			// Punctuation-only query with no matchable term (e.g. "(", "/", "-"):
			// return no matches rather than dumping the entire open list (3010.7).
			return []SuggestItem{}, 0, nil
		}
	} else if plan.PositiveFTS != "" {
		// Compound WQL OR/NOT containing text (e.g. `type:bug OR login`, 3033.11):
		// compileExpr already filtered rows, so attach PositiveFTS BM25 for ranking.
		c.joins += ` LEFT JOIN (SELECT rowid AS rid, bm25(issue_search, 10.0, 5.0, 1.0) AS score FROM issue_search WHERE issue_search MATCH ?) f ON f.rid = i.id`
		c.jargs = append(c.jargs, plan.PositiveFTS)
		bmExpr = `coalesce(f.score, 0.0)`
	}

	// For relation mode when query is empty, load similarity index before the
	// SQL candidate cut so older high-similarity tasks never fall outside
	// candLimit (3033.13).
	var simIdx *simIndex
	var srcVec map[string]float64
	var topSimIDs []int64
	if mode == "relation" && sourceIssue != nil && textQuery == "" {
		if idx, err := s.similarityIndex(ctx); err == nil && idx != nil {
			simIdx = idx
			srcVec = idx.vector(sourceIssue.Title, sourceIssue.Description)
			for _, m := range idx.related(srcVec, nil, sourceIssue.ID) {
				if excludeIDs[m.id] {
					continue
				}
				topSimIDs = append(topSimIDs, m.id)
				if len(topSimIDs) >= 60 {
					break
				}
			}
		}
	}

	// Build SQL ordering to pull the best candidate window for Go scoring.
	var orderParts []string
	var orderArgs []any
	if textQuery != "" {
		if exactKeyID != 0 {
			orderParts = append(orderParts, `(i.id = ?) DESC`)
			orderArgs = append(orderArgs, exactKeyID)
		}
		if raw := strings.ToLower(plan.RawExact); len(raw) >= 2 {
			orderParts = append(orderParts, `(lower(i.title) = ?) DESC`, `(instr(lower(i.title), ?) > 0) DESC`)
			orderArgs = append(orderArgs, raw, raw)
		}
		if len(inProject) > 0 && !explicitCrossProject {
			pids := make([]int64, 0, len(inProject))
			for id := range inProject {
				pids = append(pids, id)
			}
			orderParts = append(orderParts, `(i.project_id IN (`+idList(len(pids))+`)) DESC`)
			orderArgs = append(orderArgs, anyIDs(pids)...)
		}
		if bmExpr != "0.0" {
			orderParts = append(orderParts, bmExpr+` ASC`)
		}
	} else {
		if len(topSimIDs) > 0 {
			orderParts = append(orderParts, `(i.id IN (`+idList(len(topSimIDs))+`)) DESC`)
			orderArgs = append(orderArgs, anyIDs(topSimIDs)...)
		}
		if len(inProject) > 0 {
			pids := make([]int64, 0, len(inProject))
			for id := range inProject {
				pids = append(pids, id)
			}
			orderParts = append(orderParts, `(i.project_id IN (`+idList(len(pids))+`)) DESC`)
			orderArgs = append(orderArgs, anyIDs(pids)...)
		}
		if req.Options.PreferMine {
			orderParts = append(orderParts, `EXISTS (SELECT 1 FROM issue_assignees ia WHERE ia.issue_id = i.id AND ia.user_id = ?) DESC`)
			orderArgs = append(orderArgs, actor.ID())
		}
		if len(req.Options.PreferTypes) > 0 {
			orderParts = append(orderParts, `(i.type IN (`+placeholders(len(req.Options.PreferTypes))+`)) DESC`)
			for _, tp := range req.Options.PreferTypes {
				orderArgs = append(orderArgs, tp)
			}
		}
	}
	orderParts = append(orderParts, `i.updated_at DESC`, `i.id DESC`)

	base := `FROM issues i
	JOIN projects p ON p.id = i.project_id
	JOIN statuses st ON st.id = i.status_id
	LEFT JOIN sprints sp ON sp.id = i.sprint_id`
	c.joins += ` LEFT JOIN issue_assignees mine ON mine.issue_id = i.id AND mine.user_id = ?`
	c.jargs = append(c.jargs, actor.ID())
	candLimit := max(limit*8, 200)
	candLimit = min(candLimit, 500)
	descCol := `i.description`
	if textQuery != "" {
		// Share searchRerankCap (5000) with Service.Search: scores all typed
		// query matches up to 5000 rows in Go via ScoreCandidate; ultra-broad
		// queries exceeding 5000 matches rely on SQL pre-ordering (exact key,
		// title match, in-project, bm25) to select the 5000 candidates (3084.1,
		// 3088.1). The window reads keys and titles only: descriptions are read
		// just for rows whose body bonus could move them into the first limit
		// (resolveBodyScores), not for every candidate on every keystroke (3091.3).
		candLimit = max(candLimit, searchRerankCap)
		descCol = `''`
	}
	candSQL, candArgs := c.sql(`SELECT i.id, p.key || '-' || i.number, i.title, ` + descCol + `, i.project_id, p.key, i.type, st.category, st.name, i.updated_at, ` + bmExpr + `, mine.user_id IS NOT NULL ` + base)
	candSQL += ` ORDER BY ` + strings.Join(orderParts, ", ") + ` LIMIT ?`
	selectArgs := append(append(candArgs, orderArgs...), candLimit)

	rows, err := s.db.R.QueryContext(ctx, candSQL, selectArgs...)
	if err != nil {
		return nil, 0, err
	}

	preferType := map[string]bool{}
	for _, tp := range req.Options.PreferTypes {
		preferType[strings.ToLower(tp)] = true
	}

	type scoredCand struct {
		id         int64
		key        string
		title      string
		projID     int64
		projKey    string
		state      string
		sub        string
		score      float64
		match      string
		reason     string
		proximity  string
		inProj     bool
		exactCross bool
		updated    int64
		// Text queries: what ScoreCandidate needs again once the body is read,
		// and the steps that turn its score into sc (see final).
		bm        float64
		keyFloor  bool
		inProjAdd float64
		crossMul  float64
		openAdd   float64
		demote    bool
		hi        float64
	}
	// final turns a ScoreCandidate score into the candidate's ranking score.
	// It only adds, multiplies by positive factors and takes a floor, so a
	// higher ScoreCandidate score never gives a lower final score.
	final := func(c *scoredCand, x float64) float64 {
		if c.keyFloor {
			x = max(x, 1000)
		}
		x = x*c.crossMul + c.inProjAdd + c.openAdd
		if c.demote {
			x = x*0.35 - 50.0
		}
		return x
	}
	maxBody := plan.MaxBodyBonus()
	var list []scoredCand
	inProjCount := 0

	for rows.Next() {
		var id, pid, updated int64
		var key, title, desc, projKey, typ, stCat, stName string
		var bm float64
		var assignedToMe bool
		if err := rows.Scan(&id, &key, &title, &desc, &pid, &projKey, &typ, &stCat, &stName, &updated, &bm, &assignedToMe); err != nil {
			rows.Close()
			return nil, 0, err
		}
		if excludeIDs[id] {
			continue
		}
		isInProj := len(inProject) == 0 || inProject[pid]
		open := stCat != "done" && stCat != "canceled"

		var sc float64
		var matchKind string
		var reason string
		var exactCross bool
		cand := scoredCand{bm: bm, crossMul: 1}

		if textQuery != "" {
			// Scored on key and title (desc is '' here); the body can only add
			// up to maxBody, applied below for the rows where it matters.
			cs := searchquery.ScoreCandidate(plan, key, title, desc, bm)
			if exactKeyID != 0 && id == exactKeyID && cs.Score < 1000 {
				cs = searchquery.CandidateScore{Score: 1000, Tier: searchquery.MatchExactKey}
				cand.keyFloor = true
			}
			sc = cs.Score
			matchKind = string(cs.Tier)
			// Cross-project escape hatch applies ONLY on an explicit project-prefixed
			// key/prefix (e.g. OTHER-840, OTHER-84) or exact title match — NEVER on a
			// bare number like "840" when working inside a project (3010.2).
			hasExplicitKeyPrefix := plan.Key.Project != "" || (exactKeyID != 0 && id == exactKeyID)
			if cs.Tier == searchquery.MatchExactTitle ||
				((cs.Tier == searchquery.MatchExactKey || cs.Tier == searchquery.MatchKeyPrefix) && hasExplicitKeyPrefix) {
				exactCross = true
			}
			// Strong project affinity when working in a project.
			if len(inProject) > 0 && !explicitCrossProject {
				if isInProj {
					cand.inProjAdd = 95
				} else if !exactCross {
					cand.crossMul = 0.55
				}
			}
			if open {
				cand.openAdd = 18
			}
			sc = sc*cand.crossMul + cand.inProjAdd + cand.openAdd
		} else {
			// Proactive context scoring (query is empty).
			matchKind = "recent"
			sc = 10.0
			if isInProj {
				sc += 80.0
			}
			if req.Options.PreferMine && assignedToMe {
				sc += 65.0
				reason = "Assigned to you"
			}
			if preferType[strings.ToLower(typ)] {
				if strings.EqualFold(typ, "epic") {
					sc += 55.0
				} else {
					sc += 35.0
				}
			}
			if simIdx != nil && srcVec != nil {
				var cvec map[string]float64
				if d := simIdx.docs[id]; d != nil {
					cvec = d.vec
				} else {
					cvec = simIdx.vector(title, desc)
				}
				sim := cosine(srcVec, cvec)
				if sim >= simLow {
					sc += sim * 180.0
					matchKind = "similar"
					if shared := simIdx.shared(srcVec, cvec); shared != "." {
						reason = "Shares " + shared
					}
				} else if !isInProj {
					// Without a search query, don't suggest low-similarity tasks from other projects.
					continue
				}
				if !isInProj && sim < simHigh {
					continue
				}
			}
		}

		// De-prioritize tasks already closely related (2-hop, children/ancestors
		// of already-related tasks, siblings) unless explicitly searched by exact key.
		var prox string
		if nb != nil {
			if why, demoted := nb.indirectDemoted[id]; demoted {
				prox = "indirect"
				if reason == "" {
					reason = why
				}
				if matchKind != string(searchquery.MatchExactKey) {
					sc = sc*0.35 - 50.0
					cand.demote = true
				}
			}
		}

		if isInProj {
			inProjCount++
		}
		cand.id, cand.key, cand.title, cand.projID, cand.projKey = id, key, title, pid, projKey
		cand.state, cand.sub, cand.score, cand.match = stCat, stName, sc, matchKind
		cand.reason, cand.proximity, cand.inProj = reason, prox, isInProj
		cand.exactCross, cand.updated = exactCross, updated
		if textQuery != "" {
			// keyFloor already applied above, so the bound starts from the
			// unfloored title score plus the body's most.
			cand.hi = final(&cand, searchquery.ScoreCandidate(plan, key, title, "", bm).Score+maxBody)
		}
		list = append(list, cand)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	// Smart cross-project suppression: when working inside a project and NOT
	// explicitly searching another project's key, keep cross-project items only
	// when there is a compelling reason (explicit key/prefix, exact match on the
	// other project's task title, or zero in-project matches).
	if len(inProject) > 0 && !explicitCrossProject && textQuery != "" {
		filtered := make([]scoredCand, 0, len(list))
		for _, c := range list {
			if c.inProj || c.exactCross || inProjCount == 0 {
				filtered = append(filtered, c)
			}
		}
		list = filtered
	}

	if textQuery != "" && maxBody > 0 {
		ranked := make([]bodyRanked, len(list))
		for i := range list {
			ranked[i] = bodyRanked{id: list[i].id, lo: list[i].score, hi: list[i].hi, updated: list[i].updated}
		}
		if err := resolveBodyScores(ranked, limit, s.issueDescriptions(ctx), func(i int, body string) float64 {
			c := &list[i]
			return final(c, searchquery.ScoreCandidate(plan, c.key, c.title, body, c.bm).Score)
		}); err != nil {
			return nil, 0, err
		}
		for i := range list {
			list[i].score = ranked[i].score
		}
	}

	sort.SliceStable(list, func(a, b int) bool {
		if list[a].score != list[b].score {
			return list[a].score > list[b].score
		}
		if list[a].updated != list[b].updated {
			return list[a].updated > list[b].updated
		}
		return list[a].id > list[b].id
	})

	matched := len(list)
	if len(list) > limit {
		list = list[:limit]
	}
	ids := make([]int64, len(list))
	for i, c := range list {
		ids[i] = c.id
	}
	issues, err := s.issuesByIDs(ctx, ids, false)
	if err != nil {
		return nil, 0, err
	}
	if len(issues) > 0 {
		if err := s.listExtras(ctx, actor, issues); err != nil {
			return nil, 0, err
		}
	}
	byID := make(map[int64]*Issue, len(issues))
	for _, iss := range issues {
		byID[iss.ID] = iss
	}
	out := make([]SuggestItem, 0, len(list))
	for _, c := range list {
		out = append(out, SuggestItem{
			Kind:       KIssue,
			ID:         c.id,
			Key:        c.key,
			Title:      c.title,
			ProjectKey: c.projKey,
			State:      c.state,
			Sub:        c.sub,
			Score:      math.Round(c.score*100) / 100,
			Match:      c.match,
			Reason:     c.reason,
			Proximity:  c.proximity,
			Issue:      byID[c.id],
		})
	}
	return out, matched, nil
}

func (s *Service) existingKnowledgeTargets(ctx context.Context, actor *Actor, sc SuggestContext, sourceIssue *Issue) (map[string]bool, error) {
	out := map[string]bool{}
	srcType := sc.SourceType
	srcID := sc.SourceID
	if srcType == "" && sourceIssue != nil {
		srcType, srcID = KIssue, sourceIssue.ID
	}
	if srcType == "" || srcID == 0 {
		return out, nil
	}
	// Verify actor can read the source item before querying its knowledge_links
	// so callers cannot probe links of hidden items via source_type/source_id.
	switch srcType {
	case KIssue:
		if sourceIssue == nil || sourceIssue.ID != srcID {
			var pid int64
			if err := s.db.R.QueryRowContext(ctx, `SELECT project_id FROM issues WHERE id = ?`, srcID).Scan(&pid); err != nil {
				return out, nil
			}
			if !s.canSee(ctx, s.db.R, actor, srcID, pid) {
				return out, nil
			}
		}
	case KDesign:
		if _, err := s.GetDesign(ctx, actor, srcID); err != nil {
			return out, nil
		}
	case KPage:
		if _, err := s.GetPage(ctx, actor, srcID); err != nil {
			return out, nil
		}
	case KGlossary:
		if _, err := s.GetGlossary(ctx, actor, srcID); err != nil {
			return out, nil
		}
	default:
		return out, nil
	}
	out[srcType+":"+strconv.FormatInt(srcID, 10)] = true
	query := `SELECT dst_type, dst_id FROM knowledge_links WHERE src_type = ? AND src_id = ? AND dst_id IS NOT NULL`
	args := []any{srcType, srcID}
	if sc.RelationKind != "" {
		query += ` AND rel = ?`
		args = append(args, sc.RelationKind)
	}
	query += ` UNION SELECT src_type, src_id FROM knowledge_links WHERE dst_type = ? AND dst_id = ? AND src_id IS NOT NULL`
	args = append(args, srcType, srcID)
	if sc.RelationKind != "" {
		query += ` AND rel = ?`
		args = append(args, sc.RelationKind)
	}
	rows, err := s.db.R.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var dt string
		var did int64
		if err := rows.Scan(&dt, &did); err != nil {
			return nil, err
		}
		out[dt+":"+strconv.FormatInt(did, 10)] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Page<->issue links are stored in page_issues rather than knowledge_links
	// (see Service.AddItemLink); include them so linked pages/issues are excluded too.
	if sc.RelationKind == "" || sc.RelationKind == "relates" {
		switch srcType {
		case KPage:
			piRows, err := s.db.R.QueryContext(ctx, `SELECT issue_id FROM page_issues WHERE page_id = ?`, srcID)
			if err != nil {
				return nil, err
			}
			defer piRows.Close()
			for piRows.Next() {
				var iid int64
				if err := piRows.Scan(&iid); err != nil {
					return nil, err
				}
				out[KIssue+":"+strconv.FormatInt(iid, 10)] = true
			}
			if err := piRows.Err(); err != nil {
				return nil, err
			}
		case KIssue:
			piRows, err := s.db.R.QueryContext(ctx, `SELECT page_id FROM page_issues WHERE issue_id = ?`, srcID)
			if err != nil {
				return nil, err
			}
			defer piRows.Close()
			for piRows.Next() {
				var pid int64
				if err := piRows.Scan(&pid); err != nil {
					return nil, err
				}
				out[KPage+":"+strconv.FormatInt(pid, 10)] = true
			}
			if err := piRows.Err(); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// applyKnowledgeProjectScope applies the same soft project scoping and score
// scale used by suggestIssues to design, glossary, and page suggestions (3010.4).
func applyKnowledgeProjectScope(items []SuggestItem, itemProjIDs map[int64]*int64, inProject map[int64]bool, allowGlobal bool, hasQuery bool) []SuggestItem {
	if len(inProject) == 0 {
		return items
	}
	inCount := 0
	isIn := func(pid *int64) bool {
		if pid == nil {
			return allowGlobal
		}
		return inProject[*pid]
	}
	for i := range items {
		pid := itemProjIDs[items[i].ID]
		in := isIn(pid)
		exactCross := items[i].Match == string(searchquery.MatchExactTitle) || items[i].Match == string(searchquery.MatchExactKey)
		if hasQuery {
			if in {
				if pid != nil {
					items[i].Score += 95
				} else {
					items[i].Score += 45
				}
			} else if !exactCross {
				items[i].Score *= 0.55
			}
		} else if in {
			if pid != nil {
				items[i].Score += 80
			} else {
				items[i].Score += 40
			}
		}
		items[i].Score = math.Round(items[i].Score*100) / 100
		if in {
			inCount++
		}
	}
	if !hasQuery {
		return items
	}
	filtered := make([]SuggestItem, 0, len(items))
	for _, it := range items {
		pid := itemProjIDs[it.ID]
		exactCross := it.Match == string(searchquery.MatchExactTitle) || it.Match == string(searchquery.MatchExactKey)
		if isIn(pid) || exactCross || inCount == 0 {
			filtered = append(filtered, it)
		}
	}
	return filtered
}

func (s *Service) suggestDesign(ctx context.Context, actor *Actor, req SuggestRequest, plan searchquery.Plan, inProject map[int64]bool, allowCross bool, linked map[string]bool, limit int) ([]SuggestItem, int, error) {
	baseQ := DesignQuery{Text: req.Query, Limit: limit * 4}
	if req.Options.IncludeClosed {
		baseQ.Status = "all"
	}
	var notes []*DesignNote
	if len(inProject) > 0 && req.Context.Project != "" && allowCross && req.Query != "" {
		// Fetch in-project candidates first so they are never cut off ahead of
		// project-affinity scoring by cross-project FTS hits (3033.14).
		inQ := baseQ
		inQ.Project = req.Context.Project
		inNotes, err := s.ListDesign(ctx, actor, inQ)
		if err != nil {
			return nil, 0, err
		}
		allNotes, err := s.ListDesign(ctx, actor, baseQ)
		if err != nil {
			return nil, 0, err
		}
		seen := make(map[int64]bool, len(inNotes))
		for _, n := range inNotes {
			seen[n.ID] = true
			notes = append(notes, n)
		}
		for _, n := range allNotes {
			if !seen[n.ID] {
				notes = append(notes, n)
			}
		}
	} else {
		if !allowCross || req.Query == "" {
			baseQ.Project = req.Context.Project
		}
		var err error
		notes, err = s.ListDesign(ctx, actor, baseQ)
		if err != nil {
			return nil, 0, err
		}
	}
	// Fetch clean body text for candidate design notes so ScoreCandidate evaluates
	// exact body phrases/words without FTS snippet truncation or ⟦⟧ markers (3073.2).
	designBody := map[int64]string{}
	if req.Query != "" && len(notes) > 0 {
		ids := make([]int64, 0, len(notes))
		for _, n := range notes {
			ids = append(ids, n.ID)
		}
		// #nosec G202 -- placeholders only
		bRows, err := s.db.R.QueryContext(ctx, `SELECT id, body FROM design_notes WHERE id IN (`+placeholders(len(ids))+`)`, int64Args(ids)...)
		if err != nil {
			return nil, 0, err
		}
		for bRows.Next() {
			var id int64
			var body string
			if err := bRows.Scan(&id, &body); err != nil {
				bRows.Close()
				return nil, 0, err
			}
			designBody[id] = body
		}
		bRows.Close()
		if err := bRows.Err(); err != nil {
			return nil, 0, err
		}
	}
	var out []SuggestItem
	pids := map[int64]*int64{}
	for _, n := range notes {
		if linked[KDesign+":"+strconv.FormatInt(n.ID, 10)] {
			continue
		}
		sc := 10.0
		match := "recent"
		if req.Query != "" {
			cs := searchquery.ScoreCandidate(plan, n.Code, n.Title, designBody[n.ID], 0)
			sc = cs.Score
			match = string(cs.Tier)
		}
		st := n.Status
		if !n.Approved {
			st = "proposed"
		}
		pids[n.ID] = n.ProjectID
		out = append(out, SuggestItem{
			Kind: KDesign, ID: n.ID, Key: n.Code, Title: n.Title,
			ProjectKey: n.ProjectKey, State: st, Sub: n.Kind,
			Score: sc, Match: match,
		})
	}
	out = applyKnowledgeProjectScope(out, pids, inProject, true, req.Query != "")
	sort.SliceStable(out, func(a, b int) bool { return out[a].Score > out[b].Score })
	matched := len(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, matched, nil
}

func (s *Service) suggestGlossary(ctx context.Context, actor *Actor, req SuggestRequest, plan searchquery.Plan, inProject map[int64]bool, allowCross bool, linked map[string]bool, limit int) ([]SuggestItem, int, error) {
	baseQ := GlossaryQuery{Text: req.Query, Limit: limit * 4}
	var entries []*GlossaryEntry
	if len(inProject) > 0 && req.Context.Project != "" && allowCross && req.Query != "" {
		inQ := baseQ
		inQ.Project = req.Context.Project
		inEntries, err := s.ListGlossary(ctx, actor, inQ)
		if err != nil {
			return nil, 0, err
		}
		allEntries, err := s.ListGlossary(ctx, actor, baseQ)
		if err != nil {
			return nil, 0, err
		}
		seen := make(map[int64]bool, len(inEntries))
		for _, e := range inEntries {
			seen[e.ID] = true
			entries = append(entries, e)
		}
		for _, e := range allEntries {
			if !seen[e.ID] {
				entries = append(entries, e)
			}
		}
	} else {
		if !allowCross || req.Query == "" {
			baseQ.Project = req.Context.Project
		}
		var err error
		entries, err = s.ListGlossary(ctx, actor, baseQ)
		if err != nil {
			return nil, 0, err
		}
	}
	var out []SuggestItem
	pids := map[int64]*int64{}
	for _, e := range entries {
		if linked[KGlossary+":"+strconv.FormatInt(e.ID, 10)] {
			continue
		}
		sc := 10.0
		match := "recent"
		if req.Query != "" {
			cs := searchquery.ScoreCandidate(plan, "", e.Term, e.Definition, 0)
			sc = cs.Score
			match = string(cs.Tier)
		}
		pids[e.ID] = e.ProjectID
		out = append(out, SuggestItem{
			Kind: KGlossary, ID: e.ID, Title: e.Term,
			ProjectKey: e.ProjectKey, Sub: strings.Join(e.Aliases, ", "),
			Score: sc, Match: match,
		})
	}
	out = applyKnowledgeProjectScope(out, pids, inProject, true, req.Query != "")
	sort.SliceStable(out, func(a, b int) bool { return out[a].Score > out[b].Score })
	matched := len(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, matched, nil
}

func (s *Service) suggestPages(ctx context.Context, actor *Actor, req SuggestRequest, plan searchquery.Plan, inProject map[int64]bool, allowCross bool, linked map[string]bool, limit int) ([]SuggestItem, int, error) {
	baseQ := PageQuery{Text: req.Query, Limit: limit * 4}
	var pages []*Page
	if len(inProject) > 0 && req.Context.Project != "" && allowCross && req.Query != "" {
		inQ := baseQ
		inQ.Project = req.Context.Project
		inPages, err := s.ListPages(ctx, actor, inQ)
		if err != nil {
			return nil, 0, err
		}
		allPages, err := s.ListPages(ctx, actor, baseQ)
		if err != nil {
			return nil, 0, err
		}
		seen := make(map[int64]bool, len(inPages))
		for _, p := range inPages {
			seen[p.ID] = true
			pages = append(pages, p)
		}
		for _, p := range allPages {
			if !seen[p.ID] {
				pages = append(pages, p)
			}
		}
	} else {
		if !allowCross || req.Query == "" {
			baseQ.Project = req.Context.Project
		}
		var err error
		pages, err = s.ListPages(ctx, actor, baseQ)
		if err != nil {
			return nil, 0, err
		}
	}
	// Fetch clean body text for candidate pages so body-only matches are scored
	// identically to issues and design notes (3072.6).
	pageBody := map[int64]string{}
	if req.Query != "" && len(pages) > 0 {
		ids := make([]int64, 0, len(pages))
		for _, p := range pages {
			ids = append(ids, p.ID)
		}
		// #nosec G202 -- placeholders only
		bRows, err := s.db.R.QueryContext(ctx, `SELECT id, body FROM pages WHERE id IN (`+placeholders(len(ids))+`)`, int64Args(ids)...)
		if err != nil {
			return nil, 0, err
		}
		for bRows.Next() {
			var id int64
			var body string
			if err := bRows.Scan(&id, &body); err != nil {
				bRows.Close()
				return nil, 0, err
			}
			pageBody[id] = body
		}
		bRows.Close()
		if err := bRows.Err(); err != nil {
			return nil, 0, err
		}
	}
	var out []SuggestItem
	pids := map[int64]*int64{}
	for _, p := range pages {
		if linked[KPage+":"+strconv.FormatInt(p.ID, 10)] {
			continue
		}
		sc := 10.0
		match := "recent"
		if req.Query != "" {
			cs := searchquery.ScoreCandidate(plan, p.Code, p.Title, pageBody[p.ID], 0)
			sc = cs.Score
			match = string(cs.Tier)
		}
		pids[p.ID] = p.ProjectID
		out = append(out, SuggestItem{
			Kind: KPage, ID: p.ID, Key: p.Code, Title: p.Title,
			ProjectKey: p.ProjectKey, Sub: p.Category,
			Score: sc, Match: match,
		})
	}
	out = applyKnowledgeProjectScope(out, pids, inProject, true, req.Query != "")
	sort.SliceStable(out, func(a, b int) bool { return out[a].Score > out[b].Score })
	matched := len(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, matched, nil
}

// jsonIDSet is a SQL set over one bound argument made by jsonIDs, so an id
// list of any length uses a single bind variable.
const jsonIDSet = `(SELECT value FROM json_each(?))`

// jsonIDs encodes ids as a JSON array for jsonIDSet.
func jsonIDs(ids []int64) string {
	b := make([]byte, 0, len(ids)*8+2)
	b = append(b, '[')
	for i, id := range ids {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(b, id, 10)
	}
	return string(append(b, ']'))
}

// scanIDPairs reads two integer columns from every row, then closes rows and
// reports any scan or iteration error.
func scanIDPairs(rows *sql.Rows, fn func(a, b int64)) error {
	defer rows.Close()
	for rows.Next() {
		var a, b int64
		if err := rows.Scan(&a, &b); err != nil {
			return err
		}
		fn(a, b)
	}
	return rows.Err()
}
