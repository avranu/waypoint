package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const trustedRelayedReviewBotsSetting = "trusted_relayed_review_bots"

// defaultTrustedRelayedReviewBots is the default explicit allowlist of bot
// accounts whose mirror-relayed PR review notes and threads are admitted
// without human outside-text approval (WP-2705). Exact GitHub/Forgejo "[bot]"
// logins only: never bare names without "[bot]" and never wildcard suffixes
// like "*-bot".
var defaultTrustedRelayedReviewBots = []string{
	"coderabbitai[bot]",
}

// defaultTrustedRelayedBot reports whether login is on the default allowlist
// (exact case-insensitive match). Used by pure helpers without DB access.
func defaultTrustedRelayedBot(login string) bool {
	l := strings.TrimSpace(login)
	for _, a := range defaultTrustedRelayedReviewBots {
		if strings.EqualFold(l, a) {
			return true
		}
	}
	return false
}

// isMirrorAccount reports whether login matches f's configured mirror account
// (case-insensitive). A forge's mirror account is a relay-only transport and is
// never treated as an authorized content author on its own, even when listed in
// forge_people (WP-2705).
func isMirrorAccount(f *Forge, login string) bool {
	if f == nil {
		return false
	}
	m := strings.TrimSpace(f.MirrorAccount)
	if m == "" {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(login), m)
}

// validTrustedRelayedReviewBot reports whether login is a valid exact bot
// account for the relayed PR review-bot allowlist: non-empty, no whitespace or
// glob wildcards, and ending with "[bot]" (so bare accounts like "coderabbitai"
// and arbitrary "*-bot" logins are always rejected).
func validTrustedRelayedReviewBot(login string) bool {
	l := strings.TrimSpace(login)
	if l == "" || l != login || strings.ContainsAny(l, " \t\r\n*?") {
		return false
	}
	lower := strings.ToLower(l)
	prefix, ok := strings.CutSuffix(lower, "[bot]")
	return ok && prefix != ""
}

// parseTrustedRelayedReviewBots parses a JSON list of allowlisted bot logins,
// failing closed if the JSON is malformed or contains any invalid entry.
func parseTrustedRelayedReviewBots(raw string) ([]string, error) {
	var list []string
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(list))
	seen := map[string]bool{}
	for _, entry := range list {
		l := strings.TrimSpace(entry)
		if !validTrustedRelayedReviewBot(l) {
			return nil, invalid("trusted review bot %q must be an exact [bot] login (no wildcards or bare names)", entry)
		}
		key := strings.ToLower(l)
		if !seen[key] {
			seen[key] = true
			out = append(out, l)
		}
	}
	return out, nil
}

// trustedRelayedReviewBotsErr returns the effective allowlist of trusted
// relayed PR review bots (defaulting to ["coderabbitai[bot]"] when unset).
func (s *Service) trustedRelayedReviewBotsErr(ctx context.Context, q queryer) ([]string, error) {
	raw, err := s.serverSetting(ctx, q, trustedRelayedReviewBotsSetting)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(raw) == "" {
		return defaultTrustedRelayedReviewBots, nil
	}
	return parseTrustedRelayedReviewBots(raw)
}

// RelayedReviewBots describes the configured allowlist of exact [bot] logins
// admitted for mirror-relayed PR reviews and comments (WP-2705).
type RelayedReviewBots struct {
	Bots    []string `json:"bots"`
	Default []string `json:"default"`
	Custom  bool     `json:"custom"`
}

// GetTrustedRelayedReviewBots returns the allowlist state for an admin.
func (s *Service) GetTrustedRelayedReviewBots(ctx context.Context, actor *Actor) (*RelayedReviewBots, error) {
	if !actor.IsAdmin() {
		return nil, forbidden("only admins can see trusted relayed review bots")
	}
	raw, err := s.serverSetting(ctx, s.db.R, trustedRelayedReviewBotsSetting)
	if err != nil {
		return nil, err
	}
	def := make([]string, len(defaultTrustedRelayedReviewBots))
	copy(def, defaultTrustedRelayedReviewBots)
	if strings.TrimSpace(raw) == "" {
		bots := make([]string, len(def))
		copy(bots, def)
		return &RelayedReviewBots{Bots: bots, Default: def, Custom: false}, nil
	}
	bots, err := parseTrustedRelayedReviewBots(raw)
	if err != nil {
		return nil, err
	}
	return &RelayedReviewBots{Bots: bots, Default: def, Custom: true}, nil
}

// TrustedRelayedReviewBots returns the configured allowlist of bot logins
// admitted for mirror-relayed PR reviews and comments (default: coderabbitai[bot]).
func (s *Service) TrustedRelayedReviewBots(ctx context.Context) ([]string, error) {
	list, err := s.trustedRelayedReviewBotsErr(ctx, s.db.R)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(list))
	copy(out, list)
	return out, nil
}

