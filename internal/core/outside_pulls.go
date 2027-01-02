package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
)

// Kinds of outside text on a pull request.
const (
	OutsidePull = "pull"
)

// Outside text on a pull request, as a person decides on it.
const (
	outsideHeld      = "held"
	outsideApproved  = "approved"
	outsideDiscarded = "discarded"
	outsideGateNote  = "From outside; waiting for a person to approve it"
)

// OutsidePRText is text from outside on a pull request, waiting for a
// person (WP-281).
type OutsidePRText struct {
	ID     int64  `json:"id"`
	PRID   int64  `json:"pr_id"`
	Kind   string `json:"kind"`   // pull, inline, review, comment
	Author string `json:"author"` // the forge login ("" when the forge didn't say)
	URL    string `json:"url,omitempty"`
	Path   string `json:"path,omitempty"`
	Line   int    `json:"line,omitempty"`
	Title  string `json:"title,omitempty"` // pull
	Body   string `json:"body"`
	// HeadSHA is the code a pull request's approval covers.
	HeadSHA   string    `json:"head_sha,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

func textHash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:12])
}

// prVoice says whose words on a forge's pull requests reach agents.
type prVoice struct {
	s   *Service
	f   *Forge
	bot string
}

func (s *Service) prVoice(ctx context.Context, f *Forge) *prVoice {
	return &prVoice{s: s, f: f, bot: s.forgeBotLogin(ctx, f)}
}

// isBot reports whether login is Waypoint's own bot login on v.f.
func (v *prVoice) isBot(login string) bool {
	if isMirrorAccount(v.f, login) {
		return false
	}
	return v.bot != "" && strings.EqualFold(strings.TrimSpace(login), v.bot)
}

// isPerson reports whether login is mapped to a Waypoint person (user_id IS
// NOT NULL) on v.f. Listed agent accounts (user_id NULL) and strangers return
// false.
func (v *prVoice) isPerson(ctx context.Context, q queryer, login string) bool {
	return v.s.isForgePerson(ctx, q, v.f, login)
}

// outside: a login that isn't a Waypoint person's, nor Waypoint's own.
// Doubt counts as outside for showing text; outsideErr is for recording.
func (v *prVoice) outside(ctx context.Context, q queryer, login string) bool {
	if v.isBot(login) {
		return false
	}
	return v.s.fromOutside(ctx, q, v.f, login)
}

func (v *prVoice) outsideErr(ctx context.Context, q queryer, login string) (bool, error) {
	if v.isBot(login) {
		return false, nil
	}
	outside, _, err := v.s.forgeWriterErr(ctx, q, v.f, login)
	return outside, err
}

// authorOutside: a pull request's author isn't a Waypoint person. For
// a mirror's copies of GitHub pull requests, the GitHub author named in
// the text must be a person on some forge too, as the copying account is.
func (v *prVoice) authorOutside(ctx context.Context, q queryer, forgeAuthor, author string) bool {
	outside, err := v.authorOutsideErr(ctx, q, forgeAuthor, author)
	if err != nil {
		if readFault(err) {
			v.s.log.WarnContext(ctx, "read whether a pull request's author is a person", "forge", forgeLogID(v.f), "err", err)
		}
		return true
	}
	return outside
}

// authorOutsideErr is authorOutside with a failed read as an error, for a
// caller that records the answer: a read that failed marks nothing.
func (v *prVoice) authorOutsideErr(ctx context.Context, q queryer, forgeAuthor, author string) (bool, error) {
	if isMirrorAccount(v.f, forgeAuthor) {
		// MirrorAccount is a relay-only transport and is never trusted on its
		// own: a PR it opened must name a distinct relayed GitHub author who is
		// a mapped Waypoint person on a GitHub forge (WP-2705).
		author = strings.TrimSpace(author)
		if author == "" || strings.EqualFold(author, strings.TrimSpace(forgeAuthor)) {
			return true, nil
		}
		ok, _, err := v.s.relayedPersonErr(ctx, q, v.f, "github", author)
		if err != nil {
			return false, err
		}
		return !ok, nil
	}
	if out, err := v.outsideErr(ctx, q, forgeAuthor); err != nil || out {
		return out, err
	}
	if strings.EqualFold(author, forgeAuthor) {
		return false, nil
	}
	author = strings.TrimSpace(author)
	if author == "" {
		return true, nil
	}
	ok, _, err := v.s.relayedPersonErr(ctx, q, v.f, "github", author)
	if err != nil {
		return false, err
	}
	return !ok, nil
}

// heldPR is a comment from outside on a pull request to keep for a person.
type heldPR struct {
	externalID, kind  string
	author, url, path string
	relayedFrom       string
	line              int
	body              string
	preserveRelay     bool
}

// clipHeldBody caps a held comment body at limit runes. When preserveRelay is
// true and body is a valid mirror relay longer than limit runes, it keeps the
// end-anchored mirror trailer inside the limit so parseRelay, notePartsFor,
// and splitApprovedRelayParts still recognize the approved excerpt without
// releasing any unseen tail bytes (c12209).
func clipHeldBody(body string, limit int, preserveRelay bool) string {
	trimmed := strings.TrimSpace(body)
	if !preserveRelay || utf8.RuneCountInString(trimmed) <= limit {
		return clipText(trimmed, limit)
	}
	norm := strings.ReplaceAll(trimmed, "\r\n", "\n")
	mark := relayMarkRE.FindStringSubmatchIndex(norm)
	if mark == nil {
		return clipText(trimmed, limit)
	}
	if _, ok := parseRelay(norm); !ok {
		return clipText(trimmed, limit)
	}
	trailer := strings.TrimSpace(norm[mark[0]:mark[1]])
	trailerRunes := utf8.RuneCountInString(trailer) + 1 // "\n" + trailer
	if trailerRunes >= limit {
		return clipText(trimmed, limit)
	}
	prefix := strings.TrimSpace(norm[:mark[0]])
	return clipText(prefix, limit-trailerRunes) + "\n" + trailer
}

// passOrHold reports whether a person approved this very text and returns the
// stored text they saw (capped at 20,000 chars so unseen trailing bytes never
// pass approval); otherwise it is held for one (a text they discarded stays out).
func (s *Service) passOrHold(ctx context.Context, q queryer, prID int64, h heldPR) (string, bool, error) {
	hash := textHash(h.body)
	var state, was, shown string
	err := q.QueryRowContext(ctx, `SELECT state, body_hash, body FROM outside_pr_text WHERE pr_id = ? AND external_id = ?`, prID, h.externalID).Scan(&state, &was, &shown)
	if err == nil && was == hash && state == outsideApproved {
		return shown, true, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	now := s.nowMS()
	if _, err := s.db.W.ExecContext(ctx, `INSERT INTO outside_pr_text(pr_id, external_id, kind, author, relayed_from, url, path, line, body, body_hash, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(pr_id, external_id) DO UPDATE SET author = excluded.author, relayed_from = excluded.relayed_from, url = excluded.url, path = excluded.path,
			line = excluded.line, body = excluded.body, body_hash = excluded.body_hash,
			state = CASE WHEN outside_pr_text.body_hash != excluded.body_hash THEN 'held' ELSE outside_pr_text.state END,
			decided_by = CASE WHEN outside_pr_text.body_hash != excluded.body_hash THEN NULL ELSE outside_pr_text.decided_by END,
			updated_at = CASE WHEN outside_pr_text.body_hash != excluded.body_hash THEN excluded.updated_at ELSE outside_pr_text.updated_at END
		WHERE outside_pr_text.body_hash != excluded.body_hash OR outside_pr_text.relayed_from != excluded.relayed_from`,
		prID, h.externalID, h.kind, h.author, h.relayedFrom, h.url, h.path, h.line, clipHeldBody(h.body, 20000, h.preserveRelay), hash, now, now); err != nil {
		s.log.WarnContext(ctx, "hold text from outside", "pr", prID, "err", err)
		return "", false, err
	}
	return "", false, nil
}

// isOutsidePRApprovedErr reports whether a person explicitly approved this
// exact comment text in outside_pr_text (matching either body_hash for raw
// forge text or the exact stored approved body returned by screenThreads, so
// an edited comment never reuses a prior approval).
func (s *Service) isOutsidePRApprovedErr(ctx context.Context, q queryer, prID int64, externalID, body string) (bool, error) {
	if externalID == "" {
		return false, nil
	}
	var approved bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM outside_pr_text
		WHERE pr_id = ? AND external_id = ? AND state = 'approved' AND (body_hash = ? OR body = ?))`,
		prID, externalID, textHash(body), body).Scan(&approved)
	return approved, err
}

