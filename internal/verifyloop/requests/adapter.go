package requests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/verifyloop"
)

// Adapter implements verifyloop.Adapter, ApplyScriptAdapter, and ActionAdapter
// for Waypoint request inbox triage.
type Adapter struct {
	mu               sync.Mutex
	openList         []map[string]any
	repoMap          map[string]string
	repoSnapshots    map[string]map[string]any
	pullsByRepo      map[string][]map[string]any
	pullsByProject   map[string][]map[string]any
	issuesByKey      map[string]map[string]any
	projectSpec      map[string]projectSpecCache
	projectDecisions map[string][]map[string]any
	designDetails    map[string]string
}

type projectSpecCache struct {
	goals      []map[string]any
	principles []map[string]any
}

// New creates a fresh waypoint-requests Adapter instance.
func New() *Adapter {
	return &Adapter{
		repoSnapshots:    map[string]map[string]any{},
		pullsByRepo:      map[string][]map[string]any{},
		pullsByProject:   map[string][]map[string]any{},
		issuesByKey:      map[string]map[string]any{},
		projectSpec:      map[string]projectSpecCache{},
		projectDecisions: map[string][]map[string]any{},
		designDetails:    map[string]string{},
	}
}

func (a *Adapter) Name() string                                 { return "waypoint-requests" }
func (a *Adapter) KnownBuckets() []string                       { return AllBuckets }
func (a *Adapter) ExternalCloseBucket() string                  { return verifyloop.BucketClosedExternal }
func (a *Adapter) AppliedBucket() string                        { return BucketAppliedDismiss }
func (a *Adapter) EscalatedBucket() string                      { return BucketEscalated }
func (a *Adapter) ResumeStageIDs() []string                     { return []string{"stage3"} }
func (a *Adapter) StateDirSlug(_ verifyloop.AdapterOpts) string { return "" }
func (a *Adapter) GetSourceVersion(it verifyloop.ListedItem) string {
	return it.UpdatedAt
}

func (a *Adapter) InProgressBuckets() []string {
	return []string{
		verifyloop.BucketPending,
		verifyloop.BucketDeferred,
		BucketPendingCrossVerify,
	}
}

func (a *Adapter) BucketTones() map[string]string {
	return map[string]string{
		BucketDeterministicDismiss:      "good",
		BucketVerifiedDismiss:           "good",
		BucketAppliedDismiss:            "good",
		verifyloop.BucketClosedExternal: "muted",
		BucketNeedsHumanRewrite:         "warn",
		BucketAgentCanHandle:            "info",
		BucketKeepNeedsHuman:            "neutral",
		BucketPendingCrossVerify:        "alert",
		BucketEscalated:                 "alert",
		verifyloop.BucketDeferred:       "alert",
		verifyloop.BucketPending:        "muted",
	}
}

func (a *Adapter) ApplyEligibleBuckets(includeDeterministic, includeVerified bool) []string {
	var out []string
	if includeDeterministic {
		out = append(out, BucketDeterministicDismiss)
	}
	if includeVerified {
		out = append(out, BucketVerifiedDismiss)
	}
	return out
}

func (a *Adapter) SummarizeStage0ForDashboard(rec *verifyloop.ItemRecord) any {
	if rec == nil || rec.Stage0 == nil {
		return nil
	}
	s0 := rec.Stage0
	sc, _ := s0["shortCircuit"].(bool)
	var ot any
	if m := mapField(s0, "originTask"); m != nil {
		ot = map[string]any{"key": m["key"], "status": m["status"], "category": m["category"]}
	}
	prs := []map[string]any{}
	for _, p := range mapSliceField(s0, "linkedPRs") {
		prs = append(prs, map[string]any{"repo": p["repo"], "number": p["number"], "state": p["state"]})
	}
	issues := []map[string]any{}
	for _, i := range mapSliceField(s0, "linkedIssues") {
		issues = append(issues, map[string]any{"key": i["key"], "status": i["status"]})
	}
	conflicts := []map[string]any{}
	for _, t := range mapSliceField(s0, "conflictingOrRelatedTasks") {
		conflicts = append(conflicts, map[string]any{"key": t["key"], "status": t["status"]})
	}
	return map[string]any{
		"shortCircuit":              sc,
		"originTask":                ot,
		"linkedPRs":                 prs,
		"linkedIssues":              issues,
		"answeredPrecedents":        len(mapSliceField(s0, "answeredPrecedents")),
		"conflictingOrRelatedTasks": conflicts,
		"safety":                    mapField(s0, "request")["safety"],
	}
}

func (a *Adapter) Stages() []verifyloop.Stage {
	return []verifyloop.Stage{
		{
			ID:              "stage1",
			Kind:            "llm",
			ModelRole:       "investigator",
			WorkspaceAccess: verifyloop.WorkspaceAccessRO,
			ShouldRun: func(rec *verifyloop.ItemRecord, _ map[string]bool, _ verifyloop.Config) bool {
				return rec.Stages["stage1"] == nil &&
					(rec.Bucket == verifyloop.BucketPending || rec.Bucket == verifyloop.BucketDeferred)
			},
			BuildPrompt:       buildStage1Prompt,
			Validate:          ValidateStage1Output,
			ValidateGrounding: ValidateRequestGrounding,
			Resolve: func(rec *verifyloop.ItemRecord, res verifyloop.StageResult, cfg verifyloop.Config) verifyloop.StageDecision {
				return ResolvePostStage1(res, rec, cfg.MaxStageRetries)
			},
		},
		{
			ID:              "stage2",
			Kind:            "llm",
			ModelRole:       "reviewer",
			WorkspaceAccess: verifyloop.WorkspaceAccessRO,
			ShouldRun: func(rec *verifyloop.ItemRecord, _ map[string]bool, _ verifyloop.Config) bool {
				return rec.Stages["stage1"] != nil && rec.Stages["stage1"].OK &&
					rec.Stages["stage2"] == nil &&
					(rec.Bucket == verifyloop.BucketPending || rec.Bucket == verifyloop.BucketDeferred)
			},
			BuildPrompt:       buildStage2Prompt,
			Validate:          ValidateStage2Output,
			ValidateGrounding: ValidateRequestGrounding,
			Resolve: func(rec *verifyloop.ItemRecord, res verifyloop.StageResult, cfg verifyloop.Config) verifyloop.StageDecision {
				return ResolvePostStage2(rec.Stages["stage1"].Value, res, rec, cfg.MaxStageRetries)
			},
		},
		{
			ID:              "stage3",
			Kind:            "llm",
			ModelRole:       "crossVerifier",
			WorkspaceAccess: verifyloop.WorkspaceAccessRO,
			ShouldRun: func(rec *verifyloop.ItemRecord, _ map[string]bool, _ verifyloop.Config) bool {
				return rec.Bucket == BucketPendingCrossVerify
			},
			BuildPrompt:       buildStage3Prompt,
			Validate:          ValidateStage3Output,
			ValidateGrounding: ValidateRequestGrounding,
			Resolve: func(rec *verifyloop.ItemRecord, res verifyloop.StageResult, cfg verifyloop.Config) verifyloop.StageDecision {
				return ResolvePostStage3(rec.Stages["stage1"].Value, res, rec, cfg.MaxStageRetries)
			},
		},
	}
}

func (a *Adapter) lookupIssueLive(ctx context.Context, client *verifyloop.WPClient, issKey string, bypassCache bool) map[string]any {
	key := strings.ToUpper(strings.TrimSpace(issKey))
	if key == "" {
		return nil
	}
	if !bypassCache {
		a.mu.Lock()
		cached, ok := a.issuesByKey[key]
		a.mu.Unlock()
		if ok {
			return cached
		}
	}
	var raw map[string]any
	if err := client.GetJSON(ctx, "/api/v1/issues/"+url.PathEscape(key), &raw); err != nil {
		return nil
	}
	summary := NormalizeIssuePayload(raw, key)
	if summary != nil {
		a.mu.Lock()
		a.issuesByKey[key] = summary
		a.mu.Unlock()
	}
	return summary
}

