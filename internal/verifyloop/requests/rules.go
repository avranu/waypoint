package requests

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/verifyloop"
)

var (
	// Matches any forge host PR URL: Forgejo /pulls/N, GitHub /pull/N, GitLab /-/merge_requests/N (Audit #7528.9).
	prURLRe    = regexp.MustCompile(`https?://[^/\s]+/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/(?:pulls?|-/merge_requests)/(\d+)`)
	prRefRe    = regexp.MustCompile(`\b([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)#(\d+)\b`)
	barePRRe   = regexp.MustCompile(`(?i)\b(?:PR|pull request)\s*#?(\d{1,6})\b`)
	issueKeyRe = regexp.MustCompile(`\b([A-Z]{2,8})-(\d{1,6})\b`)
	adrCodeRe  = regexp.MustCompile(`(?i)\b(?:[A-Z]{2,8}-)?ADR-?(\d{1,4})\b`)

	nonPRBlockerOpsRe = regexp.MustCompile(`(?i)\b(after\s+(?:pr\s*)?#?\d+|after\s+[A-Z]{2,8}-\d+|once\s+(?:pr\s*)?#?\d+|post-merge|after\s+.*\bmerges?\b|after\s+.*\bdeploys?\b|ready\s+to\s+deploy|deploy\s+(?:on|to|in)\b|provision\b|roll\s*out|rotate\b|delete\s+(?:obsolete|old|the)|configure\b|set\s*up\b|mail\s*gate|dns\b|secret\b|credential\b|api\s*key|token\b)`)
	prLifecyclePhrase = regexp.MustCompile(`(?i)\b(merge|review\s+and\s+merge|close\s+pr|squash|re-?run|codeql|gitleaks|ci\s+(?:job|check|report|log)|paste\s+the\s+failed|audit\s+waiver|can't\s+merge\s+until|babysit|superseded)\b`)
	stallNagTitleRe   = regexp.MustCompile(`(?i)^Nothing is merging into\s+`)

	urlTokensRe    = regexp.MustCompile(`https?://\S+`)
	nonWordTokenRe = regexp.MustCompile(`[^a-z0-9_-]+`)
	digitsOnlyRe   = regexp.MustCompile(`^\d+$`)
	wsRe           = regexp.MustCompile(`\s+`)

	ignoredIssuePrefixes = map[string]bool{
		"UTF": true, "SHA": true, "HTTP": true, "HTTPS": true, "ISO": true,
		"RFC": true, "CVE": true, "GHSA": true, "GO": true, "PR": true,
	}
	searchStopwords = map[string]bool{
		"the": true, "and": true, "for": true, "with": true, "that": true, "this": true,
		"from": true, "into": true, "your": true, "have": true, "been": true, "will": true,
		"should": true, "could": true, "would": true, "when": true, "where": true, "what": true,
		"which": true, "about": true, "after": true, "before": true, "still": true, "need": true,
		"needs": true, "want": true, "make": true, "only": true, "just": true, "also": true,
		"than": true, "then": true, "they": true, "them": true, "their": true, "there": true,
		"here": true, "some": true, "more": true, "most": true, "very": true, "cant": true,
		"dont": true, "does": true, "doesnt": true, "isnt": true, "arent": true, "nothing": true,
		"merging": true, "pull": true, "request": true,
	}
)

// PRReference is an extracted PR pointer from request text.
type PRReference struct {
	Repo    string
	Project string
	Number  int
}

// ExtractedReferences holds PR, issue, and ADR references found in request text.
type ExtractedReferences struct {
	PRs    []PRReference
	Issues []string
	ADRs   []string
}

