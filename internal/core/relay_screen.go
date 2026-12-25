package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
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
		if len(reread) > 0 {
			slices.Sort(reread)
			reread = slices.Compact(reread)
			for _, prID := range reread {
				if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET reread_comments = 1 WHERE id = ?`, prID); err != nil {
					return err
				}
			}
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
	if r, ok := parseRelay(body); ok {
		return strings.TrimSpace(r.author), r.forge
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
		  AND e.relay_author = '' AND e.relayed_from IN ('', 'mirror')`, forgeID, account)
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
		trustedBot, err := s.isTrustedRelayedReviewBotErr(ctx, q, author)
		if err != nil {
			return err
		}
		if trustedBot {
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

// mirrorRescreenSetting is set by migration 0416 and cleared atomically by
// ReconcileMirrorImports once every mirror forge has been reconciled.
const mirrorRescreenSetting = "mirror_rescreen_pending"

// mirrorRescreenPending reports whether the 0416 mirror reconciliation flag is
// still set. It fails closed (returns true) on read errors so direct callers
// never expose unscreened pre-upgrade mirror review comments.
func (s *Service) mirrorRescreenPending(ctx context.Context, q queryer) bool {
	v, err := s.serverSetting(ctx, q, mirrorRescreenSetting)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read mirror reconciliation pending flag", "err", err)
		}
		return true
	}
	return strings.TrimSpace(v) != ""
}

// approveTxWindowMS is the fast-path maximum elapsed time between writing a
// comment (or its issue.commented event) and its outside.approve audit_log row
// inside the same SQLite write transaction in ApproveOutside (letInOutside).
// approveSlowTxWindowMS is the fallback window when an in-transaction FTS
// reindex takes longer than approveTxWindowMS.
const (
	approveTxWindowMS     = 250
	approveSlowTxWindowMS = 10_000
)

// sqlLowerIn builds a SQL predicate matching lower(col) against vals (case-
// insensitive). An empty list produces "0" so callers never emit invalid IN ().
func sqlLowerIn(col string, vals []string) (string, []any) {
	if len(vals) == 0 {
		return "0", nil
	}
	ph := strings.Repeat("?,", len(vals))
	ph = ph[:len(ph)-1]
	args := make([]any, len(vals))
	for i, v := range vals {
		args[i] = strings.ToLower(strings.TrimSpace(v))
	}
	return "lower(" + col + ") IN (" + ph + ")", args
}

func parseOutsideCommentAuditDetail(detail string) (isEdit bool, author string, ok bool) {
	const suffix = " from outside"
	if !strings.HasSuffix(detail, suffix) {
		return false, "", false
	}
	body := strings.TrimSuffix(detail, suffix)
	if a, found := strings.CutPrefix(body, "approved a comment by "); found && strings.TrimSpace(a) != "" {
		return false, strings.TrimSpace(a), true
	}
	if a, found := strings.CutPrefix(body, "approved an edit to a comment by "); found && strings.TrimSpace(a) != "" {
		return true, strings.TrimSpace(a), true
	}
	return false, "", false
}

type mirrorCommentCandidate struct {
	id, issueID          int64
	extID, url           string
	externalAuthor       string
	agent, body          string
	outsideApproved      bool
	createdAt, updatedAt int64
}