// isDependencyBotLogin reports whether login is a dependency-update bot
// (Dependabot or Renovate) whose PR bodies copy upstream release notes and
// changelogs verbatim (WP-2710).
func isDependencyBotLogin(login string) bool {
	switch strings.ToLower(strings.TrimSpace(login)) {
	case "dependabot", "dependabot[bot]", "renovate", "renovate[bot]":
		return true
	}
	return false
}

// isDependencyUpdateBranch reports whether ref is an automated dependency-update
// branch (Renovate or Dependabot; WP-2219).
func isDependencyUpdateBranch(ref string) bool {
	r := strings.ToLower(strings.TrimSpace(ref))
	return strings.HasPrefix(r, "renovate/") || strings.HasPrefix(r, "dependabot/")
}

// isDependencyBotPR reports whether pr/fp is a dependency-update PR whose
// title/body may carry upstream third-party changelog text (WP-2710).
func isDependencyBotPR(pr *PullRequest, fp *ForgePR) bool {
	if pr != nil && (isDependencyBotLogin(pr.Author) || isDependencyBotLogin(pr.forgeAuthor) || isDependencyUpdateBranch(pr.HeadRef)) {
		return true
	}
	if fp != nil && (isDependencyBotLogin(fp.Author) || isDependencyUpdateBranch(fp.HeadRef)) {
		return true
	}
	return false
}

// storedReviewBody returns the exact comment text syncReviewComments persists
// in review_comments.body for a forge comment authored by author with raw text
// body. Shared with approval matching so approved CodeRabbit/bot comments match
// their stored tidied form (audit 5919.1).
func storedReviewBody(author, body string) string {
	return excerpt(tidyReviewBody(author, body), storedCommentChars)
}

// approvedCommentBodyMatches reports whether rc.Body equals candidate or the
// exact tidied/excerpted form syncReviewComments persists in
// review_comments.body for candidate (audit 5919.1).
func approvedCommentBodyMatches(rc *PRReviewComment, approvedAuthor, candidate string) bool {
	if rc.Body == candidate || textHash(rc.Body) == textHash(candidate) {
		return true
	}
	if storedReviewBody(rc.Author, candidate) == rc.Body {
		return true
	}
	if approvedAuthor != "" && !strings.EqualFold(approvedAuthor, rc.Author) && storedReviewBody(approvedAuthor, candidate) == rc.Body {
		return true
	}
	return false
}

// isOutsidePRApprovedForComment reports whether a person explicitly approved
// rc's text (or, for split relayed review comments and split head notes, the
// exact part produced by splitting its approved parent review note) in
// outside_pr_text (WP-2710, audit 5796.5, 5919.1).
func (s *Service) isOutsidePRApprovedForComment(ctx context.Context, q queryer, prID int64, rc *PRReviewComment) bool {
	if rc == nil || rc.extID == "" {
		return false
	}
	parentExt := rc.extID
	isSplitChild := false
	if rc.Kind == "relayed" {
		i := strings.LastIndex(rc.extID, ".")
		if i <= 0 {
			return false
		}
		parentExt = rc.extID[:i]
		isSplitChild = true
	}
	var approvedKind, approvedAuthor, approvedBody, approvedHash string
	if err := q.QueryRowContext(ctx, `SELECT kind, author, body, body_hash FROM outside_pr_text WHERE pr_id = ? AND external_id = ? AND state = 'approved'`,
		prID, parentExt).Scan(&approvedKind, &approvedAuthor, &approvedBody, &approvedHash); err != nil {
		return false
	}
	if !isSplitChild {
		if approvedHash == textHash(rc.Body) || approvedCommentBodyMatches(rc, approvedAuthor, approvedBody) {
			return true
		}
	}
	for _, part := range splitApprovedRelayParts(parentExt, approvedKind, approvedBody) {
		if part.extID == rc.extID && approvedCommentBodyMatches(rc, approvedAuthor, part.body) {
			return true
		}
	}
	return false
}

// botCommentScreen reports whether rc (a bot/relayed review comment) must wait
// on the safety screen, whether that hold came from a transient screen failure,
// and why (WP-2710, c12207).
func (s *Service) botCommentScreen(ctx context.Context, q queryer, prID int64, rc *PRReviewComment) (flagged, transient bool, why string) {
	if rc == nil || rc.FindingID != 0 {
		return false, false, ""
	}
	if s.isOutsidePRApprovedForComment(ctx, q, prID, rc) {
		return false, false, ""
	}
	rules, trans := s.botTextScreen(ctx, rc.Body)
	if len(rules) == 0 {
		return false, false, ""
	}
	return true, trans, strings.Join(rules, "; ")
}

// botCommentFlagged reports whether rc (a bot/relayed review comment) contains
// prompt-injection or dangerous-command text that has NOT been explicitly
// approved by a person in outside_pr_text (WP-2710).
func (s *Service) botCommentFlagged(ctx context.Context, q queryer, prID int64, rc *PRReviewComment) (bool, string) {
	flagged, _, why := s.botCommentScreen(ctx, q, prID, rc)
	return flagged, why
}

// botHeld says rc is relayed or bot text that waits for a person, so no work
// packet, round prompt or nitpick may carry it (WP-2710).
func (s *Service) botHeld(ctx context.Context, prID int64, rc *PRReviewComment) bool {
	return rc != nil && rc.FindingID == 0 && (rc.botComment() || rc.Kind == "relayed") && s.isBotCommentFlagged(ctx, prID, rc)
}

const (
	botScreenErrTTL     = 30 * time.Second
	botScreenVerdictTTL = 1 * time.Hour
)