// SetTrustedRelayedReviewBots configures which exact [bot] logins are admitted
// for mirror-relayed PR reviews/comments without human outside-text approval.
// Passing an empty slice clears the override back to the default allowlist.
// Admins only, acting directly as a person (never an agent).
func (s *Service) SetTrustedRelayedReviewBots(ctx context.Context, actor *Actor, logins []string) ([]string, error) {
	if err := actor.RequirePersonDirect("changing trusted relayed review bots"); err != nil {
		return nil, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if !actor.IsAdmin() {
		return nil, ErrForbidden
	}
	cleaned := make([]string, 0, len(logins))
	seen := map[string]bool{}
	for _, raw := range logins {
		l := strings.TrimSpace(raw)
		if !validTrustedRelayedReviewBot(l) {
			return nil, invalid("trusted review bot %q must be an exact [bot] login (never bare names or *-bot wildcards)", raw)
		}
		key := strings.ToLower(l)
		if !seen[key] {
			seen[key] = true
			cleaned = append(cleaned, l)
		}
	}
	// Pull requests with held comments let in here, to read again.
	var reread []int64
	err := s.write(ctx, actor, func(t *tx) error {
		reread = nil
		if len(cleaned) == 0 {
			if _, err := t.ExecContext(ctx, `DELETE FROM server_settings WHERE key = ?`, trustedRelayedReviewBotsSetting); err != nil {
				return err
			}
		} else {
			b, err := json.Marshal(cleaned)
			if err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO server_settings(key, value) VALUES (?, ?)
				ON CONFLICT(key) DO UPDATE SET value = excluded.value`, trustedRelayedReviewBotsSetting, string(b)); err != nil {
				return err
			}
		}
		detail := "reset to default (coderabbitai[bot])"
		effective := defaultTrustedRelayedReviewBots
		if len(cleaned) > 0 {
			detail = "set to " + strings.Join(cleaned, ", ")
			effective = cleaned
		}
		botPlaceholders := strings.Repeat("?,", len(effective))
		botPlaceholders = botPlaceholders[:len(botPlaceholders)-1]
		botArgs := make([]any, len(effective))
		for i, b := range effective {
			botArgs[i] = strings.ToLower(b)
		}
		// Keep held outside_pr_text rows intact until syncReviewComments
		// atomically ingests them into review_comments; just record which PRs
		// need rereading so a crash or failed sync never loses held comments.
		// #nosec G202 -- botPlaceholders is fixed '?' placeholders only; values are bound
		letInIDs, err := queryIDs(ctx, t, `SELECT DISTINCT pr_id FROM outside_pr_text
			WHERE state = 'held' AND external_id != '' AND relayed_from NOT IN ('', 'mirror')
				AND lower(author) IN (`+botPlaceholders+`)`, botArgs...)
		if err != nil {
			return err
		}
		reread = append(reread, letInIDs...)
		// Also reread open/draft PRs whose comments for a newly-allowed bot
		// were quarantined earlier without a subsequent sync.
		// #nosec G202 -- botPlaceholders is fixed '?' placeholders only; values are bound
		restoreIDs, err := queryIDs(ctx, t, `SELECT DISTINCT c.pr_id FROM review_comments c
			JOIN pull_requests p ON p.id = c.pr_id
			JOIN forges g ON g.id = p.forge_id AND g.mirror_account != ''
			WHERE c.gone_at IS NOT NULL AND c.kind != 'finding' AND c.finding_id IS NULL
				AND p.state IN ('open', 'draft')
				AND lower(c.author) = lower(g.mirror_account)
				AND c.relay_author != '' AND lower(c.relay_author) IN (`+botPlaceholders+`)`, botArgs...)
		if err != nil {
			return err
		}
		reread = append(reread, restoreIDs...)
		// Immediately quarantine live review_comments from bots removed from
		// the allowlist (unless person-approved or mapped as a source-forge
		// person) by blanking and marking them gone; rereadReviewComments
		// below fetches the exact raw forge text and holds it in outside_pr_text
		// with its true body_hash (same invariant as 0079_outside_pulls.sql).
		now := s.nowMS()
		revokeArgs := append([]any{now}, botArgs...)
		// #nosec G202 -- botPlaceholders is fixed '?' placeholders only; values are bound
		revokedIDs, err := queryIDs(ctx, t, `UPDATE review_comments
			SET body = '', bot = 0, gone_at = ?
			WHERE gone_at IS NULL AND kind != 'finding' AND finding_id IS NULL
				AND bot = 1 AND relay_author != ''
				AND EXISTS (
					SELECT 1 FROM pull_requests p
					JOIN forges g ON g.id = p.forge_id AND g.mirror_account != ''
					WHERE p.id = review_comments.pr_id
						AND lower(review_comments.author) = lower(g.mirror_account)
				)
				AND lower(relay_author) NOT IN (`+botPlaceholders+`)
				AND NOT EXISTS (
					SELECT 1 FROM outside_pr_text o
					WHERE o.pr_id = review_comments.pr_id AND o.state = 'approved' AND o.external_id != ''
						AND (o.external_id = review_comments.ext_id
							OR (review_comments.kind = 'relayed' AND review_comments.ext_id LIKE o.external_id || '.%'))
				)
				AND NOT (
					relayed_from NOT IN ('', 'mirror')
					AND EXISTS (
						SELECT 1 FROM forge_people fp
						JOIN forges sg ON sg.id = fp.forge_id
						WHERE sg.kind = review_comments.relayed_from
							AND fp.login = review_comments.relay_author COLLATE NOCASE
							AND fp.user_id IS NOT NULL
							AND (sg.mirror_account = '' OR lower(sg.mirror_account) != lower(fp.login))
					)
				)
			RETURNING pr_id`, revokeArgs...)
		if err != nil {
			return err
		}
		reread = append(reread, revokedIDs...)
		// Keep pr_events.bot in sync with the allowlist for attributed mirrored
		// review events.
		evArgs := append(append([]any{}, botArgs...), botArgs...)
		// #nosec G202 -- botPlaceholders is fixed '?' placeholders only; values are bound
		if _, err := t.ExecContext(ctx, `UPDATE pr_events
			SET bot = CASE WHEN lower(relay_author) IN (`+botPlaceholders+`) THEN 1 ELSE 0 END
			WHERE relay_author != '' AND relayed_from NOT IN ('', 'mirror')
				AND EXISTS (
					SELECT 1 FROM pull_requests p
					JOIN forges g ON g.id = p.forge_id AND g.mirror_account != ''
					WHERE p.id = pr_events.pr_id
						AND lower(pr_events.actor) = lower(g.mirror_account)
				)
				AND bot != CASE WHEN lower(relay_author) IN (`+botPlaceholders+`) THEN 1 ELSE 0 END`, evArgs...); err != nil {
			return err
		}
		t.audit(AuditEntry{Action: "settings.relayed_review_bots", Category: AuditSettings, TargetType: "settings", Target: trustedRelayedReviewBotsSetting, Detail: detail})
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.rereadReviewComments(ctx, reread)
	return s.TrustedRelayedReviewBots(ctx)
}

// rereadReviewComments reads the pull requests' review comments from the
// forge again, in the background, one after another. Nothing else would on a
// quiet pull request.
func (s *Service) rereadReviewComments(ctx context.Context, prIDs []int64) {
	if len(prIDs) == 0 {
		return
	}
	slices.Sort(prIDs)
	prIDs = slices.Compact(prIDs)
	bg := context.WithoutCancel(ctx)
	s.goBG(func() {
		for _, id := range prIDs {
			pr, err := s.prByID(bg, s.db.R, id)
			if err == nil {
				_, err = s.syncReviewComments(bg, pr)
			}
			if err != nil && readFault(err) && !errors.Is(err, ErrNotFound) {
				s.log.WarnContext(bg, "read review comments let in by the review bot allowlist", "pr", id, "err", err)
			}
		}
	})
}

// isTrustedRelayedReviewBotErr reports whether login is on the explicit
// allowlist of trusted review bots for mirror-relayed PR notes and threads.
func (s *Service) isTrustedRelayedReviewBotErr(ctx context.Context, q queryer, login string) (bool, error) {
	l := strings.TrimSpace(login)
	if !validTrustedRelayedReviewBot(l) {
		return false, nil
	}
	allowed, err := s.trustedRelayedReviewBotsErr(ctx, q)
	if err != nil {
		return false, err
	}
	for _, a := range allowed {
		if strings.EqualFold(l, a) {
			return true, nil
		}
	}
	return false, nil
}

// isTrustedRelayedReviewBot is isTrustedRelayedReviewBotErr failing closed on
// lookup errors.
func (s *Service) isTrustedRelayedReviewBot(ctx context.Context, q queryer, login string) bool {
	ok, err := s.isTrustedRelayedReviewBotErr(ctx, q, login)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read trusted relayed review bots", "err", err)
		}
		return false
	}
	return ok
}

// parseMirrorHeaderAuthor extracts the original GitHub author from the first
// line of a mirrored issue or pull request body ("_Opened on GitHub by
// **login** as ..._"). Forged headers on later lines and bold names spanning
// a newline do not match.
func parseMirrorHeaderAuthor(body string) (author, forgeKind string, ok bool) {
	m := mirrorAuthorRE.FindStringSubmatch(strings.TrimSpace(body))
	if m == nil {
		return "", "", false
	}
	who := strings.TrimSpace(m[1])
	if who == "" {
		return "", "", false
	}
	return who, "github", true
}

// relayContentKind selects which mirror header format applies when unwrapping
// content posted by f.MirrorAccount.
type relayContentKind int

const (
	// relayContentComment is a comment, review, or inline thread comment
	// relayed with parseRelay's first-line header and trailing marker.
	relayContentComment relayContentKind = iota
	// relayContentItem is a mirrored issue or pull request opened with
	// mirrorAuthorRE's first-line header.
	relayContentItem
)

// relayScreenResult is the outcome of screening forge content (poster + body)
// against outside-text isolation and mirror relay rules (WP-2705).
type relayScreenResult struct {
	// Outside is true when the content must be held for human approval or
	// redacted from agents, history, and mentions.
	Outside bool
	// Author is the attributed author: the unwrapped relayed login when a
	// MirrorAccount post carries a valid mirror header, else the posting login.
	Author string
	// Agent is the forge text-agent attribution ("" for person-only or outside).
	Agent string
	// TrustedBot is true when a MirrorAccount-relayed PR review/comment came
	// from an explicitly allowlisted review bot (e.g. coderabbitai[bot]).
	TrustedBot bool
	// Relayed is true when the posting login matched f.MirrorAccount.
	Relayed bool
	// RelayValid is true when a MirrorAccount post carried a valid mirror header.
	RelayValid bool
	// Person is true when the effective author is mapped to a Waypoint person
	// (user_id IS NOT NULL).
	Person bool
	// SourceKind is the source forge namespace for mirror-relayed content
	// ("github" or "forgejo" for a valid relay header, "mirror" for a
	// headerless/unparseable mirror post, or "" for non-mirror posts).
	SourceKind string
}

// relayedPersonErr reports whether a relayed author from sourceKind ("github"
// or "forgejo") is mapped to a Waypoint person (user_id IS NOT NULL) on a forge
// of that kind. Agent accounts (user_id NULL), mirror accounts, and logins
// mapped only on another forge kind return false.
func (s *Service) relayedPersonErr(ctx context.Context, q queryer, f *Forge, sourceKind, login string) (ok, personOnly bool, err error) {
	login = strings.TrimSpace(login)
	sourceKind = strings.ToLower(strings.TrimSpace(sourceKind))
	if login == "" || sourceKind == "" || isMirrorAccount(f, login) {
		return false, false, nil
	}
	var only bool
	err = q.QueryRowContext(ctx, `SELECT fp.person_only
		FROM forge_people fp
		JOIN forges g ON g.id = fp.forge_id
		WHERE g.kind = ? AND fp.login = ? AND fp.user_id IS NOT NULL
			AND (g.mirror_account = '' OR lower(g.mirror_account) != lower(fp.login))
		ORDER BY fp.person_only ASC
		LIMIT 1`, sourceKind, login).Scan(&only)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, only, nil
}

// relayedAgentAccountErr reports whether login is listed as an agent account
// (user_id IS NULL) on any forge of kind sourceKind, without also being
// mapped to a Waypoint person on that source kind.
func (s *Service) relayedAgentAccountErr(ctx context.Context, q queryer, f *Forge, sourceKind, login string) (bool, error) {
	login = strings.TrimSpace(login)
	sourceKind = strings.ToLower(strings.TrimSpace(sourceKind))
	if login == "" || sourceKind == "" || isMirrorAccount(f, login) {
		return false, nil
	}
	var isAgent bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM forge_people fp
		JOIN forges g ON g.id = fp.forge_id
		WHERE g.kind = ? AND fp.login = ? COLLATE NOCASE AND fp.user_id IS NULL
			AND (g.mirror_account = '' OR lower(g.mirror_account) != lower(fp.login))
	) AND NOT EXISTS(
		SELECT 1 FROM forge_people fp
		JOIN forges g ON g.id = fp.forge_id
		WHERE g.kind = ? AND fp.login = ? COLLATE NOCASE AND fp.user_id IS NOT NULL
			AND (g.mirror_account = '' OR lower(g.mirror_account) != lower(fp.login))
	)`, sourceKind, login, sourceKind, login).Scan(&isAgent)
	return isAgent, err
}

// Choosing a relay screening entry point (WP-2705):
//   - Service.screenForgeItem: forge issues (importForgeIssue, linkItem). Uses
//     mirrorAuthorRE and never admits review bots (allowReviewBot=false).
//   - Service.screenForgeComment: issue comments (upsertForgeComment, with
//     allowReviewBot=false) or non-prVoice comment callers.
//   - prVoice.screenComment: pull request notes, threads, mentions, activity,
//     and timeline. Short-circuits Waypoint's own bot login (unless misconfigured
//     as MirrorAccount) and delegates to screenForgeComment (allowReviewBot=true
//     for PR comments/reviews, onPR for mentions).
//   - Service.screenForgeContentErr: low-level error-returning primitive for
//     callers that must distinguish DB read faults from Outside=true (e.g.
//     isFindingReplyAuthor).
//
// screenForgeContentErr screens a forge item or comment posted by login with
// body. When login matches f.MirrorAccount (case-insensitive), MirrorAccount is
// never trusted as a content author: the relayed author is unwrapped from the
// mirror header and screened instead, failing closed on missing/unparseable
// headers or unmapped/untrusted relayed authors (WP-2705).
func (s *Service) screenForgeContentErr(ctx context.Context, q queryer, f *Forge, login, body string, kind relayContentKind, allowReviewBot bool) (relayScreenResult, error) {
	trimmedLogin := strings.TrimSpace(login)
	if !isMirrorAccount(f, trimmedLogin) {
		acctKind, personOnly, err := s.forgeAccountErr(ctx, q, f, trimmedLogin)
		if err != nil {
			return relayScreenResult{Outside: true, Author: trimmedLogin}, err
		}
		switch acctKind {
		case forgeLoginPerson:
			agent := ""
			if !personOnly {
				agent = forgeLoginAgent(trimmedLogin)
			}
			return relayScreenResult{Outside: false, Author: trimmedLogin, Agent: agent, Person: true}, nil
		case forgeLoginAgentAcct:
			return relayScreenResult{Outside: false, Author: trimmedLogin, Agent: forgeLoginAgent(trimmedLogin)}, nil
		default:
			return relayScreenResult{Outside: true, Author: trimmedLogin}, nil
		}
	}

	res := relayScreenResult{Outside: true, Author: trimmedLogin, Relayed: true, SourceKind: "mirror"}
	var relayedAuthor, sourceKind string
	var valid bool
	switch kind {
	case relayContentComment:
		if r, ok := parseRelay(body); ok {
			relayedAuthor, sourceKind, valid = strings.TrimSpace(r.author), r.forge, true
		}
	case relayContentItem:
		relayedAuthor, sourceKind, valid = parseMirrorHeaderAuthor(body)
	}
	if !valid || relayedAuthor == "" {
		return res, nil
	}
	res.RelayValid = true
	res.Author = relayedAuthor
	res.SourceKind = sourceKind

	if allowReviewBot && kind == relayContentComment {
		trustedBot, err := s.isTrustedRelayedReviewBotErr(ctx, q, relayedAuthor)
		if err != nil {
			return res, err
		}
		if trustedBot {
			res.Outside = false
			res.TrustedBot = true
			res.Agent = forgeLoginAgent(relayedAuthor)
			return res, nil
		}
	}
	ok, personOnly, err := s.relayedPersonErr(ctx, q, f, sourceKind, relayedAuthor)
	if err != nil {
		return res, err
	}
	if ok {
		res.Outside = false
		res.Person = true
		if !personOnly {
			res.Agent = forgeLoginAgent(relayedAuthor)
		}
		return res, nil
	}
	return res, nil
}

func (s *Service) logMirrorHold(ctx context.Context, f *Forge, login string, res relayScreenResult) {
	if !res.Relayed || !res.Outside {
		return
	}
	if !res.RelayValid {
		s.log.InfoContext(ctx, "mirror relay held: missing or unparseable relay header", "forge", forgeLogID(f), "login", login)
		return
	}
	s.log.DebugContext(ctx, "mirror relay held: untrusted relayed author", "forge", forgeLogID(f), "login", login, "relayed_author", res.Author)
}

// screenForgeItem screens a forge issue (title/body) posted by author, failing
// closed on lookup errors. Review bots are never admitted for issues.
func (s *Service) screenForgeItem(ctx context.Context, q queryer, f *Forge, author, body string) relayScreenResult {
	res, err := s.screenForgeContentErr(ctx, q, f, author, body, relayContentItem, false)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "screen forge item author", "forge", forgeLogID(f), "err", err)
		}
		res.Outside, res.Agent, res.Person, res.TrustedBot = true, "", false, false
		return res
	}
	s.logMirrorHold(ctx, f, author, res)
	return res
}