// ExtractReferences extracts forge-agnostic PR URLs, owner/repo#N, bare PR #N,
// issue keys, and ADR codes from text.
func ExtractReferences(text, projectKey string) ExtractedReferences {
	prMap := map[string]PRReference{}
	var prOrder []string
	addPR := func(k string, ref PRReference) {
		if _, ok := prMap[k]; !ok {
			prOrder = append(prOrder, k)
		}
		prMap[k] = ref
	}

	for _, m := range prURLRe.FindAllStringSubmatch(text, -1) {
		repo := m[1]
		num, _ := strconv.Atoi(m[2])
		if num > 0 {
			addPR(strings.ToLower(repo)+"#"+strconv.Itoa(num), PRReference{Repo: repo, Number: num})
		}
	}
	for _, m := range prRefRe.FindAllStringSubmatch(text, -1) {
		repo := m[1]
		num, _ := strconv.Atoi(m[2])
		if !strings.Contains(repo, ".") && num > 0 {
			addPR(strings.ToLower(repo)+"#"+strconv.Itoa(num), PRReference{Repo: repo, Number: num})
		}
	}
	if projectKey != "" && projectKey != "me" {
		for _, m := range barePRRe.FindAllStringSubmatch(text, -1) {
			num, _ := strconv.Atoi(m[1])
			if num <= 0 {
				continue
			}
			existsNum := false
			for _, p := range prMap {
				if p.Number == num {
					existsNum = true
					break
				}
			}
			if !existsNum {
				addPR("project:"+projectKey+"#"+strconv.Itoa(num), PRReference{Project: projectKey, Number: num})
			}
		}
	}
	prs := make([]PRReference, 0, len(prOrder))
	for _, k := range prOrder {
		prs = append(prs, prMap[k])
	}

	issSeen := map[string]bool{}
	var issues []string
	for _, m := range issueKeyRe.FindAllStringSubmatch(text, -1) {
		if ignoredIssuePrefixes[m[1]] {
			continue
		}
		key := m[1] + "-" + m[2]
		if !issSeen[key] {
			issSeen[key] = true
			issues = append(issues, key)
		}
	}

	adrSeen := map[string]bool{}
	var adrs []string
	for _, m := range adrCodeRe.FindAllStringSubmatch(text, -1) {
		code := "ADR" + m[1]
		if !adrSeen[code] {
			adrSeen[code] = true
			adrs = append(adrs, code)
		}
	}
	return ExtractedReferences{PRs: prs, Issues: issues, ADRs: adrs}
}

// ExtractSearchKeywords selects up to maxTerms non-stopword search keywords from title+body.
func ExtractSearchKeywords(title, body string, maxTerms int) []string {
	if maxTerms <= 0 {
		maxTerms = 5
	}
	sample := title + " " + cutStr(body, 300)
	sample = strings.ToLower(sample)
	sample = urlTokensRe.ReplaceAllString(sample, " ")
	sample = nonWordTokenRe.ReplaceAllString(sample, " ")
	seen := map[string]bool{}
	var out []string
	for _, w := range strings.Fields(sample) {
		if len(w) < 4 || searchStopwords[w] || digitsOnlyRe.MatchString(w) || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
		if len(out) >= maxTerms {
			break
		}
	}
	return out
}