// botTextScreen says why relayed bot text (a CodeRabbit review, a Dependabot
// changelog) must wait for a person, or nil when it may be read, and whether
// a hold came from a transient screen-model or config-lookup failure rather
// than a definitive rule hit, model flag, oversize payload, or unconfigured
// screen. It fails closed (WP-2710): the injection rules hold what they match;
// any other text is held unless a safety screen model is configured and read
// all of it (every overlapping chunk, see screenByModel). Model verdicts are
// remembered by model config, system prompt, and text hash with a bounded TTL
// (botScreenVerdictTTL); transient failures are cached for botScreenErrTTL so
// repeated packet and poll passes do not hammer a failing model (audit 5832.3,
// c12917, c12920). It makes a model call on a miss: call it outside a
// transaction.
// botScreenConfigKey returns a fingerprint of the active task_safety model
// configuration — the provider id, kind, base URL, model and fallback chain.
// Credential changes invalidate cached and in-flight verdicts via
// UpdateAIProvider's s.botScreens.Clear() generation bump without hashing
// secrets into cache keys (c12208, audit 7492.3).
func (s *Service) botScreenConfigKey(ctx context.Context) (cfgKey string, configured bool, err error) {
	var providerID int64
	var model, fallbacks, kind, base string
	err = s.db.R.QueryRowContext(ctx, `SELECT t.provider_id, t.model, t.fallbacks, coalesce(p.kind, ''), coalesce(p.base_url, '')
		FROM ai_tasks t LEFT JOIN ai_providers p ON p.id = t.provider_id
		WHERE t.task = 'task_safety'`).Scan(&providerID, &model, &fallbacks, &kind, &base)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return fmt.Sprintf("%d|%s|%s|%s|%s", providerID, kind, model, fallbacks, textHash(base)), true, nil
}

func (s *Service) botTextScreen(ctx context.Context, text string) ([]string, bool) {
	if strings.TrimSpace(text) == "" {
		return nil, false
	}
	if rules := screenBotTextRules(text); len(rules) > 0 {
		return rules, false
	}
	gen := s.botScreens.generation()
	cfgKey, configured, err := s.botScreenConfigKey(ctx)
	switch {
	case err != nil:
		return []string{"the safety screen could not be checked"}, true
	case !configured:
		if s.AllowUnconfiguredSafetyClear {
			return nil, false
		}
		return []string{screenUnconfiguredReason}, false
	}
	textKey := textHash(text)
	cacheKey := cfgKey + "\x00" + textHash(screenSystem) + "\x00" + textKey
	now := s.now()
	if e, ok := s.botScreens.get(cacheKey, now); ok {
		if e.why != "" {
			return []string{e.why}, e.transient
		}
		return nil, false
	}
	ans, _, err := s.screenWith(ctx, "relayed-bot-text", &screenInput{title: "Relayed review bot text", desc: text, textAgent: "relayed review bot", hash: textKey}, false)
	now = s.now()
	entry := botScreenCacheEntry{expiresAt: now.Add(botScreenVerdictTTL)}
	switch {
	case errors.Is(err, errScreenOversize):
		entry.why = screenOversizeReason
	case err != nil:
		entry.why = "the safety screen has not read it yet"
		entry.transient = true
		entry.expiresAt = now.Add(botScreenErrTTL)
	default:
		if flags := cleanFlags(ans.Flags); screenVerdict(nil, flags) == SafetyHold {
			entry.why = cmp(clipRunes(strings.Join(strings.Fields(ans.Reason), " "), 300), "flagged "+strings.Join(flags, ", "))
		}
	}
	s.botScreens.put(cacheKey, entry, now, gen)
	if entry.why != "" {
		return []string{entry.why}, entry.transient
	}
	return nil, false
}

// botTextHold is botTextScreen without the transient-failure flag.
func (s *Service) botTextHold(ctx context.Context, text string) []string {
	reasons, _ := s.botTextScreen(ctx, text)
	return reasons
}

// isBotCommentFlagged is a boolean convenience wrapper for babysit gating.
func (s *Service) isBotCommentFlagged(ctx context.Context, prID int64, rc *PRReviewComment) bool {
	flagged, _ := s.botCommentFlagged(ctx, s.db.R, prID, rc)
	return flagged
}

// screenThreads leaves out of a pull request's review threads what someone
// from outside wrote and no person approved, holding it for a person. Relayed
// or bot review comments flagged for prompt injection or dangerous commands
// (WP-2710) are likewise held in outside_pr_text until a person approves them.
// Every reader of the forge's threads goes through it.
func (s *Service) screenThreads(ctx context.Context, f *Forge, pr *PullRequest, threads []ReviewThread) ([]ReviewThread, error) {
	v := s.prVoice(ctx, f)
	out := make([]ReviewThread, 0, len(threads)) // the caller's read may be kept for another
	for _, t := range threads {
		origRoot := t.root()
		var kept []ThreadComment
		for _, c := range t.Comments {
			res := v.screenComment(ctx, s.db.R, c.Author, c.Body, true)
			botFlagged := !res.Outside && (res.TrustedBot || (res.Agent != "" && isBotLogin(res.Author))) && len(s.botTextHold(ctx, c.Body)) > 0
			if res.Outside || botFlagged {
				shown, ok, err := s.passOrHold(ctx, s.db.R, pr.ID, heldPR{externalID: c.ID, kind: "inline", author: res.Author,
					relayedFrom: res.SourceKind, url: commentURL(f, pr, "inline", c.ID), path: t.Path, line: t.Line, body: c.Body,
					preserveRelay: isMirrorAccount(f, c.Author)})
				if err != nil {
					return nil, err
				}
				if !ok {
					if botFlagged {
						s.log.WarnContext(ctx, "relayed/bot review comment held by safety screen", "pr", pr.ID, "author", res.Author, "comment", c.ID)
					}
					continue
				}
				c.Body = shown
			}
			kept = append(kept, c)
		}
		if len(kept) > 0 {
			rootAuthor := strings.TrimSpace(origRoot.Author)
			t.Comments = kept
			if t.Resolved && !v.isBot(t.ResolvedBy) {
				if isMirrorAccount(f, t.ResolvedBy) {
					// A mirror may resolve ONLY a trusted review bot's own
					// relayed thread (e.g. coderabbitai[bot]), never Waypoint's
					// finding threads or another reviewer's thread (WP-2705).
					if !isMirrorAccount(f, origRoot.Author) {
						t.Resolved, t.ResolvedBy = false, ""
					} else {
						res, err := s.screenForgeContentErr(ctx, s.db.R, f, origRoot.Author, origRoot.Body, relayContentComment, true)
						switch {
						case err != nil:
							if readFault(err) {
								s.log.WarnContext(ctx, "read who resolved a mirrored review thread", "forge", forgeLogID(f), "err", err)
							}
							t.Resolved, t.ResolvedBy, t.resolveUnchecked = false, "", true
						case !res.TrustedBot:
							t.Resolved, t.ResolvedBy = false, ""
						}
					}
				} else {
					kind, _, err := s.forgeAccountErr(ctx, s.db.R, f, t.ResolvedBy)
					switch {
					case err != nil:
						if readFault(err) {
							s.log.WarnContext(ctx, "read who resolved a review thread", "forge", forgeLogID(f), "err", err)
						}
						t.Resolved, t.ResolvedBy, t.resolveUnchecked = false, "", true
					case kind == forgeLoginPerson:
					case kind == forgeLoginAgentAcct && rootAuthor != "" && strings.EqualFold(strings.TrimSpace(t.ResolvedBy), rootAuthor):
						// A listed bot/agent reviewer may resolve its own thread,
						// never another reviewer's or Waypoint's finding thread.
					default:
						t.Resolved, t.ResolvedBy = false, ""
					}
				}
			}
			out = append(out, t)
		}
	}
	return out, nil
}