// screenForgeComment screens a forge comment/review posted by author, failing
// closed on lookup errors. allowReviewBot admits explicitly allowlisted review
// bots (true for PR reviews/comments; false for issue comments).
func (s *Service) screenForgeComment(ctx context.Context, q queryer, f *Forge, author, body string, allowReviewBot bool) relayScreenResult {
	res, err := s.screenForgeContentErr(ctx, q, f, author, body, relayContentComment, allowReviewBot)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "screen forge comment author", "forge", forgeLogID(f), "err", err)
		}
		res.Outside, res.Agent, res.Person, res.TrustedBot = true, "", false, false
		return res
	}
	s.logMirrorHold(ctx, f, author, res)
	return res
}

// storedRelayHeadRE extracts the relay header prefix from an excerpted or
// header-only pr_events.body saved by onPRActivity/savePREvents (which strips
// newlines and trailing markers).
var storedRelayHeadRE = lazyre.New(`^\*\*([^*\n]+)\*\*(.*?) on (GitHub|Forgejo)( was dismissed:|[:.])(?:\s|$)`)

// parseStoredRelayHeader reads the leading mirror relay header from an already
// excerpted pr_events.body. Only valid when the row's actor is f.MirrorAccount.
func parseStoredRelayHeader(body string) (author, sourceKind string, ok bool) {
	body = strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
	firstLine, _, _ := strings.Cut(body, "\n")
	m := storedRelayHeadRE.FindStringSubmatchIndex(strings.TrimSpace(firstLine))
	if m == nil {
		return "", "", false
	}
	head := strings.TrimSpace(firstLine)[m[0]:m[9]]
	r, ok := parseRelayHeader(head)
	if !ok {
		return "", "", false
	}
	return r.author, r.forge, true
}