func (a *Adapter) lookupProjectContext(ctx context.Context, client *verifyloop.WPClient, projectKey string, keywords, citedADRs []string) map[string]any {
	if projectKey == "" || projectKey == "me" {
		return map[string]any{
			"approvedGoals":         []any{},
			"unapprovedSuggestions": []any{},
			"principles":            []any{},
			"totalGoals":            0,
			"relevantDecisions":     []any{},
		}
	}
	pKey := strings.ToUpper(projectKey)

	a.mu.Lock()
	spec, hasSpec := a.projectSpec[pKey]
	rawDecs, hasDecs := a.projectDecisions[pKey]
	a.mu.Unlock()

	if !hasSpec {
		var raw map[string]any
		if err := client.GetJSON(ctx, "/api/v1/spec?project="+url.QueryEscape(pKey), &raw); err == nil {
			spec = projectSpecCache{
				goals:      mapSliceField(raw, "goals"),
				principles: mapSliceField(raw, "principles"),
			}
			a.mu.Lock()
			a.projectSpec[pKey] = spec
			a.mu.Unlock()
		}
	}
	if !hasDecs {
		var decs []map[string]any
		if err := client.GetJSON(ctx, "/api/v1/design?project="+url.QueryEscape(pKey)+"&kind=decision", &decs); err == nil {
			rawDecs = decs
			a.mu.Lock()
			a.projectDecisions[pKey] = decs
			a.mu.Unlock()
		}
	}

	type goalEntry struct {
		overlap  int
		approved bool
		view     map[string]any
	}
	var activeGoals []goalEntry
	for _, g := range spec.goals {
		st := verifyloop.AnyString(g["status"])
		if st == "archived" || st == "superseded" {
			continue
		}
		ov := scoreKeywordOverlap(verifyloop.AnyString(g["title"])+" "+verifyloop.AnyString(g["body"]), keywords)
		approved, _ := g["approved"].(bool)
		maxEx := 180
		if ov > 0 {
			maxEx = 400
		}
		activeGoals = append(activeGoals, goalEntry{
			overlap:  ov,
			approved: approved,
			view: map[string]any{
				"id":            g["id"],
				"title":         cutStr(verifyloop.AnyString(g["title"]), 160),
				"approved":      approved,
				"overlap":       ov,
				"intentExcerpt": collapseWS(verifyloop.AnyString(g["body"]), maxEx),
			},
		})
	}
	sort.SliceStable(activeGoals, func(i, j int) bool {
		return activeGoals[i].overlap > activeGoals[j].overlap
	})

	approvedGoals := []map[string]any{}
	unapprovedSuggestions := []map[string]any{}
	for _, g := range activeGoals {
		if g.approved && len(approvedGoals) < 20 {
			approvedGoals = append(approvedGoals, g.view)
		} else if !g.approved && g.overlap > 0 && len(unapprovedSuggestions) < 5 {
			unapprovedSuggestions = append(unapprovedSuggestions, g.view)
		}
	}

	principles := []map[string]any{}
	for _, p := range spec.principles {
		st := verifyloop.AnyString(p["status"])
		if st == "archived" || st == "superseded" {
			continue
		}
		approved, _ := p["approved"].(bool)
		principles = append(principles, map[string]any{
			"id":          p["id"],
			"title":       cutStr(verifyloop.AnyString(p["title"]), 160),
			"approved":    approved,
			"bodyExcerpt": collapseWS(verifyloop.AnyString(p["body"]), 240),
		})
		if len(principles) >= 12 {
			break
		}
	}

	citedSet := map[string]bool{}
	for _, c := range citedADRs {
		citedSet[strings.ToUpper(c)] = true
	}
	type decEntry struct {
		code     string
		title    string
		approved bool
		cited    bool
		overlap  int
	}
	var matchedDecs []decEntry
	for _, d := range rawDecs {
		if verifyloop.AnyString(d["status"]) != "active" {
			continue
		}
		code := verifyloop.AnyString(d["code"])
		if code == "" {
			code = "#" + verifyloop.AnyString(d["id"])
		}
		cited := citedSet[strings.ToUpper(code)]
		ov := scoreKeywordOverlap(verifyloop.AnyString(d["title"]), keywords)
		if !cited && ov == 0 {
			continue
		}
		approved, _ := d["approved"].(bool)
		matchedDecs = append(matchedDecs, decEntry{
			code:     code,
			title:    cutStr(verifyloop.AnyString(d["title"]), 180),
			approved: approved,
			cited:    cited,
			overlap:  ov,
		})
	}
	sort.SliceStable(matchedDecs, func(i, j int) bool {
		if matchedDecs[i].cited != matchedDecs[j].cited {
			return matchedDecs[i].cited
		}
		if matchedDecs[i].overlap != matchedDecs[j].overlap {
			return matchedDecs[i].overlap > matchedDecs[j].overlap
		}
		return matchedDecs[i].approved && !matchedDecs[j].approved
	})
	if len(matchedDecs) > 12 {
		matchedDecs = matchedDecs[:12]
	}

	relevantDecisions := []map[string]any{}
	bodyFetches := 0
	for _, d := range matchedDecs {
		bodyExcerpt := ""
		if (d.cited || d.overlap >= 2) && bodyFetches < 4 && d.code != "" {
			ck := pKey + ":" + d.code
			a.mu.Lock()
			cached, ok := a.designDetails[ck]
			a.mu.Unlock()
			if !ok {
				var fullNote map[string]any
				if err := client.GetJSON(ctx, fmt.Sprintf("/api/v1/design/%s?project=%s", url.PathEscape(d.code), url.QueryEscape(pKey)), &fullNote); err == nil {
					cached = collapseWS(verifyloop.AnyString(fullNote["body"]), 500)
					a.mu.Lock()
					a.designDetails[ck] = cached
					a.mu.Unlock()
					bodyFetches++
				}
			}
			bodyExcerpt = cached
		}
		row := map[string]any{
			"code":     d.code,
			"title":    d.title,
			"approved": d.approved,
			"cited":    d.cited,
		}
		if bodyExcerpt != "" {
			row["bodyExcerpt"] = bodyExcerpt
		}
		relevantDecisions = append(relevantDecisions, row)
	}

	return map[string]any{
		"approvedGoals":         approvedGoals,
		"unapprovedSuggestions": unapprovedSuggestions,
		"principles":            principles,
		"totalGoals":            len(activeGoals),
		"relevantDecisions":     relevantDecisions,
	}
}

func (a *Adapter) lookupPullLive(ctx context.Context, client *verifyloop.WPClient, wpBin string, pr PRReference, projectKey string, bypassCache bool) (map[string]any, error) {
	var list []map[string]any
	var apiErr error
	if pr.Repo != "" {
		k := strings.ToLower(pr.Repo)
		a.mu.Lock()
		cached, ok := a.pullsByRepo[k]
		a.mu.Unlock()
		if bypassCache || !ok {
			var resp struct {
				Pulls []map[string]any `json:"pulls"`
			}
			if err := client.GetJSON(ctx, "/api/v1/pulls?repo="+url.QueryEscape(pr.Repo)+"&days=365", &resp); err == nil {
				cached = resp.Pulls
				a.mu.Lock()
				a.pullsByRepo[k] = cached
				a.mu.Unlock()
			} else {
				apiErr = err
			}
		}
		list = cached
	} else if pr.Project != "" {
		k := strings.ToUpper(pr.Project)
		a.mu.Lock()
		cached, ok := a.pullsByProject[k]
		a.mu.Unlock()
		if bypassCache || !ok {
			var resp struct {
				Pulls []map[string]any `json:"pulls"`
			}
			if err := client.GetJSON(ctx, "/api/v1/pulls?project="+url.QueryEscape(k)+"&days=365", &resp); err == nil {
				cached = resp.Pulls
				a.mu.Lock()
				a.pullsByProject[k] = cached
				a.mu.Unlock()
			} else {
				apiErr = err
			}
		}
		list = cached
	}

	if apiErr == nil {
		var matches []map[string]any
		for _, p := range list {
			if intField(p, "number") == pr.Number {
				matches = append(matches, p)
			}
		}
		var found map[string]any
		if len(matches) == 1 || (pr.Repo != "" && len(matches) > 0) {
			found = matches[0]
		}
		if found != nil {
			st := prStateOf(found)
			src := found
			if (st == "open" || st == "draft") && verifyloop.AnyString(found["id"]) != "" {
				var detail map[string]any
				if err := client.GetJSON(ctx, "/api/v1/pulls/"+url.PathEscape(verifyloop.AnyString(found["id"])), &detail); err == nil && detail != nil {
					src = detail
				}
			}
			armed, _ := src["armed"].(bool)
			return map[string]any{
				"id":            firstNonEmpty(verifyloop.AnyString(src["id"]), verifyloop.AnyString(found["id"])),
				"repo":          firstNonEmpty(verifyloop.AnyString(src["repo"]), pr.Repo, pr.Project),
				"state":         prStateOf(src),
				"merged_at":     src["merged_at"],
				"closed_at":     src["closed_at"],
				"superseded_at": src["superseded_at"],
				"head_sha":      verifyloop.AnyString(src["head_sha"]),
				"base_ref":      verifyloop.AnyString(src["base_ref"]),
				"head_ref":      verifyloop.AnyString(src["head_ref"]),
				"title":         verifyloop.AnyString(src["title"]),
				"ci":            verifyloop.AnyString(src["ci"]),
				"armed":         armed,
				"shipping":      src["shipping"],
			}, nil
		}
	}

	// CLI fallback honoring resolved Waypoint config env.
	if wpBin == "" {
		wpBin = "wp"
	}
	prArgs := []string{"pr", "show", strconv.Itoa(pr.Number), "--json"}
	if pr.Repo != "" {
		prArgs = append(prArgs, "--repo", pr.Repo)
	}
	pFlag := pr.Project
	if pFlag == "" && projectKey != "" && projectKey != "me" {
		pFlag = projectKey
	}
	if pFlag != "" {
		prArgs = append(prArgs, "-p", pFlag)
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, wpBin, prArgs...) // #nosec G204 -- validated wp binary and structured args
	env := os.Environ()
	if client.Config.Server != "" {
		env = append(env, "WAYPOINT_SERVER="+client.Config.Server)
	}
	if client.Config.Token != "" {
		env = append(env, "WAYPOINT_TOKEN="+client.Config.Token)
	}
	if client.Config.CfgPath != "" {
		env = append(env, "WAYPOINT_CONFIG_DIR="+filepath.Dir(client.Config.CfgPath))
	}
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, err
	}
	return parsed, nil
}