// screenNotes does the same for reviews and conversation comments.
func (s *Service) screenNotes(ctx context.Context, f *Forge, pr *PullRequest, notes []PRNote) ([]PRNote, error) {
	v := s.prVoice(ctx, f)
	out := make([]PRNote, 0, len(notes))
	for _, n := range notes {
		if strings.TrimSpace(n.Body) != "" {
			res := v.screenComment(ctx, s.db.R, n.Author, n.Body, true)
			botFlagged := !res.Outside && (res.TrustedBot || (res.Agent != "" && isBotLogin(res.Author))) && len(s.botTextHold(ctx, n.Body)) > 0
			if res.Outside || botFlagged {
				shown, ok, err := s.passOrHold(ctx, s.db.R, pr.ID, heldPR{externalID: n.ID, kind: n.Kind,
					author: res.Author, relayedFrom: res.SourceKind, url: cmp(n.URL, commentURL(f, pr, n.Kind, n.ID)), body: n.Body,
					preserveRelay: isMirrorAccount(f, n.Author)})
				if err != nil {
					return nil, err
				}
				if !ok {
					if botFlagged {
						s.log.WarnContext(ctx, "relayed/bot review note held by safety screen", "pr", pr.ID, "author", res.Author, "note", n.ID)
					}
					continue
				}
				n.Body = shown
			}
		}
		out = append(out, n)
	}
	return out, nil
}

// screenPull decides, as recordPR stores a pull request, whether it waits
// for a person: from outside and not approved at this title, head and description. A
// waiting one keeps an approved title, or none. Dependency-bot PRs (Dependabot/
// Renovate) whose title or changelog body is held by botTextHold (or was not
// pre-screened before entering screenPull) are also held for human review
// (WP-2710).
func (s *Service) screenPull(ctx context.Context, t *tx, v *prVoice, pr *PullRequest, fp *ForgePR) error {
	title := excerpt(stripWIP(fp.Title), 300)
	forgeAuthor := fp.Author
	if forgeAuthor == "" {
		forgeAuthor = pr.forgeAuthor
	}
	outsider, err := v.authorOutsideErr(ctx, t, forgeAuthor, pr.Author)
	if err != nil {
		return err
	}
	if !outsider && (fp.botHold || (!fp.botChecked && isDependencyBotPR(pr, fp))) {
		outsider = true
	}
	if !outsider {
		if !pr.Outside {
			return nil
		}
		now := s.nowMS()
		pr.Outside = false
		if pr.HeadSHA != "" {
			at := time.UnixMilli(now)
			pr.headAt = &at
		}
		pr.carriedAt = nil
		_, err := t.ExecContext(ctx, `UPDATE pull_requests SET outside = 0,
			head_at = CASE WHEN head_sha != '' THEN ? ELSE head_at END, carried_at = NULL, updated_at = ?
			WHERE id = ?`, now, now, pr.ID)
		return err
	}
	var state, okTitle, okHead, okHash string
	err = t.QueryRowContext(ctx, `SELECT state, title, head_sha, body_hash FROM outside_pr_text WHERE pr_id = ? AND external_id = ''`, pr.ID).
		Scan(&state, &okTitle, &okHead, &okHash)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	approved := state == outsideApproved
	if approved && okTitle == title && okHead == pr.HeadSHA && (fp.Body == "" || okHash == textHash(fp.Body)) {
		if !pr.Outside {
			return nil
		}
		now := s.nowMS()
		pr.Outside = false
		if pr.HeadSHA != "" {
			at := time.UnixMilli(now)
			pr.headAt = &at
		}
		pr.carriedAt = nil
		_, err := t.ExecContext(ctx, `UPDATE pull_requests SET outside = 0,
			head_at = CASE WHEN head_sha != '' THEN ? ELSE head_at END, carried_at = NULL, updated_at = ?
			WHERE id = ?`, now, now, pr.ID)
		return err
	}
	shown := ""
	if approved && okTitle == title && (fp.Body == "" || okHash == textHash(fp.Body)) {
		// An edited description waits with the title: neither shows, so
		// nothing of the new text is read as approved.
		shown = title
	}
	relayedFrom := ""
	if isMirrorAccount(v.f, forgeAuthor) {
		if !strings.EqualFold(strings.TrimSpace(pr.Author), strings.TrimSpace(forgeAuthor)) {
			relayedFrom = "github"
		} else {
			relayedFrom = "mirror"
		}
	} else if forgeAuthor != "" && !strings.EqualFold(strings.TrimSpace(pr.Author), strings.TrimSpace(forgeAuthor)) {
		relayedFrom = "github"
	}
	body, hash := fp.Body, textHash(fp.Body)
	now := s.nowMS()
	if _, err := t.ExecContext(ctx, `INSERT INTO outside_pr_text(pr_id, external_id, kind, author, relayed_from, url, title, body, body_hash, head_sha, created_at, updated_at)
		VALUES (?, '', 'pull', ?,?,?,?,?,?,?,?,?) ON CONFLICT(pr_id, external_id) DO UPDATE SET author = excluded.author, relayed_from = excluded.relayed_from, url = excluded.url,
			title = excluded.title, head_sha = excluded.head_sha,
			updated_at = CASE
				WHEN outside_pr_text.title != excluded.title OR outside_pr_text.head_sha != excluded.head_sha OR outside_pr_text.state = 'approved'
					OR (? AND outside_pr_text.body_hash != excluded.body_hash)
				THEN excluded.updated_at ELSE outside_pr_text.updated_at END,
			body = CASE WHEN ? THEN excluded.body ELSE outside_pr_text.body END,
			body_hash = CASE WHEN ? THEN excluded.body_hash ELSE outside_pr_text.body_hash END,
			state = CASE WHEN outside_pr_text.state = 'approved' THEN 'held' ELSE outside_pr_text.state END,
			decided_by = CASE WHEN outside_pr_text.state = 'approved' THEN NULL ELSE outside_pr_text.decided_by END
		WHERE outside_pr_text.title != excluded.title OR outside_pr_text.head_sha != excluded.head_sha OR outside_pr_text.state = 'approved'
			OR outside_pr_text.relayed_from != excluded.relayed_from
			OR (? AND outside_pr_text.body_hash != excluded.body_hash)`,
		pr.ID, pr.Author, relayedFrom, pr.URL, title, excerpt(body, 20000), hash, pr.HeadSHA, now, now, body != "", body != "", body != "", body != ""); err != nil {
		return err
	}
	wasArmed := pr.ArmedAt != nil
	wasQueued := pr.QueuedAt != nil
	oldTitle := pr.Title
	needsGateRevoke := pr.HeadSHA != "" && pr.gateSHA == pr.HeadSHA && pr.GateState != "" && pr.gateNote != outsideGateNote
	keepRevokedGate := pr.HeadSHA != "" && pr.gateSHA == pr.HeadSHA && pr.GateState == GatePending && pr.gateNote == outsideGateNote
	pr.Outside, pr.Title = true, shown
	pr.ArmedAt, pr.ArmedLabel, pr.ArmedAgent, pr.ArmedStyle, pr.armedBy, pr.armedNote, pr.QueuedAt = nil, false, "", "", nil, "", nil
	switch {
	case needsGateRevoke:
		pr.GateState, pr.gateNote, pr.gateOpen = GatePending, "", 0
	case keepRevokedGate:
		pr.gateOpen = 0
	default:
		pr.GateState, pr.gateNote, pr.gateSHA, pr.gateOpen = "", "", "", 0
	}
	_, err = t.ExecContext(ctx, `UPDATE pull_requests SET outside = 1, title = ?,
		armed_at = NULL, armed_by = NULL, armed_agent = '', armed_style = '', armed_note = '',
		armed_label = CASE WHEN armed_label = 1 THEN 0 ELSE armed_label END,
		merge_wake_at = NULL, merge_retry_n = 0, queued_at = NULL,
		gate_state = ?, gate_note = ?, gate_sha = ?, gate_open = 0,
		gate_checked_at = CASE WHEN ? THEN 0 ELSE gate_checked_at END
		WHERE id = ?`, shown, pr.GateState, pr.gateNote, pr.gateSHA, needsGateRevoke, pr.ID)
	if err != nil {
		return err
	}
	if wasArmed || wasQueued {
		if err := closeLineSpan(ctx, t, pr.ID, s.now(), "disarmed"); err != nil {
			return err
		}
	}
	if wasArmed {
		if projectID, perr := s.attachedProject(ctx, t, pr.ForgeID, pr.Repo); perr == nil && projectID != 0 {
			t.audit(AuditEntry{Action: "pr.disarm", Category: AuditControl, ProjectID: projectID, TargetType: "pr", TargetID: pr.ID,
				Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL,
				Detail: "took merge when ready off “" + cmp(oldTitle, fmt.Sprintf("#%d", pr.Number)) + "”: pull request is from outside and waits for approval", Actor: "Waypoint"})
			t.emit(&Event{Kind: EvPRActivity, ProjectID: projectID, New: "disarmed", Data: map[string]any{"pr_id": pr.ID}})
		}
	}
	return nil
}

