package core

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// trustedRelayedReviewBots is the explicit allowlist of bot accounts whose
// mirror-relayed PR review notes and threads are admitted without human
// outside-text approval (WP-2705). Exact logins only: never bare names without
// "[bot]" and never wildcard suffixes like "*-bot".
var trustedRelayedReviewBots = []string{
	"coderabbitai[bot]",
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

// isTrustedRelayedReviewBot reports whether login is on the explicit allowlist
// of trusted review bots for mirror-relayed PR review notes and threads.
func isTrustedRelayedReviewBot(login string) bool {
	l := strings.TrimSpace(login)
	for _, allowed := range trustedRelayedReviewBots {
		if strings.EqualFold(l, allowed) {
			return true
		}
	}
	return false
}

// parseMirrorHeaderAuthor extracts the original GitHub author from the first
// line of a mirrored issue or pull request body ("_Opened on GitHub by
// **login** as ..._"). Forged headers on later lines do not match.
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

	res := relayScreenResult{Outside: true, Author: trimmedLogin, Relayed: true}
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

	if allowReviewBot && kind == relayContentComment && isTrustedRelayedReviewBot(relayedAuthor) {
		res.Outside = false
		res.TrustedBot = true
		res.Agent = forgeLoginAgent(relayedAuthor)
		return res, nil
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

// screenForgeItem screens a forge issue (title/body) posted by author, failing
// closed on lookup errors.
func (s *Service) screenForgeItem(ctx context.Context, q queryer, f *Forge, author, body string) relayScreenResult {
	res, err := s.screenForgeContentErr(ctx, q, f, author, body, relayContentItem, false)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "screen forge item author", "forge", forgeLogID(f), "err", err)
		}
		res.Outside, res.Agent, res.Person, res.TrustedBot = true, "", false, false
	}
	return res
}

// screenForgeComment screens a forge comment/review posted by author, failing
// closed on lookup errors. allowReviewBot admits explicitly allowlisted review
// bots (PR reviews/comments only; false for issue comments).
func (s *Service) screenForgeComment(ctx context.Context, q queryer, f *Forge, author, body string, allowReviewBot bool) relayScreenResult {
	res, err := s.screenForgeContentErr(ctx, q, f, author, body, relayContentComment, allowReviewBot)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "screen forge comment author", "forge", forgeLogID(f), "err", err)
		}
		res.Outside, res.Agent, res.Person, res.TrustedBot = true, "", false, false
	}
	return res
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