func runGitText(repoPath string, args ...string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	full := append([]string{"-C", repoPath}, args...)
	cmd := exec.CommandContext(ctx, "git", full...) // #nosec G204 -- read-only git inspection
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// CollectRepoSnapshot returns a compact read-only snapshot of branch, head, and recent commits.
func CollectRepoSnapshot(repoPath string) map[string]any {
	if repoPath == "" {
		return nil
	}
	if _, err := os.Stat(repoPath); err != nil {
		return nil
	}
	branch := runGitText(repoPath, "rev-parse", "--abbrev-ref", "HEAD")
	if branch == "" {
		branch = "unknown"
	}
	head := runGitText(repoPath, "rev-parse", "--short", "HEAD")
	originMain := runGitText(repoPath, "rev-parse", "--short", "origin/main")
	logRef := "HEAD"
	if originMain != "" {
		logRef = "origin/main"
	}
	recentRaw := runGitText(repoPath, "log", "-n", "12", "--oneline", logRef)
	var recent []string
	if recentRaw != "" {
		for _, l := range strings.Split(recentRaw, "\n") {
			if t := strings.TrimSpace(l); t != "" {
				recent = append(recent, t)
			}
		}
	}
	if recent == nil {
		recent = []string{}
	}
	return map[string]any{
		"path":          repoPath,
		"branch":        branch,
		"head":          head,
		"originMain":    originMain,
		"recentCommits": recent,
	}
}

func scoreKeywordOverlap(text string, keywords []string) int {
	hay := strings.ToLower(text)
	score := 0
	for _, kw := range keywords {
		if strings.Contains(hay, kw) {
			score++
		}
	}
	return score
}

// mentionsPRNumber checks whether text mentions PR #N with non-digit boundary
// (so #12 never matches #120).
func mentionsPRNumber(text string, prNumber int) bool {
	if prNumber <= 0 {
		return false
	}
	needle := strconv.Itoa(prNumber)
	lower := strings.ToLower(text)
	for _, prefix := range []string{"#", "pr ", "/pulls/"} {
		idx := 0
		for {
			pos := strings.Index(lower[idx:], prefix)
			if pos < 0 {
				break
			}
			abs := idx + pos + len(prefix)
			if prefix == "pr " {
				for abs < len(lower) && (lower[abs] == ' ' || lower[abs] == '\t') {
					abs++
				}
			}
			if strings.HasPrefix(lower[abs:], needle) {
				after := abs + len(needle)
				if after >= len(lower) || lower[after] < '0' || lower[after] > '9' {
					return true
				}
			}
			idx += pos + len(prefix)
		}
	}
	return false
}

// IsRequestSafetyBlocking returns true fail-closed on any non-clear or stale
// safety screen or adverse adversarialReview verdict.
func IsRequestSafetyBlocking(req map[string]any) bool {
	if req == nil {
		return false
	}
	if safety := mapField(req, "safety"); safety != nil {
		v := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(safety["verdict"])))
		if v != "" && v != "clear" {
			return true
		}
		if cur, ok := safety["current"].(bool); ok && !cur {
			return true
		}
	}
	adv := mapField(req, "adversarialReview")
	if adv == nil {
		adv = mapField(req, "adversarial_review")
	}
	if adv != nil {
		av := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(adv["verdict"])))
		if av == "concerns" || av == "misdirected" {
			return true
		}
	}
	return false
}

func extractSafetyFromRecOrReq(rec *verifyloop.ItemRecord, req map[string]any) map[string]any {
	if rec != nil && rec.Stage0 != nil {
		if s := mapField(mapField(rec.Stage0, "request"), "safety"); s != nil {
			return s
		}
	}
	if req != nil {
		if s := mapField(req, "safety"); s != nil {
			return s
		}
	}
	return nil
}

// IsServerSafetyIncomplete returns true when safety verdict is pending/error or current=false.
func IsServerSafetyIncomplete(rec *verifyloop.ItemRecord, req map[string]any) bool {
	safety := extractSafetyFromRecOrReq(rec, req)
	if safety == nil {
		return false
	}
	v := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(safety["verdict"])))
	if v == "pending" || v == "error" {
		return true
	}
	if cur, ok := safety["current"].(bool); ok && !cur {
		return true
	}
	return false
}

// IsServerSafetyFlagged returns true when server safety verdict is "flagged".
func IsServerSafetyFlagged(rec *verifyloop.ItemRecord, req map[string]any) bool {
	safety := extractSafetyFromRecOrReq(rec, req)
	if safety == nil {
		return false
	}
	return strings.ToLower(strings.TrimSpace(verifyloop.AnyString(safety["verdict"]))) == "flagged"
}