func prStateOf(p map[string]any) string {
	if verifyloop.AnyString(p["merged_at"]) != "" {
		return "merged"
	}
	if verifyloop.AnyString(p["closed_at"]) != "" {
		return "closed"
	}
	return firstNonEmpty(verifyloop.AnyString(p["state"]), "open")
}

// ListItems paginates GET /api/v1/requests?state=open&limit=100.
func (a *Adapter) ListItems(ctx context.Context, cfg verifyloop.Config) ([]verifyloop.ListedItem, error) {
	client, err := verifyloop.NewWPClient(cfg)
	if err != nil {
		return nil, err
	}
	var out []verifyloop.ListedItem
	var openList []map[string]any
	seen := map[string]bool{}
	offset := 0
	for {
		var data struct {
			Requests []map[string]any `json:"requests"`
			Next     int              `json:"next"`
		}
		if err := client.GetJSON(ctx, fmt.Sprintf("/api/v1/requests?state=open&limit=100&offset=%d", offset), &data); err != nil {
			return nil, err
		}
		for _, r := range data.Requests {
			idStr := verifyloop.AnyString(r["id"])
			if seen[idStr] {
				continue
			}
			seen[idStr] = true
			proj := mapField(r, "project")
			projKey := firstNonEmpty(verifyloop.AnyString(proj["key"]), "me")
			code := verifyloop.AnyString(r["code"])
			if code == "" {
				numStr := firstNonEmpty(verifyloop.AnyString(r["number"]), idStr)
				code = "R-" + numStr
			}
			key := code
			if !strings.Contains(code, ":") {
				key = projKey + ":" + code
			}
			rawBody := verifyloop.AnyString(r["body"])
			urlStr := verifyloop.AnyString(r["url"])
			if urlStr == "" {
				urlStr = fmt.Sprintf("%s/requests/%s", client.Config.Server, idStr)
			}
			row := map[string]any{
				"id":                r["id"],
				"key":               key,
				"code":              code,
				"project":           projKey,
				"projectName":       verifyloop.AnyString(proj["name"]),
				"kind":              verifyloop.AnyString(r["kind"]),
				"state":             firstNonEmpty(verifyloop.AnyString(r["state"]), "open"),
				"title":             verifyloop.AnyString(r["title"]),
				"body":              cutStr(rawBody, MaxListBodyChars),
				"bodyTruncated":     len(rawBody) > MaxListBodyChars,
				"url":               urlStr,
				"createdAt":         verifyloop.AnyString(r["created_at"]),
				"updatedAt":         verifyloop.AnyString(r["updated_at"]),
				"agent":             r["agent"],
				"safety":            r["safety"],
				"adversarialReview": r["adversarial_review"],
				"issue":             r["issue"],
				"cells":             r["cells"],
				"files":             r["files"],
				"tool":              r["tool"],
				"questions":         r["questions"],
			}
			openList = append(openList, row)
			out = append(out, verifyloop.ListedItem{
				ID:        r["id"],
				Key:       key,
				Project:   projKey,
				Kind:      verifyloop.AnyString(r["kind"]),
				Title:     verifyloop.AnyString(r["title"]),
				URL:       urlStr,
				CreatedAt: verifyloop.AnyString(r["created_at"]),
				UpdatedAt: verifyloop.AnyString(r["updated_at"]),
				Payload:   row,
			})
		}
		if len(data.Requests) == 0 || data.Next <= offset {
			break
		}
		offset = data.Next
	}
	a.mu.Lock()
	a.openList = openList
	a.mu.Unlock()
	return out, nil
}

