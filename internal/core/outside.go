package core

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// errOutsideByPerson refuses anything that can't see drafts: reading and
// approving outside text is a person's act.
var errOutsideByPerson = forbidden("text from outside is for a person to read and approve: in the web app or your own terminal, not as or inside an agent")

// Kinds of outside text waiting for a person.
const (
	OutsideComment     = "comment"
	OutsideCommentEdit = "comment_edit"
	OutsideIssueEdit   = "issue_edit"
)

// OutsideText is text from outside waiting for a person (WP-279).
type OutsideText struct {
	ID       int64  `json:"id"`
	IssueKey string `json:"issue_key"`
	Kind     string `json:"kind"`
	Author   string `json:"author"` // the forge login ("" when the forge didn't say)
	Via      string `json:"via"`    // GitHub, Forgejo, GitLab
	Forge    string `json:"forge"`  // the forge's name here
	URL      string `json:"url,omitempty"`
	Title    string `json:"title,omitempty"` // issue_edit
	Body     string `json:"body"`
	// Was is the approved text it would replace (comment_edit).
	Was       string    `json:"was,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ForgePerson maps a forge login to a Waypoint person, or says it is an
// agent's own account (User nil: WP-283).
type ForgePerson struct {
	Login string   `json:"login"`
	User  *UserRef `json:"user"`
	// PersonOnly: an admin says no agent holds this login's credentials, so
	// its text is the person's own. Otherwise it counts as an agent's,
	// unreviewed (WP-282).
	PersonOnly bool `json:"person_only"`
}

// ForgePersonInput names a login's person by username, email or id, or
// says it is an agent's account (Agent, with no User).
type ForgePersonInput struct {
	Login      string `json:"login"`
	User       string `json:"user"`
	Agent      bool   `json:"agent"`
	PersonOnly bool   `json:"person_only"`
}

// forgeWriter says how to take text a forge login wrote: from outside (no
// Waypoint person's login, an empty login or a failed lookup, so that doubt
// counts as outside), or a person's login, whose text counts as written by
// agent (forgeLoginAgent) unless only that person writes as it.
//
// Showing text counts doubt as outside (it hides the text and writes
// nothing); a caller that records the outcome uses forgeWriterErr, so a failed
// read marks nothing.
func (s *Service) forgeWriter(ctx context.Context, q queryer, f *Forge, login string) (outside bool, agent string) {
	outside, agent, err := s.forgeWriterErr(ctx, q, f, login)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read whether a forge login is a person", "forge", forgeLogID(f), "err", err)
		}
		return true, ""
	}
	return outside, agent
}

func forgeLogID(f *Forge) int64 {
	if f == nil {
		return 0
	}
	return f.ID
}

// forgeLoginKind classifies a login on a forge's People list: unlisted
// (outside), an admin-listed agent account (user_id NULL), or a Waypoint
// person (user_id set).
type forgeLoginKind int

const (
	forgeLoginOutside forgeLoginKind = iota
	forgeLoginAgentAcct
	forgeLoginPerson
)

// forgeAccountErr looks up login in forge_people on f. Only sql.ErrNoRows (or
// a nil forge / empty login / the forge's configured mirror account) is
// forgeLoginOutside; a failed read is an error. A forge's mirror account is a
// relay-only transport and is never trusted as a person or agent account on its
// own, even if listed in forge_people (WP-2705).
func (s *Service) forgeAccountErr(ctx context.Context, q queryer, f *Forge, login string) (kind forgeLoginKind, personOnly bool, err error) {
	login = strings.TrimSpace(login)
	if f == nil || login == "" || isMirrorAccount(f, login) {
		return forgeLoginOutside, false, nil
	}
	var uid sql.NullInt64
	var only bool
	var mirror string
	if err := q.QueryRowContext(ctx, `SELECT fp.user_id, fp.person_only, coalesce(fg.mirror_account, '')
		FROM forge_people fp LEFT JOIN forges fg ON fg.id = fp.forge_id
		WHERE fp.forge_id = ? AND fp.login = ?`, f.ID, login).Scan(&uid, &only, &mirror); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return forgeLoginOutside, false, nil
		}
		return forgeLoginOutside, false, err
	}
	if m := strings.TrimSpace(mirror); m != "" && strings.EqualFold(login, m) {
		return forgeLoginOutside, false, nil
	}
	if !uid.Valid {
		return forgeLoginAgentAcct, false, nil
	}
	return forgeLoginPerson, only, nil
}

// isForgePerson reports whether login is mapped to a Waypoint person (user_id
// IS NOT NULL) on f. Doubt (empty login, nil forge, or failed read) returns
// false (fail closed).
func (s *Service) isForgePerson(ctx context.Context, q queryer, f *Forge, login string) bool {
	kind, _, err := s.forgeAccountErr(ctx, q, f, login)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read whether a forge login is a person", "forge", forgeLogID(f), "err", err)
		}
		return false
	}
	return kind == forgeLoginPerson
}

// isForgeAgentLoginErr reports whether login is listed on f as an agent's own
// account (user_id IS NULL). A failed read is returned as an error.
func (s *Service) isForgeAgentLoginErr(ctx context.Context, q queryer, f *Forge, login string) (bool, error) {
	kind, _, err := s.forgeAccountErr(ctx, q, f, login)
	if err != nil {
		return false, err
	}
	return kind == forgeLoginAgentAcct, nil
}

// forgeWriterErr is forgeWriter with a failed read as an error: only a login
// that is no person's (sql.ErrNoRows) is outside.
func (s *Service) forgeWriterErr(ctx context.Context, q queryer, f *Forge, login string) (outside bool, agent string, err error) {
	kind, only, err := s.forgeAccountErr(ctx, q, f, login)
	if err != nil {
		return false, "", err
	}
	if kind == forgeLoginOutside {
		return true, "", nil
	}
	if kind == forgeLoginPerson && only {
		return false, "", nil
	}
	return false, forgeLoginAgent(strings.TrimSpace(login)), nil
}

// forgeLoginAgent is who text from a forge login agents may write as counts
// as written by: unreviewed, like an agent's (WP-282).
func forgeLoginAgent(login string) string {
	return "forge/" + login
}

// fromOutside reports whether text a forge login wrote must wait for a person.
func (s *Service) fromOutside(ctx context.Context, q queryer, f *Forge, login string) bool {
	outside, _ := s.forgeWriter(ctx, q, f, login)
	return outside
}

// linkItem is a forge item as a link on an issue may show it: an issue's
// or pull request's title is outside text unless a Waypoint person wrote
// it (or, for a pull request, a person approved that title: WP-281), so the
// link shows its number alone.
func (s *Service) linkItem(ctx context.Context, f *Forge, item *ForgeItem) *ForgeItem {
	if item.IsPR {
		if s.prTitleShown(ctx, f, item) {
			return item
		}
	} else if !s.screenForgeItem(ctx, s.db.R, f, item.Author, item.Body).Outside {
		return item
	}
	c := *item
	c.Title, c.Body = "", ""
	return &c
}

// forgeSyncActor writes what a forge user wrote, named after them; agent is
// who it counts as written by ("" for a person's own text).
func forgeSyncActor(f *Forge, author, agent string) *Actor {
	via := kindLabel(f.Kind)
	u := *SystemActor().User
	u.DisplayName = cmp(author, via) + " (via " + via + ")"
	return &Actor{User: &u, ForgeSync: true, TextAgent: agent}
}

// heldText is outside text to keep for a person.
type heldText struct {
	issue       *Issue
	commentID   int64
	externalID  string
	url         string
	author      string
	relayedFrom string
	title       string
	body        string
}

// holdOutside keeps outside text for a person, replacing what was waiting
// from the same forge comment (or for the same issue's text). The same
// text again changes nothing: one a person discarded stays discarded.
func (s *Service) holdOutside(ctx context.Context, t *tx, f *Forge, h heldText) error {
	now := s.nowMS()
	var comment any
	if h.commentID != 0 {
		comment = h.commentID
	}
	res, err := t.ExecContext(ctx, `INSERT INTO outside_text(issue_id, comment_id, forge_id, external_id, url, author, relayed_from, title, body, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(issue_id, forge_id, external_id) DO UPDATE SET
		comment_id = excluded.comment_id, url = excluded.url, author = excluded.author, relayed_from = excluded.relayed_from, title = excluded.title, body = excluded.body,
		updated_at = CASE
			WHEN outside_text.body != excluded.body OR outside_text.title != excluded.title
				OR coalesce(outside_text.comment_id, 0) != coalesce(excluded.comment_id, 0)
			THEN excluded.updated_at ELSE outside_text.updated_at END,
		discarded = CASE
			WHEN outside_text.body != excluded.body OR outside_text.title != excluded.title
				OR coalesce(outside_text.comment_id, 0) != coalesce(excluded.comment_id, 0)
			THEN 0 ELSE outside_text.discarded END
		WHERE outside_text.body != excluded.body OR outside_text.title != excluded.title
			OR outside_text.relayed_from != excluded.relayed_from
			OR coalesce(outside_text.comment_id, 0) != coalesce(excluded.comment_id, 0)`,
		h.issue.ID, comment, f.ID, h.externalID, h.url, h.author, h.relayedFrom, h.title, h.body, now, now)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		t.emit(&Event{Kind: EvProjectUpdated, ProjectID: h.issue.ProjectID, IssueID: h.issue.ID, IssueKey: h.issue.Key})
	}
	return nil
}

// dropHeld forgets outside text that no longer waits (deleted, reverted, or
// its author turned out to be a person).
func (s *Service) dropHeld(ctx context.Context, t *tx, i *Issue, f *Forge, externalID string) error {
	res, err := t.ExecContext(ctx, `DELETE FROM outside_text WHERE issue_id = ? AND forge_id = ? AND external_id = ?`, i.ID, f.ID, externalID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		t.emit(&Event{Kind: EvProjectUpdated, ProjectID: i.ProjectID, IssueID: i.ID, IssueKey: i.Key})
	}
	return nil
}

// screenForgeText decides what of a forge issue's text reaches the issue
// mirroring it (p is the change to make). One still waiting as outside text
// follows its forge copy, which only people see, and is let in once its
// author turns out to be a person. On an approved issue, new text from
// outside waits for a person rather than replace what was approved.
func (s *Service) screenForgeText(ctx context.Context, f *Forge, cur *Issue, item ForgeItem, outside bool, agent, relayedFrom string, p *IssuePatch) error {
	changed := p.Title != nil || p.Description != nil
	var held bool
	if err := s.db.R.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM outside_text WHERE issue_id = ? AND forge_id = ? AND external_id = '')`, cur.ID, f.ID).Scan(&held); err != nil {
		return err
	}
	switch {
	case cur.Outside && outside:
		if item.Author == "" {
			return nil
		}
		_, err := s.db.W.ExecContext(ctx, `UPDATE issues SET outside_by = ?, outside_forge = ?, outside_relayed_from = ? WHERE id = ? AND outside = 1`,
			item.Author, f.ID, relayedFrom, cur.ID)
		return err
	case cur.Outside:
		return s.write(ctx, SystemActor(), func(t *tx) error { return s.releaseOutsideIssue(ctx, t, cur.ID, agent) })
	case outside && f != nil && f.MirrorAccount != "" &&
		(strings.EqualFold(cur.TextAgent, forgeLoginAgent(f.MirrorAccount)) ||
			strings.EqualFold(cur.ReporterAgent, forgeLoginAgent(f.MirrorAccount))):
		approved, err := s.hasApprovedOutsideIssue(ctx, s.db.R, cur.ID)
		if err != nil {
			return err
		}
		if !approved {
			// Previously laundered mirror-account issue imported before WP-2705
			// (never approved by PublishIssue): quarantine it back to an outside
			// draft and strip stale mirror-account agent provenance whether or
			// not the forge text changed, leaving p intact so the outside draft
			// tracks the latest forge copy for people to review.
			mirrorAgent := forgeLoginAgent(f.MirrorAccount)
			return s.write(ctx, SystemActor(), func(t *tx) error {
				if _, err := t.ExecContext(ctx, `UPDATE issues
					SET draft = 1, outside = 1, outside_by = ?, outside_forge = ?, outside_relayed_from = ?, outside_quarantined = 1,
					    text_agent = CASE WHEN lower(text_agent) = lower(?) THEN '' ELSE text_agent END,
					    reporter_agent = CASE WHEN lower(reporter_agent) = lower(?) THEN '' ELSE reporter_agent END,
					    updated_at = ?
					WHERE id = ?`,
					item.Author, f.ID, relayedFrom, mirrorAgent, mirrorAgent, s.nowMS(), cur.ID); err != nil {
					return err
				}
				if !cur.Draft {
					t.emit(&Event{Kind: EvIssueUpdated, ProjectID: cur.ProjectID, IssueID: cur.ID, IssueKey: cur.Key, Field: "draft", Old: "published", New: "draft", Quiet: true})
				}
				if held {
					return s.dropHeld(ctx, t, cur, f, "")
				}
				return nil
			})
		}
		if !changed {
			if !held {
				return nil
			}
			return s.write(ctx, SystemActor(), func(t *tx) error { return s.dropHeld(ctx, t, cur, f, "") })
		}
	case !outside || !changed:
		if !held {
			return nil
		}
		return s.write(ctx, SystemActor(), func(t *tx) error { return s.dropHeld(ctx, t, cur, f, "") })
	}
	p.Title, p.Description = nil, nil
	return s.write(ctx, SystemActor(), func(t *tx) error {
		return s.holdOutside(ctx, t, f, heldText{issue: cur, url: item.URL, author: item.Author, relayedFrom: relayedFrom, title: cmp(item.Title, cur.Title), body: item.Body})
	})
}