// NormalizeIssuePayload projects a Waypoint issue API payload accurately,
// including nested Relation.issue.{key,title}, links, and forge_mentions.
func NormalizeIssuePayload(v map[string]any, fallbackKey string) map[string]any {
	if v == nil {
		return nil
	}
	statusObj := mapField(v, "status")
	statusStr := verifyloop.AnyString(v["status"])
	categoryStr := ""
	if statusObj != nil {
		statusStr = firstNonEmpty(verifyloop.AnyString(statusObj["name"]), verifyloop.AnyString(statusObj["category"]))
		categoryStr = verifyloop.AnyString(statusObj["category"])
	}

	linkedPRs := []map[string]any{}
	if links, ok := v["links"].([]any); ok {
		for _, el := range links {
			l, _ := el.(map[string]any)
			if l == nil || verifyloop.AnyString(l["kind"]) != "pull" {
				continue
			}
			linkedPRs = append(linkedPRs, map[string]any{
				"repo":   verifyloop.AnyString(l["repo"]),
				"number": l["number"],
				"title":  cutStr(verifyloop.AnyString(l["title"]), 120),
				"state":  verifyloop.AnyString(l["state"]),
				"url":    verifyloop.AnyString(l["url"]),
			})
		}
	}

	relations := []map[string]any{}
	if rels, ok := v["relations"].([]any); ok {
		for i, el := range rels {
			if i >= 10 {
				break
			}
			r, _ := el.(map[string]any)
			if r == nil {
				continue
			}
			ri := mapField(r, "issue")
			relations = append(relations, map[string]any{
				"kind":       verifyloop.AnyString(r["kind"]),
				"subkind":    verifyloop.AnyString(r["subkind"]),
				"key":        firstNonEmpty(verifyloop.AnyString(ri["key"]), verifyloop.AnyString(r["target_key"]), verifyloop.AnyString(r["key"])),
				"title":      cutStr(firstNonEmpty(verifyloop.AnyString(ri["title"]), verifyloop.AnyString(r["target_title"]), verifyloop.AnyString(r["title"])), 120),
				"state":      verifyloop.AnyString(r["state"]),
				"status":     verifyloop.AnyString(r["status"]),
				"resolvedAt": r["resolved_at"],
			})
		}
	}

	forgeMentions := []map[string]any{}
	if fms, ok := v["forge_mentions"].([]any); ok {
		for i, el := range fms {
			if i >= 8 {
				break
			}
			m, _ := el.(map[string]any)
			if m == nil {
				continue
			}
			forgeMentions = append(forgeMentions, map[string]any{
				"repo":   verifyloop.AnyString(m["repo"]),
				"number": m["number"],
				"kind":   verifyloop.AnyString(m["kind"]),
				"state":  verifyloop.AnyString(m["state"]),
				"title":  cutStr(verifyloop.AnyString(m["title"]), 120),
			})
		}
	}

	var childProgress any
	if cc := intField(v, "child_count"); cc > 0 {
		childProgress = fmt.Sprintf("%d/%d", intField(v, "child_done"), cc)
	}

	return map[string]any{
		"key":                firstNonEmpty(verifyloop.AnyString(v["key"]), fallbackKey),
		"type":               verifyloop.AnyString(v["type"]),
		"title":              cutStr(verifyloop.AnyString(v["title"]), 160),
		"status":             statusStr,
		"category":           categoryStr,
		"resolvedAt":         v["resolved_at"],
		"resolvedAgent":      v["resolved_agent"],
		"updatedAt":          v["updated_at"],
		"childProgress":      childProgress,
		"descriptionExcerpt": collapseWS(verifyloop.AnyString(v["description"]), 400),
		"linkedPRs":          linkedPRs,
		"relations":          relations,
		"forgeMentions":      forgeMentions,
		"safety":             v["safety"],
	}
}

