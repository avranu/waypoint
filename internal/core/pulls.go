package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/prchurn"
	"git.jmann.me/claude/waypoint/internal/core/udiff"
	"git.jmann.me/claude/waypoint/internal/lazyre"
	"git.jmann.me/claude/waypoint/internal/opencode"
)

// PR events; they reach automations, live updates and webhooks.
const (
	EvPRUpdated = "pr.updated"
	EvPRCommand = "pr.command"
	EvBotRun    = "bot.run"
	// EvPRActivity: a review or comment joined a pull request's history.
	EvPRActivity = "pr.activity"
)

// PullRequest is a pull (merge) request of an attached repo.
type PullRequest struct {
	ID         int64     `json:"id"`
	ForgeID    int64     `json:"forge_id"`
	Repo       string    `json:"repo"`
	Number     int       `json:"number"`
	Title      string    `json:"title"`
	Author     string    `json:"author"`
	URL        string    `json:"url"`
	BaseRef    string    `json:"base_ref"`
	HeadRef    string    `json:"head_ref"`
	HeadSHA    string    `json:"head_sha"`
	State      string    `json:"state"` // open, draft, closed, merged
	Labels     []string  `json:"labels"`
	BotsPaused bool      `json:"bots_paused"`
	UpdatedAt  time.Time `json:"updated_at"`
	// Its life on the forge (WP-D15).
	OpenedAt     *time.Time `json:"opened_at"`
	MergedAt     *time.Time `json:"merged_at"`
	ClosedAt     *time.Time `json:"closed_at"`
	MergedBy     string     `json:"merged_by,omitempty"`
	Agent        string     `json:"agent,omitempty"` // the coding agent its text names
	Additions    *int       `json:"additions"`
	Deletions    *int       `json:"deletions"`
	ChangedFiles *int       `json:"changed_files"`
	Commits      *int       `json:"commits"`
	// Where it stands for merging (WP-D21): the forge's word on conflicts,
	// the review gate as last posted, CI on the head, and merge when ready.
	Mergeable  *bool      `json:"mergeable"`
	GateState  string     `json:"gate_state,omitempty"`
	CIState    string     `json:"ci_state,omitempty"` // pending, passed, failed, none
	ArmedAt    *time.Time `json:"armed_at,omitempty"`
	ArmedAgent string     `json:"armed_agent,omitempty"`
	ArmedStyle string     `json:"armed_style,omitempty"`
	ArmedLabel bool       `json:"armed_label,omitempty"`
	// Outside: from someone who isn't a Waypoint person, waiting for a
	// person to approve it (WP-281); agents and bots leave it alone.
	Outside        bool `json:"outside,omitempty"`
	forgeAuthor    string
	rereadComments bool
	labelOff       bool
	armedNote      string
	armedBy        *int64
	gateNote       string
	gateSHA        string
	gateOpen       int
	ciSHA          string
	ciAnnouncedSHA string
	files          []string
	fileLines      map[string]int
	fileHashes     map[string]string
	fileChanges    map[string]string
	diffLines      int
	filesKnown     bool
	tooLarge       bool
	headRepo       string
	headAt         *time.Time
	armDeclined    int
	carriedSHA     string
	carriedFromSHA string
	carriedAt      *time.Time
	mergeReadAt    *time.Time
	mergeSince     *time.Time
	mergeRetryN    int
	mergeRetrySHA  string
	// Draft-first (WP-158): Waypoint holds it as a draft and marks it ready;
	// when, at which head, and the status id and checks that head had then.
	WipAuto       bool       `json:"wip_auto,omitempty"`
	ReadyAt       *time.Time `json:"ready_at,omitempty"`
	readySHA      string
	readyStatusID int64
	readyChecks   []string
	readySkipped  []string
	// The merge queue (WP-222): when it joined its base's queue.
	QueuedAt *time.Time `json:"queued_at,omitempty"`
	// MergeSHA is the commit it became when merged: a squash or merge commit
	// is what deployments of its base run (WP-23, WP-D19).
	MergeSHA string `json:"merge_sha,omitempty"`
	// Superseded (WP-2157): replaced by other pull requests; disarmed,
	// babysit-stopped, bots skipped, and blocked from merging. supersededBy
	// stays unexported on PullRequest so raw PR structs (e.g. BotRun.PR) never
	// leak hidden cross-project refs; PRSummary.SupersededBy is actor-filtered.
	SupersededAt   *time.Time `json:"superseded_at,omitempty"`
	supersededBy   []SupersededRef
	SupersededNote string `json:"superseded_note,omitempty"`
	// sessionID is the agent session that opened this PR via Waypoint (WP-2519),
	// 0 when opened outside a session or adopted from the forge.
	sessionID int64
}

// SupersededRef names a pull request that replaces another (WP-2157).
type SupersededRef struct {
	PRID   int64  `json:"pr_id,omitempty"`
	Repo   string `json:"repo"`
	Number int    `json:"number"`
	Apart  bool   `json:"apart,omitempty"`
}

// supersededByText formats pr's replacements relative to pr.Repo ("#682, #683",
// or "owner/repo#12" for another repo), redacting replacements from unrelated
// projects (Apart) so shared messages never leak hidden cross-project PRs.
func (pr *PullRequest) supersededByText() string {
	return formatSupersededBy(pr.Repo, pr.supersededBy)
}

func formatSupersededBy(ownRepo string, refs []SupersededRef) string {
	if len(refs) == 0 {
		return "another pull request"
	}
	parts := make([]string, 0, len(refs))
	apartAdded := false
	for _, r := range refs {
		if r.Apart {
			if !apartAdded {
				parts = append(parts, "another pull request")
				apartAdded = true
			}
			continue
		}
		if strings.EqualFold(r.Repo, ownRepo) || r.Repo == "" {
			parts = append(parts, fmt.Sprintf("#%d", r.Number))
		} else {
			parts = append(parts, fmt.Sprintf("%s#%d", r.Repo, r.Number))
		}
	}
	return strings.Join(parts, ", ")
}

const prCols = `id, forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, labels, bots_paused, updated_at,
	opened_at, merged_at, closed_at, merged_by, agent, additions, deletions, changed_files, commits,
	mergeable, gate_state, gate_note, gate_sha, gate_open, ci_state, ci_sha, ci_announced_sha, armed_at, armed_by, armed_agent, armed_style, armed_label, armed_note,
	head_repo, head_at, arm_declined, mergeable_read_at, mergeable_since, merge_retry_n, merge_retry_sha,
	wip_auto, ready_at, ready_sha, ready_status_id, ready_checks, queued_at, outside, forge_author, merge_sha, ready_skipped, carried_sha, carried_from_sha, carried_at,
	superseded_at, superseded_by, superseded_note, session_id, reread_comments`

func scanPR(sc interface{ Scan(...any) error }) (*PullRequest, error) {
	var p PullRequest
	var labels string
	var up int64
	var opened, merged, closed, adds, dels, files, commits, mergeable, armedAt, armedBy, headAt, readAt, since, carriedAt, supersededAt, sessionID sql.NullInt64
	var armedLabel, wipAuto, rereadComments int
	var readyAt, queuedAt sql.NullInt64
	var readyChecks, readySkipped, supersededBy string
	if err := sc.Scan(&p.ID, &p.ForgeID, &p.Repo, &p.Number, &p.Title, &p.Author, &p.URL, &p.BaseRef, &p.HeadRef,
		&p.HeadSHA, &p.State, &labels, &p.BotsPaused, &up,
		&opened, &merged, &closed, &p.MergedBy, &p.Agent, &adds, &dels, &files, &commits,
		&mergeable, &p.GateState, &p.gateNote, &p.gateSHA, &p.gateOpen, &p.CIState, &p.ciSHA, &p.ciAnnouncedSHA,
		&armedAt, &armedBy, &p.ArmedAgent, &p.ArmedStyle, &armedLabel, &p.armedNote,
		&p.headRepo, &headAt, &p.armDeclined, &readAt, &since, &p.mergeRetryN, &p.mergeRetrySHA,
		&wipAuto, &readyAt, &p.readySHA, &p.readyStatusID, &readyChecks, &queuedAt, &p.Outside, &p.forgeAuthor, &p.MergeSHA, &readySkipped, &p.carriedSHA, &p.carriedFromSHA, &carriedAt,
		&supersededAt, &supersededBy, &p.SupersededNote, &sessionID, &rereadComments); err != nil {
		return nil, err
	}
	p.sessionID = sessionID.Int64
	p.rereadComments = rereadComments != 0
	p.ArmedLabel, p.labelOff = armedLabel == 1, armedLabel == 2
	p.WipAuto, p.ReadyAt, p.QueuedAt = wipAuto == 1, ptrTime(readyAt), ptrTime(queuedAt)
	p.SupersededAt = ptrTime(supersededAt)
	if supersededBy != "" {
		_ = json.Unmarshal([]byte(supersededBy), &p.supersededBy)
	}
	_ = json.Unmarshal([]byte(readyChecks), &p.readyChecks)
	_ = json.Unmarshal([]byte(readySkipped), &p.readySkipped)
	if mergeable.Valid {
		p.Mergeable = ptr(mergeable.Int64 != 0)
	}
	p.ArmedAt, p.armedBy, p.headAt = ptrTime(armedAt), ptrInt(armedBy), ptrTime(headAt)
	p.mergeReadAt, p.mergeSince, p.carriedAt = ptrTime(readAt), ptrTime(since), ptrTime(carriedAt)
	_ = json.Unmarshal([]byte(labels), &p.Labels)
	if p.Labels == nil {
		p.Labels = []string{}
	}
	p.UpdatedAt = msTime(up)
	p.OpenedAt, p.MergedAt, p.ClosedAt = ptrTime(opened), ptrTime(merged), ptrTime(closed)
	p.Additions, p.Deletions, p.ChangedFiles, p.Commits = ptrIntN(adds), ptrIntN(dels), ptrIntN(files), ptrIntN(commits)
	return &p, nil
}