// preserveApprovedMirrorComments identifies pre-WP-2705 mirror issue comments
// that a person explicitly approved via ApproveOutside (before
// comments.outside_approved existed). It matches each person outside.approve
// audit_log row 1-to-1 against agent=” comments on the same issue whose
// issue.commented event (or updated_at for an approved edit) was written in
// the same SQLite write transaction (within approveTxWindowMS). Any ambiguity
// (>1 matching candidate) or unapproved decoy fails closed.
func preserveApprovedMirrorComments(ctx context.Context, t *tx, byIssue map[int64][]mirrorCommentCandidate) (map[int64]bool, error) {
	preserved := map[int64]bool{}
	for issueID, list := range byIssue {
		hasCandidate := false
		for _, c := range list {
			if !c.outsideApproved && c.agent == "" {
				hasCandidate = true
				break
			}
		}
		if !hasCandidate {
			continue
		}
		eventAt := map[int64]int64{}
		deletedEvents := []int64{}
		erows, err := t.QueryContext(ctx, `SELECT CAST(json_extract(e.data, '$.comment_id') AS INTEGER), e.created_at,
				EXISTS(SELECT 1 FROM comments c WHERE c.id = CAST(json_extract(e.data, '$.comment_id') AS INTEGER))
			FROM events e
			WHERE e.issue_id = ? AND e.kind = 'issue.commented'
			  AND json_extract(e.data, '$.comment_id') IS NOT NULL`, issueID)
		if err != nil {
			return nil, err
		}
		for erows.Next() {
			var cid, at int64
			var exists bool
			if err := erows.Scan(&cid, &at, &exists); err != nil {
				erows.Close()
				return nil, err
			}
			eventAt[cid] = at
			if !exists {
				deletedEvents = append(deletedEvents, at)
			}
		}
		if err := erows.Close(); err != nil {
			return nil, err
		}
		if err := erows.Err(); err != nil {
			return nil, err
		}

		type auditRow struct {
			detail    string
			createdAt int64
		}
		arows, err := t.QueryContext(ctx, `SELECT detail, created_at
			FROM audit_log
			WHERE user_id IS NOT NULL AND action = 'outside.approve'
			  AND target_type = 'issue' AND target_id = ?
			  AND (detail LIKE 'approved a comment by % from outside'
			       OR detail LIKE 'approved an edit to a comment by % from outside')
			ORDER BY created_at, id`, issueID)
		if err != nil {
			return nil, err
		}
		var audits []auditRow
		for arows.Next() {
			var a auditRow
			if err := arows.Scan(&a.detail, &a.createdAt); err != nil {
				arows.Close()
				return nil, err
			}
			audits = append(audits, a)
		}
		if err := arows.Close(); err != nil {
			return nil, err
		}
		if err := arows.Err(); err != nil {
			return nil, err
		}
		if len(audits) == 0 {
			continue
		}
		type parsedAudit struct {
			isEdit    bool
			author    string
			createdAt int64
		}
		var newAudits, editAudits []parsedAudit
		for _, a := range audits {
			isEdit, auditAuthor, ok := parseOutsideCommentAuditDetail(a.detail)
			if !ok {
				continue
			}
			pa := parsedAudit{isEdit: isEdit, author: auditAuthor, createdAt: a.createdAt}
			if isEdit {
				editAudits = append(editAudits, pa)
			} else {
				newAudits = append(newAudits, pa)
			}
		}
		authorMatches := func(auditAuthor string, c mirrorCommentCandidate) bool {
			if strings.EqualFold(auditAuthor, cmp(c.externalAuthor, "someone")) {
				return true
			}
			if ra, _, rok := relayHeaderOf(c.body); rok && strings.EqualFold(auditAuthor, ra) {
				return true
			}
			return false
		}
		if len(newAudits) > 0 {
			// Include orphaned issue.commented events (comments deleted after
			// approval) as non-preservable phantom candidates so an approval
			// audit for a deleted comment can never hijack a live decoy.
			type newCand struct {
				live    bool
				idx     int // index into list when live
				evAt    int64
				phantom bool
			}
			cands := make([]newCand, 0, len(list)+len(deletedEvents))
			for ci, c := range list {
				if c.agent != "" {
					continue
				}
				evAt, hasEv := eventAt[c.id]
				if !hasEv {
					continue
				}
				cands = append(cands, newCand{live: true, idx: ci, evAt: evAt})
			}
			for _, evAt := range deletedEvents {
				cands = append(cands, newCand{evAt: evAt, phantom: true})
			}
			auditUsed := make([]bool, len(newAudits))
			candUsed := make([]bool, len(cands))
			canMatchNew := func(ai, ci int, windowMS int64) bool {
				a := newAudits[ai]
				cand := cands[ci]
				if a.createdAt < cand.evAt || a.createdAt-cand.evAt > windowMS {
					return false
				}
				if cand.phantom {
					return true
				}
				return authorMatches(a.author, list[cand.idx])
			}
			matchNewPass := func(windowMS int64) {
				// 1. Iteratively resolve unambiguous 1-to-1 new-comment matches
				// (handles sequential approvals within the window without letting
				// an already-matched comment create ambiguity for the next one).
				for {
					progress := false
					for ai := range newAudits {
						if auditUsed[ai] {
							continue
						}
						matchCI := -1
						count := 0
						for ci := range cands {
							if candUsed[ci] {
								continue
							}
							if canMatchNew(ai, ci, windowMS) {
								matchCI = ci
								count++
								if count > 1 {
									break
								}
							}
						}
						if count == 1 {
							auditUsed[ai] = true
							candUsed[matchCI] = true
							if cands[matchCI].live {
								c := list[cands[matchCI].idx]
								if !c.outsideApproved {
									preserved[c.id] = true
								}
							}
							progress = true
						}
					}
					if !progress {
						break
					}
				}
				// 2. For simultaneous new-comment approvals in the same window,
				// decompose remaining new-comment audits and candidates into
				// bipartite connected components and verify a true 1-to-1
				// perfect matching (Hall's condition) before preserving.
				seenA := make([]bool, len(newAudits))
				seenC := make([]bool, len(cands))
				for ai := range newAudits {
					if auditUsed[ai] || seenA[ai] {
						continue
					}
					var compA, compC []int
					queueA := []int{ai}
					seenA[ai] = true
					for len(queueA) > 0 {
						curA := queueA[0]
						queueA = queueA[1:]
						compA = append(compA, curA)
						for ci := range cands {
							if candUsed[ci] || seenC[ci] || !canMatchNew(curA, ci, windowMS) {
								continue
							}
							seenC[ci] = true
							compC = append(compC, ci)
							for nextA := range newAudits {
								if auditUsed[nextA] || seenA[nextA] || !canMatchNew(nextA, ci, windowMS) {
									continue
								}
								seenA[nextA] = true
								queueA = append(queueA, nextA)
							}
						}
					}
					if len(compC) == 0 || len(compC) != len(compA) {
						continue
					}
					matchC := make([]int, len(compC))
					for i := range matchC {
						matchC[i] = -1
					}
					var dfs func(u int, vis []bool) bool
					dfs = func(u int, vis []bool) bool {
						for v := range compC {
							if vis[v] || !canMatchNew(compA[u], compC[v], windowMS) {
								continue
							}
							vis[v] = true
							if matchC[v] == -1 || dfs(matchC[v], vis) {
								matchC[v] = u
								return true
							}
						}
						return false
					}
					matched := 0
					for u := range compA {
						if dfs(u, make([]bool, len(compC))) {
							matched++
						}
					}
					if matched == len(compC) {
						for _, aIdx := range compA {
							auditUsed[aIdx] = true
						}
						for _, cIdx := range compC {
							candUsed[cIdx] = true
							if cands[cIdx].live {
								c := list[cands[cIdx].idx]
								if !c.outsideApproved {
									preserved[c.id] = true
								}
							}
						}
					}
				}
			}
			matchNewPass(approveTxWindowMS)
			matchNewPass(approveSlowTxWindowMS)
		}
		// Edit approvals never enter component counting and never skip already-
		// approved comments (an edit can target an already-approved comment):
		// require a unique match across all candidates, and for the slow window
		// also require updated_at > issue.commented event time (proving the
		// comment was actually edited after creation).
		for _, a := range editAudits {
			matchEdits := func(windowMS int64, requireEdited bool) []mirrorCommentCandidate {
				var matches []mirrorCommentCandidate
				for _, c := range list {
					if c.agent != "" || !authorMatches(a.author, c) {
						continue
					}
					if a.createdAt < c.updatedAt || a.createdAt-c.updatedAt > windowMS {
						continue
					}
					if requireEdited {
						evAt, hasEv := eventAt[c.id]
						if !hasEv || c.updatedAt <= evAt {
							continue
						}
					}
					matches = append(matches, c)
				}
				return matches
			}
			matches := matchEdits(approveTxWindowMS, false)
			if len(matches) == 0 {
				matches = matchEdits(approveSlowTxWindowMS, true)
			}
			if len(matches) == 1 && !matches[0].outsideApproved {
				preserved[matches[0].id] = true
			}
		}
	}
	return preserved, nil
}