// NormalizeRequestDetail maps a full Waypoint Request API payload onto the
// evidence-bundle detail shape with explicit truncation limits and bodyTruncated flag (Audit #7580.1).
func NormalizeRequestDetail(full, item map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range item {
		out[k] = v
	}
	rawBody := ""
	if v, ok := full["body"]; ok && v != nil {
		rawBody = verifyloop.AnyString(v)
	} else if v, ok := item["body"]; ok && v != nil {
		rawBody = verifyloop.AnyString(v)
	}

	out["key"] = firstNonEmpty(verifyloop.AnyString(full["ref"]), verifyloop.AnyString(item["key"]))
	out["kind"] = firstNonEmpty(verifyloop.AnyString(full["kind"]), verifyloop.AnyString(item["kind"]))
	if _, ok := full["title"]; ok && full["title"] != nil {
		out["title"] = verifyloop.AnyString(full["title"])
	}
	out["body"] = cutStr(rawBody, MaxBodyChars)
	out["bodyTruncated"] = len(rawBody) > MaxBodyChars
	if v, ok := full["state"]; ok && v != nil {
		out["state"] = v
	} else if _, ok := out["state"]; !ok {
		out["state"] = nil
	}
	if v, ok := full["updated_at"]; ok && v != nil {
		out["updatedAt"] = v
	}
	out["followup"] = full["followup"]
	blocking, _ := full["blocking"].(bool)
	out["blocking"] = blocking

	cells := []map[string]any{}
	if rawCells, ok := full["cells"].([]any); ok {
		for i, el := range rawCells {
			if i >= MaxCells {
				break
			}
			c, _ := el.(map[string]any)
			if c == nil {
				continue
			}
			runs := []map[string]any{}
			if rawRuns, ok := c["runs"].([]any); ok {
				for j, rel := range rawRuns {
					if j >= MaxCellRuns {
						break
					}
					r, _ := rel.(map[string]any)
					if r == nil {
						continue
					}
					trunc, _ := r["truncated"].(bool)
					runs = append(runs, map[string]any{
						"id":          intField(r, "id"),
						"command":     cutStr(verifyloop.AnyString(r["command"]), MaxCommandChars),
						"state":       verifyloop.AnyString(r["state"]),
						"exit_code":   r["exit_code"],
						"output":      cutStr(verifyloop.AnyString(r["output"]), MaxCellRunOutputChars),
						"truncated":   trunc,
						"error":       cutStr(verifyloop.AnyString(r["error"]), MaxCellRunOutputChars),
						"created_at":  r["created_at"],
						"finished_at": r["finished_at"],
						"duration_ms": intField(r, "duration_ms"),
					})
				}
			}
			cid := intField(c, "id")
			cn := intField(c, "n")
			if cid == 0 {
				cid = cn
			}
			if cn == 0 {
				cn = cid
			}
			cells = append(cells, map[string]any{
				"id":          cid,
				"n":           cn,
				"label":       verifyloop.AnyString(c["label"]),
				"machine":     verifyloop.AnyString(c["machine"]),
				"command":     cutStr(verifyloop.AnyString(c["command"]), MaxCommandChars),
				"dir":         verifyloop.AnyString(c["dir"]),
				"runs_in":     verifyloop.AnyString(c["runs_in"]),
				"cant_run_in": verifyloop.AnyString(c["cant_run_in"]),
				"runs":        runs,
			})
		}
	}
	out["cells"] = cells

	if q, ok := full["questions"].([]any); ok {
		out["questions"] = q
	} else {
		out["questions"] = []any{}
	}

	files := []map[string]any{}
	if rawFiles, ok := full["files"].([]any); ok {
		for i, el := range rawFiles {
			if i >= MaxFiles {
				break
			}
			f, _ := el.(map[string]any)
			if f == nil {
				continue
			}
			delFlag, _ := f["delete"].(bool)
			newFlag, _ := f["new"].(bool)
			outFlag, _ := f["outside"].(bool)
			files = append(files, map[string]any{
				"path":      firstNonEmpty(verifyloop.AnyString(f["path"]), verifyloop.AnyString(f["name"])),
				"baseSha":   verifyloop.AnyString(f["base_sha"]),
				"delete":    delFlag,
				"new":       newFlag,
				"additions": intField(f, "additions"),
				"deletions": intField(f, "deletions"),
				"outside":   outFlag,
				"diff":      cutStr(verifyloop.AnyString(f["diff"]), MaxDiffChars),
			})
		}
	}
	out["files"] = files

	if tool := mapField(full, "tool"); tool != nil {
		var inp any
		if v, ok := tool["input"]; ok && v != nil {
			b, _ := json.Marshal(v)
			inp = cutStr(string(b), MaxToolInputChars)
		}
		out["tool"] = map[string]any{
			"name":  verifyloop.AnyString(tool["name"]),
			"input": inp,
		}
	} else {
		out["tool"] = nil
	}

	if note := verifyloop.AnyString(full["note"]); note != "" {
		out["note"] = cutStr(note, MaxNoteChars)
	} else {
		out["note"] = nil
	}

	out["envRead"] = full["env_read"]
	out["rules"] = full["rules"]
	out["refused"] = full["refused"]
	if w, ok := full["watches"].([]any); ok {
		out["watches"] = w
	} else {
		out["watches"] = []any{}
	}
	out["answers"] = full["answers"]
	out["issue"] = full["issue"]
	if full["safety"] != nil {
		out["safety"] = full["safety"]
	}
	if full["adversarial_review"] != nil {
		out["adversarialReview"] = full["adversarial_review"]
	}
	if full["agent"] != nil {
		out["agent"] = full["agent"]
	}
	out["session"] = full["session"]
	out["runner"] = full["runner"]
	out["ref"] = full["ref"]
	return out
}