// approvedBody is a pull request's description as a person approved it
// ("" when they didn't): returns the exact stored text reviewed (at most
// 20,000 chars) so bytes hidden past display truncation never leak.
func (s *Service) approvedBody(ctx context.Context, f *Forge, pr *PullRequest, fp *ForgePR) string {
	v := s.prVoice(ctx, f)
	flaggedBot := isDependencyBotPR(pr, fp) && len(s.botTextHold(ctx, fp.Title+"\n\n"+fp.Body)) > 0
	if !flaggedBot && !v.authorOutside(ctx, s.db.R, fp.Author, pr.Author) {
		return fp.Body
	}
	var body, hash string
	_ = s.db.R.QueryRowContext(ctx, `SELECT body, body_hash FROM outside_pr_text WHERE pr_id = ? AND external_id = '' AND state = 'approved'`, pr.ID).Scan(&body, &hash)
	if hash != "" && hash == textHash(fp.Body) {
		return body
	}
	return ""
}

// approvedTitle is a pull request's title as a person approved it, when its
// author is from outside: the forge's title may have changed since, and a
// review that starts before the next sync holds it again would read the new
// one (WP-1788). An author who isn't from outside keeps the forge's title.
func (s *Service) approvedTitle(ctx context.Context, f *Forge, pr *PullRequest, fp *ForgePR) string {
	v := s.prVoice(ctx, f)
	flaggedBot := isDependencyBotPR(pr, fp) && len(s.botTextHold(ctx, fp.Title+"\n\n"+fp.Body)) > 0
	if !flaggedBot && !v.authorOutside(ctx, s.db.R, fp.Author, pr.Author) {
		return fp.Title
	}
	var title string
	_ = s.db.R.QueryRowContext(ctx, `SELECT title FROM outside_pr_text WHERE pr_id = ? AND external_id = '' AND state = 'approved'`, pr.ID).Scan(&title)
	return cmp(title, outsideTitleInPrompt)
}

// errPROutside refuses work on a pull request from outside no person
// approved.
func errPROutside(pr *PullRequest) error {
	return forbidden("%s#%d is from outside (its author isn't a Waypoint person) and waits for a person to approve it", pr.Repo, pr.Number)
}