type mirrorReconcileResult struct {
	rereadPRs []int64
}

// truncateForgeCommentBody caps a forge comment at maxBytes while keeping a
// valid trailing mirror relay marker intact so later stored-body re-screening
// still sees the marker.
func truncateForgeCommentBody(raw string, maxBytes int) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) <= maxBytes {
		return trimmed
	}
	if _, ok := parseRelay(trimmed); ok {
		norm := strings.TrimSpace(strings.ReplaceAll(trimmed, "\r\n", "\n"))
		if mark := relayMarkRE.FindStringSubmatchIndex(norm); mark != nil {
			marker := strings.TrimSpace(norm[mark[0]:mark[1]])
			prefix := strings.TrimSpace(norm[:mark[0]])
			const sep = "\n\n"
			if budget := maxBytes - len(sep) - len(marker); budget > len("…") {
				out := truncateBytes(prefix, budget) + sep + marker
				if _, ok := parseRelay(out); ok {
					return out
				}
			}
		}
	}
	return truncateBytes(trimmed, maxBytes)
}

// screenStoredMirrorCommentErr screens a stored mirror-account issue comment
// during reconciliation. If a pre-fix long comment was end-truncated at
// maxCommentLen (cutting off its trailing relay marker and ending with "…"),
// fall back to its leading relay header so mapped people's comments are not
// quarantined and strangers still unwrap cleanly.
func (s *Service) screenStoredMirrorCommentErr(ctx context.Context, q queryer, f *Forge, account, body string) (relayScreenResult, error) {
	screen, err := s.screenForgeContentErr(ctx, q, f, account, body, relayContentComment, false)
	if err != nil || screen.RelayValid {
		return screen, err
	}
	trimmed := strings.TrimSpace(body)
	if !strings.HasSuffix(trimmed, "…") || len(trimmed) < maxCommentLen-3 {
		return screen, nil
	}
	author, sourceKind, ok := parseStoredRelayHeader(trimmed)
	if !ok || author == "" {
		return screen, nil
	}
	screen.RelayValid = true
	screen.Author = author
	screen.SourceKind = sourceKind
	mapped, personOnly, err := s.relayedPersonErr(ctx, q, f, sourceKind, author)
	if err != nil {
		return screen, err
	}
	if mapped {
		screen.Outside = false
		screen.Person = true
		if !personOnly {
			screen.Agent = forgeLoginAgent(author)
		}
	}
	return screen, nil
}