// CollectEvidence collects live Stage 0 evidence for one request and evaluates deterministic rules.
func (a *Adapter) CollectEvidence(ctx context.Context, item verifyloop.ListedItem, _ *verifyloop.ItemRecord, cfg verifyloop.Config) (map[string]any, error) {
	client, err := verifyloop.NewWPClient(cfg)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	if a.repoMap == nil {
		a.repoMap = verifyloop.DiscoverLocalRepos(cfg.ProjectsRoot)
	}
	repoMap := a.repoMap
	openList := a.openList
	a.mu.Unlock()

	itemMap, _ := item.Payload.(map[string]any)
	if itemMap == nil {
		itemMap = map[string]any{
			"id":        item.ID,
			"key":       item.Key,
			"project":   item.Project,
			"kind":      item.Kind,
			"title":     item.Title,
			"url":       item.URL,
			"createdAt": item.CreatedAt,
			"updatedAt": item.UpdatedAt,
		}
	}

	var full map[string]any
	if err := client.GetJSON(ctx, "/api/v1/requests/"+url.PathEscape(item.Key)+"?peek=1", &full); err != nil {
		return nil, fmt.Errorf("stage 0 evidence collection failed for %s (GET /api/v1/requests/%s?peek=1): %w", item.Key, url.PathEscape(item.Key), err)
	}
	detail := NormalizeRequestDetail(full, itemMap)

	// Closed externally on Waypoint (Audit #7563.2).
	if st := verifyloop.AnyString(detail["state"]); st != "" && st != "open" {
		reason := fmt.Sprintf("Request is no longer open on Waypoint (state=%s)", st)
		return map[string]any{
			"collectedAt":          time.Now().UTC().Format(time.RFC3339Nano),
			"request":              detail,
			"shortCircuit":         true,
			"deterministicDismiss": false,
			"bucket":               verifyloop.BucketClosedExternal,
			"reason":               reason,
			"finalReason":          reason,
			"ruleId":               nil,
			"reasonCode":           "",
			"readOnlyRepos":        []string{},
			"repoSnapshots":        []any{},
			"meta":                 map[string]any{},
		}, nil
	}

	var textParts []string
	textParts = append(textParts, verifyloop.AnyString(detail["title"]), verifyloop.AnyString(detail["body"]))
	for _, c := range mapSliceField(detail, "cells") {
		textParts = append(textParts, firstNonEmpty(verifyloop.AnyString(c["command"]), verifyloop.AnyString(c["content"])))
	}
	for _, q := range mapSliceField(detail, "questions") {
		var cParts []string
		for _, ch := range mapSliceField(q, "choices") {
			cParts = append(cParts, verifyloop.AnyString(ch["label"])+" "+verifyloop.AnyString(ch["description"]))
		}
		textParts = append(textParts, verifyloop.AnyString(q["question"])+" "+strings.Join(cParts, " "))
	}
	projKey := verifyloop.AnyString(detail["project"])
	refs := ExtractReferences(strings.Join(textParts, "\n"), projKey)
	keywords := ExtractSearchKeywords(verifyloop.AnyString(detail["title"]), verifyloop.AnyString(detail["body"]), 5)

	// 1. Explicit origin task.
	var originTask map[string]any
	if iss := mapField(detail, "issue"); iss != nil {
		if ok := verifyloop.AnyString(iss["key"]); ok != "" {
			originTask = a.lookupIssueLive(ctx, client, ok, false)
		}
	}

	// 2. Linked PRs.
	prCands := map[string]PRReference{}
	var prOrder []string
	addPRCand := func(k string, r PRReference) {
		if _, ok := prCands[k]; !ok {
			prOrder = append(prOrder, k)
			prCands[k] = r
		}
	}
	for _, pr := range refs.PRs {
		if pr.Repo != "" {
			addPRCand(fmt.Sprintf("%s#%d", strings.ToLower(pr.Repo), pr.Number), pr)
		} else {
			addPRCand(fmt.Sprintf("project:%s#%d", pr.Project, pr.Number), pr)
		}
	}
	for _, opr := range mapSliceField(originTask, "linkedPRs") {
		r := verifyloop.AnyString(opr["repo"])
		n := intField(opr, "number")
		if r != "" && n > 0 {
			addPRCand(fmt.Sprintf("%s#%d", strings.ToLower(r), n), PRReference{Repo: r, Number: n})
		}
	}

	totalExtractedPRs := len(prOrder)
	linkedPRs := []map[string]any{}
	repoPaths := map[string]bool{}
	for i, k := range prOrder {
		if i >= 8 {
			break
		}
		pr := prCands[k]
		if pr.Repo != "" {
			if lp := repoMap[strings.ToLower(pr.Repo)]; lp != "" {
				repoPaths[lp] = true
			}
		}
		d, err := a.lookupPullLive(ctx, client, cfg.WPBin, pr, projKey, false)
		if err == nil && d != nil {
			repoName := firstNonEmpty(verifyloop.AnyString(d["repo"]), pr.Repo, pr.Project)
			if lp := repoMap[strings.ToLower(repoName)]; lp != "" {
				repoPaths[lp] = true
			}
			shipping := mapField(d, "shipping")
			holds := mapSliceField(shipping, "holds")
			if len(holds) > 6 {
				holds = holds[:6]
			}
			failedChecks := []map[string]any{}
			for _, c := range mapSliceField(shipping, "checks") {
				cs := verifyloop.AnyString(c["state"])
				if cs == "failed" || cs == "failure" || cs == "error" {
					failedChecks = append(failedChecks, map[string]any{
						"name":        c["name"],
						"state":       cs,
						"description": cutStr(verifyloop.AnyString(c["description"]), 200),
					})
				}
			}
			armed, _ := d["armed"].(bool)
			linkedPRs = append(linkedPRs, map[string]any{
				"repo":         repoName,
				"number":       pr.Number,
				"title":        cutStr(verifyloop.AnyString(d["title"]), 140),
				"state":        prStateOf(d),
				"mergedAt":     d["merged_at"],
				"closedAt":     d["closed_at"],
				"supersededAt": d["superseded_at"],
				"ci":           verifyloop.AnyString(d["ci"]),
				"headSha":      cutStr(verifyloop.AnyString(d["head_sha"]), 10),
				"baseRef":      verifyloop.AnyString(d["base_ref"]),
				"headRef":      verifyloop.AnyString(d["head_ref"]),
				"armed":        armed,
				"holds":        holds,
				"failedChecks": failedChecks,
			})
		} else {
			errMsg := ""
			if err != nil {
				errMsg = cutStr(err.Error(), 240)
			}
			linkedPRs = append(linkedPRs, map[string]any{
				"repo":   firstNonEmpty(pr.Repo, pr.Project),
				"number": pr.Number,
				"state":  "unknown",
				"error":  errMsg,
			})
		}
	}

	// 3. Linked issues.
	linkedIssues := []map[string]any{}
	for i, issKey := range refs.Issues {
		if i >= 8 {
			break
		}
		if originTask != nil && strings.EqualFold(issKey, verifyloop.AnyString(originTask["key"])) {
			continue
		}
		if info := a.lookupIssueLive(ctx, client, issKey, false); info != nil {
			linkedIssues = append(linkedIssues, info)
		}
	}

	// 4. Project context.
	projectContext := a.lookupProjectContext(ctx, client, projKey, keywords, refs.ADRs)

	// 5. Answered precedents.
	answeredPrecedents := []map[string]any{}
	{
		qs := url.Values{
			"answered_only": {"1"},
			"title":         {cutStr(verifyloop.AnyString(detail["title"]), 160)},
		}
		if b := verifyloop.AnyString(detail["body"]); b != "" {
			qs.Set("body", cutStr(b, 400))
		}
		if qsList := mapSliceField(detail, "questions"); len(qsList) > 0 {
			if q0 := verifyloop.AnyString(qsList[0]["question"]); q0 != "" {
				qs.Set("question", cutStr(q0, 240))
			}
		}
		if projKey != "" && projKey != "me" {
			qs.Set("project", projKey)
		}
		if originTask != nil {
			if ok := verifyloop.AnyString(originTask["key"]); ok != "" {
				qs.Set("issue", ok)
			}
		}
		var prec struct {
			Hits []map[string]any `json:"hits"`
		}
		if err := client.GetJSON(ctx, "/api/v1/requests/precedent?"+qs.Encode(), &prec); err == nil {
			for i, h := range prec.Hits {
				if i >= 5 {
					break
				}
				answeredPrecedents = append(answeredPrecedents, map[string]any{
					"kind":    firstNonEmpty(verifyloop.AnyString(h["kind"]), "answered_request"),
					"ref":     firstNonEmpty(verifyloop.AnyString(h["ref"]), "R-"+verifyloop.AnyString(h["id"])),
					"title":   cutStr(verifyloop.AnyString(h["title"]), 140),
					"summary": cutStr(verifyloop.AnyString(h["summary"]), 240),
					"state":   firstNonEmpty(verifyloop.AnyString(h["state"]), "answered"),
					"score":   h["score"],
				})
			}
		}
	}

	// 6. Conflicting or related tasks (open AND completed via archived=1).
	conflictingTasks := []map[string]any{}
	if projKey != "" && projKey != "me" && len(keywords) > 0 {
		qTerms := keywords
		if len(qTerms) > 3 {
			qTerms = qTerms[:3]
		}
		var searchRes struct {
			Groups []struct {
				Kind string           `json:"kind"`
				Hits []map[string]any `json:"hits"`
			} `json:"groups"`
		}
		if err := client.GetJSON(ctx, fmt.Sprintf("/api/v1/search/all?q=%s&project=%s&kinds=issue&archived=1",
			url.QueryEscape(strings.Join(qTerms, " ")), url.QueryEscape(projKey)), &searchRes); err == nil {
			alreadyKnown := map[string]bool{}
			if originTask != nil {
				alreadyKnown[strings.ToUpper(verifyloop.AnyString(originTask["key"]))] = true
			}
			for _, li := range linkedIssues {
				alreadyKnown[strings.ToUpper(verifyloop.AnyString(li["key"]))] = true
			}
			for _, g := range searchRes.Groups {
				if g.Kind != "issue" {
					continue
				}
				for _, h := range g.Hits {
					hk := strings.ToUpper(verifyloop.AnyString(h["key"]))
					if hk == "" || alreadyKnown[hk] {
						continue
					}
					if info := a.lookupIssueLive(ctx, client, hk, false); info != nil {
						lprs := mapSliceField(info, "linkedPRs")
						if len(lprs) > 3 {
							lprs = lprs[:3]
						}
						conflictingTasks = append(conflictingTasks, map[string]any{
							"key":        info["key"],
							"status":     info["status"],
							"category":   info["category"],
							"title":      info["title"],
							"resolvedAt": info["resolvedAt"],
							"linkedPRs":  lprs,
						})
						if len(conflictingTasks) >= 6 {
							break
						}
					}
				}
			}
		}
	}

	projName := strings.ToLower(verifyloop.AnyString(detail["projectName"]))
	if projName != "" {
		for slug, lp := range repoMap {
			if strings.HasSuffix(slug, "/"+projName) {
				repoPaths[lp] = true
			}
		}
	}

	relatedOpen := []map[string]any{}
	detailKey := verifyloop.AnyString(detail["key"])
	for _, other := range openList {
		if verifyloop.AnyString(other["key"]) == detailKey || verifyloop.AnyString(other["project"]) != projKey {
			continue
		}
		oTitle := verifyloop.AnyString(other["title"])
		oBody := verifyloop.AnyString(other["body"])
		matched := false
		for _, pr := range refs.PRs {
			if mentionsPRNumber(oTitle, pr.Number) || strings.Contains(oBody, fmt.Sprintf("/pulls/%d", pr.Number)) {
				matched = true
				break
			}
		}
		if !matched {
			for _, iss := range refs.Issues {
				if strings.Contains(oTitle, iss) || strings.Contains(oBody, iss) {
					matched = true
					break
				}
			}
		}
		if !matched && originTask != nil {
			ok := verifyloop.AnyString(originTask["key"])
			if ok != "" && (strings.Contains(oTitle, ok) || strings.Contains(oBody, ok)) {
				matched = true
			}
		}
		if matched {
			relatedOpen = append(relatedOpen, map[string]any{
				"key":       other["key"],
				"kind":      other["kind"],
				"createdAt": other["createdAt"],
				"title":     cutStr(oTitle, 120),
			})
			if len(relatedOpen) >= 8 {
				break
			}
		}
	}

	readOnlyRepos := make([]string, 0, len(repoPaths))
	for rp := range repoPaths {
		readOnlyRepos = append(readOnlyRepos, rp)
	}
	sort.Strings(readOnlyRepos)

	repoSnapshots := []map[string]any{}
	for _, rp := range readOnlyRepos {
		a.mu.Lock()
		snap, ok := a.repoSnapshots[rp]
		a.mu.Unlock()
		if !ok {
			snap = CollectRepoSnapshot(rp)
			a.mu.Lock()
			a.repoSnapshots[rp] = snap
			a.mu.Unlock()
		}
		if snap != nil {
			repoSnapshots = append(repoSnapshots, snap)
		}
	}

	// Fetch full detail for Rule 3 duplicate candidates (Audit #7580.1).
	openRequestsForRules := openList
	if strings.TrimSpace(verifyloop.AnyString(detail["fetchError"])) == "" {
		titleTrimmed := strings.TrimSpace(verifyloop.AnyString(detail["title"]))
		detailCreated := verifyloop.AnyString(detail["createdAt"])
		detailNormBody := normalizeBodyText(verifyloop.AnyString(detail["body"]))
		detailTrunc, _ := detail["bodyTruncated"].(bool)
		potDup := map[string]bool{}
		for _, o := range openList {
			okKey := verifyloop.AnyString(o["key"])
			oTrunc, _ := o["bodyTruncated"].(bool)
			if okKey != detailKey &&
				verifyloop.AnyString(o["project"]) == projKey &&
				strings.TrimSpace(verifyloop.AnyString(o["title"])) == titleTrimmed &&
				verifyloop.AnyString(o["createdAt"]) > detailCreated &&
				(normalizeBodyText(verifyloop.AnyString(o["body"])) == detailNormBody || oTrunc || detailTrunc) {
				potDup[okKey] = true
			}
		}
		if len(potDup) > 0 {
			openRequestsForRules = make([]map[string]any, len(openList))
			for i, o := range openList {
				okKey := verifyloop.AnyString(o["key"])
				if !potDup[okKey] {
					openRequestsForRules[i] = o
					continue
				}
				var dupFull map[string]any
				if err := client.GetJSON(ctx, "/api/v1/requests/"+url.PathEscape(okKey)+"?peek=1", &dupFull); err != nil {
					cp := map[string]any{}
					for k, v := range o {
						cp[k] = v
					}
					cp["fetchError"] = err.Error()
					openRequestsForRules[i] = cp
				} else {
					openRequestsForRules[i] = NormalizeRequestDetail(dupFull, o)
				}
			}
		}
	}

	totalIssues := len(refs.Issues)
	det := EvaluateDeterministicRequestRules(RuleEvalInput{
		Request:              detail,
		OriginTask:           originTask,
		LinkedPRs:            linkedPRs,
		TotalExtractedPRs:    &totalExtractedPRs,
		LinkedIssues:         linkedIssues,
		TotalExtractedIssues: &totalIssues,
		OpenRequests:         openRequestsForRules,
	})

	out := map[string]any{
		"collectedAt":               time.Now().UTC().Format(time.RFC3339Nano),
		"request":                   detail,
		"originTask":                originTask,
		"linkedPRs":                 linkedPRs,
		"linkedIssues":              linkedIssues,
		"totalExtractedIssues":      totalIssues,
		"totalExtractedPRs":         totalExtractedPRs,
		"projectContext":            projectContext,
		"answeredPrecedents":        answeredPrecedents,
		"conflictingOrRelatedTasks": conflictingTasks,
		"relatedOpenRequests":       relatedOpen,
		"readOnlyRepos":             readOnlyRepos,
		"repoSnapshots":             repoSnapshots,
	}
	for k, v := range det {
		out[k] = v
	}
	if dm := verifyloop.AnyString(det["dismissMessage"]); dm != "" {
		out["meta"] = map[string]any{"dismissMessage": dm}
	} else {
		out["meta"] = map[string]any{}
	}
	return out, nil
}