// ListOutsidePR lists the text from outside waiting on a pull request,
// oldest first: people only.
func (s *Service) ListOutsidePR(ctx context.Context, actor *Actor, prID int64) ([]OutsidePRText, error) {
	if actor.HidesDrafts() {
		return nil, errOutsideByPerson
	}
	pr, err := s.prByID(ctx, s.db.R, prID)
	if err != nil {
		return nil, err
	}
	if _, err := s.prAuthority(ctx, actor, pr, RoleViewer); err != nil {
		return nil, err
	}
	if pr.rereadComments {
		// Mirror screening blanked or admitted review comments on this PR and
		// owes an authoritative forge re-read before the outside queue is
		// complete (even when the PR already has a held title/description row).
		// syncReviewComments clears reread_comments once the read succeeds, so
		// ordinary polls make no extra forge calls.
		if _, err := s.syncReviewComments(ctx, pr); err != nil {
			s.log.WarnContext(ctx, "read review comments for outside queue", "pr", pr.ID, "err", err)
		}
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, kind, author, url, path, line, title, body, head_sha, created_at, updated_at
		FROM outside_pr_text WHERE pr_id = ? AND state = 'held' ORDER BY external_id != '', created_at, id`, pr.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OutsidePRText{}
	for rows.Next() {
		x := OutsidePRText{PRID: pr.ID}
		var c, u int64
		if err := rows.Scan(&x.ID, &x.Kind, &x.Author, &x.URL, &x.Path, &x.Line, &x.Title, &x.Body, &x.HeadSHA, &c, &u); err != nil {
			return nil, err
		}
		x.CreatedAt, x.UpdatedAt = msTime(c), msTime(u)
		out = append(out, x)
	}
	return out, rows.Err()
}

type outsidePRRow struct {
	id, prID         int64
	externalID, kind string
	author, title    string
	body             string
	headSHA, state   string
	updated          int64
}

// outsidePRFor checks that a person may decide on outside text on a pull
// request, and returns it with its pull request.
func (s *Service) outsidePRFor(ctx context.Context, actor *Actor, id int64) (*outsidePRRow, *PullRequest, int64, error) {
	if actor.HidesDrafts() {
		return nil, nil, 0, errOutsideByPerson
	}
	if err := actor.CanWrite(); err != nil {
		return nil, nil, 0, err
	}
	var o outsidePRRow
	err := s.db.R.QueryRowContext(ctx, `SELECT id, pr_id, external_id, kind, author, title, body, head_sha, state, updated_at FROM outside_pr_text WHERE id = ?`, id).
		Scan(&o.id, &o.prID, &o.externalID, &o.kind, &o.author, &o.title, &o.body, &o.headSHA, &o.state, &o.updated)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && o.state != outsideHeld) {
		return nil, nil, 0, notFound("text from outside")
	} else if err != nil {
		return nil, nil, 0, err
	}
	pr, err := s.prByID(ctx, s.db.R, o.prID)
	if err != nil {
		return nil, nil, 0, err
	}
	pid, err := s.prAuthority(ctx, actor, pr, RoleEditor)
	if errors.Is(err, ErrNotFound) {
		return nil, nil, 0, notFound("text from outside")
	}
	return &o, pr, pid, err
}

// ApproveOutsidePR lets outside text on a pull request in, where agents,
// automations and models read it: a person's decision, after reading it.
// Approving a pull request covers its title, description and code at the
// head the person saw; bots then act on it as on one just opened.
func (s *Service) ApproveOutsidePR(ctx context.Context, actor *Actor, id int64) error {
	o, pr, pid, err := s.outsidePRFor(ctx, actor, id)
	if err != nil {
		return err
	}
	opened := false
	err = s.write(ctx, actor, func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE outside_pr_text SET state = 'approved', decided_by = ? WHERE id = ? AND state = 'held' AND updated_at = ?`,
			nullUser(actor.ID()), o.id, o.updated)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return invalid("that text changed on the forge meanwhile; read it again")
		}
		what := "a comment by " + cmp(o.author, "someone")
		if o.kind == OutsidePull {
			what = "the pull request by " + cmp(o.author, "someone") + " at " + short(o.headSHA)
			now := s.nowMS()
			res, err := t.ExecContext(ctx, `UPDATE pull_requests SET outside = 0, title = ?,
				head_at = CASE WHEN head_sha != '' THEN ? ELSE head_at END, carried_at = NULL, updated_at = ?
				WHERE id = ? AND head_sha = ?`, o.title, now, now, pr.ID, o.headSHA)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			opened = n > 0
			if opened {
				s.recordPRMentions(ctx, t, pr.ForgeID, pr.Repo, pr.ID, stripWIP(o.title)+"\n"+o.body)
			}
		}
		t.audit(AuditEntry{Action: "outside.approve", Category: AuditApproval, ProjectID: pid, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: "approved " + what + " from outside"})
		if o.kind != OutsidePull && pr.State == "merged" {
			t.emit(&Event{Kind: EvPRActivity, ProjectID: pid, New: "outside_approved", Data: map[string]any{"pr_id": pr.ID}})
		}
		return nil
	})
	if err != nil {
		return err
	}
	bg := context.WithoutCancel(ctx)
	if o.kind != OutsidePull {
		s.goBG(func() {
			if _, err := s.syncReviewComments(bg, pr); err != nil {
				if readFault(err) && !errors.Is(err, ErrNotFound) && !isStatus(err, http.StatusNotFound) {
					s.log.WarnContext(bg, "sync an outside pull request's review comments", "pr", pr.ID, "err", err)
				}
			}
		})
		return nil
	}
	if !opened {
		return nil
	}
	cur, err := s.prByID(ctx, s.db.R, pr.ID)
	if err != nil {
		return err
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	if err != nil {
		return err
	}
	s.openReleasedPR(ctx, f, cur)
	return nil
}

// isOutsidePullTx reports whether the pull request identified by linkURL or
// (forge/provider, repo, number) is currently held as an unapproved outside
// pull request. Exact URL matches decide directly without falling through to
// another forge; fallback (repo, number) matching is scoped to the same forge
// or provider+host (c12192). Database read errors fail closed (WP-2708).
func (s *Service) isOutsidePullTx(ctx context.Context, q queryer, forgeID int64, provider, linkURL, repo string, number int) (bool, error) {
	if linkURL != "" {
		var outside bool
		err := q.QueryRowContext(ctx, `SELECT outside FROM pull_requests WHERE url = ? LIMIT 1`, linkURL).Scan(&outside)
		if err == nil {
			return outside, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return true, err
		}
	}
	if repo != "" && number > 0 {
		var outside bool
		switch {
		case forgeID != 0:
			if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pull_requests WHERE forge_id = ? AND repo = ? COLLATE NOCASE AND number = ? AND outside = 1)`, forgeID, repo, number).Scan(&outside); err != nil {
				return true, err
			}
		case provider != "":
			if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pull_requests pr JOIN forges f ON f.id = pr.forge_id
				WHERE lower(f.kind) = lower(?) AND pr.repo = ? COLLATE NOCASE AND pr.number = ? AND pr.outside = 1
					AND (? = '' OR f.base_url = '' OR instr(lower(?), lower(rtrim(f.base_url, '/')) || '/') = 1))`,
				provider, repo, number, linkURL, linkURL).Scan(&outside); err != nil {
				return true, err
			}
		}
		if outside {
			return true, nil
		}
	}
	return false, nil
}

// activateReleasedPRLinks activates links and held lifecycle events (such as
// EvIssueLinked and EvExternalPROpened) for a newly approved/released outside
// pull request (WP-2708, R-568, R-565). Links to unpublished draft issues
// remain ignored until the issue is published.
func (s *Service) activateReleasedPRLinks(ctx context.Context, f *Forge, cur *PullRequest) {
	if cur == nil || cur.Outside || cur.URL == "" {
		return
	}
	provider := ""
	if f != nil {
		provider = f.Kind
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		now := s.nowMS()
		if _, err := t.ExecContext(ctx, `UPDATE forge_mentions SET title = ?, state = ?, updated_at = ? WHERE item_url = ?`,
			cur.Title, cur.State, now, cur.URL); err != nil {
			return err
		}
		// Ensure published issues with an active own=1 mention have an
		// external_links row (e.g. if the issue was published after the PR
		// first opened).
		mrows, err := t.QueryContext(ctx, `SELECT fm.issue_id, fm.place FROM forge_mentions fm
			JOIN issues i ON i.id = fm.issue_id
			WHERE fm.item_url = ? AND fm.item_kind = 'pull' AND fm.own = 1 AND fm.gone_at IS NULL AND i.draft = 0
			ORDER BY fm.id`, cur.URL)
		if err != nil {
			return err
		}
		type mlink struct {
			issueID int64
			place   string
		}
		var mentions []mlink
		seenMention := map[int64]bool{}
		for mrows.Next() {
			var ml mlink
			if err := mrows.Scan(&ml.issueID, &ml.place); err != nil {
				mrows.Close()
				return err
			}
			if !seenMention[ml.issueID] {
				seenMention[ml.issueID] = true
				mentions = append(mentions, ml)
			}
		}
		if err := mrows.Err(); err != nil {
			mrows.Close()
			return err
		}
		mrows.Close()
		for _, ml := range mentions {
			var unlinked bool
			if err := t.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM issue_unlinks WHERE issue_id = ? AND url = ?)`, ml.issueID, cur.URL).Scan(&unlinked); err != nil {
				return err
			}
			if unlinked {
				continue
			}
			if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO external_links(issue_id, provider, kind, url, repo, number, title, state, synced_at, created_at, via)
				VALUES (?,?,?,?,?,?,?,?,?,?,?)`, ml.issueID, provider, "pull", cur.URL, cur.Repo, cur.Number, cur.Title, cur.State, now, now, ml.place); err != nil {
				return err
			}
		}
		rows, err := t.QueryContext(ctx, `SELECT el.id, el.issue_id FROM external_links el
			JOIN issues i ON i.id = el.issue_id
			WHERE el.url = ? AND el.kind = 'pull' AND i.draft = 0`, cur.URL)
		if err != nil {
			return err
		}
		type row struct{ id, issueID int64 }
		var links []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.issueID); err != nil {
				rows.Close()
				return err
			}
			links = append(links, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, l := range links {
			if _, err := t.ExecContext(ctx, `UPDATE external_links SET title = ?, state = ?, synced_at = ? WHERE id = ?`,
				cur.Title, cur.State, now, l.id); err != nil {
				return err
			}
			i, err := s.issueByID(ctx, t, l.issueID, false)
			if err != nil {
				return err
			}
			linkEv := &Event{Kind: EvIssueLinked, ProjectID: i.ProjectID, IssueID: i.ID, IssueKey: i.Key, Field: "pull", New: cur.URL}
			if cur.Number != 0 {
				kernel.Attach(linkEv, &pullRef{forgeID: cur.ForgeID, repo: cur.Repo, number: cur.Number})
			}
			t.emit(linkEv)
			kind := ""
			switch cur.State {
			case "open":
				kind = EvExternalPROpened
			case "merged":
				kind = EvExternalPRMerged
			case "closed":
				kind = EvExternalPRClosed
			}
			if kind != "" {
				t.emit(&Event{Kind: kind, ProjectID: i.ProjectID, IssueID: i.ID, IssueKey: i.Key, New: cur.URL, Old: "",
					Data: map[string]any{"title": cur.Title, "number": cur.Number}})
			}
		}
		return nil
	}); err != nil && readFault(err) {
		s.log.WarnContext(ctx, "activate released outside pull request links", "pr", cur.ID, "err", err)
	}
}

