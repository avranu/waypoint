package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ForgePR is a pull request (GitLab: merge request) as its forge reports it.
type ForgePR struct {
	Number  int      `json:"number"`
	Title   string   `json:"title"`
	Body    string   `json:"body"`
	URL     string   `json:"url"`
	State   string   `json:"state"` // open, draft, closed, merged
	Author  string   `json:"author"`
	BaseRef string   `json:"base_ref"`
	HeadRef string   `json:"head_ref"`
	HeadSHA string   `json:"head_sha"`
	Labels  []string `json:"labels"`
	// Its life and size, when the forge says (nil: not told).
	OpenedAt     *time.Time `json:"opened_at,omitempty"`
	MergedAt     *time.Time `json:"merged_at,omitempty"`
	ClosedAt     *time.Time `json:"closed_at,omitempty"`
	MergedBy     string     `json:"merged_by,omitempty"`
	Additions    *int       `json:"additions,omitempty"`
	Deletions    *int       `json:"deletions,omitempty"`
	ChangedFiles *int       `json:"changed_files,omitempty"`
	Commits      *int       `json:"commits,omitempty"`
	// Mergeable: the forge says it merges cleanly (nil: not told, or still
	// working it out). HeadRepo is the repo the head branch lives in
	// (differs from the base's for a fork).
	Mergeable *bool  `json:"mergeable,omitempty"`
	HeadRepo  string `json:"head_repo,omitempty"`
	// MergeSHA is the commit a merged pull request became (WP-132).
	MergeSHA          string `json:"merge_sha,omitempty"`
	baseSHA, startSHA string
	sameRepo          bool
	fromFork          bool
	actor             string
	hookAction        string
	addedLabel        string
	requested         []string
	wipAuto           bool
	mergeMute         bool
	// declineArm records the pull request with Merge automatically declined,
	// in the transaction that stores it: a head no review read is never an
	// open row the setting could arm first (audit 5311.2).
	declineArm bool
	// botChecked, botHold, and botSkippedText: dependency-bot screening result
	// computed by recordPR outside its transaction (the screen may call a model,
	// WP-2710). If a dependency-bot PR reaches screenPull without botChecked,
	// screenPull fails closed and holds it. botSkippedText is set when a
	// settled dependency-bot PR records its state transition during a transient
	// screen outage while keeping its previously-screened title, so callers
	// must skip mention scanning on its unscreened body (audit 5940.2).
	botChecked     bool
	botHold        bool
	botSkippedText bool
}

// LineComment is one line comment of a review, on the new side of the diff.
type LineComment struct {
	Path string
	Line int
	Body string
}

// PostedReview is what a forge returned for a review it accepted.
type PostedReview struct {
	ID  string
	URL string
}

// ForgePRs is what bots need from a forge; httpForgeClient implements it
// for GitHub, Forgejo and GitLab.
type ForgePRs interface {
	GetPR(ctx context.Context, f *Forge, repo string, number int) (*ForgePR, error)
	// PRDiff is the pull request's unified diff against its base.
	PRDiff(ctx context.Context, f *Forge, repo string, pr *ForgePR) (string, error)
	// FileAt reads a file at a commit; ErrNotFound if it isn't there.
	FileAt(ctx context.Context, f *Forge, repo, path, ref string) (string, error)
	// ReviewBodies are the pull request's reviews and conversation
	// comments (author and text), newest last, for spotting the bot's
	// markers.
	ReviewBodies(ctx context.Context, f *Forge, repo string, number int) ([]ForgeComment, error)
	// PostReview posts a COMMENT review at sha with line comments.
	PostReview(ctx context.Context, f *Forge, repo string, pr *ForgePR, body string, comments []LineComment) (*PostedReview, error)
	// React adds emoji (eyes, +1, -1, confused, rocket, heart) to the pull
	// request, or to one of its comments when commentID is set, and returns
	// an id to remove it by.
	React(ctx context.Context, f *Forge, repo string, number int, commentID, emoji string) (string, error)
	Unreact(ctx context.Context, f *Forge, repo string, number int, commentID, emoji, id string) error
	// PostPRComment posts a conversation comment (GitLab: a merge request note).
	PostPRComment(ctx context.Context, f *Forge, repo string, number int, body string) (*ForgeComment, error)
}

// ForgePRLister lists a repo's recently updated pull requests, so their
// records stay current when webhooks are missed (httpForgeClient has it).
type ForgePRLister interface {
	ListPRs(ctx context.Context, f *Forge, repo string) ([]*ForgePR, error)
}