func ptrIntN(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

// prPageURL is Waypoint's page for a pull request, where every finding kept
// on it is shown; empty where Waypoint has no address (WP-1421).
func prPageURL(base string, prID int64) string {
	if base == "" {
		return ""
	}
	return fmt.Sprintf("%s/agents?tab=pulls&pr=%d", base, prID)
}

func (s *Service) prByID(ctx context.Context, q queryer, id int64) (*PullRequest, error) {
	p, err := scanPR(q.QueryRowContext(ctx, `SELECT `+prCols+` FROM pull_requests WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("pull request")
	}
	return p, err
}

func (s *Service) prByNumber(ctx context.Context, q queryer, forgeID int64, repo string, number int) (*PullRequest, error) {
	p, err := scanPR(q.QueryRowContext(ctx, `SELECT `+prCols+` FROM pull_requests WHERE forge_id = ? AND repo = ? AND number = ?`, forgeID, repo, number))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

// botProjects are the projects with repo attached and bots on there.
func (s *Service) botProjects(ctx context.Context, forgeID int64, repo string) ([]int64, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT project_id FROM project_repos WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND bots = 1 ORDER BY project_id`, forgeID, repo)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// mirrorAuthorRE: a mirror opens a Forgejo copy of a GitHub pull request
// and names who opened the original in its first line.
var mirrorAuthorRE = lazyre.New(`^_Opened on GitHub by \*\*([^*\n]+)\*\* as `)

// isForgeSyncBranch reports whether ref is a forge-sync mirror branch
// (forge-sync/pr/*).
func isForgeSyncBranch(ref string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(ref)), "forge-sync/pr/")
}

// isMirrored reports whether pr is a mirrored copy (a forge-sync/pr/* branch
// or a PR whose unwrapped Author differs from its forge-reported forgeAuthor,
// which only occurs for MirrorAccount copies).
func (pr *PullRequest) isMirrored() bool {
	if pr == nil {
		return false
	}
	if isForgeSyncBranch(pr.HeadRef) {
		return true
	}
	return pr.forgeAuthor != "" && pr.Author != "" && !strings.EqualFold(strings.TrimSpace(pr.forgeAuthor), strings.TrimSpace(pr.Author))
}

// effectiveAuthor is who wrote a pull request: for f's configured mirror
// account copying GitHub pull requests, the GitHub author named on the first
// line; for any other account (or when no mirror account is configured), the
// forge-reported author as-is (WP-2706).
func effectiveAuthor(f *Forge, author, body string) string {
	if isMirrorAccount(f, author) {
		if m := mirrorAuthorRE.FindStringSubmatch(strings.TrimSpace(body)); m != nil {
			return m[1]
		}
	}
	return author
}

// knownBots are accounts that aren't people, beyond GitHub's "[bot]" logins.
var knownBots = []string{"renovate", "dependabot", "github-actions", "forgejo-actions", "llm-review", "automerge", "release-please"}

// isBotLogin reports whether login is a GitHub App "[bot]" login (with a valid
// non-empty bot prefix) or an exact match in knownBots. Heuristic "-bot" /
// "_bot" suffixes and "<known>-" prefixes are rejected because any user can
// register such accounts (WP-2707).
func isBotLogin(login string) bool {
	l := strings.ToLower(strings.TrimSpace(login))
	if l == "" {
		return false
	}
	if validTrustedRelayedReviewBot(l) {
		return true
	}
	return slices.Contains(knownBots, l)
}

// onForgePull records a pull request webhook and, when it brings a new
// head, readiness or a reopening, fires pr.updated in each project with bots
// on for the repo. It returns any recordPR error so callers skip mention
// scanning on unscreened text (audit 5940.2).
func (s *Service) onForgePull(ctx context.Context, f *Forge, repo string, fp *ForgePR) error {
	var attached int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM project_repos WHERE forge_id = ? AND repo = ? COLLATE NOCASE`, f.ID, repo).Scan(&attached); err != nil || attached == 0 {
		return nil
	}
	orig := fp
	if fp.HeadSHA == "" || fp.Author == "" {
		if c, ok := s.Forges.(ForgePRs); ok {
			if full, err := c.GetPR(ctx, f, repo, fp.Number); err == nil {
				full.actor, full.hookAction, full.addedLabel, full.MergedBy, full.requested = fp.actor, fp.hookAction, fp.addedLabel, cmp(full.MergedBy, fp.MergedBy), fp.requested
				if full.OpenedAt == nil {
					full.OpenedAt = fp.OpenedAt
				}
				if fp.HeadRepo != "" && !strings.EqualFold(fp.HeadRepo, repo) &&
					(full.HeadRepo == "" || strings.HasPrefix(full.HeadRepo, gitlabForkRepoPrefix)) {
					full.HeadRepo = fp.HeadRepo
					full.fromFork = full.fromFork || fp.fromFork
				}
				fp = full
			} else {
				s.log.WarnContext(ctx, "read pull request", "repo", repo, "number", fp.Number, "err", err)
			}
		}
	}
	pr, err := s.recordPR(ctx, f, repo, fp, true)
	if orig != nil && fp != orig {
		orig.botChecked, orig.botHold, orig.botSkippedText = fp.botChecked, fp.botHold, fp.botSkippedText
	}
	if err != nil {
		s.log.WarnContext(ctx, "record pull request", "repo", repo, "number", fp.Number, "err", err)
		return err
	}
	s.afterPRRecorded(ctx, f, pr)
	return nil
}

// recordPR stores a pull request as its forge reports it, and what changed
// in its history; with fire, a change bots care about fires pr.updated.
// Without it, only a new head of a live pull request that had one does, so
// the bots hear of a push once, whoever reads it first (WP-129).
func (s *Service) recordPR(ctx context.Context, f *Forge, repo string, fp *ForgePR, fire bool) (*PullRequest, error) {
	if fp == nil || fp.Number <= 0 {
		return nil, fmt.Errorf("the forge answered with no pull request number for %s", repo)
	}
	var out *PullRequest
	var later []*Event
	var ended bool
	projects, err := s.botProjects(ctx, f.ID, repo)
	if err != nil {
		return nil, err
	}
	attached, err := s.attachedProject(ctx, s.db.R, f.ID, repo)
	if err != nil {
		return nil, err
	}
	var botLogin string
	if fire && len(fp.requested) > 0 && len(projects) > 0 {
		botLogin = s.forgeBotLogin(ctx, f)
	}
	live := fp.State == "open" || fp.State == "draft"
	var keepOldTitleOnTransient bool
	prevPR, prevErr := s.prByNumber(ctx, s.db.R, f.ID, repo, fp.Number)
	if isDependencyBotPR(prevPR, fp) {
		reasons, transient := s.botTextScreen(ctx, fp.Title+"\n\n"+fp.Body)
		if transient {
			// Never fall through into mention/link scanning on unscreened
			// dependency-bot text during a transient screen outage, whether the
			// PR is already recorded, first-seen, or already held (audit 5940.2, 5947.1).
			fp.botSkippedText = true
		}
		if transient && prevErr == nil && prevPR != nil && !prevPR.Outside {
			if live {
				// Transient safety-screen failure on an already-recorded,
				// non-outside open/draft dependency-bot PR: fail closed for
				// this sync or merge without destructively disarming or
				// revoking its gate (audit 5832.1).
				return nil, fmt.Errorf("screen dependency-bot pull request %s#%d: %s", repo, fp.Number, strings.Join(reasons, "; "))
			}
			// Closing or merging a previously-clean dependency-bot PR must not
			// be blocked by a transient screen outage (audit 5919.5): record
			// the state transition while keeping the previously-screened title
			// and skipping unscreened body mention extraction.
			keepOldTitleOnTransient = true
			fp.botChecked = true
			fp.botHold = false
		} else {
			fp.botChecked = true
			fp.botHold = len(reasons) > 0
		}
	}
	voice := s.prVoice(ctx, f)
	// A push that only merged the base in carries the earlier review (WP-1808).
	// Decided here, from the diff, and applied in the transaction that records
	// the head, so no read sees the new head with its waits restarted and then
	// not.
	var carry *headCarry
	// A draft someone made ready by editing its title (not markReady): does
	// the edit start a run of the checks? Asked before the transaction.
	var readyEditRuns bool
	if fp.HeadSHA != "" && (fp.State == "open" || fp.State == "draft") {
		if prevErr == nil {
			prev := prevPR
			if prev != nil && prev.State == "draft" && fp.State == "open" && prev.HeadSHA == fp.HeadSHA && !sameSHA(prev.readySHA, fp.HeadSHA) {
				var rerr error
				if readyEditRuns, rerr = s.ciRunsOnEdit(ctx, f, repo, fp.HeadSHA); rerr != nil {
					// A failed read is not "no run": hold it as if the edit runs
					// the checks (fullRunStalled lifts the hold where it does not).
					s.log.WarnContext(ctx, "read the workflows for a draft made ready by an edit", "repo", repo, "pr", fp.Number, "err", rerr)
					readyEditRuns = true
				}
			}
			carry = s.carryDecision(ctx, f, repo, prev, fp)
		}
	}
	var mergeableCleared, headChanged bool
	var reheld, reholdQueued, reholdGateGreen, releasedOutside bool
	var renumberRetroOld *PullRequest
	var renumberRetroSHA string
	err = s.write(ctx, SystemActor(), func(t *tx) error {
		old, err := s.prByNumber(ctx, t, f.ID, repo, fp.Number)
		if err != nil {
			return err
		}
		var headBefore bool
		if !fire && old != nil && old.HeadSHA != "" && fp.HeadSHA != "" && fp.HeadSHA != old.HeadSHA {
			var n int
			if err := t.QueryRowContext(ctx, `SELECT count(*) FROM pr_events WHERE pr_id = ? AND sha = ?`, old.ID, fp.HeadSHA).Scan(&n); err != nil {
				return err
			}
			headBefore = n > 0
		}
		labels := fp.Labels
		if labels == nil {
			labels = []string{}
		}
		lb, _ := json.Marshal(labels)
		author := effectiveAuthor(f, fp.Author, fp.Body)
		now := s.nowMS()
		ended = !live && old != nil && (old.State == "open" || old.State == "draft")
		storeTitle := excerpt(stripWIP(fp.Title), 300)
		skipUnscreenedText := false
		if keepOldTitleOnTransient {
			if old != nil && !old.Outside {
				storeTitle = old.Title
				skipUnscreenedText = true
			} else {
				fp.botHold = true
			}
		}
		merged, closed := nullTime(fp.MergedAt), nullTime(fp.ClosedAt)
		if fp.State == "merged" && merged == nil && (old == nil || old.MergedAt == nil) {
			merged = now
		}
		if (fp.State == "merged" || fp.State == "closed") && closed == nil && (old == nil || old.ClosedAt == nil) {
			closed = now
		}
		agent := codingAgent(fp.Body, author)
		var headAt any
		if fp.HeadSHA != "" {
			headAt = now
		}
		headRepo := headRepoOf(fp, repo)
		if old != nil {
			headRepo = keptHeadRepo(old.headRepo, headRepo, repo)
		}
		_, err = t.ExecContext(ctx, `INSERT INTO pull_requests(forge_id, repo, number, title, author, url, base_ref, head_ref, head_sha, state, labels, created_at, updated_at,
				opened_at, merged_at, closed_at, merged_by, agent, additions, deletions, changed_files, commits, head_repo, head_at, forge_author, merge_sha)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?, coalesce(?, ?),?,?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(forge_id, repo, number) DO UPDATE SET title = excluded.title, author = CASE WHEN excluded.author = '' THEN author ELSE excluded.author END,
				forge_author = CASE WHEN excluded.forge_author = '' THEN forge_author ELSE excluded.forge_author END,
				url = excluded.url, base_ref = excluded.base_ref, head_ref = excluded.head_ref,
				queued_at = CASE WHEN excluded.base_ref NOT IN ('', base_ref) AND base_ref != '' THEN NULL ELSE queued_at END,
				head_sha = CASE WHEN excluded.head_sha = '' THEN head_sha ELSE excluded.head_sha END,
				head_repo = CASE WHEN excluded.head_repo = '' THEN head_repo ELSE excluded.head_repo END,
				head_at = CASE WHEN excluded.head_sha != '' AND (excluded.head_sha != head_sha OR head_at IS NULL) THEN excluded.head_at ELSE head_at END,
				carried_sha = CASE WHEN excluded.head_sha != '' AND excluded.head_sha != head_sha THEN '' ELSE carried_sha END,
				carried_from_sha = CASE WHEN excluded.head_sha != '' AND excluded.head_sha != head_sha THEN '' ELSE carried_from_sha END,
				carried_at = CASE WHEN excluded.head_sha != '' AND excluded.head_sha != head_sha THEN NULL ELSE carried_at END,
				arm_declined = CASE WHEN arm_declined = 2 AND excluded.state = 'open' AND ((head_sha != '' AND excluded.head_sha NOT IN ('', head_sha)) OR state != 'open')
					THEN 0 ELSE arm_declined END,
				state = excluded.state, labels = excluded.labels, updated_at = excluded.updated_at,
				ready_at = CASE WHEN excluded.state = 'draft' AND state != 'draft' THEN NULL ELSE ready_at END,
				ready_sha = CASE WHEN excluded.state = 'draft' AND state != 'draft' AND (ready_cand != 0 OR ready_status_id = 0) THEN '' ELSE ready_sha END,
				ready_cand = CASE WHEN excluded.state = 'draft' AND state != 'draft' THEN 0 ELSE ready_cand END,
				opened_at = coalesce(?, opened_at),
				merged_at = CASE WHEN ? THEN NULL ELSE coalesce(excluded.merged_at, merged_at) END,
				closed_at = CASE WHEN ? THEN NULL ELSE coalesce(excluded.closed_at, closed_at) END,
				merged_by = CASE WHEN excluded.merged_by = '' THEN merged_by ELSE excluded.merged_by END,
				merge_sha = CASE WHEN ? THEN '' WHEN excluded.merge_sha = '' THEN merge_sha ELSE excluded.merge_sha END,
				agent = CASE WHEN excluded.agent = '' THEN agent ELSE excluded.agent END,
				additions = coalesce(excluded.additions, additions), deletions = coalesce(excluded.deletions, deletions),
				changed_files = coalesce(excluded.changed_files, changed_files), commits = coalesce(excluded.commits, commits)`,
			f.ID, repo, fp.Number, storeTitle, author, fp.URL, fp.BaseRef, fp.HeadRef, fp.HeadSHA, fp.State, string(lb), now, now,
			nullTime(fp.OpenedAt), now, merged, closed, fp.MergedBy, agent,
			nullIntP(fp.Additions), nullIntP(fp.Deletions), nullIntP(fp.ChangedFiles), nullIntP(fp.Commits), headRepo, headAt, fp.Author, fp.MergeSHA,
			nullTime(fp.OpenedAt), live, live, live)
		if err != nil {
			return err
		}
		pr, err := s.prByNumber(ctx, t, f.ID, repo, fp.Number)
		if err != nil || pr == nil {
			return cmpErr(err, notFound("pull request"))
		}
		if fp.declineArm && pr.ArmedAt == nil {
			labeled := live && slices.ContainsFunc(pr.Labels, func(l string) bool { return strings.EqualFold(l, automergeLabel) })
			if pr.armDeclined != 1 || (labeled && !pr.labelOff) {
				if _, err := t.ExecContext(ctx, `UPDATE pull_requests
					SET arm_declined = 1,
						armed_label = CASE WHEN ? AND armed_label = 0 THEN 2 ELSE armed_label END
					WHERE id = ? AND armed_at IS NULL`, labeled, pr.ID); err != nil {
					return err
				}
				pr.armDeclined = 1
				if labeled {
					pr.labelOff = true
				}
			}
		}
		switch {
		case fp.State == "merged":
			err = closeLineSpan(ctx, t, pr.ID, s.now(), "merged")
		case old != nil && fp.BaseRef != "" && old.BaseRef != "" && fp.BaseRef != old.BaseRef:
			err = closeLineSpan(ctx, t, pr.ID, s.now(), "base changed")
		}
		if err != nil {
			return err
		}
		if carry != nil && old != nil && old.HeadSHA == carry.from && pr.HeadSHA == fp.HeadSHA {
			if err := s.applyCarry(ctx, t, pr.ID, pr.HeadSHA, carry); err != nil {
				return err
			}
			pr.carriedSHA, pr.carriedFromSHA, pr.carriedAt = pr.HeadSHA, carry.contentSHA, ptrTime(sql.NullInt64{Int64: carry.contentAt, Valid: true})
		} else if carry == nil && old != nil && old.HeadSHA != "" && pr.HeadSHA == fp.HeadSHA && !kernel.SameSHA(old.HeadSHA, pr.HeadSHA) && pr.carriedSHA == "" && isRenumberCommitTx(ctx, t, pr.ID, pr.HeadSHA) {
			// recordRenumber wrote the renumber event between carryDecision and
			// this transaction: apply the carry atomically here so the push
			// never drops the renumber carry (WP-2153).
			csha, cat, copied, err := s.applyRenumberCarryTx(ctx, t, old, pr.HeadSHA)
			if err != nil {
				return err
			}
			pr.carriedSHA, pr.carriedFromSHA, pr.carriedAt = pr.HeadSHA, csha, ptrTime(sql.NullInt64{Int64: cat, Valid: true})
			if copied {
				renumberRetroOld, renumberRetroSHA = old, pr.HeadSHA
			}
		}
		wasQueued := pr.QueuedAt != nil
		if err := s.screenPull(ctx, t, voice, pr, fp); err != nil {
			return err
		}
		reheld, reholdQueued, reholdGateGreen, releasedOutside = false, false, false, false
		if pr.Outside {
			reheld = old != nil && !old.Outside
			reholdQueued = wasQueued
			reholdGateGreen = pr.HeadSHA != "" && pr.gateSHA == pr.HeadSHA && pr.GateState == GatePending && pr.gateNote != outsideGateNote
		} else if old != nil && old.Outside {
			releasedOutside = true
		}
		if fp.wipAuto || s.ownDraftComing(f.ID, repo, fp) {
			if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET wip_auto = 1 WHERE id = ?`, pr.ID); err != nil {
				return err
			}
			pr.WipAuto = true
		}
		if readyEditRuns && old != nil && old.State == "draft" && pr.State == "open" && old.HeadSHA == pr.HeadSHA && !sameSHA(pr.readySHA, pr.HeadSHA) {
			if err := s.markReadyByEdit(ctx, t, pr, now); err != nil {
				return err
			}
		}
		headChanged = fp.HeadSHA != "" && (old == nil || old.HeadSHA != fp.HeadSHA)
		if fp.mergeMute {
			if err := forgetMergeable(ctx, t, pr.ID); err != nil {
				return err
			}
			pr.Mergeable = nil
		} else if err := s.noteMergeable(ctx, t, pr, headChanged, fp.Mergeable); err != nil {
			return err
		}
		if fp.Mergeable != nil {
			pr.Mergeable = fp.Mergeable
		}
		mergeableCleared = live && !pr.Outside && !fp.mergeMute && old != nil && old.Mergeable != nil && !*old.Mergeable && fp.Mergeable != nil && *fp.Mergeable
		if err := s.armByLabel(ctx, t, f, old, pr, fp, live); err != nil {
			return err
		}
		out = pr
		if !pr.Outside && !skipUnscreenedText {
			s.recordPRMentions(ctx, t, f.ID, repo, pr.ID, stripWIP(fp.Title)+"\n"+fp.Body)
		}
		history := prHistory(old, pr, fp.actor, now)
		if err := s.savePREvents(ctx, t, pr, history, attached, old != nil); err != nil {
			return err
		}
		if ended && fp.State == "merged" && attached != 0 {
			t.emit(withHint(&Event{Kind: EvPRActivity, ProjectID: attached, New: "merged", Quiet: true, Data: map[string]any{"pr_id": pr.ID}}, stackParentHint(pr.ID)))
		}
		if pr.Outside {
			return nil
		}
		if len(history) > 0 && attached != 0 {
			t.emit(&Event{Kind: EvPRActivity, ProjectID: attached, New: history[len(history)-1].kind, Data: map[string]any{"pr_id": pr.ID}})
		} else if old != nil && live && old.BaseRef != "" && pr.BaseRef != "" && old.BaseRef != pr.BaseRef && attached != 0 {
			// A read that names no base is not a retarget.
			t.emit(&Event{Kind: EvPRActivity, ProjectID: attached, New: "edited", Data: map[string]any{"pr_id": pr.ID}})
		}
		if fire && live {
			for _, l := range addedLabels(old, pr) {
				for _, pid := range projects {
					t.emit(&Event{Kind: EvPRLabeled, ProjectID: pid, New: l, Data: prEventData(pr, map[string]any{"label": l})})
				}
			}
			for _, who := range fp.requested {
				bot := botLogin != "" && strings.EqualFold(who, botLogin)
				for _, pid := range projects {
					t.emit(&Event{Kind: EvPRReviewRequested, ProjectID: pid, New: who, Data: prEventData(pr, map[string]any{"reviewer": who, "bot": bot})})
				}
			}
		}
		reason := prChange(old, pr)
		if reason == "" && old != nil && old.Outside && live && pr.HeadSHA != "" {
			reason = "opened"
		}
		if !fire {
			if reason == "pushed" && !headBefore {
				for _, pid := range projects {
					later = append(later, &Event{Kind: EvPRUpdated, ProjectID: pid, New: reason, Data: prEventData(pr, map[string]any{"reason": reason})})
				}
			}
			return nil
		}
		if reason == "" {
			return nil
		}
		for _, pid := range projects {
			t.emit(&Event{Kind: EvPRUpdated, ProjectID: pid, New: reason, Data: prEventData(pr, map[string]any{"reason": reason})})
		}
		return nil
	})
	if err == nil && renumberRetroOld != nil {
		oldPR, sha := renumberRetroOld, renumberRetroSHA
		s.goBG(func() { s.renumberedHash(withoutLineLocks(context.WithoutCancel(ctx)), oldPR, sha) })
	}
	if err == nil && len(later) > 0 {
		at := s.now().UTC()
		for _, e := range later {
			e.At = at
		}
		bg := withoutLineLocks(context.WithoutCancel(ctx))
		s.goBG(func() { s.dispatch(bg, SystemActor(), later) })
	}
	if err == nil && ended && out != nil {
		s.clearPRAuditDeferred(ctx, out.ID)
		bg, endedPR := withoutLineLocks(context.WithoutCancel(ctx)), out
		s.goBG(func() { s.nudgeMergeWaiters(bg, endedPR) })
		s.goBG(func() {
			note := fmt.Sprintf("Closed automatically: pull request %s#%d is %s, so this close review request is moot.", endedPR.Repo, endedPR.Number, endedPR.State)
			s.closeOpenPRCloseRequests(bg, endedPR.ID, note)
		})
	}
	if err == nil && (ended || headChanged) {
		bg := withoutLineLocks(context.WithoutCancel(ctx))
		s.goBG(func() { s.skipStaleRuns(bg) })
	}
	if err == nil && out != nil && mergeableCleared {
		bg, prID := withoutLineLocks(context.WithoutCancel(ctx)), out.ID
		s.goBG(func() { s.nudgeHeldStackedChildrenByPRID(bg, prID) })
	}
	if err == nil && out != nil && (mergeableCleared || (headChanged && !ended && (out.State == "open" || out.State == "draft") && !out.Outside)) {
		if deferred, derr := s.prAuditDeferred(ctx, out.ID); derr == nil && deferred {
			bg, prID := withoutLineLocks(context.WithoutCancel(ctx)), out.ID
			s.goBG(func() { s.requestPRAudit(bg, prID) })
		}
	}
	if err == nil && releasedOutside && out != nil {
		s.activateReleasedPRLinks(ctx, f, out)
	}
	if err == nil && out != nil && (reheld || reholdQueued || reholdGateGreen) {
		bg, prCopy := withoutLineLocks(context.WithoutCancel(ctx)), out
		if reheld {
			s.goBG(func() { s.babysitStep(bg, prCopy.ID, false) })
		}
		if reholdQueued {
			s.goBG(func() { s.nudgeLine(bg, prCopy) })
		}
		if reholdGateGreen {
			s.goBG(func() {
				if perr := s.revokeOutsideGate(bg, prCopy.ID); perr != nil && readFault(perr) {
					s.log.WarnContext(bg, "revoke stale review gate on re-held outside pull request", "repo", prCopy.Repo, "number", prCopy.Number, "err", perr)
				}
			})
		}
	}
	return out, err
}

func cmpErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// prChange names what changed that bots care about: opened, pushed, ready
// or reopened; "" for anything else (an edited title, a label, a repeat
// delivery).
func prChange(old, cur *PullRequest) string {
	live := cur.State == "open" || cur.State == "draft"
	switch {
	case !live || cur.HeadSHA == "":
		return ""
	case old == nil, old.HeadSHA == "":
		return "opened"
	case old.State == "closed" || old.State == "merged":
		return "reopened"
	case old.HeadSHA != cur.HeadSHA:
		return "pushed"
	case old.State == "draft" && cur.State == "open":
		return "ready"
	}
	return ""
}

func prEventData(pr *PullRequest, extra map[string]any) map[string]any {
	d := map[string]any{"pr_id": pr.ID, "repo": pr.Repo, "number": pr.Number, "title": pr.Title, "url": pr.URL, "head_sha": pr.HeadSHA, "author": pr.Author}
	for k, v := range extra {
		d[k] = v
	}
	return d
}

// botCommandRE finds "@waypoint review" and friends at the start of a line.
var botCommandRE = lazyre.New(`(?im)^\s*@waypoint\s+(full review|review|check|pause|resume|help)\b`)

const botHelp = `Waypoint's bots answer these, each at the start of a line of a comment:

- ` + "`@waypoint review`" + `: review this pull request now
- ` + "`@waypoint full review`" + `: review it again from scratch, even at a head already reviewed
- ` + "`@waypoint check`" + `: look at the threads and checks again now and update the ` + "`waypoint/review`" + ` status
- ` + "`@waypoint pause`" + ` / ` + "`@waypoint resume`" + `: stop or restart automatic reviews here
- ` + "`@waypoint help`" + `: this list

What runs, and with which models, is set in the project's automations in Waypoint.`

// onPRComment acts on a new conversation comment on a pull request.
func (s *Service) onPRComment(ctx context.Context, f *Forge, repo string, number int, c ForgeComment) {
	at := c.UpdatedAt
	if at.IsZero() {
		at = s.now()
	}
	s.maybeNoteCodeRabbitRateLimitForRepo(ctx, f, repo, number, c.Author, c.Body, at)
	m := botCommandRE.FindStringSubmatch(c.Body)
	if m == nil || strings.Contains(c.Body, "<!-- waypoint") {
		return
	}
	if !s.prVoice(ctx, f).isPerson(ctx, s.db.R, c.Author) {
		return
	}
	projects, err := s.botProjects(ctx, f.ID, repo)
	if err != nil || len(projects) == 0 {
		return
	}
	cl, ok := s.Forges.(ForgePRs)
	if !ok {
		return
	}
	pr, err := s.prByNumber(ctx, s.db.R, f.ID, repo, number)
	if err == nil && (pr == nil || pr.HeadSHA == "") {
		var fp *ForgePR
		if fp, err = cl.GetPR(ctx, f, repo, number); err == nil {
			pr, err = s.recordPR(ctx, f, repo, fp, false)
		}
	}
	if err != nil || pr == nil {
		s.log.WarnContext(ctx, "pull request command", "repo", repo, "number", number, "err", err)
		return
	}
	bf := botForge(f)
	cmd := strings.ToLower(strings.Join(strings.Fields(m[1]), " "))
	switch cmd {
	case "pause", "resume":
		if _, err := s.db.W.ExecContext(ctx, `UPDATE pull_requests SET bots_paused = ? WHERE id = ?`, boolInt(cmd == "pause"), pr.ID); err != nil {
			s.log.WarnContext(ctx, "pause bots", "err", err)
			return
		}
		_, _ = cl.React(ctx, bf, repo, number, c.ID, "+1")
	case "help":
		_, _ = cl.PostPRComment(ctx, bf, repo, number, botHelp+"\n<!-- waypoint help -->")
	case "check":
		if pr.Outside {
			return
		}
		_, _ = cl.React(ctx, bf, repo, number, c.ID, "eyes")
		s.checkPR(ctx, pr.ID, "command")
		s.refreshPRChecks(ctx, pr.ID)
		_, _ = cl.React(ctx, bf, repo, number, c.ID, "+1")
	default:
		if pr.Outside {
			return
		}
		err := s.write(ctx, SystemActor(), func(t *tx) error {
			for _, pid := range projects {
				t.emit(&Event{Kind: EvPRCommand, ProjectID: pid, New: cmd,
					Data: prEventData(pr, map[string]any{"command": cmd, "comment_id": c.ID, "by": c.Author})})
			}
			return nil
		})
		if err != nil {
			s.log.WarnContext(ctx, "pull request command", "err", err)
		}
	}
}

// botForge is f as the bot account: its own token when one is set.
func botForge(f *Forge) *Forge {
	if f.botToken == "" {
		return f
	}
	c := *f
	c.token = f.botToken
	return &c
}

// isPREvent: the event is about a pull request rather than an issue.
func isPREvent(kind string) bool {
	return kind == EvPRUpdated || kind == EvPRCommand || kind == EvPRComment
}

// eventHasPR: automations get the pull request the event is about as .PR (the
// bots' events, and the CI, review gate and review events of WP-D21).
func eventHasPR(kind string) bool {
	return isPREvent(kind) || kind == EvPRCI || kind == EvPRReviewGate || kind == EvPRReview || kind == EvPRLabeled || kind == EvPRReviewRequested
}

// eventPR loads the pull request a PR event is about.
func (s *Service) eventPR(ctx context.Context, e *Event) (*PullRequest, error) {
	id := dataInt(e, "pr_id")
	if id == 0 {
		return nil, notFound("pull request")
	}
	pr, err := s.prByID(ctx, s.db.R, id)
	if err == nil && pr.Outside {
		return nil, errPROutside(pr)
	}
	return pr, err
}

// BotRun is one job a bot did or will do on a pull request.
type BotRun struct {
	ID           int64          `json:"id"`
	ProjectID    int64          `json:"project_id"`
	AutomationID *int64         `json:"automation_id"`
	Automation   string         `json:"automation,omitempty"`
	PR           *PullRequest   `json:"pr"`
	Kind         string         `json:"kind"`
	HeadSHA      string         `json:"head_sha"`
	Reason       string         `json:"reason"`
	Status       string         `json:"status"`
	Attempts     int            `json:"attempts"`
	Summary      string         `json:"summary"`
	Error        string         `json:"error,omitempty"`
	Log          []ModelAttempt `json:"log"`
	ReviewURL    string         `json:"review_url,omitempty"`
	Findings     []BotFinding   `json:"findings,omitempty"`
	StartedAt    *time.Time     `json:"started_at"`
	FinishedAt   *time.Time     `json:"finished_at"`
	CreatedAt    time.Time      `json:"created_at"`
	// What the run was made of (WP-363): empty on runs before it.
	PromptVersion string `json:"prompt_version,omitempty"`
	Strategy      string `json:"strategy,omitempty"`
	Arm           string `json:"arm,omitempty"` // the first reviewer's arm (WP-365), e.g. "diff/none"
	Verified      bool   `json:"verified"`
	options       string
	commentID     string
	notBefore     int64
}

// BotFinding is a finding a run posted (or held back).
type BotFinding struct {
	ID        int64  `json:"id"`
	Path      string `json:"path"`
	Line      *int   `json:"line"`
	Severity  string `json:"severity"`
	Claim     string `json:"claim"`
	Model     string `json:"model"`
	Placement string `json:"placement"`
	State     string `json:"state"`              // open, fixed, withdrawn, dismissed, resolved (WP-D21); dropped: left out before posting (WP-363)
	HeadSHA   string `json:"head_sha,omitempty"` // the head it was raised at
	// Private: on a path a mirror keeps off the other forge.
	Private bool `json:"private,omitempty"`
	// Agreed: how many reviewers raised it; VerifiedBy: the model that
	// checked it against the code before it was posted (WP-D14).
	Agreed     int    `json:"agreed"`
	VerifiedBy string `json:"verified_by,omitempty"`
	// What it came from and how the verifier judged it (WP-363): the
	// prompt version and context strategy of its run; verify is kept,
	// corrected, dropped, unchecked or skipped.
	PromptVersion string         `json:"prompt_version,omitempty"`
	Strategy      string         `json:"strategy,omitempty"`
	Verify        string         `json:"verify,omitempty"`
	VerifyReason  string         `json:"verify_reason,omitempty"`
	CreatedAt     time.Time      `json:"created_at"`
	UpdatedAt     time.Time      `json:"updated_at"`
	History       []FindingEvent `json:"history,omitempty"`
}

// reviewOptions are a review action's settings, kept with its runs.
type reviewOptions struct {
	Models      []ChainModel `json:"models,omitempty"`
	Focus       string       `json:"focus,omitempty"`
	Force       bool         `json:"force,omitempty"`
	MaxFindings int          `json:"max_findings,omitempty"`
	// Reviewers are more chains reviewing beside Models, in parallel;
	// Verifier checks each new finding before it is posted (else Admin →
	// AI's verify models), unless NoVerify (WP-D14).
	Reviewers [][]ChainModel `json:"reviewers,omitempty"`
	Verifier  []ChainModel   `json:"verifier,omitempty"`
	NoVerify  bool           `json:"no_verify,omitempty"`
	// A reply run answers one person's comment on one finding (WP-D21).
	FindingID int64 `json:"finding_id,omitempty"`
	// MinSeverity (critical … low, P0 … P3): findings below it aren't
	// posted; SkipFiles: globs left out beside noisePaths (WP-D14).
	MinSeverity string   `json:"min_severity,omitempty"`
	SkipFiles   []string `json:"skip_files,omitempty"`
}

const runCols = `r.id, r.project_id, r.automation_id, COALESCE(a.name, ''), r.pr_id, r.kind, r.head_sha, r.reason, r.status, r.attempts,
	r.summary, r.error, r.log, r.review_url, r.started_at, r.finished_at, r.created_at, r.options, r.comment_id, r.not_before,
	r.prompt_version, r.strategy, r.arm, r.verified`