// addForgeComment writes a forge comment onto an issue, attributed to its
// forge author, and remembers where it came from. A quiet one (released
// after waiting, so not news) sets nothing off.
func (s *Service) addForgeComment(ctx context.Context, t *tx, f *Forge, i *Issue, author, agent, externalID, url, body string, createdAt int64, quiet bool) error {
	via := kindLabel(f.Kind)
	prev := t.Actor
	t.Actor = forgeSyncActor(f, author, agent)
	n := len(t.Events())
	added, err := s.addComment(ctx, t, t.Actor, i, body)
	t.Actor = prev
	if err != nil {
		return err
	}
	if quiet {
		for _, e := range t.Events()[n:] {
			e.Quiet = true
		}
	}
	if _, err := t.ExecContext(ctx, `UPDATE comments SET external_author = ?, external_via = ?, created_at = min(created_at, ?) WHERE id = ?`,
		cmp(author, via), via, createdAt, added.ID); err != nil {
		return err
	}
	_, err = t.ExecContext(ctx, `INSERT INTO comment_links(comment_id, forge_id, external_id, url, origin) VALUES (?,?,?,?,1)`, added.ID, f.ID, externalID, url)
	return err
}

// hasApprovedOutsideIssue reports whether a person explicitly approved this
// issue's text from outside via PublishIssue or ApproveOutside.
func (s *Service) hasApprovedOutsideIssue(ctx context.Context, q queryer, issueID int64) (bool, error) {
	var ok bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM audit_log
		WHERE action = 'outside.approve' AND target_type = 'issue' AND target_id = ?
		  AND (detail LIKE 'approved an issue %' OR detail LIKE 'approved a new title and description %'))`, issueID).Scan(&ok)
	return ok, err
}

// setForgeCommentBody writes a forge comment's new text; agent is who it
// counts as written by when agents may write as its login (WP-282), and a
// person reviews it again. When agent is empty (person-only author or
// human-approved outside edit), any stale agent provenance is cleared.
func (s *Service) setForgeCommentBody(ctx context.Context, t *tx, commentID int64, body, agent string) error {
	_, err := t.ExecContext(ctx, `UPDATE comments SET body = ?, updated_at = ?, agent = ?, reviewed_by = NULL, reviewed_at = NULL WHERE id = ?`,
		body, s.nowMS(), agent, commentID)
	return err
}

// outsideRow is one row of outside_text.
type outsideRow struct {
	id, issueID, forgeID int64
	commentID            sql.NullInt64
	externalID, url      string
	author, relayedFrom  string
	title, body          string
	created, updated     int64
}

func (o *outsideRow) kind() string {
	switch {
	case o.externalID == "":
		return OutsideIssueEdit
	case o.commentID.Valid:
		return OutsideCommentEdit
	}
	return OutsideComment
}

func (s *Service) outsideRow(ctx context.Context, q queryer, id int64) (*outsideRow, error) {
	var o outsideRow
	err := q.QueryRowContext(ctx, `SELECT id, issue_id, forge_id, comment_id, external_id, url, author, relayed_from, title, body, created_at, updated_at
		FROM outside_text WHERE id = ? AND discarded = 0`, id).Scan(&o.id, &o.issueID, &o.forgeID, &o.commentID, &o.externalID, &o.url, &o.author, &o.relayedFrom, &o.title, &o.body, &o.created, &o.updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, notFound("text from outside")
	}
	return &o, err
}

// ListOutside lists the outside text waiting on an issue, oldest first:
// people only.
func (s *Service) ListOutside(ctx context.Context, actor *Actor, ref string) ([]OutsideText, error) {
	if actor.HidesDrafts() {
		return nil, errOutsideByPerson
	}
	i, _, err := s.getIssueFor(ctx, s.db.R, actor, ref, RoleViewer, false)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT o.id, o.comment_id, o.external_id, o.url, o.author, o.title, o.body, o.relayed_from, o.created_at, o.updated_at,
			f.kind, f.name, coalesce(c.body, '')
		FROM outside_text o JOIN forges f ON f.id = o.forge_id LEFT JOIN comments c ON c.id = o.comment_id
		WHERE o.issue_id = ? AND o.discarded = 0 ORDER BY o.created_at, o.id`, i.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []OutsideText{}
	for rows.Next() {
		var o outsideRow
		var kind string
		x := OutsideText{IssueKey: i.Key}
		if err := rows.Scan(&o.id, &o.commentID, &o.externalID, &o.url, &o.author, &o.title, &o.body, &o.relayedFrom, &o.created, &o.updated, &kind, &x.Forge, &x.Was); err != nil {
			return nil, err
		}
		author, _ := relayedAttribution(o.body, o.author, o.relayedFrom)
		x.ID, x.Kind, x.Author, x.Via, x.URL, x.Title, x.Body = o.id, o.kind(), author, kindLabel(kind), o.url, o.title, o.body
		x.CreatedAt, x.UpdatedAt = msTime(o.created), msTime(o.updated)
		out = append(out, x)
	}
	return out, rows.Err()
}