// ForgeHeadPRFinder lists the open pull requests from one branch, as the
// forge filters or pages them, so a pull request isn't missed in a busy repo
// that ListPRs' one page doesn't reach (httpForgeClient has it).
type ForgeHeadPRFinder interface {
	OpenPRsFromHead(ctx context.Context, f *Forge, repo, head string) ([]*ForgePR, error)
}

// ForgeCommitDiff reads the unified diff between two commits on a repo, for
// deterministic PR churn / heuristic-churn analysis on external pushes
// (WP-2232, WP-ADR170). httpForgeClient implements it.
type ForgeCommitDiff interface {
	CompareDiff(ctx context.Context, f *Forge, repo, base, head string) (string, error)
}

// OpenPRsFromHead is the open pull requests from branch head of repo: GitLab
// and GitHub filter on the branch; Forgejo is paged through its open ones.
func (c *httpForgeClient) OpenPRsFromHead(ctx context.Context, f *Forge, repo, head string) ([]*ForgePR, error) {
	var out []*ForgePR
	switch f.Kind {
	case "gitlab":
		var list []glMR
		if err := c.do(ctx, f, http.MethodGet, glProject(repo)+"/merge_requests?state=opened&per_page=50&source_branch="+url.QueryEscape(head), nil, &list); err != nil {
			return nil, err
		}
		for _, m := range list {
			out = append(out, m.pr(repo))
		}
		return out, nil
	case "github":
		owner, _, _ := strings.Cut(repo, "/")
		var list []apiPR
		if err := c.do(ctx, f, http.MethodGet, fmt.Sprintf("/repos/%s/pulls?state=open&per_page=50&head=%s", repo, url.QueryEscape(owner+":"+head)), nil, &list); err != nil {
			return nil, err
		}
		for _, a := range list {
			out = append(out, a.pr())
		}
		return out, nil
	}
	for page := 1; page <= maxForgePages; page++ {
		var list []apiPR
		if err := c.do(ctx, f, http.MethodGet, fmt.Sprintf("/repos/%s/pulls?state=open&limit=50&page=%d", repo, page), nil, &list); err != nil {
			return nil, err
		}
		for _, a := range list {
			if p := a.pr(); p.HeadRef == head {
				out = append(out, p)
			}
		}
		if len(list) < 50 {
			break
		}
	}
	return out, nil
}

// raw fetches a non-JSON body (a diff, a file) up to limit bytes.
func (c *httpForgeClient) raw(ctx context.Context, f *Forge, path, accept string, limit int64) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase(f)+path, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", accept)
	if f.token != "" {
		switch f.Kind {
		case "github":
			req.Header.Set("Authorization", "Bearer "+f.token)
		case "gitlab":
			req.Header.Set("PRIVATE-TOKEN", f.token)
		default:
			req.Header.Set("Authorization", "token "+f.token)
		}
	}
	resp, err := c.send(f, req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", ErrNotFound
	}
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return "", &forgeAPIError{method: http.MethodGet, path: path, status: resp.StatusCode, body: strings.TrimSpace(string(b))}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return "", err
	}
	if int64(len(b)) > limit {
		return "", errDiffTooLarge
	}
	return string(b), nil
}

var errDiffTooLarge = errors.New("the diff is too large to review")

// maxDiffBytes bounds a diff Waypoint downloads; reviews use far less.
const maxDiffBytes = 8 << 20