func modelLabels(cfg verifyloop.Config) (investigator, reviewer, crossVerifier string) {
	defaults := verifyloop.DefaultModels()
	pick := func(role string) string {
		if m, ok := cfg.Models[role]; ok {
			if m.Label != "" {
				return m.Label
			}
			if m.Model != "" {
				return m.Model
			}
		}
		return defaults[role].Label
	}
	return pick("investigator"), pick("reviewer"), pick("crossVerifier")
}

// FormatReport renders the Markdown triage REPORT.md.
func (a *Adapter) FormatReport(state *verifyloop.State, summary verifyloop.StateSummary, cfg verifyloop.Config) string {
	invLabel, revLabel, crossLabel := modelLabels(cfg)
	byBucket := func(b string) []*verifyloop.ItemRecord {
		var list []*verifyloop.ItemRecord
		for _, k := range state.Order {
			if it := state.Items[k]; it != nil && it.Bucket == b {
				list = append(list, it)
			}
		}
		return list
	}

	lines := []string{
		"# Waypoint Request Inbox Triage Report",
		"",
		fmt.Sprintf("- **Status:** %s (%d/%d finished)", summary.Status, summary.Done, summary.Total),
		fmt.Sprintf("- **Updated:** %s", summary.UpdatedAt),
		"",
		"## Summary Counts",
		"| Bucket | Count | Meaning |",
		"|---|---:|---|",
		fmt.Sprintf("| `deterministic_dismiss` | %d | 100%% objective proof (PR merged/closed, canceled origin task, exact dupe; zero safety/ops flags) |", summary.Counts[BucketDeterministicDismiss]),
		fmt.Sprintf("| `verified_dismiss` | %d | Triple-verified dismiss (%s -> %s -> Cross-family %s) |", summary.Counts[BucketVerifiedDismiss], invLabel, revLabel, crossLabel),
		fmt.Sprintf("| `agent_can_handle` | %d | Real work an agent should handle (do NOT blindly dismiss before fixing) |", summary.Counts[BucketAgentCanHandle]),
		fmt.Sprintf("| `needs_human_rewrite` | %d | Needs human, but poorly filed or missing safety/goal context — polish/refile first |", summary.Counts[BucketNeedsHumanRewrite]),
		fmt.Sprintf("| `keep_needs_human` | %d | Legitimate, safe, goal-aligned human request — keep as-is |", summary.Counts[BucketKeepNeedsHuman]),
		fmt.Sprintf("| `pending_cross_verify` | %d | Passed %s + %s; awaiting %s cross-family check |", summary.Counts[BucketPendingCrossVerify], invLabel, revLabel, crossLabel),
		fmt.Sprintf("| `deferred` | %d | Deferred on transient error (will retry automatically) |", summary.Counts[verifyloop.BucketDeferred]),
		fmt.Sprintf("| `escalated` | %d | Reviewers disagreed, safety policy blocked, or low confidence — hold for stronger review |", summary.Counts[BucketEscalated]),
		fmt.Sprintf("| `applied_dismiss` | %d | Dismissed via explicit opt-in apply |", summary.Counts[BucketAppliedDismiss]),
		fmt.Sprintf("| `closed_external` | %d | Closed or snoozed externally on Waypoint |", summary.Counts[verifyloop.BucketClosedExternal]),
		fmt.Sprintf("| `pending` | %d | Not yet triaged |", summary.Counts[verifyloop.BucketPending]),
		"",
	}

	extraFlags := func(it *verifyloop.ItemRecord) string {
		var s1 map[string]any
		if st := it.Stages["stage1"]; st != nil {
			s1 = st.Value
		}
		var tags []string
		if sa := verifyloop.AnyString(s1["safety_assessment"]); sa != "" && sa != "safe" && sa != "unknown" {
			tags = append(tags, "safety="+sa)
		}
		if gt := verifyloop.AnyString(s1["goal_tension"]); gt != "" && strings.ToLower(gt) != "none" {
			tags = append(tags, "goal_tension="+cutStr(gt, 120))
		}
		if ct := verifyloop.AnyStringSlice(s1["conflicting_tasks"]); len(ct) > 0 {
			tags = append(tags, "conflicts="+cutStr(strings.Join(ct, "; "), 140))
		}
		if it.ApplyError != "" {
			tags = append(tags, "apply_error="+cutStr(it.ApplyError, 160))
		}
		if len(tags) == 0 {
			return ""
		}
		return "\n  - Flags: " + strings.Join(tags, " | ")
	}

	section := func(title, bucket string, fmtItem func(*verifyloop.ItemRecord) string) {
		list := byBucket(bucket)
		lines = append(lines, fmt.Sprintf("## %s (%d)", title, len(list)), "")
		if len(list) == 0 {
			lines = append(lines, "_(none)_", "")
			return
		}
		for _, it := range list {
			lines = append(lines, fmtItem(it))
		}
		lines = append(lines, "")
	}

	section("1. Ready to Dismiss — Deterministic (0-Token Proof)", BucketDeterministicDismiss, func(it *verifyloop.ItemRecord) string {
		return fmt.Sprintf("- **%s** (%s) — %s\n  - Proof: %s%s", it.Key, it.Kind, it.Title, it.FinalReason, extraFlags(it))
	})
	section(fmt.Sprintf("2. Ready to Dismiss — Triple-Verified (%s ×2 + Cross-Family)", invLabel), BucketVerifiedDismiss, func(it *verifyloop.ItemRecord) string {
		return fmt.Sprintf("- **%s** (%s) — %s\n  - Reason: %s%s", it.Key, it.Kind, it.Title, firstNonEmpty(verifyloop.AnyString(it.Meta["dismissMessage"]), it.FinalReason), extraFlags(it))
	})
	section("3. Agent-Solvable Backlog (Dispatch Agents, Do Not Blindly Dismiss)", BucketAgentCanHandle, func(it *verifyloop.ItemRecord) string {
		return fmt.Sprintf("- **%s** (%s) — %s\n  - Suggested action: %s%s", it.Key, it.Kind, it.Title, firstNonEmpty(verifyloop.AnyString(it.Meta["suggestedAgentAction"]), it.FinalReason), extraFlags(it))
	})
	section("4. Needs Human Attention — Flagged for Rewrite/Refiling by Stronger Agent", BucketNeedsHumanRewrite, func(it *verifyloop.ItemRecord) string {
		return fmt.Sprintf("- **%s** (%s) — %s\n  - Rewrite notes: %s%s", it.Key, it.Kind, it.Title, firstNonEmpty(verifyloop.AnyString(it.Meta["rewriteNotes"]), it.FinalReason), extraFlags(it))
	})
	section("5. Keep — Valid Human Requests", BucketKeepNeedsHuman, func(it *verifyloop.ItemRecord) string {
		return fmt.Sprintf("- **%s** (%s) — %s\n  - Why keep: %s%s", it.Key, it.Kind, it.Title, it.FinalReason, extraFlags(it))
	})
	section("6. Escalated / Disagreed", BucketEscalated, func(it *verifyloop.ItemRecord) string {
		return fmt.Sprintf("- **%s** (%s) — %s\n  - Notes: %s%s", it.Key, it.Kind, it.Title, it.FinalReason, extraFlags(it))
	})

	return strings.Join(lines, "\n")
}