// reconcileForgeMirror is the single Go mirror reconciliation engine shared by
// startup upgrade reconciliation (ReconcileMirrorImports) and runtime
// UpdateForge mirror-account activation (WP-2705). Using Go's canonical
// screenForgeContentErr and relay parsers directly inside one transaction:
//   - Preserves published mirrored issues & comments whose relayed author is
//     already a mapped source-forge Waypoint person (even on sync_issues=0
//     repos), replacing stale mirror-agent attribution in place.
//   - Preserves pre-upgrade person-approved mirror issue comments via strict
//     1-to-1 transaction-timestamp matching against audit_log + events.
//   - Quarantines unmapped/stranger issues and comments under their unwrapped
//     (author, relayed_from) so mapping the real author via SetForgePeople
//     releases them immediately without waiting for a repo sync.
//   - Backfills pr_events and review_comments relay identity, blanks
//     unapproved stranger review comments, and durably marks affected PRs with
//     pull_requests.reread_comments = 1.
func (s *Service) reconcileForgeMirror(ctx context.Context, t *tx, f *Forge, account string) (mirrorReconcileResult, error) {
	var res mirrorReconcileResult
	account = strings.TrimSpace(account)
	if f == nil || account == "" {
		return res, nil
	}
	fMirror := *f
	fMirror.MirrorAccount = account
	now := s.nowMS()
	forgeAgent := forgeLoginAgent(account)

	// 1. Mirrored issues: evaluate each candidate with screenForgeContentErr.
	type issueCandidate struct {
		id          int64
		description string
	}
	irows, err := t.QueryContext(ctx, `SELECT i.id, i.description
		FROM issues i
		WHERE i.draft = 0 AND i.outside = 0
		  AND EXISTS (
		      SELECT 1 FROM external_links el
		      JOIN project_repos r ON r.project_id = i.project_id AND lower(r.repo) = lower(el.repo)
		      WHERE el.issue_id = i.id AND el.mirror = 1 AND r.forge_id = ?
		  )
		  AND (
		      lower(i.text_agent) = lower(?) OR lower(i.reporter_agent) = lower(?)
		      OR (i.text_agent = '' AND i.reporter_agent = ''
		          AND instr(ltrim(i.description, ' ' || char(9) || char(10) || char(13)), '_Opened on GitHub by **') = 1)
		  )`, f.ID, forgeAgent, forgeAgent)
	if err != nil {
		return res, err
	}
	var issues []issueCandidate
	for irows.Next() {
		var c issueCandidate
		if err := irows.Scan(&c.id, &c.description); err != nil {
			irows.Close()
			return res, err
		}
		issues = append(issues, c)
	}
	if err := irows.Close(); err != nil {
		return res, err
	}
	if err := irows.Err(); err != nil {
		return res, err
	}
	for _, iss := range issues {
		approved, err := s.hasApprovedOutsideIssue(ctx, t, iss.id)
		if err != nil {
			return res, err
		}
		if approved {
			continue
		}
		screen, err := s.screenForgeContentErr(ctx, t, &fMirror, account, iss.description, relayContentItem, false)
		if err != nil {
			return res, err
		}
		if !screen.Outside {
			if _, err := t.ExecContext(ctx, `UPDATE issues
				SET text_agent = CASE WHEN lower(text_agent) = lower(?) THEN ? ELSE text_agent END,
				    reporter_agent = CASE WHEN lower(reporter_agent) = lower(?) THEN ? ELSE reporter_agent END,
				    updated_at = ?
				WHERE id = ?`, forgeAgent, screen.Agent, forgeAgent, screen.Agent, now, iss.id); err != nil {
				return res, err
			}
			continue
		}
		outsideBy := ""
		if screen.RelayValid {
			outsideBy = screen.Author
		}
		if _, err := t.ExecContext(ctx, `UPDATE issues
			SET draft = 1, outside = 1, outside_by = ?, outside_forge = ?, outside_relayed_from = ?, outside_quarantined = 1,
			    text_agent = CASE WHEN lower(text_agent) = lower(?) THEN '' ELSE text_agent END,
			    reporter_agent = CASE WHEN lower(reporter_agent) = lower(?) THEN '' ELSE reporter_agent END,
			    updated_at = ?
			WHERE id = ?`, outsideBy, f.ID, screen.SourceKind, forgeAgent, forgeAgent, now, iss.id); err != nil {
			return res, err
		}
	}

	// Normalize any pre-existing held outside issues still stored under the
	// mirror transport login so SetForgePeople can release them by source-forge
	// identity (and release any whose relayed author is already mapped).
	ohrows, err := t.QueryContext(ctx, `SELECT id, description
		FROM issues
		WHERE outside = 1 AND outside_forge = ?
		  AND lower(outside_by) = lower(?) AND outside_relayed_from IN ('', 'mirror')`, f.ID, account)
	if err != nil {
		return res, err
	}
	var heldIssues []issueCandidate
	for ohrows.Next() {
		var c issueCandidate
		if err := ohrows.Scan(&c.id, &c.description); err != nil {
			ohrows.Close()
			return res, err
		}
		heldIssues = append(heldIssues, c)
	}
	if err := ohrows.Close(); err != nil {
		return res, err
	}
	if err := ohrows.Err(); err != nil {
		return res, err
	}
	for _, iss := range heldIssues {
		screen, err := s.screenForgeContentErr(ctx, t, &fMirror, account, iss.description, relayContentItem, false)
		if err != nil {
			return res, err
		}
		if !screen.Outside {
			if err := s.releaseOutsideIssue(ctx, t, iss.id, screen.Agent); err != nil {
				return res, err
			}
			continue
		}
		outsideBy := ""
		if screen.RelayValid {
			outsideBy = screen.Author
		}
		if _, err := t.ExecContext(ctx, `UPDATE issues SET outside_by = ?, outside_relayed_from = ? WHERE id = ? AND outside = 1`, outsideBy, screen.SourceKind, iss.id); err != nil {
			return res, err
		}
	}

	// 2. Mirrored issue comments: preserve pre-upgrade approved comments and
	// mapped source-forge people's comments; quarantine strangers under their
	// unwrapped (author, relayed_from).
	crows, err := t.QueryContext(ctx, `SELECT c.id, c.issue_id, l.external_id, l.url, c.external_author, c.agent, c.body, c.outside_approved, c.created_at, c.updated_at
		FROM comments c
		JOIN comment_links l ON l.comment_id = c.id AND l.origin = 1
		WHERE l.forge_id = ? AND lower(c.external_author) = lower(?)
		ORDER BY c.issue_id, c.id`, f.ID, account)
	if err != nil {
		return res, err
	}
	var comments []mirrorCommentCandidate
	byIssue := map[int64][]mirrorCommentCandidate{}
	for crows.Next() {
		var c mirrorCommentCandidate
		if err := crows.Scan(&c.id, &c.issueID, &c.extID, &c.url, &c.externalAuthor, &c.agent, &c.body, &c.outsideApproved, &c.createdAt, &c.updatedAt); err != nil {
			crows.Close()
			return res, err
		}
		comments = append(comments, c)
		byIssue[c.issueID] = append(byIssue[c.issueID], c)
	}
	if err := crows.Close(); err != nil {
		return res, err
	}
	if err := crows.Err(); err != nil {
		return res, err
	}
	preserved, err := preserveApprovedMirrorComments(ctx, t, byIssue)
	if err != nil {
		return res, err
	}
	reindexed := map[int64]bool{}
	for _, c := range comments {
		if c.outsideApproved {
			continue
		}
		if preserved[c.id] {
			extAuthor := c.externalAuthor
			if ra, _, ok := relayHeaderOf(c.body); ok && ra != "" {
				extAuthor = ra
			}
			if _, err := t.ExecContext(ctx, `UPDATE comments SET outside_approved = 1, external_author = ? WHERE id = ?`, extAuthor, c.id); err != nil {
				return res, err
			}
			continue
		}
		screen, err := s.screenStoredMirrorCommentErr(ctx, t, &fMirror, account, c.body)
		if err != nil {
			return res, err
		}
		if !screen.Outside {
			if _, err := t.ExecContext(ctx, `UPDATE comments SET external_author = ?, agent = ? WHERE id = ?`, screen.Author, screen.Agent, c.id); err != nil {
				return res, err
			}
			continue
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO outside_text(issue_id, forge_id, external_id, url, author, relayed_from, body, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?)
			ON CONFLICT(issue_id, forge_id, external_id) DO UPDATE SET
			    author = excluded.author,
			    relayed_from = excluded.relayed_from
			WHERE outside_text.relayed_from IN ('', 'mirror') AND excluded.relayed_from NOT IN ('', 'mirror')`,
			c.issueID, f.ID, c.extID, c.url, screen.Author, screen.SourceKind, c.body, c.createdAt, c.updatedAt); err != nil {
			return res, err
		}
		if _, err := t.ExecContext(ctx, `UPDATE events SET new_value = '' WHERE kind = 'issue.commented' AND json_extract(data, '$.comment_id') = ?`, c.id); err != nil {
			return res, err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM comments WHERE id = ?`, c.id); err != nil {
			return res, err
		}
		reindexed[c.issueID] = true
	}
	for issueID := range reindexed {
		if err := s.reindex(ctx, t, issueID); err != nil {
			return res, err
		}
	}

	// Normalize any pre-existing held outside_text rows still stored under the
	// mirror transport login so SetForgePeople can release them by source-forge
	// identity without waiting for a repo sync, and release already-mapped
	// people's held comments atomically inside this transaction.
	type heldRow struct {
		id          int64
		issueID     int64
		commentID   sql.NullInt64
		externalID  string
		url         string
		author      string
		relayedFrom string
		body        string
		createdAt   int64
		updatedAt   int64
		discarded   bool
	}
	hrows, err := t.QueryContext(ctx, `SELECT id, issue_id, comment_id, external_id, url, author, relayed_from, body, created_at, updated_at, discarded
		FROM outside_text
		WHERE forge_id = ? AND external_id != ''
		  AND lower(author) = lower(?) AND relayed_from IN ('', 'mirror')
		ORDER BY id`, f.ID, account)
	if err != nil {
		return res, err
	}
	var heldRows []heldRow
	for hrows.Next() {
		var h heldRow
		if err := hrows.Scan(&h.id, &h.issueID, &h.commentID, &h.externalID, &h.url, &h.author, &h.relayedFrom, &h.body, &h.createdAt, &h.updatedAt, &h.discarded); err != nil {
			hrows.Close()
			return res, err
		}
		heldRows = append(heldRows, h)
	}
	if err := hrows.Close(); err != nil {
		return res, err
	}
	if err := hrows.Err(); err != nil {
		return res, err
	}
	for _, h := range heldRows {
		screen, err := s.screenStoredMirrorCommentErr(ctx, t, &fMirror, account, h.body)
		if err != nil {
			return res, err
		}
		if !screen.Outside && !h.discarded {
			delRes, err := t.ExecContext(ctx, `DELETE FROM outside_text WHERE id = ? AND updated_at = ?`, h.id, h.updatedAt)
			if err != nil {
				return res, err
			}
			if n, _ := delRes.RowsAffected(); n == 0 {
				continue
			}
			i, err := s.issueByID(ctx, t, h.issueID, false)
			if err != nil {
				return res, err
			}
			if h.commentID.Valid {
				if err := s.setForgeCommentBody(ctx, t, h.commentID.Int64, h.body, screen.Agent); err != nil {
					return res, err
				}
				if _, err := t.ExecContext(ctx, `UPDATE comments SET external_author = ? WHERE id = ?`, screen.Author, h.commentID.Int64); err != nil {
					return res, err
				}
				if err := s.reindex(ctx, t, i.ID); err != nil {
					return res, err
				}
			} else {
				if err := s.addForgeComment(ctx, t, &fMirror, i, screen.Author, screen.Agent, h.externalID, h.url, h.body, h.createdAt, true); err != nil {
					return res, err
				}
			}
			prevActor := t.Actor
			t.Actor = SystemActor()
			t.emit(&Event{Kind: EvProjectUpdated, ProjectID: i.ProjectID, IssueID: i.ID, IssueKey: i.Key})
			t.Actor = prevActor
			continue
		}
		if screen.Author != h.author || screen.SourceKind != h.relayedFrom {
			if _, err := t.ExecContext(ctx, `UPDATE outside_text SET author = ?, relayed_from = ? WHERE id = ?`, screen.Author, screen.SourceKind, h.id); err != nil {
				return res, err
			}
		}
	}

	// 3. PR history and review comments: backfill relay identity in Go, blank
	// unapproved/unmapped mirror review comments, and durably mark affected PRs
	// with reread_comments = 1.
	if err := s.backfillMirrorRelay(ctx, t, f.ID, account); err != nil {
		return res, err
	}
	allowedBots, err := s.trustedRelayedReviewBotsErr(ctx, t)
	if err != nil {
		return res, err
	}
	botInClause, botArgs := sqlLowerIn("review_comments.relay_author", allowedBots)
	blankArgs := append([]any{now, account, f.ID}, botArgs...)
	// #nosec G202 -- botInClause is fixed column name + '?' placeholders; values are bound
	rereadPRs, err := queryIDs(ctx, t, `UPDATE review_comments
		SET body = '',
		    bot = 0,
		    gone_at = coalesce(gone_at, ?)
		WHERE kind != 'finding' AND finding_id IS NULL
		  AND lower(author) = lower(?)
		  AND pr_id IN (SELECT id FROM pull_requests WHERE forge_id = ?)
		  AND (gone_at IS NULL OR body != '')
		  AND NOT EXISTS (
		      SELECT 1 FROM outside_pr_text o
		      WHERE o.pr_id = review_comments.pr_id AND o.state = 'approved' AND o.external_id != ''
		        AND (o.external_id = review_comments.ext_id
		             OR (review_comments.kind = 'relayed' AND review_comments.ext_id LIKE o.external_id || '.%'))
		  )
		  AND NOT (
		      review_comments.relay_author != ''
		      AND review_comments.relayed_from NOT IN ('', 'mirror')
		      AND `+botInClause+`
		  )
		  AND NOT (
		      review_comments.relay_author != ''
		      AND review_comments.relayed_from NOT IN ('', 'mirror')
		      AND EXISTS (
		          SELECT 1 FROM forge_people fp
		          JOIN forges sg ON sg.id = fp.forge_id
		          WHERE sg.kind = review_comments.relayed_from
		            AND fp.login = review_comments.relay_author COLLATE NOCASE
		            AND fp.user_id IS NOT NULL
		            AND (sg.mirror_account = '' OR lower(sg.mirror_account) != lower(fp.login))
		      )
		  )
		RETURNING pr_id`, blankArgs...)
	if err != nil {
		return res, err
	}
	botSetClause, botSetArgs := sqlLowerIn("relay_author", allowedBots)
	updateBotArgs := append(botSetArgs, account, f.ID)
	// #nosec G202 -- botSetClause is fixed column name + '?' placeholders; values are bound
	if _, err := t.ExecContext(ctx, `UPDATE review_comments
		SET bot = CASE WHEN relay_author != '' AND relayed_from NOT IN ('', 'mirror') AND `+botSetClause+` THEN 1 ELSE 0 END
		WHERE gone_at IS NULL AND kind != 'finding' AND finding_id IS NULL
		  AND lower(author) = lower(?)
		  AND pr_id IN (SELECT id FROM pull_requests WHERE forge_id = ?)`, updateBotArgs...); err != nil {
		return res, err
	}
	if len(rereadPRs) > 0 {
		slices.Sort(rereadPRs)
		rereadPRs = slices.Compact(rereadPRs)
		for _, prID := range rereadPRs {
			if _, err := t.ExecContext(ctx, `UPDATE pull_requests SET reread_comments = 1 WHERE id = ?`, prID); err != nil {
				return res, err
			}
		}
		res.rereadPRs = rereadPRs
	}
	if _, err := t.ExecContext(ctx, `UPDATE project_repos SET last_synced_at = NULL WHERE forge_id = ? AND sync_issues = 1`, f.ID); err != nil {
		return res, err
	}
	return res, nil
}