// outsideFor checks that a person may decide on outside text, and returns
// it with its issue.
func (s *Service) outsideFor(ctx context.Context, actor *Actor, id int64) (*outsideRow, *Issue, error) {
	if actor.HidesDrafts() {
		return nil, nil, errOutsideByPerson
	}
	if err := actor.CanWrite(); err != nil {
		return nil, nil, err
	}
	o, err := s.outsideRow(ctx, s.db.R, id)
	if err != nil {
		return nil, nil, err
	}
	i, _, err := s.getIssueFor(ctx, s.db.R, actor, itoa64(o.issueID), RoleEditor, false)
	if errors.Is(err, ErrNotFound) {
		return nil, nil, notFound("text from outside")
	}
	return o, i, err
}

// ApproveOutside puts outside text where everyone, agents too, reads it:
// a person's decision, after reading it.
func (s *Service) ApproveOutside(ctx context.Context, actor *Actor, id int64) error {
	o, _, err := s.outsideFor(ctx, actor, id)
	if err != nil {
		return err
	}
	return s.letInOutside(ctx, actor, o, false)
}

// DiscardOutside keeps outside text out for good, as a person decided: the
// forge sending the same text again changes nothing, and only a new edit
// of it waits again.
func (s *Service) DiscardOutside(ctx context.Context, actor *Actor, id int64) error {
	o, i, err := s.outsideFor(ctx, actor, id)
	if err != nil {
		return err
	}
	return s.write(ctx, actor, func(t *tx) error {
		res, err := t.ExecContext(ctx, `UPDATE outside_text SET discarded = 1 WHERE id = ? AND discarded = 0`, o.id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		t.emit(&Event{Kind: EvProjectUpdated, ProjectID: i.ProjectID, IssueID: i.ID, IssueKey: i.Key})
		author, _ := relayedAttribution(o.body, o.author, o.relayedFrom)
		t.audit(AuditEntry{Action: "outside.discard", Category: AuditApproval, ProjectID: i.ProjectID, TargetType: "issue", TargetID: i.ID,
			Target: i.Key, URL: "/issue/" + i.Key, Detail: "discarded " + outsideWhat(o, author) + " from outside"})
		return nil
	})
}

func outsideWhat(o *outsideRow, author string) string {
	what := map[string]string{OutsideComment: "a comment", OutsideCommentEdit: "an edit to a comment", OutsideIssueEdit: "a new title and description"}[o.kind()]
	return what + " by " + cmp(author, "someone")
}

// letInOutside writes outside text where everything reads it, as by its
// author, and stops it waiting. by is the person approving it, or
// Waypoint when its author turned out to be a person (quiet: not news).
func (s *Service) letInOutside(ctx context.Context, by *Actor, o *outsideRow, quiet bool) error {
	f, err := s.forgeByID(ctx, o.forgeID)
	if err != nil {
		return err
	}
	// A row quarantined under the mirror transport alone (relayedFrom
	// "mirror") is attributed to the author its relay header names, so an
	// approval before the next sync does not publish it as the mirror's.
	author, relayedFrom := relayedAttribution(o.body, o.author, o.relayedFrom)
	var agent string
	if relayedFrom != "" {
		if o.relayedFrom != "mirror" {
			if ok, personOnly, err := s.relayedPersonErr(ctx, s.db.R, f, relayedFrom, author); err == nil && ok && !personOnly {
				agent = forgeLoginAgent(author)
			}
		} else if strictAuthor, strictSource, ok := parseRelayAuthor(o.body); ok {
			if mapped, personOnly, err := s.relayedPersonErr(ctx, s.db.R, f, strictSource, strictAuthor); err == nil && mapped && !personOnly {
				agent = forgeLoginAgent(strictAuthor)
			}
		}
	} else {
		_, agent = s.forgeWriter(ctx, s.db.R, f, author)
	}
	if o.kind() == OutsideIssueEdit {
		cur, err := s.issueByID(ctx, s.db.R, o.issueID, true)
		if err != nil {
			return err
		}
		p := IssuePatch{}
		if o.title != "" && o.title != cur.Title {
			p.Title = &o.title
		}
		if o.body != cur.Description {
			p.Description = &o.body
		}
		if p.Title != nil || p.Description != nil {
			if _, err := s.UpdateIssue(ctx, forgeSyncActor(f, author, agent), itoa64(o.issueID), p); err != nil {
				return err
			}
		}
	}
	return s.write(ctx, by, func(t *tx) error {
		res, err := t.ExecContext(ctx, `DELETE FROM outside_text WHERE id = ? AND updated_at = ?`, o.id, o.updated)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if o.kind() == OutsideIssueEdit {
				return nil
			}
			return invalid("that text changed on the forge meanwhile; read it again")
		}
		i, err := s.issueByID(ctx, t, o.issueID, false)
		if err != nil {
			return err
		}
		switch o.kind() {
		case OutsideComment:
			if err := s.addForgeComment(ctx, t, f, i, author, agent, o.externalID, o.url, o.body, o.created, quiet); err != nil {
				return err
			}
			if !quiet && by.ID() != 0 {
				if _, err := t.ExecContext(ctx, `UPDATE comments SET outside_approved = 1
					WHERE id = (SELECT comment_id FROM comment_links WHERE forge_id = ? AND external_id = ?)`, f.ID, o.externalID); err != nil {
					return err
				}
			}
		case OutsideCommentEdit:
			if err := s.setForgeCommentBody(ctx, t, o.commentID.Int64, o.body, agent); err != nil {
				return err
			}
			if !quiet && by.ID() != 0 {
				if _, err := t.ExecContext(ctx, `UPDATE comments SET outside_approved = 1 WHERE id = ?`, o.commentID.Int64); err != nil {
					return err
				}
			}
			if err := s.reindex(ctx, t, i.ID); err != nil {
				return err
			}
		}
		t.emit(&Event{Kind: EvProjectUpdated, ProjectID: i.ProjectID, IssueID: i.ID, IssueKey: i.Key})
		t.audit(AuditEntry{Action: "outside.approve", Category: AuditApproval, ProjectID: i.ProjectID, TargetType: "issue", TargetID: i.ID,
			Target: i.Key, URL: "/issue/" + i.Key, Detail: "approved " + outsideWhat(o, author) + " from outside"})
		return nil
	})
}