// FormatApplyScript writes an auditable bash runner invoking native `wp request triage --apply-actions`.
func (a *Adapter) FormatApplyScript(state *verifyloop.State, cfg verifyloop.Config) string {
	shQuote := func(s string) string {
		return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
	}
	wpBin := cfg.WPBin
	if wpBin == "" {
		wpBin = "wp"
	}
	lines := []string{
		"#!/usr/bin/env bash",
		"set -euo pipefail",
		"# Auditable guarded dismissal runner (review REPORT.md first!).",
		"# Executes through wp request triage --apply-actions so live TOCTOU, safety-rescreen, and PR/issue re-checks run before every dismissal.",
		"# NOTE: Requires a person token (agent tokens can only withdraw own requests with server-verified mootness).",
		"",
		fmt.Sprintf("%s request triage --state-dir %s --apply-actions \"$@\"", shQuote(wpBin), shQuote(cfg.StateDir)),
		"",
		"# --- Reference list of currently queued dismissals (for human audit only) ---",
	}
	for _, bucket := range []string{BucketDeterministicDismiss, BucketVerifiedDismiss} {
		var items []*verifyloop.ItemRecord
		for _, k := range state.Order {
			if it := state.Items[k]; it != nil && it.Bucket == bucket {
				items = append(items, it)
			}
		}
		lines = append(lines, fmt.Sprintf("# === %s (%d) ===", bucket, len(items)))
		for _, it := range items {
			msg := cutStr(firstNonEmpty(verifyloop.AnyString(it.Meta["dismissMessage"]), it.FinalReason, "Triaged stale/obsolete"), 240)
			lines = append(lines, fmt.Sprintf("# wp request dismiss %s -m %s", shQuote(it.Key), shQuote(fmt.Sprintf("[%s] %s", bucket, msg))))
		}
	}
	lines = append(lines, "")
	return strings.Join(lines, "\n")
}

// PreflightApply verifies actor permissions via /api/v1/me and fail-fast probes
// a live open request when a restricted token is detected (Audit #7528.7).
func (a *Adapter) PreflightApply(ctx context.Context, cfg verifyloop.Config, logFn func(string)) verifyloop.PreflightResult {
	client, err := verifyloop.NewWPClient(cfg)
	if err != nil {
		return verifyloop.PreflightResult{OK: false, Error: "Could not verify Waypoint actor via /api/v1/me: " + err.Error()}
	}
	var me map[string]any
	if err := client.GetJSON(ctx, "/api/v1/me", &me); err != nil {
		return verifyloop.PreflightResult{OK: false, Error: "Could not verify Waypoint actor via /api/v1/me: " + err.Error()}
	}
	perms := verifyloop.AnyStringSlice(mapField(me, "token")["permissions"])
	if len(perms) > 0 {
		if logFn != nil {
			logFn(fmt.Sprintf("[apply:preflight] WARNING: restricted Waypoint token in use (permissions: %s); this token may not be able to decide/dismiss requests. Run with an unrestricted person token to apply semantic dismissals.", strings.Join(perms, ", ")))
		}
		var probe any
		if err := client.GetJSON(ctx, "/api/v1/requests?state=open&limit=1", &probe); err == nil {
			var first map[string]any
			switch x := probe.(type) {
			case []any:
				if len(x) > 0 {
					first, _ = x[0].(map[string]any)
				}
			case map[string]any:
				if reqs := mapSliceField(x, "requests"); len(reqs) > 0 {
					first = reqs[0]
				}
			}
			if first != nil && !canDecideTrue(first) {
				return verifyloop.PreflightResult{
					OK:    false,
					Error: "Active restricted Waypoint token cannot decide requests (can_decide=false); run with a person token.",
				}
			}
		}
	}
	return verifyloop.PreflightResult{OK: true}
}

func canDecideTrue(m map[string]any) bool {
	if b, ok := m["can_decide"].(bool); ok && b {
		return true
	}
	if b, ok := m["canDecide"].(bool); ok && b {
		return true
	}
	return false
}