// parseRelayAuthor strictly unwraps a full mirror relay comment (leading
// header + trailing marker via parseRelay, matching runtime screenForgeComment).
// Used whenever auto-releasing or promoting relayed content without human approval.
func parseRelayAuthor(body string) (author, sourceKind string, ok bool) {
	if r, parsed := parseRelay(body); parsed {
		if a := strings.TrimSpace(r.author); a != "" {
			return a, r.forge, true
		}
	}
	return "", "", false
}

// relayedAttribution unwraps a mirror transport attribution (author is the
// mirror login, relayedFrom "mirror") to the relayed author and source forge
// named in body's relay header, when one parses. Text quarantined before a
// resync rewrote it (migration 0416, quarantineMirrorImports) carries only
// the transport identity; approving or listing it must still attribute it to
// its author.
func relayedAttribution(body, author, relayedFrom string) (string, string) {
	if relayedFrom != "mirror" {
		return author, relayedFrom
	}
	if a, src, ok := parseRelayAuthor(body); ok {
		return a, src
	}
	if a, src, ok := parseStoredRelayHeader(body); ok {
		return a, src
	}
	return author, relayedFrom
}

// screenStoredTimelineBody reports whether a stored pr_events.body must be
// hidden from an agent reading the PR timeline (c11467). For MirrorAccount
// rows, structured relay_author/relayed_from columns are authoritative; legacy
// pre-migration rows with relayedFrom=="" fall back to parsing the stored
// relay header. Missing headers, unmapped authors, or lookup errors fail closed.
func (v *prVoice) screenStoredTimelineBody(ctx context.Context, q queryer, login, relayAuthor, relayedFrom, body string) bool {
	if !isMirrorAccount(v.f, login) && relayedFrom == "" {
		if v.isBot(login) {
			return false
		}
		return v.outside(ctx, q, login)
	}
	if relayedFrom == "mirror" {
		return true
	}
	author, sourceKind := strings.TrimSpace(relayAuthor), strings.ToLower(strings.TrimSpace(relayedFrom))
	ok := author != "" && sourceKind != ""
	if !ok && relayedFrom == "" {
		if r, rok := parseRelay(body); rok {
			author, sourceKind, ok = strings.TrimSpace(r.author), r.forge, true
		} else {
			author, sourceKind, ok = parseStoredRelayHeader(body)
		}
	}
	if !ok || author == "" {
		return true
	}
	if trusted, err := v.s.isTrustedRelayedReviewBotErr(ctx, q, author); err == nil && trusted {
		return false
	} else if err != nil {
		if readFault(err) {
			v.s.log.WarnContext(ctx, "screen stored timeline review bot", "forge", forgeLogID(v.f), "err", err)
		}
		return true
	}
	person, _, err := v.s.relayedPersonErr(ctx, q, v.f, sourceKind, author)
	if err != nil {
		if readFault(err) {
			v.s.log.WarnContext(ctx, "screen stored timeline relayed author", "forge", forgeLogID(v.f), "err", err)
		}
		return true
	}
	return !person
}