type apiPR struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
	Merged  bool   `json:"merged"`
	Draft   bool   `json:"draft"`
	User    struct {
		Login    string `json:"login"`
		Username string `json:"username"`
	} `json:"user"`
	Head struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Mergeable      *bool  `json:"mergeable"`
	MergeCommitSHA string `json:"merge_commit_sha"`
	Base           struct {
		Ref string `json:"ref"`
	} `json:"base"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	CreatedAt *time.Time `json:"created_at"`
	MergedAt  *time.Time `json:"merged_at"`
	ClosedAt  *time.Time `json:"closed_at"`
	MergedBy  *struct {
		Login    string `json:"login"`
		Username string `json:"username"`
	} `json:"merged_by"`
	// Only GitHub's single pull request (not its list) and Forgejo say these.
	Additions    *int `json:"additions"`
	Deletions    *int `json:"deletions"`
	ChangedFiles *int `json:"changed_files"`
	Commits      *int `json:"commits"`
}

// draftTitle: Forgejo marks work in progress by title.
func draftTitle(t string) bool {
	l := strings.ToLower(strings.TrimSpace(t))
	return strings.HasPrefix(l, "wip:") || strings.HasPrefix(l, "[wip]") || strings.HasPrefix(l, "draft:")
}

func (a apiPR) pr() *ForgePR {
	p := &ForgePR{Number: a.Number, Title: a.Title, Body: a.Body, URL: a.HTMLURL, State: a.State,
		Author: cmp(a.User.Login, a.User.Username), BaseRef: a.Base.Ref, HeadRef: a.Head.Ref, HeadSHA: a.Head.SHA}
	switch {
	case a.Merged || (a.State == "closed" && a.MergedAt != nil):
		p.State = "merged"
	case a.State == "open" && (a.Draft || draftTitle(a.Title)):
		p.State = "draft"
	}
	for _, l := range a.Labels {
		p.Labels = append(p.Labels, l.Name)
	}
	p.OpenedAt, p.MergedAt, p.ClosedAt = a.CreatedAt, a.MergedAt, a.ClosedAt
	if a.MergedBy != nil {
		p.MergedBy = cmp(a.MergedBy.Login, a.MergedBy.Username)
	}
	p.Additions, p.Deletions, p.ChangedFiles, p.Commits = a.Additions, a.Deletions, a.ChangedFiles, a.Commits
	p.Mergeable = a.Mergeable
	if draftTitle(a.Title) {
		p.Mergeable, p.mergeMute = nil, true
	}
	if p.State == "merged" {
		p.MergeSHA = a.MergeCommitSHA
	}
	if a.Head.Repo != nil {
		p.HeadRepo = a.Head.Repo.FullName
	}
	return p
}

// gitlabForkRepoPrefix marks a GitLab fork MR whose source project's path
// isn't known: the REST API names only its id. The stored head_repo must not
// be empty for one, since the SQL same-repo checks let an empty value pass (the
// rows recorded before Waypoint stored it).
const gitlabForkRepoPrefix = "gitlab-project:"

// glHead says where a GitLab merge request's head lives, from its project ids
// (which decide) and the source project's path, "" when not given. A fork
// whose path isn't given, or contradicts the ids, gets the id marker.
func glHead(source, target int64, path, repo string) (headRepo string, sameRepo, fromFork bool) {
	switch {
	case source == 0 || target == 0:
		return path, false, false
	case source == target:
		return repo, true, false
	case path == "" || strings.EqualFold(path, repo):
		return gitlabForkRepoPrefix + strconv.FormatInt(source, 10), false, true
	}
	return path, false, true
}

// keptHeadRepo is the head repo to write over a pull request's stored one, ""
// to keep that: the id marker doesn't replace a fork's path a webhook gave.
func keptHeadRepo(stored, next, repo string) string {
	if strings.HasPrefix(next, gitlabForkRepoPrefix) && stored != "" &&
		!strings.HasPrefix(stored, gitlabForkRepoPrefix) && !strings.EqualFold(stored, repo) {
		return ""
	}
	return next
}

// forkName names a fork's head repo for a person.
func forkName(headRepo string) string {
	if id, ok := strings.CutPrefix(headRepo, gitlabForkRepoPrefix); ok {
		return "GitLab project " + id
	}
	return headRepo
}

// headRepoOf is the repo fp's head lives in, "" when the forge didn't say.
func headRepoOf(fp *ForgePR, repo string) string {
	if fp.fromFork && strings.EqualFold(fp.HeadRepo, repo) {
		return ""
	}
	if fp.HeadRepo == "" && fp.sameRepo && !fp.fromFork {
		return repo
	}
	return fp.HeadRepo
}

// isForkPR reports whether fp is known to come from a repository other than repo.
func isForkPR(fp *ForgePR, repo string) bool {
	if fp.fromFork {
		return true
	}
	hr := headRepoOf(fp, repo)
	return hr != "" && !strings.EqualFold(hr, repo)
}

func (c *httpForgeClient) GetPR(ctx context.Context, f *Forge, repo string, number int) (*ForgePR, error) {
	if f.Kind == "gitlab" {
		return c.glGetPR(ctx, f, repo, number)
	}
	var a apiPR
	if err := c.do(ctx, f, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d", repo, number), nil, &a); err != nil {
		return nil, err
	}
	return a.pr(), nil
}

func (c *httpForgeClient) PRDiff(ctx context.Context, f *Forge, repo string, pr *ForgePR) (string, error) {
	switch f.Kind {
	case "github":
		return c.raw(ctx, f, fmt.Sprintf("/repos/%s/pulls/%d", repo, pr.Number), "application/vnd.github.v3.diff", maxDiffBytes)
	case "gitlab":
		return c.glDiff(ctx, f, repo, pr.Number)
	}
	return c.raw(ctx, f, fmt.Sprintf("/repos/%s/pulls/%d.diff", repo, pr.Number), "text/plain", maxDiffBytes)
}

// PRDiffHead returns the commit SHA that Forgejo/Gitea's pull request diff ref
// (refs/pull/{number}/head) currently points to. Forgejo updates that ref
// asynchronously after a branch push, so GET /pulls/{n} can report the new
// branch head while GET /pulls/{n}.diff still serves the previous head's diff
// (WP-2567). GitHub and GitLab return ErrUnsupported.
func (c *httpForgeClient) PRDiffHead(ctx context.Context, f *Forge, repo string, number int) (string, error) {
	if f.Kind == "github" || f.Kind == "gitlab" {
		return "", ErrUnsupported
	}
	var raw json.RawMessage
	if err := c.do(ctx, f, http.MethodGet, fmt.Sprintf("/repos/%s/git/refs/pull/%d/head", repo, number), nil, &raw); err != nil {
		return "", err
	}
	type gitRef struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	wantRef := fmt.Sprintf("refs/pull/%d/head", number)
	var list []gitRef
	if err := json.Unmarshal(raw, &list); err == nil {
		for _, r := range list {
			if r.Ref == wantRef && r.Object.SHA != "" {
				return r.Object.SHA, nil
			}
		}
		if len(list) == 1 && list[0].Object.SHA != "" {
			return list[0].Object.SHA, nil
		}
		return "", fmt.Errorf("pull ref %s not found in response", wantRef)
	}
	var one gitRef
	if err := json.Unmarshal(raw, &one); err == nil && one.Object.SHA != "" {
		return one.Object.SHA, nil
	}
	return "", fmt.Errorf("unreadable pull ref %s response", wantRef)
}

// CompareDiff reads the unified diff between base and head (or head alone when
// base is empty), capped to maxPushDiffBytes.
func (c *httpForgeClient) CompareDiff(ctx context.Context, f *Forge, repo, base, head string) (string, error) {
	if head == "" {
		return "", nil
	}
	switch f.Kind {
	case "github":
		if base != "" {
			return c.raw(ctx, f, fmt.Sprintf("/repos/%s/compare/%s...%s", repo, url.PathEscape(base), url.PathEscape(head)), "application/vnd.github.v3.diff", maxPushDiffBytes)
		}
		return c.raw(ctx, f, fmt.Sprintf("/repos/%s/commits/%s", repo, url.PathEscape(head)), "application/vnd.github.v3.diff", maxPushDiffBytes)
	case "gitlab":
		if base != "" {
			var res struct {
				Diffs []struct {
					OldPath string `json:"old_path"`
					NewPath string `json:"new_path"`
					Diff    string `json:"diff"`
				} `json:"diffs"`
			}
			if err := c.do(ctx, f, http.MethodGet, fmt.Sprintf("%s/repository/compare?from=%s&to=%s", glProject(repo), url.QueryEscape(base), url.QueryEscape(head)), nil, &res); err != nil {
				return "", err
			}
			var b strings.Builder
			for _, d := range res.Diffs {
				fmt.Fprintf(&b, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n%s\n", d.OldPath, d.NewPath, d.OldPath, d.NewPath, d.Diff)
				if b.Len() >= maxPushDiffBytes {
					break
				}
			}
			return b.String(), nil
		}
		return "", nil
	}
	// Forgejo / Gitea
	if base == "" {
		return c.fjCommitDiff(ctx, f, repo, head, maxPushDiffBytes)
	}
	return c.fjCompareDiff(ctx, f, repo, base, head)
}

// maxPushDiffCommits bounds the commits of one push whose diffs Forgejo is
// asked for, one call each.
const maxPushDiffCommits = 30

// fjCompareDiff is CompareDiff on Forgejo and Gitea, whose API compare answers
// in JSON only (a ".diff" suffix is read as part of the head's name and not
// found): it lists the commits from base to head and joins their diffs,
// oldest first, leaving out merge commits (their diff is the base's work,
// not the push's). A push it can't read whole is an error, not the diff of
// its last commit alone.
func (c *httpForgeClient) fjCompareDiff(ctx context.Context, f *Forge, repo, base, head string) (string, error) {
	var cmp struct {
		TotalCommits int `json:"total_commits"`
		Commits      []struct {
			SHA     string `json:"sha"`
			Parents []struct {
				SHA string `json:"sha"`
			} `json:"parents"`
		} `json:"commits"`
	}
	if err := c.do(ctx, f, http.MethodGet, fmt.Sprintf("/repos/%s/compare/%s...%s", repo, url.PathEscape(base), url.PathEscape(head)), nil, &cmp); err != nil {
		return "", fmt.Errorf("compare %s...%s: %w", short(base), short(head), err)
	}
	n := max(cmp.TotalCommits, len(cmp.Commits))
	if n > maxPushDiffCommits {
		return "", fmt.Errorf("compare %s...%s: %d commits, more than the %d whose diffs are read", short(base), short(head), n, maxPushDiffCommits)
	}
	if len(cmp.Commits) < cmp.TotalCommits {
		return "", fmt.Errorf("compare %s...%s: the forge listed %d of its %d commits", short(base), short(head), len(cmp.Commits), cmp.TotalCommits)
	}
	// The forge lists them newest first, as git log does.
	var b strings.Builder
	for i := len(cmp.Commits) - 1; i >= 0; i-- {
		cm := cmp.Commits[i]
		if cm.SHA == "" || len(cm.Parents) > 1 {
			continue
		}
		left := maxPushDiffBytes - b.Len()
		if left <= 0 {
			break
		}
		d, err := c.fjCommitDiff(ctx, f, repo, cm.SHA, int64(left))
		if errors.Is(err, errDiffTooLarge) && b.Len() > 0 {
			// the size cap, as RecordPRPushDiff truncates: the commits
			// before it are kept
			break
		}
		if err != nil {
			return "", err
		}
		b.WriteString(d)
		if d != "" && !strings.HasSuffix(d, "\n") {
			b.WriteByte('\n')
		}
	}
	return b.String(), nil
}

// fjCommitDiff is one commit's diff against its first parent on Forgejo and
// Gitea.
func (c *httpForgeClient) fjCommitDiff(ctx context.Context, f *Forge, repo, sha string, limit int64) (string, error) {
	d, err := c.raw(ctx, f, fmt.Sprintf("/repos/%s/git/commits/%s.diff", repo, url.PathEscape(sha)), "text/plain", limit)
	if err != nil {
		return "", fmt.Errorf("read commit %s's diff: %w", short(sha), err)
	}
	return d, nil
}

// maxRepoFile bounds config and instruction files read from a repo.
const maxRepoFile = 256 << 10

func (c *httpForgeClient) FileAt(ctx context.Context, f *Forge, repo, path, ref string) (string, error) {
	esc := strings.Join(mapStrings(strings.Split(path, "/"), url.PathEscape), "/")
	switch f.Kind {
	case "github":
		return c.raw(ctx, f, fmt.Sprintf("/repos/%s/contents/%s?ref=%s", repo, esc, url.QueryEscape(ref)), "application/vnd.github.raw", maxRepoFile)
	case "gitlab":
		return c.raw(ctx, f, fmt.Sprintf("%s/repository/files/%s/raw?ref=%s", glProject(repo), url.PathEscape(path), url.QueryEscape(ref)), "text/plain", maxRepoFile)
	}
	return c.raw(ctx, f, fmt.Sprintf("/repos/%s/raw/%s?ref=%s", repo, esc, url.QueryEscape(ref)), "text/plain", maxRepoFile)
}

func mapStrings(in []string, f func(string) string) []string {
	out := make([]string, len(in))
	for n, s := range in {
		out[n] = f(s)
	}
	return out
}

func (c *httpForgeClient) ReviewBodies(ctx context.Context, f *Forge, repo string, number int) ([]ForgeComment, error) {
	if f.Kind == "gitlab" {
		return c.glListMRNotes(ctx, f, repo, number)
	}
	var out []ForgeComment
	q := "per_page=100"
	if f.Kind != "github" {
		q = "limit=50"
	}
	var reviews []struct {
		Body  string `json:"body"`
		State string `json:"state"`
		User  struct {
			Login    string `json:"login"`
			Username string `json:"username"`
		} `json:"user"`
	}
	if err := c.do(ctx, f, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d/reviews?%s", repo, number, q), nil, &reviews); err != nil {
		return nil, err
	}
	for _, r := range reviews {
		if strings.EqualFold(r.State, "PENDING") {
			continue
		}
		out = append(out, ForgeComment{Author: cmp(r.User.Login, r.User.Username), Body: r.Body})
	}
	cs, err := c.ListComments(ctx, f, repo, number)
	if err != nil {
		return nil, err
	}
	return append(out, cs...), nil
}

func (c *httpForgeClient) PostReview(ctx context.Context, f *Forge, repo string, pr *ForgePR, body string, comments []LineComment) (*PostedReview, error) {
	if f.Kind == "gitlab" {
		return c.glPostReview(ctx, f, repo, pr, body, comments)
	}
	lines := make([]map[string]any, 0, len(comments))
	for _, cm := range comments {
		if f.Kind == "github" {
			lines = append(lines, map[string]any{"path": cm.Path, "line": cm.Line, "side": "RIGHT", "body": cm.Body})
		} else {
			lines = append(lines, map[string]any{"path": cm.Path, "new_position": cm.Line, "old_position": 0, "body": cm.Body})
		}
	}
	var res struct {
		ID      int64  `json:"id"`
		HTMLURL string `json:"html_url"`
	}
	err := c.do(ctx, f, http.MethodPost, fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, pr.Number), map[string]any{
		"commit_id": pr.HeadSHA, "event": "COMMENT", "body": body, "comments": lines,
	}, &res)
	if err != nil {
		return nil, err
	}
	u := res.HTMLURL
	if u == "" {
		u = pr.URL
	}
	return &PostedReview{ID: strconv.FormatInt(res.ID, 10), URL: u}, nil
}

func (c *httpForgeClient) React(ctx context.Context, f *Forge, repo string, number int, commentID, emoji string) (string, error) {
	if f.Kind == "gitlab" {
		path := fmt.Sprintf("%s/merge_requests/%d/award_emoji", glProject(repo), number)
		if commentID != "" {
			path = fmt.Sprintf("%s/merge_requests/%d/notes/%s/award_emoji", glProject(repo), number, url.PathEscape(commentID))
		}
		var res struct {
			ID int64 `json:"id"`
		}
		if err := c.do(ctx, f, http.MethodPost, path, map[string]string{"name": glEmoji(emoji)}, &res); err != nil {
			return "", err
		}
		return strconv.FormatInt(res.ID, 10), nil
	}
	if f.Kind != "github" {
		_ = c.Unreact(ctx, f, repo, number, commentID, emoji, "")
	}
	path := fmt.Sprintf("/repos/%s/issues/%d/reactions", repo, number)
	if commentID != "" {
		path = fmt.Sprintf("/repos/%s/issues/comments/%s/reactions", repo, url.PathEscape(commentID))
	}
	var res struct {
		ID int64 `json:"id"`
	}
	if err := c.do(ctx, f, http.MethodPost, path, map[string]string{"content": emoji}, &res); err != nil {
		return "", err
	}
	return strconv.FormatInt(res.ID, 10), nil
}

func (c *httpForgeClient) Unreact(ctx context.Context, f *Forge, repo string, number int, commentID, emoji, id string) error {
	switch f.Kind {
	case "gitlab":
		path := fmt.Sprintf("%s/merge_requests/%d/award_emoji/%s", glProject(repo), number, url.PathEscape(id))
		if commentID != "" {
			path = fmt.Sprintf("%s/merge_requests/%d/notes/%s/award_emoji/%s", glProject(repo), number, url.PathEscape(commentID), url.PathEscape(id))
		}
		return c.do(ctx, f, http.MethodDelete, path, nil, nil)
	case "github":
		path := fmt.Sprintf("/repos/%s/issues/%d/reactions/%s", repo, number, url.PathEscape(id))
		if commentID != "" {
			path = fmt.Sprintf("/repos/%s/issues/comments/%s/reactions/%s", repo, url.PathEscape(commentID), url.PathEscape(id))
		}
		return c.do(ctx, f, http.MethodDelete, path, nil, nil)
	}
	path := fmt.Sprintf("/repos/%s/issues/%d/reactions", repo, number)
	if commentID != "" {
		path = fmt.Sprintf("/repos/%s/issues/comments/%s/reactions", repo, url.PathEscape(commentID))
	}
	return c.do(ctx, f, http.MethodDelete, path, map[string]string{"content": emoji}, nil)
}

func glEmoji(e string) string {
	switch e {
	case "+1":
		return "thumbsup"
	case "-1":
		return "thumbsdown"
	case "hooray":
		return "tada"
	case "rocket", "heart", "confused", "eyes":
		return e
	}
	return e
}

type glMR struct {
	// The projects the source and target branches live in (a fork's differ).
	SourceProjectID int64    `json:"source_project_id"`
	TargetProjectID int64    `json:"target_project_id"`
	IID             int      `json:"iid"`
	Title           string   `json:"title"`
	Description     string   `json:"description"`
	State           string   `json:"state"`
	Draft           bool     `json:"draft"`
	WebURL          string   `json:"web_url"`
	SourceBranch    string   `json:"source_branch"`
	TargetBranch    string   `json:"target_branch"`
	SHA             string   `json:"sha"`
	Labels          []string `json:"labels"`
	Author          struct {
		Username string `json:"username"`
	} `json:"author"`
	CreatedAt *time.Time `json:"created_at"`
	MergedAt  *time.Time `json:"merged_at"`
	ClosedAt  *time.Time `json:"closed_at"`
	// merge_user replaced merged_by (GitLab 14.7); older servers send only the latter.
	MergeUser *struct {
		Username string `json:"username"`
	} `json:"merge_user"`
	MergedBy *struct {
		Username string `json:"username"`
	} `json:"merged_by"`
	MergeStatus     string `json:"merge_status"` // can_be_merged, cannot_be_merged, checking, unchecked
	MergeCommitSHA  string `json:"merge_commit_sha"`
	SquashCommitSHA string `json:"squash_commit_sha"`
	ChangesCount    string `json:"changes_count"` // "12", or "1000+"
	DiffRefs        struct {
		BaseSHA  string `json:"base_sha"`
		HeadSHA  string `json:"head_sha"`
		StartSHA string `json:"start_sha"`
	} `json:"diff_refs"`
}

func (c *httpForgeClient) glGetPR(ctx context.Context, f *Forge, repo string, number int) (*ForgePR, error) {
	var m glMR
	if err := c.do(ctx, f, http.MethodGet, fmt.Sprintf("%s/merge_requests/%d", glProject(repo), number), nil, &m); err != nil {
		return nil, err
	}
	return m.pr(repo), nil
}

func (m glMR) pr(repo string) *ForgePR {
	state := glState(m.State)
	if state == "open" && m.Draft {
		state = "draft"
	}
	head := cmp(m.DiffRefs.HeadSHA, m.SHA)
	headRepo, sameRepo, fromFork := glHead(m.SourceProjectID, m.TargetProjectID, "", repo)
	p := &ForgePR{Number: m.IID, Title: m.Title, Body: m.Description, URL: m.WebURL, State: state,
		Author: m.Author.Username, BaseRef: m.TargetBranch, HeadRef: m.SourceBranch, HeadSHA: head, Labels: m.Labels,
		OpenedAt: m.CreatedAt, MergedAt: m.MergedAt, ClosedAt: m.ClosedAt,
		baseSHA: m.DiffRefs.BaseSHA, startSHA: m.DiffRefs.StartSHA,
		HeadRepo: headRepo, sameRepo: sameRepo, fromFork: fromFork}
	switch {
	case m.MergeUser != nil:
		p.MergedBy = m.MergeUser.Username
	case m.MergedBy != nil:
		p.MergedBy = m.MergedBy.Username
	}
	if state == "merged" {
		p.MergeSHA = cmp(m.MergeCommitSHA, m.SquashCommitSHA)
	}
	if n, err := strconv.Atoi(m.ChangesCount); err == nil {
		p.ChangedFiles = &n
	}
	switch m.MergeStatus {
	case "can_be_merged":
		p.Mergeable = ptr(true)
	case "cannot_be_merged", "cannot_be_merged_recheck":
		p.Mergeable = ptr(false)
	}
	return p
}

// ListPRs lists a repo's most recently updated pull requests, open or not,
// for keeping their records current between webhooks.
func (c *httpForgeClient) ListPRs(ctx context.Context, f *Forge, repo string) ([]*ForgePR, error) {
	var out []*ForgePR
	switch f.Kind {
	case "gitlab":
		var list []glMR
		if err := c.do(ctx, f, http.MethodGet, glProject(repo)+"/merge_requests?state=all&order_by=updated_at&sort=desc&per_page=50", nil, &list); err != nil {
			return nil, err
		}
		for _, m := range list {
			out = append(out, m.pr(repo))
		}
		return out, nil
	case "github":
		var list []apiPR
		if err := c.do(ctx, f, http.MethodGet, fmt.Sprintf("/repos/%s/pulls?state=all&sort=updated&direction=desc&per_page=50", repo), nil, &list); err != nil {
			return nil, err
		}
		for _, a := range list {
			out = append(out, a.pr())
		}
		return out, nil
	}
	var list []apiPR
	if err := c.do(ctx, f, http.MethodGet, fmt.Sprintf("/repos/%s/pulls?state=all&sort=recentupdate&limit=50", repo), nil, &list); err != nil {
		return nil, err
	}
	for _, a := range list {
		out = append(out, a.pr())
	}
	return out, nil
}

// glIndexLines maps each "diff --git" header of a merge request to its
// "index old..new" line. Only the raw diff has them, and it stops short on a
// large merge request, so it isn't used as the diff itself. A file (or a whole
// request, on a GitLab without the endpoint) that is missing has no line.
func (c *httpForgeClient) glIndexLines(ctx context.Context, f *Forge, repo string, number int) map[string]string {
	raw, err := c.raw(ctx, f, fmt.Sprintf("%s/merge_requests/%d/raw_diffs", glProject(repo), number), "text/plain", maxDiffBytes)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	header := ""
	// A hunk's body lines all start with ' ', '+', '-' or '\', so neither
	// prefix can be file content.
	for line := range strings.SplitSeq(raw, "\n") {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			header = line
		case header != "" && strings.HasPrefix(line, "index "):
			out[header] = line
			header = ""
		}
	}
	return out
}

// glDiff rebuilds a unified diff from the merge request's per-file diffs, with
// the blob hashes PR overlap detection compares bases by (audit #6000).
func (c *httpForgeClient) glDiff(ctx context.Context, f *Forge, repo string, number int) (string, error) {
	var b strings.Builder
	index := c.glIndexLines(ctx, f, repo, number)
	for page := 1; page <= maxForgePages; page++ {
		var files []struct {
			OldPath     string `json:"old_path"`
			NewPath     string `json:"new_path"`
			NewFile     bool   `json:"new_file"`
			DeletedFile bool   `json:"deleted_file"`
			Diff        string `json:"diff"`
		}
		if err := c.do(ctx, f, http.MethodGet, fmt.Sprintf("%s/merge_requests/%d/diffs?per_page=100&page=%d", glProject(repo), number, page), nil, &files); err != nil {
			return "", err
		}
		for _, d := range files {
			old, nw := "a/"+d.OldPath, "b/"+d.NewPath
			if d.NewFile {
				old = "/dev/null"
			}
			if d.DeletedFile {
				nw = "/dev/null"
			}
			header := fmt.Sprintf("diff --git a/%s b/%s", d.OldPath, d.NewPath)
			b.WriteString(header + "\n")
			if line := index[header]; line != "" {
				b.WriteString(line + "\n")
			}
			fmt.Fprintf(&b, "--- %s\n+++ %s\n%s", old, nw, d.Diff)
			if !strings.HasSuffix(d.Diff, "\n") {
				b.WriteByte('\n')
			}
			if b.Len() > maxDiffBytes {
				return "", errDiffTooLarge
			}
		}
		if len(files) < 100 {
			break
		}
	}
	return b.String(), nil
}

func (c *httpForgeClient) glListMRNotes(ctx context.Context, f *Forge, repo string, number int) ([]ForgeComment, error) {
	var out []ForgeComment
	for page := 1; page <= maxForgePages; page++ {
		var list []glNote
		if err := c.do(ctx, f, http.MethodGet, fmt.Sprintf("%s/merge_requests/%d/notes?per_page=100&page=%d", glProject(repo), number, page), nil, &list); err != nil {
			return nil, err
		}
		for _, n := range list {
			out = append(out, ForgeComment{ID: strconv.FormatInt(n.ID, 10), Author: n.Author.Username, Body: n.Body})
		}
		if len(list) < 100 {
			break
		}
	}
	return out, nil
}

// glPostReview posts the summary as a note and each line comment as a
// discussion on the diff (GitLab has no single review object to post).
func (c *httpForgeClient) glPostReview(ctx context.Context, f *Forge, repo string, pr *ForgePR, body string, comments []LineComment) (*PostedReview, error) {
	for _, cm := range comments {
		err := c.do(ctx, f, http.MethodPost, fmt.Sprintf("%s/merge_requests/%d/discussions", glProject(repo), pr.Number), map[string]any{
			"body": cm.Body,
			"position": map[string]any{
				"position_type": "text", "base_sha": pr.baseSHA, "start_sha": pr.startSHA, "head_sha": pr.HeadSHA,
				"new_path": cm.Path, "old_path": cm.Path, "new_line": cm.Line,
			},
		}, nil)
		if err != nil {
			return nil, err
		}
	}
	var n glNote
	if err := c.do(ctx, f, http.MethodPost, fmt.Sprintf("%s/merge_requests/%d/notes", glProject(repo), pr.Number), map[string]string{"body": body}, &n); err != nil {
		return nil, err
	}
	return &PostedReview{ID: strconv.FormatInt(n.ID, 10), URL: pr.URL + "#note_" + strconv.FormatInt(n.ID, 10)}, nil
}

func (c *httpForgeClient) PostPRComment(ctx context.Context, f *Forge, repo string, number int, body string) (*ForgeComment, error) {
	if f.Kind != "gitlab" {
		return c.PostComment(ctx, f, repo, number, body)
	}
	var n glNote
	if err := c.do(ctx, f, http.MethodPost, fmt.Sprintf("%s/merge_requests/%d/notes", glProject(repo), number), map[string]string{"body": body}, &n); err != nil {
		return nil, err
	}
	return &ForgeComment{ID: strconv.FormatInt(n.ID, 10), Author: n.Author.Username, Body: n.Body, UpdatedAt: time.Now()}, nil
}