// releaseOutsideIssue publishes an issue held as outside text whose author
// turned out to be a person, with the drafts under it that weren't from
// outside themselves. One quarantined after it was published goes alone: the
// drafts under it never waited on it (WP-2705). Quietly: it was news when it
// arrived. agent is who its text counts as written by, when agents may write
// as that login (WP-282).
func (s *Service) releaseOutsideIssue(ctx context.Context, t *tx, issueID int64, agent string) error {
	ids, err := queryIDs(ctx, t, `WITH RECURSIVE d(id) AS (SELECT ? UNION SELECT x.id FROM issues x JOIN d ON x.parent_id = d.id
			WHERE x.outside = 0 AND NOT EXISTS (SELECT 1 FROM issues root WHERE root.id = ? AND root.outside_quarantined = 1))
		SELECT i.id FROM d JOIN issues i ON i.id = d.id WHERE i.draft = 1`, issueID, issueID)
	if err != nil {
		return err
	}
	now := s.nowMS()
	for _, id := range ids {
		if _, err := t.ExecContext(ctx, `UPDATE issues SET draft = 0, outside = 0, outside_by = '', outside_forge = NULL, outside_relayed_from = '', outside_quarantined = 0, updated_at = ? WHERE id = ?`, now, id); err != nil {
			return err
		}
		if id == issueID {
			if _, err := t.ExecContext(ctx, `UPDATE issues SET text_agent = ?, reporter_agent = ?, reviewed_by = NULL, reviewed_at = NULL WHERE id = ?`, agent, agent, id); err != nil {
				return err
			}
		}
		i, err := s.issueByID(ctx, t, id, false)
		if err != nil {
			return err
		}
		t.emit(&Event{Kind: EvIssueUpdated, ProjectID: i.ProjectID, IssueID: id, IssueKey: i.Key, Field: "draft", Old: "draft", New: "published", Quiet: true})
	}
	return nil
}