// ApplyAction performs full live TOCTOU, safety-rescreen, and motivating-entity
// checks before executing HTTP POST /api/v1/requests/{key}/decide.
func (a *Adapter) ApplyAction(ctx context.Context, rec *verifyloop.ItemRecord, cfg verifyloop.Config) verifyloop.ApplyResult {
	client, err := verifyloop.NewWPClient(cfg)
	if err != nil {
		return verifyloop.ApplyResult{Skipped: true, Error: fmt.Sprintf("Pre-apply freshness check failed for %s: %v", rec.Key, err)}
	}
	skipped := func(msg string) verifyloop.ApplyResult {
		return verifyloop.ApplyResult{OK: false, Skipped: true, Error: msg}
	}
	isActiveCategory := func(iss map[string]any) bool {
		cat := strings.ToLower(verifyloop.AnyString(iss["category"]))
		st := strings.ToLower(verifyloop.AnyString(iss["status"]))
		switch cat {
		case "todo", "in_progress", "backlog":
			return true
		}
		switch st {
		case "todo", "to do", "in progress", "in_progress", "backlog":
			return true
		}
		return false
	}
	wasTerminal := func(iss map[string]any) bool {
		cat := strings.ToLower(verifyloop.AnyString(iss["category"]))
		st := strings.ToLower(verifyloop.AnyString(iss["status"]))
		return cat == "canceled" || cat == "done" || st == "canceled" || st == "won't do" || st == "done"
	}

	var live map[string]any
	if err := client.GetJSON(ctx, "/api/v1/requests/"+url.PathEscape(rec.Key)+"?peek=1", &live); err != nil {
		return skipped(fmt.Sprintf("Pre-apply freshness check failed for %s: %v", rec.Key, err))
	}
	if st := verifyloop.AnyString(live["state"]); st != "" && st != "open" {
		return verifyloop.ApplyResult{
			OK:           true,
			NoSideEffect: true, // Audit #7580.2: do not stamp appliedAt
			NextBucket:   verifyloop.BucketClosedExternal,
			Note:         fmt.Sprintf("Already %s on Waypoint (closed externally)", st),
		}
	}
	if !canDecideTrue(live) {
		return skipped(fmt.Sprintf("Request %s cannot be decided by the active token (can_decide is not true); refusing dismissal", rec.Key))
	}

	s0Req := mapField(rec.Stage0, "request")
	expectedUpdated := verifyloop.AnyString(s0Req["updatedAt"])
	liveUpdated := verifyloop.AnyString(live["updated_at"])
	if expectedUpdated == "" || liveUpdated == "" {
		return skipped(fmt.Sprintf("Request %s has a missing updated timestamp (stage0=%s, live=%s); refusing dismissal without TOCTOU timestamps, re-triage before dismissing",
			rec.Key, firstNonEmpty(expectedUpdated, "missing"), firstNonEmpty(liveUpdated, "missing")))
	}
	if liveUpdated != expectedUpdated {
		return skipped(fmt.Sprintf("Request %s changed since Stage 0 (%s -> %s); re-triage before dismissing", rec.Key, expectedUpdated, liveUpdated))
	}

	prevSafety := strings.ToLower(verifyloop.AnyString(mapField(s0Req, "safety")["verdict"]))
	liveSafetyMap := mapField(live, "safety")
	liveSafety := strings.ToLower(verifyloop.AnyString(liveSafetyMap["verdict"]))
	if liveSafety != prevSafety {
		return skipped(fmt.Sprintf("Request %s safety verdict changed since Stage 0 (%s -> %s); re-triage before dismissing",
			rec.Key, firstNonEmpty(prevSafety, "none"), liveSafety))
	}
	if cur, ok := liveSafetyMap["current"].(bool); ok && !cur {
		return skipped(fmt.Sprintf("Request %s safety screen is stale (safety.current=false); re-triage before dismissing", rec.Key))
	}

	prevAdvMap := mapField(s0Req, "adversarialReview")
	if prevAdvMap == nil {
		prevAdvMap = mapField(s0Req, "adversarial_review")
	}
	liveAdvMap := mapField(live, "adversarial_review")
	if liveAdvMap == nil {
		liveAdvMap = mapField(live, "adversarialReview")
	}
	prevAdv := strings.ToLower(verifyloop.AnyString(prevAdvMap["verdict"]))
	liveAdv := strings.ToLower(verifyloop.AnyString(liveAdvMap["verdict"]))
	if (prevAdv != "" && liveAdv != prevAdv) || (prevAdv == "" && (liveAdv == "concerns" || liveAdv == "misdirected")) {
		return skipped(fmt.Sprintf("Request %s adversarial_review verdict changed since Stage 0 (%s -> %s); re-triage before dismissing",
			rec.Key, firstNonEmpty(prevAdv, "none"), firstNonEmpty(liveAdv, "none")))
	}

	// Re-verify motivating linked PRs fail-closed.
	for _, pr := range mapSliceField(rec.Stage0, "linkedPRs") {
		st := verifyloop.AnyString(pr["state"])
		if st != "merged" && st != "closed" {
			continue
		}
		ref := PRReference{Repo: verifyloop.AnyString(pr["repo"]), Number: intField(pr, "number")}
		freshPR, err := a.lookupPullLive(ctx, client, cfg.WPBin, ref, rec.Project, true)
		if err != nil || freshPR == nil {
			errTxt := "no result"
			if err != nil {
				errTxt = err.Error()
			}
			return skipped(fmt.Sprintf("Motivating PR %s#%d lookup failed (%s); refusing dismissal", ref.Repo, ref.Number, errTxt))
		}
		freshSt := prStateOf(freshPR)
		if freshSt != "merged" && freshSt != "closed" {
			return skipped(fmt.Sprintf("Motivating PR %s#%d is now %s; refusing dismissal", ref.Repo, ref.Number, firstNonEmpty(freshSt, "unknown")))
		}
	}

	// Re-verify origin task fail-closed (Audit #7528.4).
	s0Origin := mapField(rec.Stage0, "originTask")
	originKey := verifyloop.AnyString(s0Origin["key"])
	if originKey == "" {
		originKey = verifyloop.AnyString(mapField(s0Req, "issue")["key"])
	}
	if originKey != "" {
		freshIss := a.lookupIssueLive(ctx, client, originKey, true)
		if freshIss == nil {
			return skipped(fmt.Sprintf("Origin task %s lookup failed; refusing dismissal", originKey))
		}
		if s0Origin == nil && isActiveCategory(freshIss) {
			return skipped(fmt.Sprintf("Origin task %s was unverified in Stage 0 and is currently active (%s); refusing dismissal",
				verifyloop.AnyString(freshIss["key"]), verifyloop.AnyString(freshIss["status"])))
		}
		if s0Origin != nil && wasTerminal(s0Origin) && isActiveCategory(freshIss) {
			return skipped(fmt.Sprintf("Origin task %s moved out of a terminal state (%s); refusing dismissal",
				verifyloop.AnyString(freshIss["key"]), verifyloop.AnyString(freshIss["status"])))
		}
	}

	// Re-verify linked issues fail-closed.
	for _, iss := range mapSliceField(rec.Stage0, "linkedIssues") {
		ik := verifyloop.AnyString(iss["key"])
		if ik == "" {
			continue
		}
		freshIss := a.lookupIssueLive(ctx, client, ik, true)
		if freshIss == nil {
			return skipped(fmt.Sprintf("Linked issue %s lookup failed; refusing dismissal", ik))
		}
		if wasTerminal(iss) && isActiveCategory(freshIss) {
			return skipped(fmt.Sprintf("Linked issue %s moved out of a terminal state (%s); refusing dismissal",
				verifyloop.AnyString(freshIss["key"]), verifyloop.AnyString(freshIss["status"])))
		}
	}

	// Re-verify Stage-0 duplicateOf target is still open.
	if dupOf := verifyloop.AnyString(rec.Stage0["duplicateOf"]); dupOf != "" {
		var dupLive map[string]any
		if err := client.GetJSON(ctx, "/api/v1/requests/"+url.PathEscape(dupOf)+"?peek=1", &dupLive); err != nil {
			return skipped(fmt.Sprintf("Pre-apply freshness check failed for %s: %v", rec.Key, err))
		}
		if verifyloop.AnyString(dupLive["state"]) != "open" {
			return skipped(fmt.Sprintf("duplicateOf request %s is no longer open (%s); refusing dismissal",
				dupOf, firstNonEmpty(verifyloop.AnyString(dupLive["state"]), "unknown")))
		}
	}

	msg := fmt.Sprintf("[%s] %s", rec.Bucket, cutStr(firstNonEmpty(verifyloop.AnyString(rec.Meta["dismissMessage"]), rec.FinalReason, "Triaged stale/obsolete"), 240))
	var decided map[string]any
	if err := client.PostJSON(ctx, "/api/v1/requests/"+url.PathEscape(rec.Key)+"/decide", map[string]any{
		"decision": "dismiss",
		"note":     msg,
	}, &decided); err != nil {
		return verifyloop.ApplyResult{OK: false, Error: cutStr(strings.TrimSpace(err.Error()), 300)}
	}
	if verifyloop.AnyString(decided["state"]) == "open" {
		return verifyloop.ApplyResult{OK: false, Error: fmt.Sprintf("POST /decide returned %s still open on Waypoint", rec.Key)}
	}
	return verifyloop.ApplyResult{
		OK:         true,
		NextBucket: BucketAppliedDismiss,
		Note:       fmt.Sprintf("%s: %s", firstNonEmpty(verifyloop.AnyString(decided["state"]), "dismissed"), msg),
	}
}