// relayHeaderOf reads the author and source forge a stored mirror body
// names in its leading relay header, with or without the trailing marker an
// excerpt may have cut off.
func relayHeaderOf(body string) (author, source string, ok bool) {
	if r, parsed := parseRelay(body); parsed {
		return strings.TrimSpace(r.author), r.forge, true
	}
	return parseStoredRelayHeader(body)
}

// backfillMirrorRelay recovers relay_author/relayed_from (and the pr_events
// bot flag) for mirror rows recorded before WP-2705 stored them, parsing the
// relay header out of the stored excerpt with the same parsers runtime
// screening uses. Unattributed pr_events rows are tagged
// relayed_from='mirror': transport only, never a reviewer. This is the one
// implementation behind quarantineMirrorImports (a forge gaining a mirror
// account) and RescreenMirrorImports (the 0416 upgrade); migration 0416
// deliberately does not duplicate it in SQL, where header parsing over
// excerpts diverged from runtime screening every round.
func (s *Service) backfillMirrorRelay(ctx context.Context, q queryer, forgeID int64, account string) error {
	type eventRow struct {
		id   int64
		body string
	}
	rows, err := q.QueryContext(ctx, `SELECT e.id, e.body FROM pr_events e
		JOIN pull_requests pr ON pr.id = e.pr_id
		WHERE pr.forge_id = ? AND lower(e.actor) = lower(?)
		  AND e.relay_author = ''`, forgeID, account)
	if err != nil {
		return err
	}
	var events []eventRow
	for rows.Next() {
		var r eventRow
		if err := rows.Scan(&r.id, &r.body); err != nil {
			rows.Close()
			return err
		}
		events = append(events, r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range events {
		author, source, ok := relayHeaderOf(r.body)
		if !ok || author == "" {
			if _, err := q.ExecContext(ctx, `UPDATE pr_events SET relayed_from = 'mirror' WHERE id = ?`, r.id); err != nil {
				return err
			}
			continue
		}
		bot := 0
		if s.isTrustedRelayedReviewBot(ctx, q, author) {
			bot = 1
		}
		if _, err := q.ExecContext(ctx, `UPDATE pr_events SET relay_author = ?, relayed_from = ?, bot = ? WHERE id = ?`, author, source, bot, r.id); err != nil {
			return err
		}
	}

	var forgeKind string
	if err := q.QueryRowContext(ctx, `SELECT kind FROM forges WHERE id = ?`, forgeID).Scan(&forgeKind); err != nil {
		return err
	}
	type commentRow struct {
		id, prID             int64
		extID, kind, body    string
		relayAuthor, relayID string
		relayedFrom          string
	}
	crows, err := q.QueryContext(ctx, `SELECT c.id, c.pr_id, c.ext_id, c.kind, c.body, c.relay_author, c.relay_id, c.relayed_from
		FROM review_comments c
		JOIN pull_requests pr ON pr.id = c.pr_id
		WHERE pr.forge_id = ? AND c.kind != 'finding' AND c.finding_id IS NULL
		  AND c.relayed_from IN ('', 'mirror') AND lower(c.author) = lower(?)`, forgeID, account)
	if err != nil {
		return err
	}
	var comments []commentRow
	for crows.Next() {
		var r commentRow
		if err := crows.Scan(&r.id, &r.prID, &r.extID, &r.kind, &r.body, &r.relayAuthor, &r.relayID, &r.relayedFrom); err != nil {
			crows.Close()
			return err
		}
		comments = append(comments, r)
	}
	if err := crows.Close(); err != nil {
		return err
	}
	if err := crows.Err(); err != nil {
		return err
	}
	for _, r := range comments {
		author, source := strings.TrimSpace(r.relayAuthor), ""
		parsed := false
		if parsedAuthor, parsedSource, ok := relayHeaderOf(r.body); ok {
			if author == "" {
				author = parsedAuthor
			}
			source, parsed = parsedSource, true
		}
		if source == "" && r.kind == "relayed" {
			if i := strings.LastIndex(r.extID, "."); i > 0 {
				err := q.QueryRowContext(ctx, `SELECT e.relayed_from FROM pr_events e
					WHERE e.pr_id = ? AND lower(e.actor) = lower(?) AND e.relayed_from NOT IN ('', 'mirror')
					  AND e.ext_id = ? ORDER BY e.id DESC LIMIT 1`, r.prID, account, r.extID[:i]).Scan(&source)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
		}
		if source == "" && author != "" {
			err := q.QueryRowContext(ctx, `SELECT e.relayed_from FROM pr_events e
				WHERE e.pr_id = ? AND lower(e.actor) = lower(?) AND lower(e.relay_author) = lower(?)
				  AND e.relayed_from NOT IN ('', 'mirror') ORDER BY e.id DESC LIMIT 1`, r.prID, account, author).Scan(&source)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if source == "" && !parsed && strings.EqualFold(r.relayedFrom, "mirror") {
			// Already tagged transport: a headerless row stays unattributed
			// rather than guessing its source forge.
			continue
		}
		if source == "" && strings.TrimSpace(r.relayID) != "" {
			source = "github"
		}
		if source == "" {
			if strings.EqualFold(forgeKind, "github") {
				source = "forgejo"
			} else {
				source = "github"
			}
		}
		if author == "" {
			continue
		}
		if _, err := q.ExecContext(ctx, `UPDATE review_comments SET relay_author = ?, relayed_from = ? WHERE id = ?`, author, source, r.id); err != nil {
			return err
		}
	}
	return nil
}

// mirrorRescreenSetting is set by migration 0416 when it provisionally hides
// mirror-imported issues and comments, and cleared by RescreenMirrorImports
// once it has re-screened them from the forge.
const mirrorRescreenSetting = "mirror_rescreen_pending"

// mirrorRescreenPending reports whether migration 0416's local quarantine has
// not yet completed (failing closed if the flag cannot be read).
func (s *Service) mirrorRescreenPending(ctx context.Context, q queryer) bool {
	v, err := s.serverSetting(ctx, q, mirrorRescreenSetting)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read mirror rescreen flag", "err", err)
		}
		return true
	}
	return v != ""
}

// hasPendingMirrorReviewReread reports whether prID has any blanked
// quarantined mirror review comment that has not yet been re-read from the
// forge into outside_pr_text (or restored as live).
func (s *Service) hasPendingMirrorReviewReread(ctx context.Context, q queryer, prID int64) bool {
	var pending bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
		SELECT 1 FROM review_comments c
		JOIN pull_requests p ON p.id = c.pr_id
		JOIN forges g ON g.id = p.forge_id AND g.mirror_account != ''
		WHERE c.pr_id = ? AND c.gone_at IS NOT NULL AND c.body = ''
		  AND c.kind != 'finding' AND c.finding_id IS NULL
		  AND lower(c.author) = lower(g.mirror_account)
		  AND NOT EXISTS (
		      SELECT 1 FROM outside_pr_text o
		      WHERE o.pr_id = c.pr_id AND o.external_id != ''
		        AND (o.external_id = c.ext_id
		             OR (c.kind = 'relayed' AND instr(c.ext_id, o.external_id || '.') = 1))
		  )
	)`, prID).Scan(&pending)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "check pending mirror review reread", "pr", prID, "err", err)
		}
		return false
	}
	return pending
}

// retryPendingMirrorReviewRereads re-reads open/draft mirror PRs that still
// have blanked quarantined review comments without a covering outside_pr_text
// row (e.g. after a transient forge failure or a process exit before a
// background reread finished).
func (s *Service) retryPendingMirrorReviewRereads(ctx context.Context) {
	ids, err := queryIDs(ctx, s.db.R, `SELECT DISTINCT c.pr_id FROM review_comments c
		JOIN pull_requests p ON p.id = c.pr_id
		JOIN forges g ON g.id = p.forge_id AND g.mirror_account != ''
		WHERE p.state IN ('open', 'draft')
		  AND c.gone_at IS NOT NULL AND c.body = ''
		  AND c.kind != 'finding' AND c.finding_id IS NULL
		  AND lower(c.author) = lower(g.mirror_account)
		  AND NOT EXISTS (
		      SELECT 1 FROM outside_pr_text o
		      WHERE o.pr_id = c.pr_id AND o.external_id != ''
		        AND (o.external_id = c.ext_id
		             OR (c.kind = 'relayed' AND instr(c.ext_id, o.external_id || '.') = 1))
		  )
		ORDER BY c.pr_id`)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "list pending mirror review rereads", "err", err)
		}
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		pr, err := s.prByID(ctx, s.db.R, id)
		if err != nil {
			continue
		}
		if _, err := s.syncReviewComments(ctx, pr); err != nil && readFault(err) && !errors.Is(err, ErrNotFound) {
			s.log.WarnContext(ctx, "retry mirror review comment reread", "pr", id, "err", err)
		}
	}
}

// RescreenMirrorImports runs the one-time rescreen migration 0416 arms:
// for each forge with a mirror account it runs the same local quarantine a
// forge gaining a mirror account gets (unwrap/release mapped issues &
// comments, backfill relay identity, blank unapproved mirror review comments)
// synchronously, clears the flag only when every such forge quarantined
// successfully, and re-reads issue/PR text from the forge in the background.
// It returns an error if any local quarantine step fails (leaving the flag
// set) so cmd/waypoint refuses to start serving while pre-upgrade mirror PR
// text is still unquarantined. Forge re-read failures do not re-arm the flag:
// periodic RefreshPullRequests / SyncAllRepos and sync-on-read
// (ListReviewComments, ListOutsidePR) retry them. It is a no-op without the
// flag and safe to rerun after a failure.
func (s *Service) RescreenMirrorImports(ctx context.Context) error {
	v, err := s.serverSetting(ctx, s.db.R, mirrorRescreenSetting)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read mirror rescreen flag", "err", err)
		}
		return fmt.Errorf("read mirror rescreen flag: %w", err)
	}
	if v == "" {
		return nil
	}
	forges, err := s.forges(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "mirror rescreen: list forges", "err", err)
		return fmt.Errorf("list forges: %w", err)
	}
	var reread []int64
	var forgeIDs []int64
	var firstErr error
	for _, f := range forges {
		if strings.TrimSpace(f.MirrorAccount) == "" {
			continue
		}
		var ids []int64
		err := s.write(ctx, SystemActor(), func(t *tx) error {
			var qerr error
			ids, qerr = s.quarantineMirrorImports(ctx, t, f.ID, f.MirrorAccount)
			return qerr
		})
		if err != nil {
			s.log.WarnContext(ctx, "mirror rescreen: quarantine", "forge", f.ID, "err", err)
			if firstErr == nil {
				firstErr = fmt.Errorf("quarantine forge %d: %w", f.ID, err)
			}
			continue
		}
		reread = append(reread, ids...)
		forgeIDs = append(forgeIDs, f.ID)
	}
	if firstErr != nil {
		s.log.WarnContext(ctx, "mirror rescreen: quarantine failed for a forge; flag left set for the next start")
		return firstErr
	}
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM server_settings WHERE key = ?`, mirrorRescreenSetting)
		return err
	}); err != nil {
		s.log.WarnContext(ctx, "mirror rescreen: clear flag", "err", err)
		return fmt.Errorf("clear mirror rescreen flag: %w", err)
	}
	bg := context.WithoutCancel(ctx)
	s.goBG(func() {
		s.rereadReviewComments(bg, reread)
		for _, id := range forgeIDs {
			s.syncForgeIssues(bg, id)
		}
	})
	return nil
}