// releaseOutside lets in what was waiting from a forge login now mapped to
// a person: their text carries their own authority. A forge's mirror account
// is a relay-only transport, so adding it to forge_people releases nothing
// (WP-2705). When login is mapped to a Waypoint person (user_id IS NOT NULL)
// on a source forge (e.g. github), held mirror-relayed items and comments from
// that source forge kind are also released across all forges.
func (s *Service) releaseOutside(ctx context.Context, forgeID int64, login string) error {
	f, ferr := s.forgeByID(ctx, forgeID)
	if ferr == nil && isMirrorAccount(f, login) {
		return nil
	}
	if err := s.releaseOutsidePRs(ctx, forgeID, login); err != nil {
		return err
	}
	ids, err := queryIDs(ctx, s.db.R, `SELECT id FROM outside_text WHERE forge_id = ? AND relayed_from = '' AND author = ? COLLATE NOCASE AND discarded = 0 ORDER BY id`, forgeID, login)
	if err != nil {
		return err
	}
	for _, id := range ids {
		o, err := s.outsideRow(ctx, s.db.R, id)
		if errors.Is(err, ErrNotFound) {
			continue
		} else if err != nil {
			return err
		}
		if err := s.letInOutside(ctx, SystemActor(), o, true); err != nil {
			return err
		}
	}
	ids, err = queryIDs(ctx, s.db.R, `SELECT id FROM issues WHERE outside = 1 AND outside_forge = ? AND outside_relayed_from = '' AND outside_by = ? COLLATE NOCASE`, forgeID, login)
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		if ferr != nil {
			return ferr
		}
		_, agent := s.forgeWriter(ctx, s.db.R, f, login)
		if err := s.write(ctx, SystemActor(), func(t *tx) error {
			for _, id := range ids {
				if err := s.releaseOutsideIssue(ctx, t, id, agent); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if ferr != nil || f == nil || !s.isForgePerson(ctx, s.db.R, f, login) {
		return nil
	}
	sourceKind := strings.ToLower(strings.TrimSpace(f.Kind))
	if sourceKind == "" {
		return nil
	}
	relayedTextIDs, err := queryIDs(ctx, s.db.R, `SELECT id FROM outside_text WHERE relayed_from = ? AND author = ? COLLATE NOCASE AND discarded = 0 ORDER BY id`, sourceKind, login)
	if err != nil {
		return err
	}
	// Also check any mirror-transport rows whose relay header has not been
	// unwrapped yet (e.g. before RescreenMirrorImports ran).
	mirrorTextIDs, err := queryIDs(ctx, s.db.R, `SELECT id FROM outside_text WHERE relayed_from = 'mirror' AND discarded = 0 ORDER BY id`)
	if err != nil {
		return err
	}
	for _, id := range mirrorTextIDs {
		o, err := s.outsideRow(ctx, s.db.R, id)
		if errors.Is(err, ErrNotFound) {
			continue
		} else if err != nil {
			return err
		}
		var author, src string
		if o.externalID == "" {
			if a, k, ok := parseMirrorHeaderAuthor(o.body); ok {
				author, src = a, k
			}
		} else if a, k, ok := parseRelayAuthor(o.body); ok {
			author, src = a, k
		}
		if src == sourceKind && strings.EqualFold(author, login) {
			relayedTextIDs = append(relayedTextIDs, id)
		}
	}
	for _, id := range relayedTextIDs {
		o, err := s.outsideRow(ctx, s.db.R, id)
		if errors.Is(err, ErrNotFound) {
			continue
		} else if err != nil {
			return err
		}
		if err := s.letInOutside(ctx, SystemActor(), o, true); err != nil {
			return err
		}
	}
	relayedIssueIDs, err := queryIDs(ctx, s.db.R, `SELECT id FROM issues WHERE outside = 1 AND outside_relayed_from = ? AND outside_by = ? COLLATE NOCASE ORDER BY id`, sourceKind, login)
	if err != nil {
		return err
	}
	if sourceKind == "github" {
		mrows, err := s.db.R.QueryContext(ctx, `SELECT id, description FROM issues WHERE outside = 1 AND outside_relayed_from = 'mirror' ORDER BY id`)
		if err != nil {
			return err
		}
		for mrows.Next() {
			var id int64
			var desc string
			if err := mrows.Scan(&id, &desc); err != nil {
				mrows.Close()
				return err
			}
			if a, k, ok := parseMirrorHeaderAuthor(desc); ok && k == sourceKind && strings.EqualFold(a, login) {
				relayedIssueIDs = append(relayedIssueIDs, id)
			}
		}
		if err := mrows.Close(); err != nil {
			return err
		}
		if err := mrows.Err(); err != nil {
			return err
		}
	}
	if len(relayedIssueIDs) == 0 {
		return nil
	}
	ok, personOnly, err := s.relayedPersonErr(ctx, s.db.R, f, sourceKind, login)
	if err != nil || !ok {
		return err
	}
	agent := ""
	if !personOnly {
		agent = forgeLoginAgent(strings.TrimSpace(login))
	}
	return s.write(ctx, SystemActor(), func(t *tx) error {
		for _, id := range relayedIssueIDs {
			if err := s.releaseOutsideIssue(ctx, t, id, agent); err != nil {
				return err
			}
		}
		return nil
	})
}

// quarantineMirrorImports hides previously imported unapproved issues,
// comments, and PR review comments authored by a forge's newly configured
// mirror_account, backfills relay metadata on its historical pr_events, and
// resets issue sync timestamps so SyncRepo re-screens them (WP-2705). It
// returns pull request IDs whose quarantined review comments should be reread.
// An issue matches on stored mirror-agent provenance, or — only where that
// provenance is absent (a mirror once mapped person-only imported with no
// agent) — on the mirror header its description starts with. The match is
// provisional: the re-screen releases mapped authors.
func (s *Service) quarantineMirrorImports(ctx context.Context, t *tx, forgeID int64, account string) ([]int64, error) {
	account = strings.TrimSpace(account)
	if account == "" {
		return nil, nil
	}
	f, err := s.scanForge(t.QueryRowContext(ctx, `SELECT `+forgeCols+` FROM forges WHERE id = ?`, forgeID))
	if err != nil {
		return nil, err
	}
	now := s.nowMS()
	forgeAgent := forgeLoginAgent(account)
	if _, err := t.ExecContext(ctx, `UPDATE issues
		SET draft = 1, outside = 1, outside_by = '', outside_forge = ?, outside_relayed_from = 'mirror', outside_quarantined = 1,
		    text_agent = CASE WHEN lower(text_agent) = lower(?) THEN '' ELSE text_agent END,
		    reporter_agent = CASE WHEN lower(reporter_agent) = lower(?) THEN '' ELSE reporter_agent END,
		    updated_at = ?
		WHERE draft = 0 AND outside = 0
		  AND EXISTS (
		      SELECT 1 FROM external_links el
		      JOIN project_repos r ON r.project_id = issues.project_id AND lower(r.repo) = lower(el.repo)
		      WHERE el.issue_id = issues.id AND el.mirror = 1 AND r.forge_id = ?
		  )
		  AND (lower(text_agent) = lower(?) OR lower(reporter_agent) = lower(?)
		       OR (text_agent = '' AND reporter_agent = ''
		           AND instr(ltrim(description, ' ' || char(9) || char(10) || char(13)), '_Opened on GitHub by **') = 1))
		  AND NOT EXISTS (
		      SELECT 1 FROM audit_log a
		      WHERE a.action = 'outside.approve' AND a.target_type = 'issue' AND a.target_id = issues.id
		        AND (a.detail LIKE 'approved an issue %' OR a.detail LIKE 'approved a new title and description %')
		  )`, forgeID, forgeAgent, forgeAgent, now, forgeID, forgeAgent, forgeAgent); err != nil {
		return nil, err
	}
	// Unwrap quarantined mirror issues' real relayed author from their
	// mirror header, and release mapped source-forge people immediately
	// (including on sync_issues = 0 repos that SyncRepo never touches).
	type qIssue struct {
		id          int64
		description string
	}
	irows, err := t.QueryContext(ctx, `SELECT id, description FROM issues
		WHERE outside = 1 AND outside_forge = ? AND outside_relayed_from = 'mirror' ORDER BY id`, forgeID)
	if err != nil {
		return nil, err
	}
	var qIssues []qIssue
	for irows.Next() {
		var qi qIssue
		if err := irows.Scan(&qi.id, &qi.description); err != nil {
			irows.Close()
			return nil, err
		}
		qIssues = append(qIssues, qi)
	}
	if err := irows.Close(); err != nil {
		return nil, err
	}
	if err := irows.Err(); err != nil {
		return nil, err
	}
	for _, qi := range qIssues {
		author, sourceKind, ok := parseMirrorHeaderAuthor(qi.description)
		if !ok || author == "" {
			continue
		}
		if _, err := t.ExecContext(ctx, `UPDATE issues SET outside_by = ?, outside_relayed_from = ? WHERE id = ?`, author, sourceKind, qi.id); err != nil {
			return nil, err
		}
		person, personOnly, err := s.relayedPersonErr(ctx, t, f, sourceKind, author)
		if err != nil {
			return nil, err
		}
		if person {
			agent := ""
			if !personOnly {
				agent = forgeLoginAgent(author)
			}
			if err := s.releaseOutsideIssue(ctx, t, qi.id, agent); err != nil {
				return nil, err
			}
		}
	}
	type movedComment struct {
		commentID, issueID   int64
		extID, url, author   string
		body                 string
		createdAt, updatedAt int64
	}
	rows, err := t.QueryContext(ctx, `SELECT c.id, c.issue_id, l.external_id, l.url, c.external_author, c.body, c.created_at, c.updated_at
		FROM comments c
		JOIN comment_links l ON l.comment_id = c.id AND l.origin = 1
		WHERE l.forge_id = ? AND lower(c.external_author) = lower(?)
		  AND c.outside_approved = 0`, forgeID, account)
	if err != nil {
		return nil, err
	}
	var moved []movedComment
	for rows.Next() {
		var m movedComment
		if err := rows.Scan(&m.commentID, &m.issueID, &m.extID, &m.url, &m.author, &m.body, &m.createdAt, &m.updatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		moved = append(moved, m)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	reindexed := map[int64]bool{}
	for _, m := range moved {
		// Attribute the comment to its relayed author when the stored body
		// carries a full mirror relay header+marker. Mapped source-forge
		// people stay live (even on sync_issues = 0 repos); strangers move
		// to outside_text under their real relayed author so later mapping
		// releases them without waiting for a repo sync.
		author, relayedFrom := m.author, "mirror"
		if a, k, ok := parseRelayAuthor(m.body); ok {
			author, relayedFrom = a, k
		}
		if relayedFrom != "mirror" {
			person, personOnly, err := s.relayedPersonErr(ctx, t, f, relayedFrom, author)
			if err != nil {
				return nil, err
			}
			if person {
				agent := ""
				if !personOnly {
					agent = forgeLoginAgent(author)
				}
				if _, err := t.ExecContext(ctx, `UPDATE comments SET external_author = ?, agent = ? WHERE id = ?`, author, agent, m.commentID); err != nil {
					return nil, err
				}
				continue
			}
		}
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO outside_text(issue_id, forge_id, external_id, url, author, relayed_from, body, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?)`, m.issueID, forgeID, m.extID, m.url, author, relayedFrom, m.body, m.createdAt, m.updatedAt); err != nil {
			return nil, err
		}
		if _, err := t.ExecContext(ctx, `UPDATE events SET new_value = '' WHERE kind = 'issue.commented' AND json_extract(data, '$.comment_id') = ?`, m.commentID); err != nil {
			return nil, err
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM comments WHERE id = ?`, m.commentID); err != nil {
			return nil, err
		}
		reindexed[m.issueID] = true
	}
	// Unwrap outside_text rows migration 0416 quarantined under the mirror
	// transport login ('mirror'): rewrite parseable rows to their real
	// relayed author/source so mapping that author later auto-releases them
	// without SyncRepo, and immediately restore already-mapped people's
	// comments (including on sync_issues = 0 repos).
	orows, err := t.QueryContext(ctx, `SELECT id, issue_id, comment_id, external_id, url, author, body, created_at
		FROM outside_text WHERE forge_id = ? AND relayed_from = 'mirror' AND discarded = 0 ORDER BY id`, forgeID)
	if err != nil {
		return nil, err
	}
	var heldMirror []outsideRow
	for orows.Next() {
		var o outsideRow
		o.forgeID, o.relayedFrom = forgeID, "mirror"
		if err := orows.Scan(&o.id, &o.issueID, &o.commentID, &o.externalID, &o.url, &o.author, &o.body, &o.created); err != nil {
			orows.Close()
			return nil, err
		}
		heldMirror = append(heldMirror, o)
	}
	if err := orows.Close(); err != nil {
		return nil, err
	}
	if err := orows.Err(); err != nil {
		return nil, err
	}
	for _, o := range heldMirror {
		if o.externalID == "" {
			if author, sourceKind, ok := parseMirrorHeaderAuthor(o.body); ok && author != "" {
				if _, err := t.ExecContext(ctx, `UPDATE outside_text SET author = ?, relayed_from = ? WHERE id = ?`, author, sourceKind, o.id); err != nil {
					return nil, err
				}
			}
			continue
		}
		author, relayedFrom, ok := parseRelayAuthor(o.body)
		if !ok {
			continue
		}
		if _, err := t.ExecContext(ctx, `UPDATE outside_text SET author = ?, relayed_from = ? WHERE id = ?`, author, relayedFrom, o.id); err != nil {
			return nil, err
		}
		person, personOnly, err := s.relayedPersonErr(ctx, t, f, relayedFrom, author)
		if err != nil {
			return nil, err
		}
		if !person {
			continue
		}
		agent := ""
		if !personOnly {
			agent = forgeLoginAgent(author)
		}
		if _, err := t.ExecContext(ctx, `DELETE FROM outside_text WHERE id = ?`, o.id); err != nil {
			return nil, err
		}
		if !o.commentID.Valid {
			var exists bool
			if err := t.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM comment_links WHERE forge_id = ? AND external_id = ?)`, forgeID, o.externalID).Scan(&exists); err != nil {
				return nil, err
			}
			if !exists {
				i, err := s.issueByID(ctx, t, o.issueID, false)
				if errors.Is(err, ErrNotFound) {
					continue
				}
				if err != nil {
					return nil, err
				}
				if err := s.addForgeComment(ctx, t, f, i, author, agent, o.externalID, o.url, truncateBytes(o.body, maxCommentLen), o.created, true); err != nil {
					return nil, err
				}
			}
		} else {
			if err := s.setForgeCommentBody(ctx, t, o.commentID.Int64, o.body, agent); err != nil {
				return nil, err
			}
			reindexed[o.issueID] = true
		}
	}
	for issueID := range reindexed {
		if err := s.reindex(ctx, t, issueID); err != nil {
			return nil, err
		}
	}
	// Relay identity recorded before WP-2705 is recovered by the Go parsers
	// runtime screening already uses, not SQL header parsing: stored bodies
	// are excerpts, and the two copies diverged every round.
	if err := s.backfillMirrorRelay(ctx, t, forgeID, account); err != nil {
		return nil, err
	}
	rereadPRs, err := queryIDs(ctx, t, `UPDATE review_comments
		SET body = '',
		    bot = 0,
		    gone_at = coalesce(gone_at, ?)
		WHERE kind != 'finding' AND finding_id IS NULL
		  AND lower(author) = lower(?)
		  AND pr_id IN (SELECT id FROM pull_requests WHERE forge_id = ?)
		  AND NOT EXISTS (
		      SELECT 1 FROM outside_pr_text o
		      WHERE o.pr_id = review_comments.pr_id AND o.state = 'approved' AND o.external_id != ''
		        AND (o.external_id = review_comments.ext_id
		             OR (review_comments.kind = 'relayed' AND review_comments.ext_id LIKE o.external_id || '.%'))
		  )
		  AND NOT (
		      review_comments.relay_author != ''
		      AND review_comments.relayed_from NOT IN ('', 'mirror')
		      AND EXISTS (
		          SELECT 1 FROM json_each(coalesce(
		              (SELECT value FROM server_settings WHERE key = ? AND trim(value) != '' AND json_valid(value) AND json_type(value) = 'array'),
		              '["coderabbitai[bot]"]'
		          )) WHERE lower(trim(value)) = lower(review_comments.relay_author)
		      )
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
		RETURNING pr_id`, now, account, forgeID, trustedRelayedReviewBotsSetting)
	if err != nil {
		return nil, err
	}
	if _, err := t.ExecContext(ctx, `UPDATE review_comments
		SET bot = CASE WHEN relay_author != '' AND relayed_from NOT IN ('', 'mirror') AND EXISTS (
			SELECT 1 FROM json_each(coalesce(
				(SELECT value FROM server_settings WHERE key = ? AND trim(value) != '' AND json_valid(value) AND json_type(value) = 'array'),
				'["coderabbitai[bot]"]'
			)) WHERE lower(trim(value)) = lower(relay_author)
		) THEN 1 ELSE 0 END
		WHERE gone_at IS NULL AND kind != 'finding' AND finding_id IS NULL
		  AND lower(author) = lower(?)
		  AND pr_id IN (SELECT id FROM pull_requests WHERE forge_id = ?)`, trustedRelayedReviewBotsSetting, account, forgeID); err != nil {
		return nil, err
	}
	if _, err := t.ExecContext(ctx, `UPDATE project_repos SET last_synced_at = NULL WHERE forge_id = ? AND sync_issues = 1`, forgeID); err != nil {
		return nil, err
	}
	return rereadPRs, nil
}

// forgePeople lists a forge's logins that are Waypoint people or agents'
// accounts.
func (s *Service) forgePeople(ctx context.Context, forgeID int64) ([]ForgePerson, error) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT fp.login, fp.person_only, u.id, coalesce(u.username, ''), coalesce(u.display_name, ''), coalesce(u.avatar_version, 0)
		FROM forge_people fp LEFT JOIN users u ON u.id = fp.user_id WHERE fp.forge_id = ? ORDER BY lower(fp.login)`, forgeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ForgePerson{}
	for rows.Next() {
		var p ForgePerson
		var id sql.NullInt64
		var u UserRef
		var av int64
		if err := rows.Scan(&p.Login, &p.PersonOnly, &id, &u.Username, &u.DisplayName, &av); err != nil {
			return nil, err
		}
		if id.Valid {
			u.ID = id.Int64
			u.DisplayName = cmp(u.DisplayName, u.Username)
			u.AvatarURL = avatarURL(u.ID, av)
			p.User = &u
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// SetForgePeople replaces which of a forge's logins are Waypoint people
// or agents' accounts, and lets in what was waiting from the ones added. Admins only, and only
// as themselves: whose word counts is never an agent's call.
func (s *Service) SetForgePeople(ctx context.Context, actor *Actor, forgeID int64, people []ForgePersonInput) ([]ForgePerson, error) {
	if err := actor.RequirePersonDirect("saying who is a Waypoint person on a forge"); err != nil {
		return nil, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if !actor.IsAdmin() {
		return nil, ErrForbidden
	}
	f, err := s.forgeByID(ctx, forgeID)
	if err != nil {
		return nil, err
	}
	type pair struct {
		login string
		user  *User
		only  bool
	}
	var list []pair
	seen := map[string]bool{}
	for _, p := range people {
		login := strings.TrimPrefix(strings.TrimSpace(p.Login), "@")
		if login == "" {
			continue
		}
		if seen[strings.ToLower(login)] {
			return nil, invalid("%s is listed twice", login)
		}
		seen[strings.ToLower(login)] = true
		if p.Agent {
			if p.User != "" || p.PersonOnly {
				return nil, invalid("%s is an agent's account: it has no person, and no person writes only as it", login)
			}
			list = append(list, pair{login, nil, false})
			continue
		}
		u, err := s.userByName(ctx, s.db.R, p.User)
		if err != nil {
			return nil, invalid("no Waypoint person %q for %s", p.User, login)
		}
		list = append(list, pair{login, u, p.PersonOnly})
	}
	var added []string
	err = s.write(ctx, actor, func(t *tx) error {
		type was struct {
			user sql.NullInt64
			only bool
		}
		before := map[string]was{}
		rows, err := t.QueryContext(ctx, `SELECT lower(login), user_id, person_only FROM forge_people WHERE forge_id = ?`, forgeID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var l string
			var w was
			if err := rows.Scan(&l, &w.user, &w.only); err != nil {
				rows.Close()
				return err
			}
			before[l] = w
		}
		rows.Close()
		if _, err := t.ExecContext(ctx, `DELETE FROM forge_people WHERE forge_id = ?`, forgeID); err != nil {
			return err
		}
		var changes []string
		for _, p := range list {
			var user sql.NullInt64
			who := "an agent's account"
			if p.user != nil {
				user = sql.NullInt64{Int64: p.user.ID, Valid: true}
				who = p.user.Username
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO forge_people(forge_id, login, user_id, person_only) VALUES (?,?,?,?)`, forgeID, p.login, user, p.only); err != nil {
				return err
			}
			w, ok := before[strings.ToLower(p.login)]
			if !ok || w.user != user {
				added = append(added, p.login)
				changes = append(changes, p.login+" is "+who)
			}
			switch {
			case p.only && (!ok || !w.only):
				changes = append(changes, "only "+who+" writes as "+p.login)
			case !p.only && ok && w.only:
				changes = append(changes, "agents may write as "+p.login)
			}
			delete(before, strings.ToLower(p.login))
		}
		for l := range before {
			changes = append(changes, l+" is no longer listed")
		}
		if len(changes) > 0 {
			t.audit(AuditEntry{Action: "forge.people", Category: AuditSettings, TargetType: "forge", TargetID: forgeID,
				Target: f.Name, Detail: strings.Join(changes, ", ")})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, l := range added {
		if err := s.releaseOutside(ctx, forgeID, l); err != nil {
			s.log.WarnContext(ctx, "release outside text", "forge", f.Name, "login", l, "err", err)
		}
	}
	return s.forgePeople(ctx, forgeID)
}

// ForgeWhoami is the optional part of a ForgeClient that names the
// account a forge's token belongs to.
type ForgeWhoami interface {
	Whoami(ctx context.Context, f *Forge) (string, error)
}

// seedForgePeople maps each forge's token login to the person who
// connected the forge, once: they gave Waypoint that account's token.
func (s *Service) seedForgePeople(ctx context.Context) {
	w, ok := s.Forges.(ForgeWhoami)
	if !ok {
		return
	}
	forges, err := s.forges(ctx)
	if err != nil {
		return
	}
	for _, f := range forges {
		var seeded bool
		if err := s.db.R.QueryRowContext(ctx, `SELECT people_seeded FROM forges WHERE id = ?`, f.ID).Scan(&seeded); err != nil || seeded || f.token == "" {
			continue
		}
		login, err := w.Whoami(ctx, f)
		if err != nil {
			s.log.Info("forge token login", "forge", f.Name, "err", err)
			continue
		}
		if _, err := s.db.W.ExecContext(ctx, `UPDATE forges SET people_seeded = 1 WHERE id = ?`, f.ID); err != nil {
			continue
		}
		if login == "" || f.createdBy == nil {
			continue
		}
		res, err := s.db.W.ExecContext(ctx, `INSERT OR IGNORE INTO forge_people(forge_id, login, user_id) SELECT ?, ?, id FROM users WHERE id = ?`, f.ID, login, *f.createdBy)
		if err != nil {
			s.log.WarnContext(ctx, "map forge token login", "forge", f.Name, "err", err)
			continue
		}
		if n, _ := res.RowsAffected(); n > 0 {
			s.log.Info("forge token login is its connector's", "forge", f.Name, "login", login)
			if err := s.releaseOutside(ctx, f.ID, login); err != nil {
				s.log.WarnContext(ctx, "release outside text", "forge", f.Name, "login", login, "err", err)
			}
		}
	}
}

// outsideWaiting counts the issues with outside text waiting for the
// actor: in projects they can edit, and only for people.
func (s *Service) outsideWaiting(ctx context.Context, actor *Actor, project string) int {
	if actor.HidesDrafts() {
		return 0
	}
	ids, err := queryIDs(ctx, s.db.R, `SELECT i.id FROM issues i JOIN projects p ON p.id = i.project_id
		WHERE (i.outside = 1 OR EXISTS (SELECT 1 FROM outside_text o WHERE o.issue_id = i.id AND o.discarded = 0)) AND (? = '' OR p.key = ?) LIMIT 1000`, project, project)
	if err != nil {
		return 0
	}
	n := 0
	for _, id := range ids {
		if i, err := s.issueByID(ctx, s.db.R, id, false); err == nil {
			if r, err := s.issueRole(ctx, s.db.R, actor, i); err == nil && r >= RoleEditor {
				n++
			}
		}
	}
	return n
}