func buildStage1Prompt(rec *verifyloop.ItemRecord, sctx verifyloop.StageContext) string {
	repos := strings.Join(verifyloop.AnyStringSlice(rec.Stage0["readOnlyRepos"]), ", ")
	if repos == "" {
		repos = "(none mounted)"
	}
	rubricBlock := ""
	if sctx.RubricText != "" {
		rubricBlock = "\n## Persistent Rubric Extensions\n" + sctx.RubricText + "\n"
	}
	return strings.Join([]string{
		fmt.Sprintf("You are a strictly READ-ONLY Stage 1 Triage Investigator evaluating Waypoint request %s.", rec.Key),
		"DO NOT modify any code, git state, or Waypoint state. Only read files and write your final JSON decision.",
		rubricBlock,
		"## Inputs",
		"- Pre-collected live evidence file (read this FIRST!): " + sctx.EvidenceFile,
		"- Read-only local repositories mounted for targeted source inspection: " + repos,
		"- Required output JSON file: " + sctx.OutputFile,
		"",
		"## Efficiency & Grounding Rules",
		`- Read evidence.json FIRST. Every entry in evidence[] MUST be {"source": "...", "detail": "..."} citing evidence.json, a known PR/issue/goal/ADR/precedent ref from evidence.json, or an existing file path in mounted :ro repos.`,
		"- NEVER inspect `.git/` internals, write scripts to parse git packfiles/objects, or run exploratory loops.",
		"",
		"## Mandatory Evaluation Dimensions (check ALL FIVE before choosing a verdict)",
		"1. Origin Task (`originTask`) & Linked Tasks.",
		"2. Project Goals, Principles & ADRs (`projectContext`).",
		"3. Conflicting / Potentially-Regressed Tasks (`conflictingOrRelatedTasks`) & Answered Precedents (`answeredPrecedents`).",
		"4. Safety Screening (`request.safety`, `request.adversarialReview`, `files`, `tool`, `cells`).",
		"5. Human vs Agent Boundary.",
		"",
		"## Required Output Schema",
		fmt.Sprintf("Write a single plain JSON object to %s (and also print it in a ```json fence):", sctx.OutputFile),
		"{",
		`  "final": true,`,
		fmt.Sprintf(`  "verdict": "%s",`, strings.Join(Stage1Verdicts, `" | "`)),
		fmt.Sprintf(`  "reason_code": "%s" (required if propose_dismiss, else ""),`, strings.Join(DismissReasons, `" | "`)),
		`  "confidence": "high" | "medium" | "low",`,
		`  "origin_task_assessment": "status of originTask",`,
		`  "goal_tension": "none or concrete description",`,
		`  "conflicting_tasks": [],`,
		`  "answered_precedent": "none or REF",`,
		fmt.Sprintf(`  "safety_assessment": "%s" (REQUIRED),`, strings.Join(SafetyAssessments, `" | "`)),
		`  "safety_notes": "brief assessment of request.safety flags and hazards",`,
		`  "summary": "2-4 sentence concrete factual explanation (>=20 chars)",`,
		`  "evidence": [{"source": "evidence.json or ref or mounted file path", "detail": "exact verified fact (>=8 chars)"}],`,
		`  "dismiss_message": "required if propose_dismiss (>=8 chars)",`,
		`  "rewrite_notes": "if needs_human_rewrite",`,
		`  "suggested_agent_action": "if agent_can_handle"`,
		"}",
	}, "\n")
}

func buildStage2Prompt(rec *verifyloop.ItemRecord, sctx verifyloop.StageContext) string {
	repos := strings.Join(verifyloop.AnyStringSlice(rec.Stage0["readOnlyRepos"]), ", ")
	if repos == "" {
		repos = "(none mounted)"
	}
	var s1JSON []byte
	if s1 := rec.Stages["stage1"]; s1 != nil {
		s1JSON, _ = json.MarshalIndent(s1.Value, "", "  ")
	}
	rubricBlock := ""
	if sctx.RubricText != "" {
		rubricBlock = "\n## Persistent Rubric Extensions\n" + sctx.RubricText + "\n"
	}
	return strings.Join([]string{
		fmt.Sprintf("You are a FRESH, INDEPENDENT, ADVERSARIAL Stage 2 Reviewer challenging Stage 1's triage proposal for %s.", rec.Key),
		"Your job is to CATCH MISTAKES AND PREVENT FALSE DISMISSALS OR UNSAFE APPROVALS.",
		"DO NOT modify any repo or Waypoint state.",
		rubricBlock,
		"## Inputs",
		"- Live evidence bundle: " + sctx.EvidenceFile,
		"- Read-only local repositories: " + repos,
		"- Stage 1 proposal to attack:",
		"```json",
		string(s1JSON),
		"```",
		"- Required output JSON file: " + sctx.OutputFile,
		"",
		"## Required Output Schema",
		fmt.Sprintf("Write a single plain JSON object to %s (and also print it in a ```json fence):", sctx.OutputFile),
		"{",
		`  "final": true,`,
		fmt.Sprintf(`  "verdict": "%s",`, strings.Join(Stage2Verdicts, `" | "`)),
		`  "confidence": "high" | "medium" | "low",`,
		fmt.Sprintf(`  "safety_confirmed": "%s" (REQUIRED),`, strings.Join(SafetyAssessments, `" | "`)),
		`  "critique": "concrete adversarial assessment referencing verified facts (>=20 chars)",`,
		`  "evidence": [{"source": "evidence.json or ref or mounted file path", "detail": "independently verified fact (>=8 chars)"}],`,
		`  "counter_evidence": [],`,
		`  "rewrite_notes": "optional refinement if DOWNGRADE_TO_REWRITE"`,
		"}",
	}, "\n")
}

func buildStage3Prompt(rec *verifyloop.ItemRecord, sctx verifyloop.StageContext) string {
	repos := strings.Join(verifyloop.AnyStringSlice(rec.Stage0["readOnlyRepos"]), ", ")
	if repos == "" {
		repos = "(none mounted)"
	}
	var s1JSON, s2JSON []byte
	if s1 := rec.Stages["stage1"]; s1 != nil {
		s1JSON, _ = json.MarshalIndent(s1.Value, "", "  ")
	}
	if s2 := rec.Stages["stage2"]; s2 != nil {
		s2JSON, _ = json.MarshalIndent(s2.Value, "", "  ")
	}
	invLabel, revLabel, crossLabel := modelLabels(sctx.Config)
	rubricBlock := ""
	if sctx.RubricText != "" {
		rubricBlock = "\n## Persistent Rubric Extensions\n" + sctx.RubricText + "\n"
	}
	return strings.Join([]string{
		fmt.Sprintf("You are an INDEPENDENT CROSS-FAMILY FINAL VERIFIER (Stage 3, %s) auditing a proposed dismissal of Waypoint request %s.", crossLabel, rec.Key),
		fmt.Sprintf("Two earlier passes agreed to dismiss this request (Stage 1: %s; Stage 2: %s). Because the same model family can share blind spots, YOU are the final safety gate before this request is queued for dismissal.", invLabel, revLabel),
		"DO NOT modify any repo or Waypoint state. Fail closed if anything is unproven.",
		rubricBlock,
		"## Inputs",
		"- Live evidence bundle: " + sctx.EvidenceFile,
		"- Read-only local repositories: " + repos,
		fmt.Sprintf("- Stage 1 (%s):", invLabel),
		"```json",
		string(s1JSON),
		"```",
		fmt.Sprintf("- Stage 2 (%s):", revLabel),
		"```json",
		string(s2JSON),
		"```",
		"- Required output JSON file: " + sctx.OutputFile,
		"",
		"## Required Output Schema",
		fmt.Sprintf("Write a single plain JSON object to %s (and also print it in a ```json fence):", sctx.OutputFile),
		"{",
		`  "final": true,`,
		fmt.Sprintf(`  "verdict": "%s",`, strings.Join(Stage3Verdicts, `" | "`)),
		`  "confidence": "high" | "medium" | "low",`,
		fmt.Sprintf(`  "safety_confirmed": "%s" (REQUIRED),`, strings.Join(SafetyAssessments, `" | "`)),
		`  "rationale": "concise independent verification rationale (>=20 chars)",`,
		`  "evidence": [{"source": "evidence.json or ref or mounted file path", "detail": "verified fact (>=8 chars)"}],`,
		`  "dismiss_message": "required if APPROVE_DISMISS (>=8 chars)",`,
		`  "rewrite_notes": "if REWRITE_FOR_HUMAN"`,
		"}",
	}, "\n")
}