// ReconcileMirrorImports runs the one-time mirror reconciliation armed by
// migration 0416 synchronously and atomically before the server starts
// serving. Every mirror forge is reconciled and the pending flag is cleared in
// one database transaction: any error rolls back, leaves the flag set, and is
// returned so startup fails closed instead of serving unscreened pre-upgrade
// mirror text. Best-effort background forge re-reads start after commit; PR
// comment rereads are tracked durably via pull_requests.reread_comments.
func (s *Service) ReconcileMirrorImports(ctx context.Context) error {
	v, err := s.serverSetting(ctx, s.db.R, mirrorRescreenSetting)
	if err != nil {
		return err
	}
	if v == "" {
		return nil
	}
	forges, err := s.forges(ctx)
	if err != nil {
		return err
	}
	var reread []int64
	var forgeIDs []int64
	if err := s.write(ctx, SystemActor(), func(t *tx) error {
		reread = nil
		forgeIDs = nil
		for _, f := range forges {
			if strings.TrimSpace(f.MirrorAccount) == "" {
				continue
			}
			res, err := s.reconcileForgeMirror(ctx, t, f, f.MirrorAccount)
			if err != nil {
				return err
			}
			reread = append(reread, res.rereadPRs...)
			forgeIDs = append(forgeIDs, f.ID)
		}
		_, err := t.ExecContext(ctx, `DELETE FROM server_settings WHERE key = ?`, mirrorRescreenSetting)
		return err
	}); err != nil {
		return err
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