// openReleasedPR announces a newly approved or released outside pull request
// as opened (so review automations queue their run before checkPR/evalGate and
// autoArm run in afterPRRecorded), and activates any held Closes/Fixes links.
func (s *Service) openReleasedPR(ctx context.Context, f *Forge, cur *PullRequest) {
	if cur == nil || cur.Outside {
		return
	}
	s.activateReleasedPRLinks(ctx, f, cur)
	if cur.State != "open" && cur.State != "draft" {
		return
	}
	if cur.HeadSHA != "" {
		if projects, err := s.botProjects(ctx, cur.ForgeID, cur.Repo); err == nil && len(projects) > 0 {
			if err := s.write(ctx, SystemActor(), func(t *tx) error {
				for _, p := range projects {
					t.emit(&Event{Kind: EvPRUpdated, ProjectID: p, New: "opened", Data: prEventData(cur, map[string]any{"reason": "opened"})})
				}
				return nil
			}); err != nil && readFault(err) {
				s.log.WarnContext(ctx, "announce released outside pull request", "pr", cur.ID, "err", err)
			}
		}
	}
	s.afterPRRecorded(context.WithoutCancel(ctx), f, cur)
}

// DiscardOutsidePR keeps a comment from outside out for good, as a person
// decided: only a new edit of it waits again. A pull request isn't
// discarded: it waits until approved, or closed on the forge.
func (s *Service) DiscardOutsidePR(ctx context.Context, actor *Actor, id int64) error {
	o, pr, pid, err := s.outsidePRFor(ctx, actor, id)
	if err != nil {
		return err
	}
	if o.kind == OutsidePull {
		return invalid("a pull request from outside waits until a person approves it; close it on the forge to turn it down")
	}
	return s.write(ctx, actor, func(t *tx) error {
		if _, err := t.ExecContext(ctx, `UPDATE outside_pr_text SET state = 'discarded', decided_by = ? WHERE id = ? AND state = 'held'`, nullUser(actor.ID()), o.id); err != nil {
			return err
		}
		t.audit(AuditEntry{Action: "outside.discard", Category: AuditApproval, ProjectID: pid, TargetType: "pr", TargetID: pr.ID,
			Target: fmt.Sprintf("%s#%d", pr.Repo, pr.Number), URL: pr.URL, Detail: "discarded a comment by " + cmp(o.author, "someone") + " from outside"})
		return nil
	})
}