// syncForgeIssues re-reads a forge's repos' issues and comments now, one
// after another, so screening that changed (a newly configured mirror
// account, the 0416 rescreen) applies to already-imported text at once
// rather than at the next periodic sync.
func (s *Service) syncForgeIssues(ctx context.Context, forgeID int64) {
	ids, err := queryIDs(ctx, s.db.R, `SELECT id FROM project_repos WHERE forge_id = ? AND sync_issues = 1 ORDER BY id`, forgeID)
	if err != nil {
		s.log.WarnContext(ctx, "mirror resync: list repos", "forge", forgeID, "err", err)
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		if err := s.SyncRepo(ctx, id); err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "mirror resync: sync repo issues", "forge", forgeID, "repo", id, "err", err)
		}
	}
}

// screenComment screens a pull request comment/review/thread comment for prVoice.
// Waypoint's own bot login passes (unless misconfigured as MirrorAccount);
// MirrorAccount posts always unwrap and screen the relayed author.
func (v *prVoice) screenComment(ctx context.Context, q queryer, login, body string, allowReviewBot bool) relayScreenResult {
	if !isMirrorAccount(v.f, login) && v.isBot(login) {
		return relayScreenResult{Outside: false, Author: strings.TrimSpace(login)}
	}
	return v.s.screenForgeComment(ctx, q, v.f, login, body, allowReviewBot)
}
