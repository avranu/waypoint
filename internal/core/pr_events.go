package core

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"
)

// addedLabels are cur's labels that old didn't have (all of them for a pull
// request seen for the first time).
func addedLabels(old, cur *PullRequest) []string {
	var out []string
	for _, l := range cur.Labels {
		if old != nil && slices.ContainsFunc(old.Labels, func(x string) bool { return strings.EqualFold(x, l) }) {
			continue
		}
		out = append(out, l)
	}
	return out
}

// ForgeWhoAmI says whose account a token is; httpForgeClient has it.
type ForgeWhoAmI interface {
	TokenLogin(ctx context.Context, f *Forge) (string, error)
}

// TokenLogin is the login of the account f's token belongs to.
func (c *httpForgeClient) TokenLogin(ctx context.Context, f *Forge) (string, error) {
	var u struct {
		Login    string `json:"login"`
		Username string `json:"username"`
	}
	if err := c.do(ctx, f, http.MethodGet, "/user", nil, &u); err != nil {
		return "", err
	}
	return cmp(u.Login, u.Username), nil
}

type botLogin struct {
	token, login string
	at           time.Time
}

// tokenLoginKey: one cached login per forge and token kind.
type tokenLoginKey struct {
	forge int64
	bot   bool
}

// forgeBotLogin is the account the forge's bots post as: its bot token's,
// else its token's; "" when the forge can't say. Kept a day per token.
func (s *Service) forgeBotLogin(ctx context.Context, f *Forge) string {
	return s.tokenLogin(ctx, f, true)
}

// forgeOwnLogin is the account of the forge's token, the one Waypoint posts
// its commit statuses as (WP-416); "" when the forge can't say.
func (s *Service) forgeOwnLogin(ctx context.Context, f *Forge) string {
	return s.tokenLogin(ctx, f, false)
}

func (s *Service) tokenLogin(ctx context.Context, f *Forge, bot bool) string {
	tf := f
	if bot {
		tf = botForge(f)
	}
	if tf.token == "" {
		return ""
	}
	key := tokenLoginKey{f.ID, bot}
	var prevLogin string
	if v, ok := s.botLogins.Load(key); ok {
		if b := v.(botLogin); b.token == tf.token {
			if s.now().Sub(b.at) < time.Hour || (b.login != "" && s.now().Sub(b.at) < 24*time.Hour) {
				return b.login
			}
			prevLogin = b.login
		}
	}
	who, ok := s.Forges.(ForgeWhoAmI)
	if !ok {
		return prevLogin
	}
	login, err := who.TokenLogin(ctx, tf)
	if err != nil {
		s.log.WarnContext(ctx, "read the account of a forge token", "forge", f.Name, "bot", bot, "err", err)
		if ctx.Err() == nil {
			// Preserve a previously verified login for the same token across
			// transient TokenLogin failures (audit 5780.6).
			s.botLogins.Store(key, botLogin{token: tf.token, login: prevLogin, at: s.now()})
		}
		return prevLogin
	}
	s.botLogins.Store(key, botLogin{token: tf.token, login: login, at: s.now()})
	return login
}

// posters are the accounts Waypoint posts as on a forge: its token's (it
// posts as that person without a bot token, and sets statuses as them) and
// its bot token's. A marker Waypoint or a bot leaves in a comment says a
// bot wrote it only when one of them posted it: anyone can type a marker,
// and one in a person's comment made it a bot's finding, with a bot's
// severity, and took their review out of the people's (WP-934).
type posters struct {
	logins []string
	mirror string
	ids    map[string]bool
}

// waypointPosters are the accounts Waypoint posts as on f; none on a forge
// with no token, where it posts nothing. A token whose account can't be read
// falls back only to DB-verified bot_findings authors on the same forge (never
// arbitrary authors); unknown accounts still count as a person's. The forge's
// MirrorAccount is always excluded: it is a relay transport, never a Waypoint
// author (WP-2707, audit 5780.6).
func (s *Service) waypointPosters(ctx context.Context, f *Forge) posters {
	var p posters
	if f == nil {
		return p
	}
	p.mirror = strings.TrimSpace(f.MirrorAccount)
	hasToken := f.token != "" || f.botToken != ""
	for _, bot := range []bool{false, true} {
		if (bot && f.botToken == "") || (!bot && f.token == "") {
			continue
		}
		if l := s.tokenLogin(ctx, f, bot); l != "" && !isMirrorAccount(f, l) {
			p.logins = append(p.logins, l)
		}
	}
	if len(p.logins) == 0 && hasToken && f.ID != 0 && s != nil && s.db != nil {
		if rows, err := s.db.R.QueryContext(ctx, `SELECT DISTINCT rc.author FROM review_comments rc
			JOIN pull_requests pr ON pr.id = rc.pr_id
			WHERE pr.forge_id = ? AND rc.finding_id IS NOT NULL AND rc.author != ''
			LIMIT 5`, f.ID); err == nil {
			for rows.Next() {
				var l string
				if rows.Scan(&l) == nil && l != "" && !isMirrorAccount(f, l) {
					p.logins = append(p.logins, l)
				}
			}
			rows.Close()
		}
	}
	return p
}

// withLogin returns a copy of p that also trusts login (unless empty or the
// forge's mirror account).
func (p posters) withLogin(login string) posters {
	l := strings.TrimSpace(login)
	if l == "" || (p.mirror != "" && strings.EqualFold(l, p.mirror)) || p.ours(l) {
		return p
	}
	out := p
	out.logins = append(slices.Clone(p.logins), l)
	return out
}

// withOwnIDs returns a copy of p carrying DB-recorded forge comment IDs that
// Waypoint itself posted (audit 5780.6).
func (p posters) withOwnIDs(ids map[string]bool) posters {
	if len(ids) == 0 {
		return p
	}
	out := p
	out.ids = ids
	return out
}

// ours says whether author is an account Waypoint posts as (and never the
// forge's mirror account).
func (p posters) ours(author string) bool {
	a := strings.TrimSpace(author)
	if a == "" {
		return false
	}
	if p.mirror != "" && strings.EqualFold(a, p.mirror) {
		return false
	}
	return slices.ContainsFunc(p.logins, func(l string) bool { return strings.EqualFold(l, a) })
}

// isOwn reports whether a comment with forge comment ID id and author was
// posted by Waypoint (verified by poster login or DB-recorded own comment ID;
// audit 5780.6).
func (p posters) isOwn(id, author string) bool {
	if p.ours(author) {
		return true
	}
	return id != "" && p.ids[id]
}

// botText says whether a bot wrote body, by its marker (isBotText), and an
// account Waypoint posts as posted it.
func (p posters) botText(author, body string) bool {
	return isBotText(body) && p.ours(author)
}

// waypointText says whether body carries a Waypoint marker (<!-- waypoint)
// AND was posted by one of Waypoint's own non-mirror accounts (WP-2707).
func (p posters) waypointText(author, body string) bool {
	return isWaypointText(body) && p.ours(author)
}

// waypointComment says whether a comment carries a Waypoint marker AND was
// posted by Waypoint (by poster login or DB-recorded own comment ID).
func (p posters) waypointComment(id, author, body string) bool {
	return isWaypointText(body) && p.isOwn(id, author)
}