// releaseOutsidePRs lets in what waited on a forge's pull requests from a
// login now mapped to a person: their native pull requests on this forge, with
// their titles, and their comments (read again from the forge next time).
// Copied GitHub PRs — whether author already holds the GitHub login or still
// holds the copier's login because the copier was previously unlisted — stay
// held until the GitHub author is mapped as a Waypoint person on a GitHub
// forge (authorOutsideErr). Conversely, mapping a person on a source forge
// (e.g. github) releases held mirrored PRs and relayed PR comments from that
// source forge kind across all forges (WP-2705).
func (s *Service) releaseOutsidePRs(ctx context.Context, forgeID int64, login string) error {
	f, ferr := s.forgeByID(ctx, forgeID)
	if ferr == nil && isMirrorAccount(f, login) {
		return nil
	}
	isSourcePerson := ferr == nil && f != nil && s.isForgePerson(ctx, s.db.R, f, login)
	sourceKind := ""
	if isSourcePerson {
		sourceKind = strings.ToLower(strings.TrimSpace(f.Kind))
	}
	forgeCache := map[int64]*Forge{}
	if ferr == nil && f != nil {
		forgeCache[forgeID] = f
	}
	voices := map[int64]*prVoice{}
	if isSourcePerson && sourceKind == "github" {
		fids, err := queryIDs(ctx, s.db.R, `SELECT DISTINCT forge_id FROM pull_requests
			WHERE outside = 1 AND author = ? COLLATE NOCASE AND forge_author != '' AND lower(forge_author) != lower(author)`, login)
		if err != nil {
			return err
		}
		for _, fid := range fids {
			pf, ok := forgeCache[fid]
			if !ok {
				var err error
				pf, err = s.forgeByID(ctx, fid)
				if errors.Is(err, ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				forgeCache[fid] = pf
			}
			voices[fid] = s.prVoice(ctx, pf)
		}
	}
	type releasedPR struct {
		id, forgeID int64
	}
	var released []releasedPR
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		rows, err := t.QueryContext(ctx, `SELECT p.id, p.repo, coalesce(o.title, p.title), coalesce(o.body, '')
			FROM pull_requests p
			LEFT JOIN outside_pr_text o ON o.pr_id = p.id AND o.external_id = ''
			WHERE p.forge_id = ? AND p.outside = 1 AND p.author = ? COLLATE NOCASE
				AND (p.forge_author = '' OR p.forge_author = p.author COLLATE NOCASE)`, forgeID, login)
		if err != nil {
			return err
		}
		type cand struct {
			id                int64
			repo, title, body string
		}
		var cands []cand
		for rows.Next() {
			var c cand
			if err := rows.Scan(&c.id, &c.repo, &c.title, &c.body); err != nil {
				rows.Close()
				return err
			}
			cands = append(cands, c)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		now := s.nowMS()
		isMirror := ferr == nil && f != nil && f.MirrorAccount != "" && strings.EqualFold(login, f.MirrorAccount)
		for _, c := range cands {
			eff := effectiveAuthor(f, login, c.body)
			if !strings.EqualFold(eff, login) {
				// Copied GitHub PR whose copier was previously unlisted: record
				// the real GitHub author now and only release if they are a
				// Waypoint person on a GitHub forge.
				var ghPerson bool
				if err := t.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM forge_people fp JOIN forges g ON g.id = fp.forge_id
					WHERE g.kind = 'github' AND fp.login = ? AND fp.user_id IS NOT NULL
						AND (g.mirror_account = '' OR lower(g.mirror_account) != lower(fp.login)))`, strings.TrimSpace(eff)).Scan(&ghPerson); err != nil {
					return err
				}
				if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET author = ? WHERE id = ?`, eff, c.id); err != nil {
					return err
				}
				if !ghPerson {
					if _, err := t.ExecContext(ctx, `UPDATE outside_pr_text SET author = ?, relayed_from = 'github' WHERE pr_id = ? AND external_id = ''`, eff, c.id); err != nil {
						return err
					}
					continue
				}
			} else if isMirror && strings.TrimSpace(c.body) == "" {
				// Mirror PR with no stored body: leave held until the forge
				// supplies the body so the original GitHub author can be checked.
				continue
			}
			if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET outside = 0, title = coalesce((SELECT o.title FROM outside_pr_text o
					WHERE o.pr_id = pull_requests.id AND o.external_id = ''), title),
				head_at = CASE WHEN head_sha != '' THEN ? ELSE head_at END, carried_at = NULL, updated_at = ?
				WHERE id = ? AND outside = 1`, now, now, c.id); err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `DELETE FROM outside_pr_text WHERE pr_id = ? AND external_id = '' AND state = 'held'`, c.id); err != nil {
				return err
			}
			s.recordPRMentions(ctx, t, forgeID, c.repo, c.id, stripWIP(c.title)+"\n"+c.body)
			released = append(released, releasedPR{id: c.id, forgeID: forgeID})
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM outside_pr_text WHERE author = ? COLLATE NOCASE AND state = 'held' AND relayed_from = ''
			AND pr_id IN (SELECT id FROM pull_requests WHERE forge_id = ? AND (outside_pr_text.external_id != '' OR outside = 0))`, login, forgeID); err != nil {
			return err
		}
		if isSourcePerson && sourceKind == "github" {
			mrows, err := t.QueryContext(ctx, `SELECT p.id, p.forge_id, p.repo, p.forge_author, p.author, coalesce(o.title, p.title), coalesce(o.body, '')
				FROM pull_requests p
				LEFT JOIN outside_pr_text o ON o.pr_id = p.id AND o.external_id = ''
				WHERE p.outside = 1 AND p.author = ? COLLATE NOCASE AND p.forge_author != '' AND lower(p.forge_author) != lower(p.author)`, login)
			if err != nil {
				return err
			}
			type mirrorCand struct {
				id, forgeID               int64
				repo, forgeAuthor, author string
				title, body               string
			}
			var mcands []mirrorCand
			for mrows.Next() {
				var c mirrorCand
				if err := mrows.Scan(&c.id, &c.forgeID, &c.repo, &c.forgeAuthor, &c.author, &c.title, &c.body); err != nil {
					mrows.Close()
					return err
				}
				mcands = append(mcands, c)
			}
			if err := mrows.Close(); err != nil {
				return err
			}
			if err := mrows.Err(); err != nil {
				return err
			}
			for _, c := range mcands {
				v := voices[c.forgeID]
				if v == nil {
					continue
				}
				out, err := v.authorOutsideErr(ctx, t, c.forgeAuthor, c.author)
				if err != nil {
					return err
				}
				if out {
					continue
				}
				if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET outside = 0, title = coalesce((SELECT o.title FROM outside_pr_text o
						WHERE o.pr_id = pull_requests.id AND o.external_id = ''), title),
					head_at = CASE WHEN head_sha != '' THEN ? ELSE head_at END, carried_at = NULL, updated_at = ?
					WHERE id = ? AND outside = 1`, now, now, c.id); err != nil {
					return err
				}
				if _, err := t.ExecContext(ctx, `DELETE FROM outside_pr_text WHERE pr_id = ? AND external_id = '' AND state = 'held'`, c.id); err != nil {
					return err
				}
				s.recordPRMentions(ctx, t, c.forgeID, c.repo, c.id, stripWIP(c.title)+"\n"+c.body)
				released = append(released, releasedPR{id: c.id, forgeID: c.forgeID})
			}
		}
		if isSourcePerson && sourceKind != "" {
			if _, err := t.ExecContext(ctx, `DELETE FROM outside_pr_text WHERE author = ? COLLATE NOCASE AND state = 'held' AND relayed_from = ?
				AND pr_id IN (SELECT id FROM pull_requests WHERE outside_pr_text.external_id != '' OR outside = 0)`, login, sourceKind); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if len(released) > 0 {
		for _, r := range released {
			pf := forgeCache[r.forgeID]
			if pf == nil {
				continue
			}
			if pr, perr := s.prByID(ctx, s.db.R, r.id); perr == nil && !pr.Outside {
				s.openReleasedPR(ctx, pf, pr)
			}
		}
	}
	return nil
}

// outsidePullsWaiting counts the pull requests with text from outside
// waiting for the actor: in projects they can edit, and only for people.
func (s *Service) outsidePullsWaiting(ctx context.Context, actor *Actor, project string) int {
	if actor.HidesDrafts() {
		return 0
	}
	ids, err := queryIDs(ctx, s.db.R, `SELECT DISTINCT o.pr_id FROM outside_pr_text o JOIN pull_requests p ON p.id = o.pr_id
		WHERE o.state = 'held' AND p.state IN ('open', 'draft') LIMIT 1000`)
	if err != nil {
		return 0
	}
	var pid int64
	if project != "" {
		if p, err := s.projectByRef(ctx, s.db.R, project); err == nil {
			pid = p.ID
		}
	}
	n := 0
	for _, id := range ids {
		pr, err := s.prByID(ctx, s.db.R, id)
		if err != nil {
			continue
		}
		if got, err := s.prAuthority(ctx, actor, pr, RoleEditor); err == nil && (pid == 0 || got == pid) {
			n++
		}
	}
	return n
}

// prTitleShown: a pull request's title may show on links. As Waypoint
// recorded it: not from outside, or this very title approved. One it hasn't
// recorded: by a Waypoint person, the original author of a mirror's copy
// included.
func (s *Service) prTitleShown(ctx context.Context, f *Forge, item *ForgeItem) bool {
	title := excerpt(stripWIP(item.Title), 300)
	var outside bool
	var stored string
	err := s.db.R.QueryRowContext(ctx, `SELECT outside, title FROM pull_requests WHERE forge_id = ? AND url = ?`, f.ID, item.URL).Scan(&outside, &stored)
	switch {
	case err == nil:
		return stored == title && (!outside || stored != "")
	case !errors.Is(err, sql.ErrNoRows):
		return false
	}
	v := s.prVoice(ctx, f)
	if v.authorOutside(ctx, s.db.R, item.Author, effectiveAuthor(f, item.Author, item.Body)) {
		return false
	}
	if isDependencyBotLogin(item.Author) {
		if reasons, _ := s.botTextScreen(ctx, item.Title+"\n\n"+item.Body); len(reasons) > 0 {
			return false
		}
	}
	return true
}