func normalizeBodyText(s string) string {
	return strings.TrimSpace(wsRe.ReplaceAllString(s, " "))
}

// RuleEvalInput supplies deterministic Stage 0 inputs to EvaluateDeterministicRequestRules.
type RuleEvalInput struct {
	Request              map[string]any
	OriginTask           map[string]any
	LinkedPRs            []map[string]any
	TotalExtractedPRs    *int
	LinkedIssues         []map[string]any
	TotalExtractedIssues *int
	OpenRequests         []map[string]any
}

func noShortCircuit() map[string]any {
	return map[string]any{
		"shortCircuit":         false,
		"deterministicDismiss": false,
		"ruleId":               nil,
		"reasonCode":           "",
		"finalReason":          "",
		"deterministicReason":  "",
		"dismissMessage":       "",
	}
}

func issueKeyOfRequest(r map[string]any) string {
	if r == nil {
		return ""
	}
	if iss := mapField(r, "issue"); iss != nil {
		if k := strings.ToUpper(strings.TrimSpace(verifyloop.AnyString(iss["key"]))); k != "" {
			return k
		}
	}
	return strings.ToUpper(strings.TrimSpace(verifyloop.AnyString(r["issueKey"])))
}

func sliceLenAny(v any) int {
	switch x := v.(type) {
	case []any:
		return len(x)
	case []map[string]any:
		return len(x)
	case []string:
		return len(x)
	default:
		return 0
	}
}

