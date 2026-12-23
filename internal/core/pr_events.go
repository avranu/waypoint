package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
	stale        bool
}

// tokenLoginKey: one cached login per forge and token kind.
type tokenLoginKey struct {
	forge int64
	bot   bool
}

const tokenLoginSettingPrefix = "forge_token_login:"

func tokenLoginSettingKey(forgeID int64, bot bool) string {
	kind := "own"
	if bot {
		kind = "bot"
	}
	return fmt.Sprintf("%s%d:%s", tokenLoginSettingPrefix, forgeID, kind)
}

func tokenLoginDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:16])
}

// loadTokenLogin reads the last verified forge login persisted for (f.ID, bot)
// if and only if its stored token digest matches token. Never trusts the
// forge's mirror account or a different token's cached login (audit 5799.1).
func (s *Service) loadTokenLogin(ctx context.Context, f *Forge, bot bool, token string) string {
	if s == nil || s.db == nil || s.db.R == nil || f == nil || f.ID == 0 || token == "" {
		return ""
	}
	var raw string
	if err := s.db.R.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key = ?`, tokenLoginSettingKey(f.ID, bot)).Scan(&raw); err != nil {
		return ""
	}
	digest, login, ok := strings.Cut(raw, ":")
	if !ok || digest != tokenLoginDigest(token) {
		return ""
	}
	login = strings.TrimSpace(login)
	if login == "" || isMirrorAccount(f, login) {
		return ""
	}
	return login
}

// saveTokenLogin persists a verified forge login bound to a digest of token so
// server restarts during a transient forge outage still recognize Waypoint's
// real forge account without guessing synthetic authors (audit 5799.1).
func (s *Service) saveTokenLogin(ctx context.Context, f *Forge, bot bool, token, login string) {
	login = strings.TrimSpace(login)
	if s == nil || s.db == nil || s.db.W == nil || f == nil || f.ID == 0 || token == "" || login == "" || isMirrorAccount(f, login) {
		return
	}
	val := tokenLoginDigest(token) + ":" + login
	_, _ = s.db.W.ExecContext(ctx, `INSERT INTO server_settings(key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		tokenLoginSettingKey(f.ID, bot), val)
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
	settingBot := bot && f.botToken != ""
	var prevLogin string
	if v, ok := s.botLogins.Load(key); ok {
		if b := v.(botLogin); b.token == tf.token {
			ttl := 24 * time.Hour
			if b.login == "" || b.stale {
				ttl = time.Hour
			}
			if s.now().Sub(b.at) < ttl {
				return b.login
			}
			prevLogin = b.login
		}
	}
	persisted := ""
	if prevLogin == "" {
		persisted = s.loadTokenLogin(ctx, f, settingBot, tf.token)
		prevLogin = persisted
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
			// transient TokenLogin failures (audit 5780.6, 5799.1).
			s.botLogins.Store(key, botLogin{token: tf.token, login: prevLogin, at: s.now(), stale: prevLogin != ""})
		}
		return prevLogin
	}
	s.botLogins.Store(key, botLogin{token: tf.token, login: login, at: s.now()})
	if login != "" && !isMirrorAccount(f, login) && login != persisted {
		s.saveTokenLogin(ctx, f, settingBot, tf.token, login)
	}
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
// with no token, where it posts nothing. Only verified token logins (in-memory
// or token-hash-bound persisted TokenLogin results) are trusted — never
// synthetic review_comments authors like "waypoint" and never f.MirrorAccount
// (WP-2707, audit 5780.6, 5799.1).
func (s *Service) waypointPosters(ctx context.Context, f *Forge) posters {
	var p posters
	if f == nil {
		return p
	}
	p.mirror = strings.TrimSpace(f.MirrorAccount)
	for _, bot := range []bool{false, true} {
		if (bot && f.botToken == "") || (!bot && f.token == "") {
			continue
		}
		if l := s.tokenLogin(ctx, f, bot); l != "" && !isMirrorAccount(f, l) && !p.ours(l) {
			p.logins = append(p.logins, l)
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