func (s *Service) scanRun(ctx context.Context, sc interface{ Scan(...any) error }) (*BotRun, error) {
	var r BotRun
	var auto, started, finished sql.NullInt64
	var prID, created int64
	var log string
	if err := sc.Scan(&r.ID, &r.ProjectID, &auto, &r.Automation, &prID, &r.Kind, &r.HeadSHA, &r.Reason, &r.Status, &r.Attempts,
		&r.Summary, &r.Error, &log, &r.ReviewURL, &started, &finished, &created, &r.options, &r.commentID, &r.notBefore,
		&r.PromptVersion, &r.Strategy, &r.Arm, &r.Verified); err != nil {
		return nil, err
	}
	r.AutomationID, r.StartedAt, r.FinishedAt, r.CreatedAt = ptrInt(auto), ptrTime(started), ptrTime(finished), msTime(created)
	_ = json.Unmarshal([]byte(log), &r.Log)
	if r.Log == nil {
		r.Log = []ModelAttempt{}
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	r.PR = pr
	return &r, nil
}

func (s *Service) botRun(ctx context.Context, id int64) (*BotRun, error) {
	r, err := s.scanRun(ctx, s.db.R.QueryRowContext(ctx, `SELECT `+runCols+` FROM bot_runs r LEFT JOIN automations a ON a.id = r.automation_id WHERE r.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("bot run")
	} else if err != nil {
		return nil, err
	}
	r.Findings, err = s.runFindings(ctx, id)
	return r, err
}

// ListBotRuns lists a project's recent bot runs, newest first.
func (s *Service) ListBotRuns(ctx context.Context, actor *Actor, projectRef string, limit int) ([]*BotRun, error) {
	return s.ListBotRunsFiltered(ctx, actor, projectRef, BotRunFilter{Limit: limit})
}

// BotRunFilter narrows a project's bot runs. Status is live (queued or
// running), failed, done or "" for all; Automation is a rule's id (0 for
// any); Before is the id to page from (0 for the newest).
type BotRunFilter struct {
	Status     string
	Automation int64
	Before     int64
	Limit      int
}

// ListBotRunsFiltered is ListBotRuns with a filter and paging.
func (s *Service) ListBotRunsFiltered(ctx context.Context, actor *Actor, projectRef string, f BotRunFilter) ([]*BotRun, error) {
	limit := f.Limit
	p, err := s.projectByRef(ctx, s.db.R, projectRef)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, p.ID, RoleViewer); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	status := f.Status
	if status == "all" {
		status = ""
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT `+runCols+` FROM bot_runs r LEFT JOIN automations a ON a.id = r.automation_id
		WHERE r.project_id = ?
		AND (? = '' OR (? = 'live' AND r.status IN ('queued','running')) OR r.status = ?)
		AND (? = 0 OR r.automation_id = ?) AND (? = 0 OR r.id < ?)
		AND (? = 0 OR NOT EXISTS (SELECT 1 FROM pull_requests p WHERE p.id = r.pr_id AND p.outside = 1))
		ORDER BY r.id DESC LIMIT ?`, p.ID, status, status, status, f.Automation, f.Automation, f.Before, f.Before, actor.HidesDrafts(), limit)
	if err != nil {
		return nil, err
	}
	var out []*BotRun
	for rows.Next() {
		r, err := s.scanRun(ctx, rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, r := range out {
		if r.Findings, err = s.runFindings(ctx, r.ID); err != nil {
			return nil, err
		}
	}
	if out == nil {
		out = []*BotRun{}
	}
	return out, nil
}

func (s *Service) runFindings(ctx context.Context, runID int64) ([]BotFinding, error) {
	rows, err := s.db.R.QueryContext(ctx, runFindingsSQL, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BotFinding
	for rows.Next() {
		f, err := scanFindingRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f.BotFinding)
	}
	return out, rows.Err()
}

// botRunToAct loads a run the actor may cancel or retry: an editor's, and
// for agents not one on a pull request from outside (WP-281).
func (s *Service) botRunToAct(ctx context.Context, actor *Actor, id int64) (*BotRun, error) {
	r, err := s.botRun(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := s.requireProjectRole(ctx, s.db.R, actor, r.ProjectID, RoleEditor); err != nil {
		return nil, err
	}
	if actor.HidesDrafts() && r.PR.Outside {
		return nil, notFound("bot run")
	}
	return r, nil
}

// CancelBotRun stops a queued or running run. Agents can't cancel the
// review of an open pull request's head (WP-217): a cancelled review counts
// as the rule having acted and leaves the gate green, so the pull request
// would merge unreviewed.
func (s *Service) CancelBotRun(ctx context.Context, actor *Actor, id int64) (*BotRun, error) {
	r, err := s.botRunToAct(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	return s.cancelRun(ctx, actor, r)
}

// cancelRun cancels r, read earlier: if it finished since, nothing is
// cancelled and the error says so.
func (s *Service) cancelRun(ctx context.Context, actor *Actor, r *BotRun) (*BotRun, error) {
	if r.Status != "queued" && r.Status != "running" {
		return nil, invalid("this run has already finished")
	}
	if actor.WritesAsAgent() && r.Kind == "review" && sameSHA(r.HeadSHA, r.PR.HeadSHA) && (r.PR.State == "open" || r.PR.State == "draft") {
		return nil, forbidden("agents can't cancel the review of a pull request's head: a cancelled review counts as done, so it would merge unreviewed; a person can cancel it")
	}
	ended, err := s.endBotRun(ctx, r.ID, "cancelled", "Cancelled by "+actor.User.DisplayName+".", "", nil, "")
	if err != nil {
		return nil, err
	}
	if !ended {
		return nil, invalid("this run has already finished")
	}
	s.botMu.Lock()
	if cancel := s.botCancels[r.ID]; cancel != nil {
		cancel()
	}
	s.botMu.Unlock()
	s.audit(ctx, actor, botRunAudit("bot.cancel", r, "cancelled the "+r.Kind+" at "+short(r.HeadSHA)))
	return s.botRun(ctx, r.ID)
}

// RetryBotRun queues a finished run again, at the pull request's current
// head, reviewing even if that head was reviewed.
func (s *Service) RetryBotRun(ctx context.Context, actor *Actor, id int64) (*BotRun, error) {
	r, err := s.botRunToAct(ctx, actor, id)
	if err != nil {
		return nil, err
	}
	if r.Status == "queued" || r.Status == "running" {
		return nil, invalid("this run hasn't finished")
	}
	var opts reviewOptions
	_ = json.Unmarshal([]byte(r.options), &opts)
	opts.Force = true
	newID, err := s.enqueueBotRun(ctx, r.ProjectID, r.AutomationID, r.PR, r.Kind, opts, "retried by "+actor.User.DisplayName, "")
	if err != nil {
		return nil, err
	}
	s.audit(ctx, actor, botRunAudit("bot.retry", r, "ran the "+r.Kind+" again at the current head"))
	return s.botRun(ctx, newID)
}

// enqueueBotRun queues a run, unless the same job is already waiting or
// running for this head.
func (s *Service) enqueueBotRun(ctx context.Context, projectID int64, automationID *int64, pr *PullRequest, kind string, opts reviewOptions, reason, commentID string) (int64, error) {
	ob, _ := json.Marshal(opts)
	var id int64
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		err := t.QueryRowContext(ctx, `SELECT id FROM bot_runs WHERE project_id = ? AND automation_id IS ? AND pr_id = ? AND kind = ? AND head_sha = ? AND status IN ('queued','running')
			AND (kind != 'reply' OR comment_id = ?)`,
			projectID, automationID, pr.ID, kind, pr.HeadSHA, commentID).Scan(&id)
		if err == nil {
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		res, err := t.ExecContext(ctx, `INSERT INTO bot_runs(project_id, automation_id, pr_id, kind, head_sha, options, reason, comment_id, created_at) VALUES (?,?,?,?,?,?,?,?,?)`,
			projectID, automationID, pr.ID, kind, pr.HeadSHA, string(ob), reason, commentID, s.nowMS())
		if err != nil {
			return err
		}
		id, _ = res.LastInsertId()
		t.emit(&Event{Kind: EvBotRun, ProjectID: projectID, New: "queued", Data: prEventData(pr, map[string]any{"run_id": id, "bot_run": id})})
		return nil
	})
	if err == nil {
		if kind == "review" {
			s.skipStaleRuns(ctx)
		}
		s.kickBots()
		if kind == "review" {
			s.goBG(func() {
				if err := s.evalGate(context.WithoutCancel(ctx), pr.ID); err != nil {
					if readFault(err) && !errors.Is(err, ErrNotFound) && !isStatus(err, http.StatusNotFound) {
						s.log.WarnContext(ctx, "eval gate failed", "pr", pr.ID, "err", err)
					}
				}
			})
		}
	}
	return id, err
}

// finishRun records how a run ended.
func (s *Service) finishRun(ctx context.Context, id int64, status, summary, errText string, log []ModelAttempt, reviewURL string) error {
	_, err := s.endBotRun(ctx, id, status, summary, errText, log, reviewURL)
	return err
}

// endBotRun is finishRun, saying whether it ended the run: false when the run
// had finished already.
func (s *Service) endBotRun(ctx context.Context, id int64, status, summary, errText string, log []ModelAttempt, reviewURL string) (bool, error) {
	return s.endBotRunCoverage(ctx, id, status, summary, errText, log, reviewURL, 0, false)
}

// endBotRunCoverage records how a run ended together with its diff coverage
// (how many files were dropped unreviewed and whether any file diff was cut;
// WP-1434, WP-2021).
func (s *Service) endBotRunCoverage(ctx context.Context, id int64, status, summary, errText string, log []ModelAttempt, reviewURL string, droppedFiles int, diffCut bool) (bool, error) {
	sets := `status = ?, summary = ?, error = ?, finished_at = ?, dropped_files = ?, diff_cut = ?`
	args := []any{status, summary, errText, s.nowMS(), droppedFiles, boolInt(diffCut)}
	if log != nil {
		lb, _ := json.Marshal(log)
		sets += `, log = ?`
		args = append(args, string(lb))
	}
	if reviewURL != "" {
		sets += `, review_url = ?`
		args = append(args, reviewURL)
	}
	var projectID, prID int64
	var kind string
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		args[3] = s.nowMS()
		// #nosec G202 -- fixed column names only; values are bound
		err := t.QueryRowContext(ctx, `UPDATE bot_runs SET `+sets+` WHERE id = ? AND status IN ('queued','running') RETURNING project_id, pr_id, kind`, append(args, id)...).Scan(&projectID, &prID, &kind)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		t.emit(&Event{Kind: EvBotRun, ProjectID: projectID, New: status, Data: map[string]any{"run_id": id, "bot_run": id}})
		if kind == "review" && (status == "done" || (status == "failed" && strings.HasPrefix(errText, providersDownText))) {
			s.reviewsDownCheck(ctx, t, projectID, prID, id)
		}
		return nil
	})
	if err == nil && (kind == "review" || kind == "reply") {
		if gerr := s.evalGate(context.WithoutCancel(ctx), prID); gerr != nil {
			s.log.WarnContext(ctx, "review gate", "pull request", prID, "err", gerr)
			s.markGatePending(context.WithoutCancel(ctx), prID)
		} else {
			s.maybeAutoMerge(context.WithoutCancel(ctx), prID)
		}
	}
	if err == nil && kind == "review" && status == "done" && projectID != 0 {
		s.requeueProviderDownReviews(context.WithoutCancel(ctx), projectID)
	}
	return err == nil && kind != "", err
}

const (
	recoveryRetryReason  = "provider recovered"
	recoveryRequeueLimit = 20
)

// requeueProviderDownReviews re-queues open/draft PRs in projectID whose latest
// review run on their current head failed with every review model unavailable
// (including no_model_at_bar), once a review succeeds again (WP-215, WP-2889).
// Each (pr, automation, head_sha) is auto-requeued at most once to avoid loops.
func (s *Service) requeueProviderDownReviews(ctx context.Context, projectID int64) {
	if projectID == 0 || ctx.Err() != nil {
		return
	}
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT r.id, r.automation_id, r.pr_id, r.head_sha, r.options
		FROM bot_runs r
		JOIN pull_requests p ON p.id = r.pr_id
		JOIN project_repos pr ON pr.project_id = r.project_id AND pr.forge_id = p.forge_id AND pr.repo = p.repo COLLATE NOCASE AND pr.bots = 1
		LEFT JOIN automations a ON a.id = r.automation_id
		WHERE r.project_id = ?
			AND r.kind = 'review'
			AND r.status = 'failed'
			AND substr(r.error, 1, ?) = ?
			AND (r.automation_id IS NULL OR a.enabled = 1)
			AND p.state IN ('open', 'draft')
			AND p.outside = 0
			AND p.bots_paused = 0
			AND p.superseded_at IS NULL
			AND p.head_sha != ''
			AND r.head_sha = p.head_sha
			AND r.id = (
				SELECT MAX(b.id) FROM bot_runs b
				WHERE b.project_id = r.project_id AND b.pr_id = r.pr_id AND b.automation_id IS r.automation_id
					AND b.kind = 'review' AND b.head_sha = p.head_sha
			)
			AND NOT EXISTS (
				SELECT 1 FROM bot_runs b2
				WHERE b2.project_id = r.project_id AND b2.pr_id = r.pr_id AND b2.automation_id IS r.automation_id
					AND b2.kind = 'review' AND b2.head_sha = p.head_sha
					AND (b2.status IN ('queued', 'running', 'done') OR b2.reason = ?)
			)
		ORDER BY r.created_at ASC, r.id ASC
		LIMIT ?`, projectID, len(providersDownText), providersDownText, recoveryRetryReason, recoveryRequeueLimit)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "look for failed reviews to re-queue on recovery", "project", projectID, "err", err)
		}
		return
	}
	type candidate struct {
		failedRunID  int64
		automationID *int64
		prID         int64
		headSHA      string
		options      string
	}
	var list []candidate
	for rows.Next() {
		var id, prID int64
		var auto sql.NullInt64
		var headSHA, rawOpts string
		if rows.Scan(&id, &auto, &prID, &headSHA, &rawOpts) == nil {
			list = append(list, candidate{failedRunID: id, automationID: ptrInt(auto), prID: prID, headSHA: headSHA, options: rawOpts})
		}
	}
	_ = rows.Close()
	for _, c := range list {
		if ctx.Err() != nil {
			return
		}
		var opts reviewOptions
		_ = json.Unmarshal([]byte(c.options), &opts)
		if _, err := s.enqueueRecoveryReview(ctx, projectID, c.failedRunID, c.automationID, c.prID, c.headSHA, opts); err != nil {
			s.log.WarnContext(ctx, "re-queue review after provider recovery", "pr", c.prID, "err", err)
		}
	}
}

// enqueueRecoveryReview atomically re-verifies PR eligibility (open/draft, not
// outside, not paused, not superseded, still on headSHA, repo bots enabled,
// automation still enabled) and single-recovery-per-head guards inside the
// write transaction before inserting a recovery review bot_run.
func (s *Service) enqueueRecoveryReview(ctx context.Context, projectID, failedRunID int64, automationID *int64, prID int64, headSHA string, opts reviewOptions) (bool, error) {
	ob, _ := json.Marshal(opts)
	var queued bool
	err := s.write(ctx, SystemActor(), func(t *tx) error {
		pr, err := s.prByID(ctx, t, prID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if pr == nil || (pr.State != "open" && pr.State != "draft") || pr.Outside || pr.BotsPaused || pr.SupersededAt != nil || pr.HeadSHA == "" || pr.HeadSHA != headSHA {
			return nil
		}
		var repoBots int
		if err := t.QueryRowContext(ctx, `SELECT count(*) FROM project_repos WHERE project_id = ? AND forge_id = ? AND repo = ? COLLATE NOCASE AND bots = 1`,
			projectID, pr.ForgeID, pr.Repo).Scan(&repoBots); err != nil {
			return err
		}
		if repoBots == 0 {
			return nil
		}
		if automationID != nil {
			var enabled int
			err := t.QueryRowContext(ctx, `SELECT enabled FROM automations WHERE id = ?`, *automationID).Scan(&enabled)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && enabled == 0) {
				return nil
			}
			if err != nil {
				return err
			}
		}
		var blocked int
		if err := t.QueryRowContext(ctx, `SELECT count(*) FROM bot_runs
			WHERE project_id = ? AND pr_id = ? AND automation_id IS ? AND kind = 'review' AND head_sha = ?
				AND (status IN ('queued', 'running', 'done') OR reason = ? OR id > ?)`,
			projectID, pr.ID, automationID, headSHA, recoveryRetryReason, failedRunID).Scan(&blocked); err != nil {
			return err
		}
		if blocked > 0 {
			return nil
		}
		res, err := t.ExecContext(ctx, `INSERT INTO bot_runs(project_id, automation_id, pr_id, kind, head_sha, options, reason, comment_id, created_at) VALUES (?,?,?,?,?,?,?,?,?)`,
			projectID, automationID, pr.ID, "review", headSHA, string(ob), recoveryRetryReason, "", s.nowMS())
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		t.emit(&Event{Kind: EvBotRun, ProjectID: projectID, New: "queued", Data: prEventData(pr, map[string]any{"run_id": id, "bot_run": id})})
		queued = true
		return nil
	})
	if err == nil && queued {
		s.skipStaleRuns(ctx)
		s.kickBots()
		s.goBG(func() {
			if err := s.evalGate(context.WithoutCancel(ctx), prID); err != nil {
				if readFault(err) && !errors.Is(err, ErrNotFound) && !isStatus(err, http.StatusNotFound) {
					s.log.WarnContext(ctx, "eval gate failed", "pr", prID, "err", err)
				}
			}
		})
	}
	return queued, err
}

// Bot run limits.
const (
	botWorkers     = 8
	botMaxAttempts = 3
	botRetryAfter  = 10 * time.Minute
	botBusyWaitMax = 6 * time.Hour
	botRunTimeout  = 40 * time.Minute
)

func (s *Service) kickBots() {
	select {
	case s.botKick <- struct{}{}:
	default:
	}
}

// RunBots carries out queued bot runs until ctx ends. Runs a restart
// interrupted go back in the queue.
func (s *Service) RunBots(ctx context.Context) {
	ctx = WithLogSource(ctx, sourceBotRuns)
	if _, err := s.db.W.ExecContext(ctx, `UPDATE bot_runs SET status = 'queued', attempts = max(attempts - 1, 0) WHERE status = 'running'`); err != nil {
		s.log.ErrorContext(ctx, "requeue bot runs", "err", err)
	}
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	slots := make(chan struct{}, botWorkers)
	for {
		for {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			r, err := s.claimRun(ctx)
			if err != nil || r == nil {
				<-slots
				if err != nil && ctx.Err() == nil {
					s.log.ErrorContext(ctx, "claim bot run", "err", err)
				}
				break
			}
			s.goBG(func() {
				defer func() { <-slots; s.kickBots() }()
				s.carryOut(ctx, r)
			})
		}
		select {
		case <-ctx.Done():
			return
		case <-s.botKick:
		case <-tick.C:
		}
	}
}

// claimRun takes the oldest queued run that may start now, prioritizing runs
// for open/draft, non-superseded ci-urgent pull requests ahead of non-urgent
// ones (WP-2884).
func (s *Service) claimRun(ctx context.Context) (*BotRun, error) {
	s.skipStaleRuns(ctx)
	now := s.nowMS()
	var id int64
	// #nosec G202 -- fixed SQL fragment; values are bound
	err := s.db.W.QueryRowContext(ctx, `UPDATE bot_runs SET status = 'running', started_at = ?, attempts = attempts + 1
		WHERE id = (SELECT b.id FROM bot_runs b LEFT JOIN pull_requests p ON p.id = b.pr_id
			WHERE b.status = 'queued' AND b.not_before <= ?
			ORDER BY CASE WHEN p.state IN ('open', 'draft') AND p.superseded_at IS NULL AND `+urgentPR+` THEN 0 ELSE 1 END, b.id
			LIMIT 1) RETURNING id`, now, now).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return s.botRun(ctx, id)
}

// skipStaleRuns ends queued and running bot runs that no longer have a point,
// without calling the forge: a run of a pull request that has merged, closed,
// or been superseded, and a review of a head the pull request has moved past.
// Queued runs would otherwise wait behind slow runs and hold the review gate;
// running runs would keep burning model/runner tokens on a dead head (WP-2404).
func (s *Service) skipStaleRuns(ctx context.Context) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT b.id, b.status, b.head_sha, p.state, p.head_sha, p.superseded_at IS NOT NULL FROM bot_runs b JOIN pull_requests p ON p.id = b.pr_id
		WHERE b.status IN ('queued','running') AND (p.state IN ('closed','merged') OR p.superseded_at IS NOT NULL OR (b.kind = 'review' AND p.head_sha != '' AND b.head_sha != p.head_sha))`)
	if err != nil {
		s.log.WarnContext(ctx, "look for stale bot runs", "err", err)
		return
	}
	type stale struct {
		id      int64
		running bool
		why     string
	}
	var list []stale
	for rows.Next() {
		var id int64
		var status, runHead, state, head string
		var superseded bool
		if err := rows.Scan(&id, &status, &runHead, &state, &head, &superseded); err != nil {
			break
		}
		why := "the pull request was " + state
		switch {
		case state == "closed" || state == "merged":
		case superseded:
			why = "the pull request was superseded"
		default:
			if kernel.SameSHA(runHead, head) {
				continue
			}
			why = "a newer push (" + short(head) + ") replaced this run's head"
		}
		list = append(list, stale{id: id, running: status == "running", why: why})
	}
	_ = rows.Close()
	for _, x := range list {
		ended, err := s.endBotRun(ctx, x.id, "skipped", x.why, "", nil, "")
		if err != nil {
			s.log.WarnContext(ctx, "skip stale bot run", "run", x.id, "err", err)
			continue
		}
		if x.running && ended {
			s.botMu.Lock()
			cancel := s.botCancels[x.id]
			s.botMu.Unlock()
			if cancel != nil {
				cancel()
			}
			s.cancelBotRunJobs(ctx, x.id)
		}
	}
}

// staleReviewWhy checks local DB state to see whether a review of headSHA on
// prID has been superseded by a newer push, close, merge, or PR supersession
// without making a forge network call (WP-2404).
func (s *Service) staleReviewWhy(ctx context.Context, prID int64, headSHA string) string {
	cur, err := s.prByID(ctx, s.db.R, prID)
	if err != nil || cur == nil {
		return ""
	}
	switch {
	case cur.State == "closed" || cur.State == "merged":
		return "the pull request was " + cur.State
	case cur.SupersededAt != nil:
		return "superseded by " + cur.supersededByText()
	case cur.HeadSHA != "" && headSHA != "" && !kernel.SameSHA(cur.HeadSHA, headSHA):
		return "a newer push (" + short(cur.HeadSHA) + ") replaced " + short(headSHA)
	}
	return ""
}

// errSkip ends a run without doing anything, with the reason as summary.
type errSkip struct{ why string }

func (e *errSkip) Error() string { return e.why }

// errProvidersDown: every model of a pass failed with a provider error, so
// the run ends instead of walking the chain again, later.
type errProvidersDown struct {
	noBar bool
}

func (e *errProvidersDown) Error() string {
	if e.noBar {
		return providersDownText + noBarText() + downGaveUp
	}
	return providersDownText + "is unavailable (rate limited, down or timing out); not retrying, ask for a review again later"
}

// downWaitText turns the text of a run whose models were all unavailable
// into the one it shows while it waits for its next attempt (WP-1916).
func downWaitText(text string, at time.Time, next int) string {
	text = strings.TrimSuffix(text, downGaveUp)
	return fmt.Sprintf("%s; trying again at %s UTC (attempt %d of %d)", text, at.UTC().Format("15:04"), next, botMaxAttempts)
}

const downGaveUp = "; not retrying, ask for a review again later"

// noBarText: what a run's error says when no model at the minimum answered.
func noBarText() string {
	return "was unavailable, and no model at the review minimum (" + reviewFloorBar + ") could take it"
}

// errAllModelsFailed: no model answered any part of the diff.
var errAllModelsFailed = errors.New("every model failed on every part of the diff")

// runErrorText is the error a failed run records: what the models did when
// that is why it failed (the log says each outcome), else the request's own
// public error. Counts and outcomes only; a provider's text stays in the log.
func runErrorText(err error, log []ModelAttempt) string {
	var down *errProvidersDown
	var wait *aiWaitError
	sum := attemptSummary(log)
	switch {
	case sum != "" && errors.As(err, &down) && down.noBar:
		return providersDownText + noBarText() + ": " + sum + downGaveUp
	case sum != "" && errors.As(err, &down):
		return providersDownText + "was unavailable: " + sum + downGaveUp
	case errors.As(err, &down):
		return down.Error()
	case errors.As(err, &wait) && (wait.why == "busy" || wait.why == "draining"):
		cause := "the AI gateway asked to wait"
		if wait.why == "draining" {
			cause = "local confined runners were draining"
		}
		if sum != "" {
			return providersDownText + "was unavailable (" + cause + "): " + sum
		}
		return providersDownText + "was unavailable: " + cause
	case sum != "" && (errors.Is(err, errAllModelsFailed) || strings.HasPrefix(err.Error(), "every model failed")):
		return "every model failed: " + sum
	}
	return PublicError(err)
}

// quotaWait: no reviewer answered because the AI key's daily limit is spent.
func quotaWait(answers []reviewerAnswer) *aiWaitError {
	for _, a := range answers {
		var w *aiWaitError
		if a.err != nil && errors.As(a.err, &w) {
			return w
		}
	}
	return nil
}

// providersDown: no reviewer answered, and each attempt failed on the
// provider's side, or the gateway had no model at the review minimum
// (no_model_at_bar: it says retrying cannot help). A bad answer or an auth
// error is not that: another try may differ.
func providersDown(answers []reviewerAnswer) bool {
	n := 0
	for _, a := range answers {
		for _, at := range a.log {
			switch at.Outcome {
			case "rate_limit", "server", "unavailable", "timeout", "no_model_at_bar":
				n++
			default:
				return false
			}
		}
	}
	return n > 0
}

// anyNoBar: an attempt ended no_model_at_bar.
func anyNoBar(answers []reviewerAnswer) bool {
	for _, a := range answers {
		for _, at := range a.log {
			if at.Outcome == "no_model_at_bar" {
				return true
			}
		}
	}
	return false
}

// botResult is what a run did.
type botResult struct {
	summary      string
	reviewURL    string
	log          []ModelAttempt
	droppedFiles int
	diffCut      bool
}

// carryOut does one run and records the outcome; failures are retried a
// few times, later.
func (s *Service) carryOut(ctx context.Context, r *BotRun) {
	ctx, cancel := context.WithTimeout(ctx, botRunTimeout)
	defer cancel()
	s.botMu.Lock()
	s.botCancels[r.ID] = cancel
	s.botMu.Unlock()
	defer func() {
		s.botMu.Lock()
		delete(s.botCancels, r.ID)
		s.botMu.Unlock()
	}()
	var res botResult
	var err error
	switch r.Kind {
	case "review":
		res, err = s.reviewPR(ctx, r)
	case "reply":
		res, err = s.replyRun(ctx, r)
	default:
		err = fmt.Errorf("unknown kind of bot run %q", r.Kind)
	}
	done := context.WithoutCancel(ctx)
	var skip *errSkip
	var down *errProvidersDown
	var wait *aiWaitError
	switch {
	case err == nil:
		_, err = s.endBotRunCoverage(done, r.ID, "done", res.summary, "", res.log, res.reviewURL, res.droppedFiles, res.diffCut)
	case errors.As(err, &wait) && (wait.why == "quota" || ((wait.why == "busy" || wait.why == "draining") && s.now().Sub(r.CreatedAt) < botBusyWaitMax)):
		not := wait.until.Add(time.Duration(r.ID%20) * 30 * time.Second)
		if wait.why == "busy" || wait.why == "draining" {
			// Floor busy/draining requeues at botRetryAfter so short waits
			// cannot hot-loop, and clamp to CreatedAt + botBusyWaitMax so a
			// persistent wait still stays bounded (WP-2137, WP-2159).
			if floor := s.now().Add(botRetryAfter); not.Before(floor) {
				not = floor
			}
			if maxAt := r.CreatedAt.Add(botBusyWaitMax); not.After(maxAt) {
				not = maxAt
			}
			if wait.why == "draining" {
				s.log.WarnContext(ctx, "bot run waits for a draining local runner", "run", r.ID, "until", not)
			} else {
				s.log.WarnContext(ctx, "bot run waits for the AI gateway to cool down", "run", r.ID, "until", not)
			}
		} else {
			s.log.WarnContext(ctx, "bot run waits for the AI key's daily limit to reset", "run", r.ID, "until", wait.until)
		}
		lb, _ := json.Marshal(res.log)
		_, err = s.db.W.ExecContext(done, `UPDATE bot_runs SET status = 'queued', error = ?, log = ?, not_before = ?, attempts = max(attempts - 1, 0) WHERE id = ? AND status = 'running'`,
			wait.Error(), string(lb), not.UnixMilli(), r.ID)
		if err == nil && r.Kind == "review" {
			if gerr := s.evalGate(done, r.PR.ID); gerr != nil {
				s.log.WarnContext(ctx, "review gate", "pull request", r.PR.ID, "err", gerr)
				s.markGatePending(done, r.PR.ID)
			}
		}
		if err == nil {
			s.botRunRequeued(r.PR.ID)
		}
	case errors.As(err, &skip):
		if r.commentID != "" {
			s.replySkipped(done, r, skip.why)
		}
		err = s.finishRun(done, r.ID, "skipped", skip.why, "", res.log, "")
	case errors.Is(ctx.Err(), context.Canceled) && s.bgCtx.Err() == nil:
		return
	case s.bgCtx.Err() != nil:
		return
	case errors.As(err, &down) && r.Attempts < botMaxAttempts:
		at := s.now().Add(botRetryAfter * time.Duration(r.Attempts))
		s.log.WarnContext(ctx, "bot run failed; every model unavailable, will retry", "run", r.ID, "attempt", r.Attempts, "no_bar", down.noBar)
		lb, _ := json.Marshal(res.log)
		_, err = s.db.W.ExecContext(done, `UPDATE bot_runs SET status = 'queued', error = ?, log = ?, not_before = ? WHERE id = ? AND status = 'running'`,
			downWaitText(runErrorText(err, res.log), at, r.Attempts+1), string(lb), at.UnixMilli(), r.ID)
		if err == nil {
			// The gate may have passed while the run sat queued past the
			// review wait; waiting to run again holds it (computeGate).
			if gerr := s.evalGate(done, r.PR.ID); gerr != nil {
				s.log.WarnContext(ctx, "review gate", "pull request", r.PR.ID, "err", gerr)
				s.markGatePending(done, r.PR.ID)
			}
			s.botRunRequeued(r.PR.ID)
		}
	case errors.As(err, &down):
		s.log.WarnContext(ctx, "bot run failed; every model unavailable", "run", r.ID)
		s.botFailedReaction(done, r)
		err = s.finishRun(done, r.ID, "failed", "", runErrorText(err, res.log), res.log, "")
	case r.Attempts < botMaxAttempts:
		s.log.WarnContext(ctx, "bot run failed; will retry", "run", r.ID, "attempt", r.Attempts, "err", err)
		lb, _ := json.Marshal(res.log)
		_, err = s.db.W.ExecContext(done, `UPDATE bot_runs SET status = 'queued', error = ?, log = ?, not_before = ? WHERE id = ? AND status = 'running'`,
			runErrorText(err, res.log), string(lb), s.now().Add(botRetryAfter).UnixMilli(), r.ID)
		if err == nil && r.Kind == "review" {
			// The gate may have passed while the run sat queued past the
			// review wait; waiting to run again holds it (computeGate).
			if gerr := s.evalGate(done, r.PR.ID); gerr != nil {
				s.log.WarnContext(ctx, "review gate", "pull request", r.PR.ID, "err", gerr)
				s.markGatePending(done, r.PR.ID)
			}
		}
		if err == nil {
			s.botRunRequeued(r.PR.ID)
		}
	default:
		s.log.WarnContext(ctx, "bot run failed", "run", r.ID, "err", err)
		s.botFailedReaction(done, r)
		err = s.finishRun(done, r.ID, "failed", "", runErrorText(err, res.log), res.log, "")
	}
	if err != nil {
		s.log.ErrorContext(ctx, "record bot run", "run", r.ID, "err", err)
	}
}

// botRunRequeued wakes pull request waits, active babysits, and armed merge
// checks when a running bot run drops back to queued so one past
// reviewWaitOver releases right away instead of waiting for the next periodic
// sweep (WP-2841).
func (s *Service) botRunRequeued(prID int64) {
	if prID == 0 {
		return
	}
	s.prWait.wake(&Event{Data: map[string]any{"pr_id": prID}})
	s.nudgeBabysit(prID, false)
	s.goBG(func() { s.maybeAutoMerge(withoutLineLocks(context.Background()), prID) })
}

// signedOff: an earlier run of this rule (any rule) finished reviewing
// this head, or carried an earlier review to it (WP-1808). A review with nothing to say leaves no review on the forge to
// find (signOff), so the runs are asked too.
func (s *Service) signedOff(ctx context.Context, r *BotRun, sha string, anyRule bool) bool {
	q := `SELECT count(*) FROM bot_runs WHERE pr_id = ? AND kind = 'review' AND head_sha = ? AND (status = 'done' OR (status = 'skipped' AND summary LIKE ? || '%')) AND id != ?`
	args := []any{r.PR.ID, sha, carriedPrefix, r.ID}
	if !anyRule {
		q += ` AND automation_id IS ?`
		args = append(args, r.AutomationID)
	}
	var n int
	_ = s.db.R.QueryRowContext(ctx, q, args...).Scan(&n)
	return n > 0
}

// replySkipped answers a request that won't be carried out.
func (s *Service) replySkipped(ctx context.Context, r *BotRun, why string) {
	f, err := s.forgeByID(ctx, r.PR.ForgeID)
	cl, ok := s.Forges.(ForgePRs)
	if err != nil || !ok {
		return
	}
	msg := "Not reviewing: " + why + "."
	if strings.HasPrefix(why, "already reviewed") {
		msg += " `@waypoint full review` reviews it again."
	}
	_, _ = cl.PostPRComment(ctx, botForge(f), r.PR.Repo, r.PR.Number, msg+"\n<!-- waypoint skipped -->")
}

// botFailedReaction puts 😕 on the pull request when a run gives up, as
// Greptile does, so people know nothing more is coming.
func (s *Service) botFailedReaction(ctx context.Context, r *BotRun) {
	f, err := s.forgeByID(ctx, r.PR.ForgeID)
	cl, ok := s.Forges.(ForgePRs)
	if err != nil || !ok {
		return
	}
	_, _ = cl.React(ctx, botForge(f), r.PR.Repo, r.PR.Number, "", "confused")
}

// reviewPR reviews the pull request at the run's head and posts one review.
func (s *Service) reviewPR(ctx context.Context, r *BotRun) (botResult, error) {
	var res botResult
	var opts reviewOptions
	_ = json.Unmarshal([]byte(r.options), &opts)
	pr := r.PR
	var on int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM project_repos WHERE project_id = ? AND forge_id = ? AND repo = ? COLLATE NOCASE AND bots = 1`,
		r.ProjectID, pr.ForgeID, pr.Repo).Scan(&on); err != nil {
		return res, err
	}
	if on == 0 {
		return res, &errSkip{"bots are off for " + pr.Repo + " in this project"}
	}
	cur, err := s.prByID(ctx, s.db.R, pr.ID)
	if err != nil || cur.Outside {
		return res, cmpErr(err, &errSkip{"it is from outside and waits for a person to approve it"})
	}
	if cur.SupersededAt != nil {
		return res, &errSkip{"superseded by " + cur.supersededByText()}
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return res, err
	}
	cl, ok := s.Forges.(ForgePRs)
	if !ok {
		return res, errors.New("this forge client can't review")
	}
	bf := botForge(f)
	fp, err := cl.GetPR(ctx, f, pr.Repo, pr.Number)
	if err != nil {
		return res, err
	}
	// Only a title and description a Waypoint person wrote, or ones
	// approved, are read (WP-281).
	fp.Title, fp.Body = s.approvedTitle(ctx, f, pr, fp), s.approvedBody(ctx, f, pr, fp)
	if fp.State == "closed" || fp.State == "merged" {
		return res, &errSkip{"the pull request was " + fp.State}
	}
	if fp.HeadSHA != r.HeadSHA {
		return res, &errSkip{"a newer push (" + short(fp.HeadSHA) + ") replaced " + short(r.HeadSHA)}
	}
	if !opts.Force && r.Reason == "pushed" && r.AutomationID != nil {
		var rawRule string
		if qerr := s.db.R.QueryRowContext(ctx, `SELECT rule FROM automations WHERE id = ?`, *r.AutomationID).Scan(&rawRule); qerr == nil {
			var rule Rule
			if json.Unmarshal([]byte(rawRule), &rule) == nil && rule.PR.needsFiles(cur) {
				s.loadPRFiles(ctx, cur)
				if !cur.filesKnown && !cur.tooLarge {
					return res, errors.New("pull request files couldn't be read")
				}
				if why := rule.PR.skip(cur, EvPRUpdated); why != "" {
					return res, &errSkip{why}
				}
			}
		}
	}
	ctx = s.botRunnerScope(ctx, r, f, fp)
	chain := opts.Models
	if len(chain) == 0 {
		if chain, err = s.taskChain(ctx, "review"); err != nil {
			return res, err
		}
	}
	if !opts.Force && r.Reason == "pushed" {
		from, earlier, ok, err := s.carriedHead(ctx, pr.ID, ruleID(r.AutomationID), fp.HeadSHA)
		if err != nil {
			return res, err
		}
		if ok {
			return res, &errSkip{carriedSummary(from, earlier)}
		}
	}
	sr, err := s.syncFindings(ctx, f, pr, true)
	if err != nil {
		s.log.WarnContext(ctx, "read the review threads", "repo", pr.Repo, "number", pr.Number, "err", err)
		sr = &syncResult{}
	}
	s.gateThreads(ctx, r.ProjectID, sr.threads)
	if !opts.Force {
		posts, err := cl.ReviewBodies(ctx, f, pr.Repo, pr.Number)
		if err != nil {
			return res, fmt.Errorf("check earlier reviews: %w", err)
		}
		rule := ruleTag(r.AutomationID)
		if r.Reason == "review" {
			rule = "*"
		}
		if reviewedSHAs(posts, rule, s.waypointPosters(ctx, f))[fp.HeadSHA] || s.signedOff(ctx, r, fp.HeadSHA, rule == "*") {
			return res, &errSkip{"already reviewed at " + short(fp.HeadSHA)}
		}
	}
	if len(chain) == 0 {
		return res, &errSkip{"no model is set up to review: choose one under Admin → AI → Review pull requests"}
	}

	eyes, _ := cl.React(ctx, bf, pr.Repo, pr.Number, "", "eyes")
	var eyesOnComment string
	if r.commentID != "" {
		eyesOnComment, _ = cl.React(ctx, bf, pr.Repo, pr.Number, r.commentID, "eyes")
	}
	var tidied sync.Once
	tidy := func() {
		tidied.Do(func() {
			done := context.WithoutCancel(ctx)
			if eyes != "" {
				_ = cl.Unreact(done, bf, pr.Repo, pr.Number, "", "eyes", eyes)
			}
			if eyesOnComment != "" {
				_ = cl.Unreact(done, bf, pr.Repo, pr.Number, r.commentID, "eyes", eyesOnComment)
				_, _ = cl.React(done, bf, pr.Repo, pr.Number, r.commentID, "+1")
			}
		})
	}
	defer tidy()

	checkDiffRef := func(retryFmt string) error {
		if s.prDiffAtHead(ctx, cl, f, pr.Repo, pr.Number, "", fp.HeadSHA, true) {
			return nil
		}
		if cur, cerr := cl.GetPR(ctx, f, pr.Repo, pr.Number); cerr == nil && cur != nil && !sameSHA(cur.HeadSHA, fp.HeadSHA) {
			return &errSkip{"a newer push (" + short(cur.HeadSHA) + ") replaced " + short(fp.HeadSHA)}
		}
		return fmt.Errorf(retryFmt, short(fp.HeadSHA))
	}
	if err := checkDiffRef("pull request diff ref is not at %s yet; will retry"); err != nil {
		return res, err
	}
	// Run fix_check after confirming the diff ref is at fp.HeadSHA (so stale-ref
	// retries and superseded pushes never waste LLM calls) and BEFORE PRDiff so
	// oversized PR diffs (errDiffTooLarge) still resolve fixed open findings
	// using FileAt (Audit #5630.3).
	var verified verifyOutcome
	if len(sr.findings) > 0 {
		verified = s.verifyFindings(ctx, r, f, cl, fp, sr, chain)
		res.log = append(res.log, verified.log...)
	}
	diff, err := cl.PRDiff(ctx, f, pr.Repo, fp)
	if errors.Is(err, errDiffTooLarge) {
		return res, &errSkip{diffTooLargeSummary}
	} else if err != nil {
		return res, err
	}
	if err := checkDiffRef("pull request diff ref changed while reading %s; will retry"); err != nil {
		return res, err
	}
	private, err := s.privatePaths(ctx, cl, f, pr.Repo, fp.HeadSHA, cmp(fp.BaseRef, pr.BaseRef))
	if err != nil {
		return res, err
	}
	noise, err := newGlobSet(append(slices.Clone(noisePaths), opts.SkipFiles...))
	if err != nil {
		noise, _ = newGlobSet(noisePaths)
	}
	var files []fileDiff
	o := reviewOutcome{private: private}
	all := splitDiff(diff)
	for _, fd := range all {
		if noise.match(fd.path) || isTrivialFileDiff(fd) {
			o.noise++
			continue
		}
		files = append(files, fd)
	}
	if len(files) == 0 {
		return res, &errSkip{"nothing reviewable in the diff"}
	}
	for i := range files {
		files[i].index = i
	}
	rules := s.repoReviewRules(ctx, cl, f, pr.Repo, fp.HeadSHA)
	earlier, rerr := s.prFindings(ctx, s.db.R, pr.ID)
	if rerr != nil {
		if readFault(rerr) {
			s.log.WarnContext(ctx, "pr findings failed", "pr", pr.ID, "err", rerr)
		}
	}
	paths := make([]string, len(files))
	for i, fd := range files {
		paths[i] = fd.path
	}
	history := s.codeRiskNotes(ctx, f.ID, pr.Repo, paths)
	intent := s.reviewIntent(ctx, pr.ID)
	churnStatus := s.prChurnStatus(ctx, pr)
	var ruleFound []Finding
	if s.hygieneEnabledForPR(ctx, r.ProjectID, pr.Repo) {
		ruleFound = hygieneFindings(files)
	}
	vchain := opts.Verifier
	if len(vchain) == 0 && !opts.NoVerify {
		if vchain, err = s.taskChain(ctx, "verify_review"); err != nil {
			return res, err
		}
	}
	origChains := reviewerChains(chain, opts.Reviewers, s.gatewayWith(ctx, GatewayExclude))
	chains := slices.Clone(origChains)
	arms := s.drawArms(ctx, len(vchain) > 0 && !opts.NoVerify, len(chains))
	rec := &runRecord{set: true, arm: arms[0].key(), strategy: arms[0].strategy.name, promptVersion: arms[0].strategy.promptVersion()}
	defer func() { s.saveRunRecord(context.WithoutCancel(ctx), r.ID, rec) }()
	hf := newHeadFiles(ctx, cl, f, pr.Repo, fp.HeadSHA)
	rt := newRepoTools(hf, cl, f, pr.Repo, fp.HeadSHA, files, private)
	reviewToolCfg := &llmToolConfig{
		tools:        rt.defs(),
		exec:         rt.exec,
		toolSystem:   reviewSystemWithTools,
		runnerSystem: reviewSystemRunner,
	}
	verifyToolCfg := &llmToolConfig{
		tools:        rt.defs(),
		exec:         rt.exec,
		toolSystem:   verifyNewSystemWithTools,
		runnerSystem: verifyNewSystemRunner,
	}
	budget := s.reviewFileBudget(ctx).Chars
	var noEvidence, nonDefect []droppedFinding
	show := opts.MaxFindings
	if show <= 0 || show > findingsGuard {
		show = reviewDefaultShown
	}
	byReviewer := make([][]Finding, len(chains))
	slotModels := make([]string, len(chains))
	defer func() {
		for _, m := range slotModels {
			if m != "" {
				rec.reviewers = append(rec.reviewers, m)
			}
		}
	}()
	recordAnswer := func(i int, a reviewerAnswer) {
		if !slices.Contains(o.models, a.model) {
			o.models = append(o.models, a.model)
		}
		if slotModels[i] == "" {
			slotModels[i] = a.model
		}
		if len(a.findings) == 0 && a.requestID != "" {
			o.emptyRequests = append(o.emptyRequests, a.requestID)
		}
		if a.salvaged > 0 {
			o.salvagedAnswers++
			o.salvagedFindings += a.salvaged
		}
		raised := normalizeFindings(a.findings, 0)
		o.guardCut += max(0, len(raised)-findingsGuard)
		for _, fnd := range raised[:min(len(raised), findingsGuard)] {
			fnd.Model = a.model
			fnd.Strategy, fnd.PromptVersion = arms[i].strategy.name, arms[i].strategy.promptVersion()
			if a.requestID != "" {
				fnd.Requests = []string{a.requestID}
			}
			if severityRank(fnd.Severity) > severityRank("high") && isNonDefectClaim(fnd.Claim) {
				fnd.Verify, fnd.VerifyReason = VerifyDropped, nonDefectReason
				nonDefect = append(nonDefect, droppedFinding{Finding: fnd, reason: nonDefectReason})
				continue
			}
			if fnd.Evidence != "" {
				path := fnd.File
				if fd, ok := resolvePath(fnd.File, files); ok {
					path = fd.path
				}
				if !evidenceHolds(fnd.Evidence, hf.get(path)) {
					fnd.Verify, fnd.VerifyReason = VerifyUnchecked, evidenceMissing
					noEvidence = append(noEvidence, droppedFinding{Finding: fnd, reason: evidenceMissing})
					continue
				}
			}
			byReviewer[i] = append(byReviewer[i], fnd)
		}
	}
	churnFor := func(fs []fileDiff) string {
		if churnStatus == nil || !churnStatus.Report.Tripped {
			return ""
		}
		ps := make([]string, len(fs))
		for i, fd := range fs {
			ps[i] = fd.path
		}
		return prchurn.RenderReviewerSection(churnStatus.Report, ps)
	}
	cov := newReviewCoverage(files, len(chains))
	slotSegs := make([][]chainSegment, len(chains))
	slotSegExhausted := make([][]bool, len(chains))
	for i := range chains {
		slotSegs[i] = splitChainSegments(chains[i])
		slotSegExhausted[i] = make([]bool, len(slotSegs[i]))
	}
	type runnerChunkAns struct {
		ch  reviewChunk
		ans reviewerAnswer
	}
	type runnerReviewOutcome struct {
		results      []runnerChunkAns
		failedChunks int
		planned      []bool
		log          []ModelAttempt
		err          error
	}
	ours := s.waypointPosters(ctx, f).withOwnIDs(s.ownReplyIDs(ctx, pr.ID))
	runRunnerChain := func(runCtx context.Context, runnerChain []ChainModel, targetFiles []fileDiff) runnerReviewOutcome {
		var out runnerReviewOutcome
		if len(targetFiles) == 0 {
			return out
		}
		allHits := hitsIn(ruleFound, targetFiles)
		allConv := reviewConversationFor(earlier, sr.threads, targetFiles, ours)
		allChurn := churnFor(targetFiles)
		inlineBudget := runnerInlineBudget(fp, rules, opts.Focus, allConv, intent, history, allChurn, allHits)
		canCheckoutDiff := s.runnerSupportsReviewDiff(runCtx, runnerChain)
		plan := planRunnerReview(targetFiles, inlineBudget, canCheckoutDiff)
		out.planned = make([]bool, len(files))
		for _, ch := range plan.chunks {
			for _, fd := range ch.files {
				if fd.index >= 0 && fd.index < len(out.planned) {
					out.planned[fd.index] = true
				}
			}
		}
		for n, ch := range plan.chunks {
			if n > 0 {
				if why := s.staleReviewWhy(ctx, pr.ID, r.HeadSHA); why != "" {
					out.err = &errSkip{why}
					return out
				}
			}
			var conv, churn string
			if len(plan.chunks) == 1 {
				ch.hits, conv, churn = allHits, allConv, allChurn
			} else {
				ch.hits = hitsIn(ruleFound, ch.files)
				conv = reviewConversationFor(earlier, sr.threads, ch.files, ours)
				churn = churnFor(ch.files)
			}
			manifest := ""
			if n == 0 && len(plan.chunks) == 1 {
				manifest = plan.manifest
			}
			prompt := reviewPromptForRunner(fp, rules, opts.Focus, conv, intent, history, churn, manifest, ch, n+1, len(plan.chunks))
			// The runner path carries the run's gateway routing like Phase B's
			// HTTP calls do: openllms/* jobs read it in runnerAttempt for their
			// capability bar, and an HTTP entry in such a chain asks the gateway
			// under the run's request ids.
			callCtx := withLLMTools(withGatewayRouting(aiContext(runCtx, "review"), reviewRouting(r.ID)), reviewToolCfg)
			if n == 0 && len(plan.reviewDiff) > 0 {
				callCtx = withRunnerReviewDiff(callCtx, plan.reviewDiff)
			}
			ans := s.reviewOnce(callCtx, runnerChain, prompt)
			out.log = append(out.log, ans.log...)
			if ctx.Err() != nil {
				out.err = ctx.Err()
				return out
			}
			out.results = append(out.results, runnerChunkAns{ch: ch, ans: ans})
			if ans.err != nil {
				out.failedChunks++
				if len(plan.chunks) > 1 && (quotaWait([]reviewerAnswer{ans}) != nil || providersDown([]reviewerAnswer{ans})) {
					// Record the aborting outage/quota answer against remaining
					// unattempted chunks (without duplicating out.log) so tail
					// files outside HTTP's cap still preserve the failure cause.
					for _, rem := range plan.chunks[n+1:] {
						out.results = append(out.results, runnerChunkAns{ch: rem, ans: ans})
						out.failedChunks++
					}
					break
				}
			}
		}
		return out
	}

	// Phase A: run any reviewer slot whose leading segment is agentic runner
	// CLIs (claude, opencode) in one unified whole-PR session instead of
	// splitting the diff into 35 KB HTTP chunks (WP-2862). If a slot's leading
	// runner segment fails completely or only partially covers the PR (e.g.
	// multi-chunk pre-FeatureReviewDiff runner), advance to any remaining
	// segments (HTTP fallback) in Phase B to cover the uncovered files.
	type leadJob struct {
		slot    int
		runners []ChainModel
		out     runnerReviewOutcome
	}
	var leadJobs []leadJob
	for i := range chains {
		if len(slotSegs[i]) > 0 && slotSegs[i][0].runner {
			leadJobs = append(leadJobs, leadJob{slot: i, runners: slotSegs[i][0].models})
		}
	}
	if len(leadJobs) == 1 {
		leadJobs[0].out = runRunnerChain(ctx, leadJobs[0].runners, files)
	} else if len(leadJobs) > 1 {
		// WP-365 model diversity: only slots containing an opencode/openllms/*
		// entry consume GatewayExclude in runnerAttempt. Non-OpenLLMs leads
		// run concurrently with each other (no latency penalty), and then
		// OpenLLMs leads run sequentially in slot order with every already-
		// answered lead model excluded via mergeGatewayExclude so 2- and 3-slot
		// reviews never pick the same upstream weights (c12782, Audit 7638.1).
		chainUsesOpenLLMs := func(chain []ChainModel) bool {
			return slices.ContainsFunc(chain, func(cm ChainModel) bool {
				return cm.CLI == "opencode" && opencode.IsOpenLLMs(cm.Model)
			})
		}
		var nonOpenLLMs, openLLMs []int
		for j := range leadJobs {
			if chainUsesOpenLLMs(leadJobs[j].runners) {
				openLLMs = append(openLLMs, j)
			} else {
				nonOpenLLMs = append(nonOpenLLMs, j)
			}
		}
		var wg sync.WaitGroup
		for _, j := range nonOpenLLMs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				leadJobs[j].out = runRunnerChain(ctx, leadJobs[j].runners, files)
			}()
		}
		wg.Wait()
		leadCtx := ctx
		addAnswered := func(out runnerReviewOutcome) {
			for _, rc := range out.results {
				if rc.ans.err == nil && rc.ans.model != "" {
					leadCtx = mergeGatewayExclude(leadCtx, []string{rc.ans.model})
				}
			}
		}
		for _, j := range nonOpenLLMs {
			addAnswered(leadJobs[j].out)
		}
		for _, j := range openLLMs {
			leadJobs[j].out = runRunnerChain(leadCtx, leadJobs[j].runners, files)
			addAnswered(leadJobs[j].out)
		}
	}
	var deferredLeadFails []runnerChunkAns
	for _, lj := range leadJobs {
		res.log = append(res.log, lj.out.log...)
		if lj.out.err != nil {
			return res, lj.out.err
		}
		slotAnswered := 0
		var slotFailed []runnerChunkAns
		for _, rc := range lj.out.results {
			if rc.ans.err == nil {
				recordAnswer(lj.slot, rc.ans)
				cov.markCovered(lj.slot, rc.ch, false)
				slotAnswered++
			} else {
				slotFailed = append(slotFailed, rc)
			}
		}
		if slotAnswered > 0 && lj.out.failedChunks == 0 {
			cov.completeRunnerPlan(files, lj.out.planned)
			if cov.slotAllCovered(lj.slot, files) {
				slotSegs[lj.slot] = nil
				slotSegExhausted[lj.slot] = nil
			} else {
				slotSegs[lj.slot] = slotSegs[lj.slot][1:]
				slotSegExhausted[lj.slot] = slotSegExhausted[lj.slot][1:]
			}
		} else {
			slotSegs[lj.slot] = slotSegs[lj.slot][1:]
			slotSegExhausted[lj.slot] = slotSegExhausted[lj.slot][1:]
			if len(slotSegs[lj.slot]) == 0 {
				for _, rc := range slotFailed {
					cov.recordFileFail(rc.ch.files, rc.ans)
				}
			} else {
				deferredLeadFails = append(deferredLeadFails, slotFailed...)
			}
		}
	}

	// Phase B: run remaining HTTP/provider reviewer slots with chunkDiff, and
	// when a slot's primary HTTP segment fails on a chunk, walk that slot's
	// remaining fallback segments (runner and/or HTTP) in order without
	// discarding its primary HTTP segment for later chunks (WP-2862).
	hasHTTPSlots := false
	for i := range chains {
		if len(slotSegs[i]) > 0 && !slotSegs[i][0].runner {
			hasHTTPSlots = true
			break
		}
	}
	if hasHTTPSlots {
		chunks, _ := chunkDiff(files)
		inHTTPChunks := make([]bool, len(files))
		var httpPlanned []fileDiff
		for _, ch := range chunks {
			for _, fd := range ch.files {
				if fd.index >= 0 && fd.index < len(inHTTPChunks) && !inHTTPChunks[fd.index] {
					inHTTPChunks[fd.index] = true
					httpPlanned = append(httpPlanned, fd)
				}
			}
		}
		for _, rc := range deferredLeadFails {
			for _, fd := range rc.ch.files {
				if fd.index >= 0 && fd.index < len(inHTTPChunks) && !inHTTPChunks[fd.index] {
					cov.recordFileFail([]fileDiff{fd}, rc.ans)
				}
			}
		}
		// Propagate all models that already answered in Phase A as gateway
		// exclusions so mixed Phase A + Phase B reviews (and Phase B fallbacks)
		// do not pick the same upstream weights (WP-365, Audit 7638.1).
		phaseBCtx := ctx
		for _, m := range slotModels {
			if m != "" {
				phaseBCtx = mergeGatewayExclude(phaseBCtx, []string{m})
			}
		}
		httpCtxBase := withLLMTools(withGatewayRouting(aiContext(phaseBCtx, "review"), reviewRouting(r.ID)), reviewToolCfg)
		var fallbackFailed bool
		for n, ch := range chunks {
			if n > 0 {
				if why := s.staleReviewWhy(ctx, pr.ID, r.HeadSHA); why != "" {
					return res, &errSkip{why}
				}
			}
			var activeSlots []int
			for i := range chains {
				if len(slotSegs[i]) > 0 && !slotSegs[i][0].runner && !cov.slotAllCovered(i, ch.files) {
					activeSlots = append(activeSlots, i)
				}
			}
			if len(activeSlots) == 0 {
				continue
			}
			ch.hits = hitsIn(ruleFound, ch.files)
			conversation := reviewConversationFor(earlier, sr.threads, ch.files, ours)
			churnText := churnFor(ch.files)
			chunkChains := make([][]ChainModel, len(activeSlots))
			chunkPrompts := make([]string, len(activeSlots))
			for k, i := range activeSlots {
				chunkChains[k] = slotSegs[i][0].models
				chunkPrompts[k] = reviewPrompt(fp, rules, opts.Focus, conversation, intent, history, churnText, ch, n+1, len(chunks), arms[i].strategy, hf.get, budget)
			}
			answers := s.reviewChunk(httpCtxBase, chunkChains, chunkPrompts)
			reviewed := false
			slotAnsweredHTTP := make([]bool, len(activeSlots))
			var chunkAnsweredModels []string
			for k, a := range answers {
				i := activeSlots[k]
				res.log = append(res.log, a.log...)
				if a.err != nil {
					continue
				}
				reviewed = true
				slotAnsweredHTTP[k] = true
				recordAnswer(i, a)
				cov.markCovered(i, ch, true)
				if a.model != "" {
					chunkAnsweredModels = append(chunkAnsweredModels, a.model)
				}
			}
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			// Walk remaining fallback segments for any slot whose primary HTTP
			// segment failed on this chunk.
			for k, a := range answers {
				i := activeSlots[k]
				if a.err == nil {
					continue
				}
				if len(slotSegs[i]) <= 1 {
					cov.markSlotHTTPFailed(i)
					continue
				}
				fbHTTPCtx := mergeGatewayExclude(httpCtxBase, chunkAnsweredModels)
				fbRunCtx := mergeGatewayExclude(phaseBCtx, chunkAnsweredModels)
				for segIdx := 1; segIdx < len(slotSegs[i]); segIdx++ {
					if slotSegExhausted[i][segIdx] {
						continue
					}
					seg := slotSegs[i][segIdx]
					if seg.runner {
						trTarget := uncoveredFiles(files, cov.slotUncut[i])
						trOut := runRunnerChain(fbRunCtx, seg.models, trTarget)
						res.log = append(res.log, trOut.log...)
						if trOut.err != nil {
							return res, trOut.err
						}
						trAnswered := 0
						for _, rc := range trOut.results {
							if rc.ans.err == nil {
								recordAnswer(i, rc.ans)
								cov.markCovered(i, rc.ch, false)
								trAnswered++
								if rc.ans.model != "" {
									chunkAnsweredModels = append(chunkAnsweredModels, rc.ans.model)
								}
							} else {
								answers = append(answers, rc.ans)
								cov.recordFileFail(rc.ch.files, rc.ans)
							}
						}
						if trAnswered > 0 && trOut.failedChunks == 0 {
							cov.completeRunnerPlan(trTarget, trOut.planned)
							if cov.slotAllCovered(i, trTarget) {
								reviewed = true
								slotSegs[i] = nil
								slotSegExhausted[i] = nil
								break
							}
							slotSegExhausted[i][segIdx] = true
							if cov.slotAllCovered(i, ch.files) {
								reviewed = true
								break
							}
							continue
						}
						// This runner segment already ran on all remaining
						// files and failed completely or partially; skip it on
						// later chunks without disturbing slotSegs[i][0] or
						// later segments.
						slotSegExhausted[i][segIdx] = true
						if trAnswered > 0 && cov.slotAllCovered(i, ch.files) {
							reviewed = true
							break
						}
						continue
					}
					fbAns := s.reviewOnce(fbHTTPCtx, seg.models, chunkPrompts[k])
					res.log = append(res.log, fbAns.log...)
					if ctx.Err() != nil {
						return res, ctx.Err()
					}
					if fbAns.err == nil {
						reviewed = true
						slotAnsweredHTTP[k] = true
						recordAnswer(i, fbAns)
						cov.markCovered(i, ch, true)
						if fbAns.model != "" {
							chunkAnsweredModels = append(chunkAnsweredModels, fbAns.model)
						}
						break
					}
					answers = append(answers, fbAns)
				}
				if !slotAnsweredHTTP[k] {
					cov.markSlotHTTPFailed(i)
				}
			}
			if !reviewed && !fallbackFailed && (cov.answered == 0 || !cov.allCovered(ch.files)) {
				cands, ownerID, draining := s.localReviewFallback(ctx, cur, origChains)
				if len(cands) > 0 {
					fbCtx := withRunnerFallback(mergeGatewayExclude(phaseBCtx, chunkAnsweredModels), ownerID)
					s.log.InfoContext(ctx, "review provider chain failed; failing over to local confined runner",
						"run", r.ID, "repo", pr.Repo, "number", pr.Number, "cli", cands[0].CLI, "model", cands[0].Model, "candidates", len(cands), "owner", ownerID)
					fbTarget := uncoveredFiles(files, cov.uncut)
					fbOut := runRunnerChain(fbCtx, cands, fbTarget)
					res.log = append(res.log, fbOut.log...)
					if fbOut.err != nil {
						return res, fbOut.err
					}
					fbAnswered := 0
					for _, rc := range fbOut.results {
						if rc.ans.err == nil {
							recordAnswer(0, rc.ans)
							cov.markCovered(0, rc.ch, false)
							fbAnswered++
						} else {
							answers = append(answers, rc.ans)
							cov.recordFileFail(rc.ch.files, rc.ans)
						}
					}
					if fbAnswered > 0 && fbOut.failedChunks == 0 {
						cov.completeRunnerPlan(fbTarget, fbOut.planned)
						if cov.allCovered(files) {
							break
						}
						fallbackFailed = true
						if cov.allCovered(ch.files) {
							reviewed = true
						}
					} else {
						fallbackFailed = true
						if fbAnswered > 0 && cov.allCovered(ch.files) {
							reviewed = true
						}
					}
				} else if draining {
					s.log.InfoContext(ctx, "review provider chain failed; local confined runner is draining, deferring",
						"run", r.ID, "repo", pr.Repo, "number", pr.Number, "owner", ownerID)
					if w := quotaWait(answers); w != nil && w.until.After(s.now().Add(botRetryAfter)) && w.why == "busy" {
						return res, &aiWaitError{until: s.now().Add(botRetryAfter), why: "draining"}
					}
				}
			}
			if !reviewed {
				if cov.answered > 0 && cov.allCovered(files) {
					break
				}
				if cov.answered > 0 && cov.allResolved(ch.files) {
					continue
				}
				chunkAnswers := cov.chunkFailureAnswers(ch, answers)
				if w := quotaWait(chunkAnswers); w != nil {
					return res, w
				}
				if providersDown(chunkAnswers) {
					return res, &errProvidersDown{noBar: anyNoBar(chunkAnswers)}
				}
				cov.recordFileFail(ch.files, answers...)
				continue
			}
		}
		cov.completeHTTPPlan(httpPlanned, inHTTPChunks)
	}
	dropped, cut, failedFiles, err := cov.finalize()
	if err != nil {
		return res, err
	}
	o.dropped = dropped
	o.cut = cut
	o.failedChunks = failedFiles
	o.minSev, _ = parseSeverity(opts.MinSeverity)
	// The rules' findings join the reviewers' as they are: neither is dropped or
	// changed for the other (review_hygiene.go).
	raised := append(mergeReviewers(byReviewer), ruleFound...)
	found, below := atLeast(normalizeFindings(raised, 0), o.minSev)
	o.guardCut += max(0, len(found)-findingsGuard)
	found = normalizeFindings(found, findingsGuard)
	if o.guardCut > 0 {
		s.log.WarnContext(ctx, "a review's findings were cut at the guard", "pr", pr.ID, "cut", o.guardCut, "kept", len(found))
	}
	found, o.repeated, err = s.dropRepeated(ctx, pr.ID, found, sr.threads)
	if err != nil {
		return res, err
	}
	if len(found) > 0 {
		if why := s.staleReviewWhy(ctx, pr.ID, r.HeadSHA); why != "" {
			return res, &errSkip{why}
		}
	}
	found = s.markTrusted(ctx, found)
	runVerify := func(toVerify []Finding) []Finding {
		v := s.verifyNewIn(withLLMTools(withGatewayRouting(aiContext(ctx, "verify_review"), verifyRouting(r.ID)), verifyToolCfg), vchain, hf, pr.Repo, fp.HeadSHA, toVerify, files)
		res.log = append(res.log, v.log...)
		rec.verified = rec.verified || len(v.models) > 0
		if ctx.Err() != nil {
			return toVerify
		}
		o.verifiers = v.models
		o.unverified += v.unchecked
		kept := v.kept
		dropPost := s.serverNumber(ctx, settingDropPost, defaultDropPost)
		for _, d := range v.dropped {
			if s.draw() < dropPost {
				kept = append(kept, d.Finding)
				o.doubted++
				continue
			}
			o.verifyDropped = append(o.verifyDropped, d)
		}
		return kept
	}
	switch {
	case len(found) > 0 && !arms[0].verify && len(vchain) > 0 && !opts.NoVerify:
		// Even on a no-verifier arm, critical/high (P0/P1) findings are always
		// verified when a verifier chain is configured (WP-2086, WP-ADR168).
		var mustVerify, canSkip []Finding
		for _, fnd := range found {
			if severityRank(fnd.Severity) <= severityRank("high") {
				mustVerify = append(mustVerify, fnd)
			} else {
				canSkip = append(canSkip, fnd)
			}
		}
		canSkip = markVerify(canSkip, VerifySkipped)
		if len(mustVerify) > 0 {
			mustVerify = runVerify(mustVerify)
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
		}
		found = append(mustVerify, canSkip...)
	case len(found) > 0 && !arms[0].verify:
		found = markVerify(found, VerifySkipped)
	case len(found) > 0 && arms[0].verify:
		found = runVerify(found)
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
	default:
		found = markVerify(found, VerifyUnchecked)
	}
	o.noEvidence = len(noEvidence)
	o.nonDefect = len(nonDefect)
	var lowered int
	found, lowered = atLeast(found, o.minSev)
	o.belowMin = below + lowered
	found = normalizeFindings(found, findingsGuard)
	o.trusted = countVerify(found, VerifyTrusted)
	o.placed = placeFindings(found, files, private)
	o.later = keepPast(o.placed, show, private)
	if o.later > 0 {
		o.readAt = fmt.Sprintf("`wp pr todo %d` lists them", fp.Number)
		if page := prPageURL(s.BaseURL(), pr.ID); page != "" {
			o.readAt += ", as does " + page
		}
	}
	o.note = s.reviewNote(ctx)

	var comments []LineComment
	for n := range o.placed {
		p := &o.placed[n]
		p.marker = findingMarker(r.ID, n)
		if p.placement == "inline" {
			comments = append(comments, LineComment{Path: p.File, Line: p.Line, Body: inlineComment(*p, o.note)})
		}
	}
	o.rule = ruleTag(r.AutomationID)
	// Again, found or not: a push may have landed while the models or the
	// verifier ran, and neither a review nor a sign-off of the old head
	// should follow it.
	if why := s.staleReviewWhy(ctx, pr.ID, r.HeadSHA); why != "" {
		return res, &errSkip{why}
	}
	if !signOff(o) {
		posted, err := cl.PostReview(ctx, bf, pr.Repo, fp, reviewBody(fp.HeadSHA, o), comments)
		if err != nil && len(comments) > 0 && ctx.Err() == nil {
			s.log.WarnContext(ctx, "forge refused line comments; folding them into the review", "repo", pr.Repo, "number", pr.Number, "err", err)
			for n, p := range o.placed {
				if p.placement == "inline" {
					if private.match(p.File) {
						o.placed[n].placement = "withheld"
					} else {
						o.placed[n].placement = "body"
					}
				}
			}
			posted, err = cl.PostReview(ctx, bf, pr.Repo, fp, reviewBody(fp.HeadSHA, o), nil)
		}
		if err != nil {
			return res, fmt.Errorf("post the review: %w", err)
		}
		res.reviewURL = posted.URL
	}
	droppedAll := append(slices.Clone(o.verifyDropped), noEvidence...)
	droppedAll = append(droppedAll, nonDefect...)
	if err := s.saveFindings(ctx, r, fp.HeadSHA, o.placed, droppedAll, o.emptyRequests, private); err != nil {
		s.log.ErrorContext(ctx, "save findings", "run", r.ID, "err", err)
		o.unsaved = true
		// An earlier review of this head (or one carried to it) no longer
		// stands either: this one's findings, which the gate hasn't seen,
		// are on the same head, so a later merge-only push must not carry it.
		s.forgetReviewedHead(context.WithoutCancel(ctx), pr.ID, ruleID(r.AutomationID), fp.HeadSHA)
	} else if _, err := s.syncFindings(ctx, f, pr, false); err != nil {
		s.log.WarnContext(ctx, "link findings to their threads", "run", r.ID, "err", err)
	}
	shown := 0
	for _, p := range o.placed {
		if p.placement != "withheld" && p.placement != placementLater {
			shown++
		}
	}
	tidy()
	if signOff(o) {
		if why := s.staleReviewWhy(ctx, pr.ID, r.HeadSHA); why != "" {
			return res, &errSkip{why}
		}
		if _, err := cl.React(ctx, bf, pr.Repo, pr.Number, "", "+1"); err != nil {
			return res, fmt.Errorf("react to sign off: %w", err)
		}
		res.summary = signedOffSummary
	} else if len(o.placed) == 0 {
		res.summary = "Nothing found in what was reviewed"
	} else {
		res.summary = fmt.Sprintf("%d finding%s", shown, plural(shown))
		if o.later > 0 {
			res.summary += fmt.Sprintf(" and %d more kept, not posted", o.later)
		}
	}
	res.summary += " by " + strings.Join(o.models, ", ")
	if len(o.verifiers) > 0 {
		res.summary += ", checked by " + strings.Join(o.verifiers, ", ")
	}
	if n := len(o.verifyDropped); n > 0 {
		res.summary += fmt.Sprintf("; %d dropped by the verifier", n)
	}
	if o.doubted > 0 {
		res.summary += fmt.Sprintf("; %d doubted by the verifier but posted", o.doubted)
	}
	if o.noEvidence > 0 {
		res.summary += fmt.Sprintf("; %d dropped: %s", o.noEvidence, evidenceMissing)
	}
	if o.nonDefect > 0 {
		res.summary += fmt.Sprintf("; %d dropped: %s", o.nonDefect, nonDefectReason)
	}
	if o.unverified > 0 {
		res.summary += fmt.Sprintf("; %d not verified", o.unverified)
	}
	if o.trusted > 0 {
		res.summary += fmt.Sprintf("; %d from a trusted reviewer, no verifier needed", o.trusted)
	}
	if o.repeated > 0 {
		res.summary += fmt.Sprintf("; %d already raised", o.repeated)
	}
	if o.belowMin > 0 {
		res.summary += fmt.Sprintf("; %d below %s not posted", o.belowMin, priority(o.minSev))
	}
	res.summary += verified.summary()
	// A review that suffered transient chunk failures, truncated answers, or
	// unsaved findings isn't one a later head carries (WP-1808, WP-2088);
	// deterministic size-cap drops still carry: see reviewedWhole.
	// The diff read at the start must still be the head's: the forge is asked
	// again, as the diff isn't pinned to a head.
	if cur, err := s.prByID(ctx, s.db.R, pr.ID); err == nil && reviewedWhole(o) && cur.HeadSHA == fp.HeadSHA {
		if again, err := cl.GetPR(ctx, f, pr.Repo, pr.Number); err == nil && again != nil && sameSHA(again.HeadSHA, fp.HeadSHA) {
			since := cur.UpdatedAt
			if t := cur.contentSince(); t != nil {
				since = *t
			}
			s.noteReviewedHead(context.WithoutCancel(ctx), pr.ID, ruleID(r.AutomationID), fp.HeadSHA, udiff.ChangeHash(diff), res.summary, cur.contentHeadSHA(), since)
		}
	}
	res.droppedFiles = len(o.dropped)
	res.diffCut = o.cut
	return res, nil
}

// signedOffSummary starts the summary of a run that signed its head off; the
// gate reads it (WP-234).
const signedOffSummary = "No issues found"

// privatePaths are the paths a mirror keeps off the forge it copies a repo
// to: the forge's own list (Admin → Forges) and, on Forgejo, the `private`
// list in the repo's .forgejo/sync.toml at the head and at the base. The
// base's counts too: a pull request that drops or empties the file at its
// head doesn't open what the base keeps private to the review, its repo
// tools or its findings (2417.1). base may be "" where none is known. None
// without a mirror.
func (s *Service) privatePaths(ctx context.Context, cl ForgePRs, f *Forge, repo, head, base string) (globSet, error) {
	globs := slices.Clone(f.MirrorPrivate)
	if f.Kind == "forgejo" {
		for i, ref := range []string{head, base} {
			if ref == "" || (i == 1 && ref == head) {
				continue
			}
			toml, err := cl.FileAt(ctx, f, repo, ".forgejo/sync.toml", ref)
			switch {
			case errors.Is(err, ErrNotFound):
			case err != nil:
				return nil, fmt.Errorf("read .forgejo/sync.toml: %w", err)
			default:
				more, err := syncPrivate(toml)
				if err != nil {
					return nil, &errSkip{"can't read .forgejo/sync.toml (" + err.Error() + "), so findings might reach the mirror; not reviewing"}
				}
				globs = append(globs, more...)
			}
		}
	}
	if len(globs) == 0 {
		return nil, nil
	}
	gs, err := newGlobSet(globs)
	if err != nil {
		return nil, &errSkip{"a private path in .forgejo/sync.toml isn't a valid pattern: " + err.Error()}
	}
	return gs, nil
}

// repoReviewRules reads the review section of REVIEW.md or AGENTS.md at the
// head, as Codex and Copilot do.
func (s *Service) repoReviewRules(ctx context.Context, cl ForgePRs, f *Forge, repo, sha string) string {
	for _, name := range []string{"REVIEW.md", "AGENTS.md", ".github/copilot-instructions.md"} {
		md, err := cl.FileAt(ctx, f, repo, name, sha)
		if err != nil {
			continue
		}
		if rules := reviewRules(name, md); rules != "" {
			return rules
		}
	}
	return ""
}

// saveFindings records a run's findings: those placed on the review, and
// those dropped before posting, as rows in state "dropped" that no gate,
// packet or comment sees (WP-363); and the requests whose answers raised
// none (empty).
func (s *Service) saveFindings(ctx context.Context, r *BotRun, sha string, placed []placedFinding, dropped []droppedFinding, empty []string, private globSet) error {
	return s.write(ctx, SystemActor(), func(t *tx) error {
		if err := s.recordEmptyRequests(ctx, t, r.ID, empty, s.nowMS()); err != nil {
			return err
		}
		const insertSQL = `INSERT INTO bot_findings(run_id, pr_id, path, line, severity, claim, model, placement, state, created_at, updated_at, ordinal, head_sha, checked_sha, private, agreed, verified_by,
				prompt_version, strategy, verify, verify_reason) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`
		insert := func(f Finding, placement, state string, n int) error {
			var line any
			if f.Line > 0 {
				line = f.Line
			}
			now := s.nowMS()
			res, err := t.ExecContext(ctx, insertSQL, r.ID, r.PR.ID, f.File, line, f.Severity, f.Claim, f.Model, placement, state, now, now, n, sha, sha,
				boolInt(private.match(f.File)), max(f.Agreed, 1), f.VerifiedBy, f.PromptVersion, f.Strategy, f.Verify, f.VerifyReason)
			if err != nil {
				return err
			}
			id, err := res.LastInsertId()
			if err != nil {
				return err
			}
			return s.linkFindingRequests(ctx, t, r.ID, id, f.Requests, now)
		}
		for n, p := range placed {
			if err := insert(p.Finding, p.placement, FindingOpen, n); err != nil {
				return err
			}
		}
		for n, d := range dropped {
			if err := insert(d.Finding, "withheld", FindingDropped, len(placed)+n); err != nil {
				return err
			}
		}
		return nil
	})
}

// botRunAudit is a person stepping in on a bot's run, for the log.
func botRunAudit(action string, r *BotRun, detail string) AuditEntry {
	if r.Automation != "" {
		detail += " (" + r.Automation + ")"
	}
	return AuditEntry{Action: action, Category: AuditControl, ProjectID: r.ProjectID, TargetType: "pr", TargetID: r.PR.ID,
		Target: fmt.Sprintf("%s#%d", r.PR.Repo, r.PR.Number), URL: r.PR.URL, Detail: detail}
}