// EvaluateDeterministicRequestRules applies the 5 objective Stage 0 rules (0 LLM tokens).
// Never auto-dismisses deploy/ops tasks, partial/fetchError payloads, truncated-body
// duplicate candidates, or requests with non-clear/stale safety screens or adverse reviews.
func EvaluateDeterministicRequestRules(in RuleEvalInput) map[string]any {
	req := in.Request
	if req == nil {
		return noShortCircuit()
	}
	if strings.TrimSpace(verifyloop.AnyString(req["fetchError"])) != "" {
		return noShortCircuit()
	}

	title := verifyloop.AnyString(req["title"])
	body := verifyloop.AnyString(req["body"])
	fullText := title + "\n" + body
	if IsRequestSafetyBlocking(req) || nonPRBlockerOpsRe.MatchString(fullText) {
		return noShortCircuit()
	}

	prListComplete := in.TotalExtractedPRs == nil || len(in.LinkedPRs) >= *in.TotalExtractedPRs

	// Rule 1: Stall nag whose ALL cited PRs are closed or merged.
	if stallNagTitleRe.MatchString(title) && len(in.LinkedPRs) > 0 && prListComplete {
		allClosed := true
		parts := make([]string, 0, len(in.LinkedPRs))
		for _, p := range in.LinkedPRs {
			st := verifyloop.AnyString(p["state"])
			if st != "merged" && st != "closed" {
				allClosed = false
				break
			}
			parts = append(parts, fmt.Sprintf("%s#%d (%s)", verifyloop.AnyString(p["repo"]), intField(p, "number"), st))
		}
		if allClosed {
			desc := strings.Join(parts, ", ")
			reason := "Stall nag whose cited PR(s) are no longer open: " + desc
			return map[string]any{
				"shortCircuit":         true,
				"deterministicDismiss": true,
				"ruleId":               "rule1_stall_nag",
				"bucket":               BucketDeterministicDismiss,
				"reasonCode":           "stale_merged_or_closed",
				"finalReason":          reason,
				"deterministicReason":  reason,
				"dismissMessage":       fmt.Sprintf("Stale stall nag: cited PR(s) already closed/merged (%s).", desc),
			}
		}
	}

	// Rule 2: PR-lifecycle blocker whose sole referenced PR is already merged or closed.
	if len(in.LinkedPRs) == 1 && prListComplete {
		pr := in.LinkedPRs[0]
		prNum := intField(pr, "number")
		prState := verifyloop.AnyString(pr["state"])
		prMentioned := mentionsPRNumber(title, prNum) || strings.Contains(body, "can't merge until you answer this")
		isLifecycle := prLifecyclePhrase.MatchString(fullText) || strings.Contains(strings.ToLower(verifyloop.AnyString(req["agent"])), "babysit")
		if prMentioned && isLifecycle && (prState == "merged" || prState == "closed") {
			when := firstNonEmpty(verifyloop.AnyString(pr["mergedAt"]), verifyloop.AnyString(pr["closedAt"]), "verified live")
			repo := verifyloop.AnyString(pr["repo"])
			reason := fmt.Sprintf("PR-scoped request for %s#%d, which is already %s (%s)", repo, prNum, prState, when)
			return map[string]any{
				"shortCircuit":         true,
				"deterministicDismiss": true,
				"ruleId":               "rule2_merged_pr_blocker",
				"bucket":               BucketDeterministicDismiss,
				"reasonCode":           "stale_merged_or_closed",
				"finalReason":          reason,
				"deterministicReason":  reason,
				"dismissMessage":       fmt.Sprintf("Stale: %s#%d is already %s.", repo, prNum, prState),
			}
		}
	}

	// Rule 3: Exact duplicate of a newer open request with empty payloads on both sides.
	titleTrimmed := strings.TrimSpace(title)
	if titleTrimmed != "" {
		reqKey := verifyloop.AnyString(req["key"])
		reqProj := verifyloop.AnyString(req["project"])
		reqCreated := verifyloop.AnyString(req["createdAt"])
		reqNormBody := normalizeBodyText(body)
		reqKind := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(req["kind"])))
		reqIssueKey := issueKeyOfRequest(req)
		reqBodyTrunc, _ := req["bodyTruncated"].(bool)

		reqHasPayloads := sliceLenAny(req["cells"]) > 0 ||
			sliceLenAny(req["files"]) > 0 ||
			req["tool"] != nil ||
			sliceLenAny(req["questions"]) > 0

		if !reqBodyTrunc && !reqHasPayloads {
			for _, other := range in.OpenRequests {
				if other == nil || verifyloop.AnyString(other["key"]) == reqKey {
					continue
				}
				if strings.TrimSpace(verifyloop.AnyString(other["fetchError"])) != "" {
					continue
				}
				if obTrunc, _ := other["bodyTruncated"].(bool); obTrunc {
					continue
				}
				if verifyloop.AnyString(other["project"]) != reqProj {
					continue
				}
				if strings.TrimSpace(verifyloop.AnyString(other["title"])) != titleTrimmed {
					continue
				}
				if verifyloop.AnyString(other["createdAt"]) <= reqCreated {
					continue
				}
				if normalizeBodyText(verifyloop.AnyString(other["body"])) != reqNormBody {
					continue
				}
				otherKind := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(other["kind"])))
				if reqKind != "" && otherKind != "" && reqKind != otherKind {
					continue
				}
				if issueKeyOfRequest(other) != reqIssueKey {
					continue
				}
				if sliceLenAny(other["cells"]) > 0 ||
					sliceLenAny(other["files"]) > 0 ||
					other["tool"] != nil ||
					sliceLenAny(other["questions"]) > 0 {
					continue
				}
				dupKey := verifyloop.AnyString(other["key"])
				reason := fmt.Sprintf("Exact duplicate of newer open request %s with identical title in %s", dupKey, reqProj)
				return map[string]any{
					"shortCircuit":         true,
					"deterministicDismiss": true,
					"ruleId":               "rule3_exact_duplicate",
					"duplicateOf":          dupKey,
					"bucket":               BucketDeterministicDismiss,
					"reasonCode":           "duplicate",
					"finalReason":          reason,
					"deterministicReason":  reason,
					"dismissMessage":       fmt.Sprintf("Duplicate of newer open request %s.", dupKey),
				}
			}
		}
	}

	// Rule 4: Explicit origin task is Canceled / Won't Do.
	if in.OriginTask != nil {
		st := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(in.OriginTask["status"])))
		cat := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(in.OriginTask["category"])))
		if st == "canceled" || st == "won't do" || cat == "canceled" {
			oKey := verifyloop.AnyString(in.OriginTask["key"])
			oSt := verifyloop.AnyString(in.OriginTask["status"])
			reason := fmt.Sprintf("Origin task %s is already %s", oKey, oSt)
			return map[string]any{
				"shortCircuit":         true,
				"deterministicDismiss": true,
				"ruleId":               "rule4_origin_canceled",
				"bucket":               BucketDeterministicDismiss,
				"reasonCode":           "stale_origin_task_closed",
				"finalReason":          reason,
				"deterministicReason":  reason,
				"dismissMessage":       fmt.Sprintf("Stale: origin task %s is %s.", oKey, oSt),
			}
		}
	}

	// Rule 5: Sole linked issue is explicitly Canceled / Won't Do (no originTask, all extracted issues resolved).
	allIssuesResolved := in.TotalExtractedIssues == nil || *in.TotalExtractedIssues == len(in.LinkedIssues)
	if in.OriginTask == nil && issueKeyOfRequest(req) == "" && allIssuesResolved && len(in.LinkedIssues) == 1 && len(in.LinkedPRs) == 0 {
		iss := in.LinkedIssues[0]
		st := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(iss["status"])))
		cat := strings.ToLower(strings.TrimSpace(verifyloop.AnyString(iss["category"])))
		if st == "canceled" || st == "won't do" || cat == "canceled" {
			iKey := verifyloop.AnyString(iss["key"])
			iSt := verifyloop.AnyString(iss["status"])
			reason := fmt.Sprintf("Only referenced issue %s is already %s", iKey, iSt)
			return map[string]any{
				"shortCircuit":         true,
				"deterministicDismiss": true,
				"ruleId":               "rule5_linked_issue_canceled",
				"bucket":               BucketDeterministicDismiss,
				"reasonCode":           "stale_merged_or_closed",
				"finalReason":          reason,
				"deterministicReason":  reason,
				"dismissMessage":       fmt.Sprintf("Stale: linked issue %s is %s.", iKey, iSt),
			}
		}
	}

	return noShortCircuit()
}

func mapField(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	sub, _ := m[key].(map[string]any)
	return sub
}

func intField(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	switch x := m[key].(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	default:
		return 0
	}
}

func cutStr(s string, maxLen int) string {
	if maxLen > 0 && len(s) > maxLen {
		return s[:maxLen]
	}
	return s
}

func collapseWS(s string, maxLen int) string {
	return cutStr(strings.TrimSpace(wsRe.ReplaceAllString(s, " ")), maxLen)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
