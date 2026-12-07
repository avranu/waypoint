package core

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// Keep-warm evidence (WP-1000, WP-ADR95). Each keep-warm decision is kept
// in warm_decisions with the kind of wait it named (its class), and the
// hooks fill in what became of the session: its next real prompt, or its
// end (a /clear, an exit) before one. Whether a person or a session's own
// work comes back to it doesn't depend on whether it was pinged, so every
// decision of a class, cooled ones too, says how often a ping or a
// compaction would have paid for it.
//
// A ping pays when the session's next prompt comes within the hour it buys:
// it reads the context once (cache read) and saves rewriting it cold (1-hour
// cache write). A compaction pays when the session is used again at all: it
// reads the context and writes a summary (output), and saves rewriting the
// context less what the compaction keeps. So a ping needs a share of read /
// (write − read) of its class's sessions used within the hour, and a
// compaction of C tokens (read·C + output·warmCompactOut) / (write·(C −
// keeps)) used again at all. Both ping and compaction verdicts use the 90%
// one-sided Wilson lower bound over warmEvidenceDays (28 days) alongside a
// warmRecentDays (7-day) recency guard. With fewer than warmEvidenceMin (10)
// decisions, decideWarm's rules stand except that contexts too small to break
// even even at 100% reuse (and not over the context limit) are not compacted.
const (
	warmEvidenceDays = 28
	// warmRecentDays is the short window checked alongside warmEvidenceDays so
	// a sudden collapse in reuse turns off pings or compactions within days
	// instead of waiting weeks for old hits to age out (WP-1183).
	warmRecentDays  = 7
	warmEvidenceMin = 10
	// warmConfidenceZ is the one-sided Wilson score z (90% confidence) required
	// before a class's observed 1h reuse counts as provably above ping break-even.
	warmConfidenceZ = 1.28
	// warmOpenAfter: a decision this old with no prompt or end since counts
	// as one the session wasn't used again after.
	warmOpenAfter = 3 * 24 * time.Hour
	// warmCompactKeeps is the fallback context a compaction leaves when
	// fact_compactions has fewer than warmEvidenceMin manual compactions;
	// measuredCompactKeeps replaces it with the user's actual median post_tokens.
	warmCompactKeeps    = 36_000
	warmCompactKeepsMin = 15_000
	warmCompactKeepsMax = 150_000
	// warmCompactOut is the estimated output tokens of a compaction summary;
	// fact_compactions records no output tokens, so this stays an unmeasured estimate.
	warmCompactOut = 8_000
)

// Warm classes: the kind of wait a keep-warm decision named.
const (
	warmClassPaused       = "paused"
	warmClassClearable    = "clearable"
	warmClassWork         = "work"
	warmClassReview       = "review"
	warmClassWorkCap      = "work_cap"
	warmClassUnattended   = "unattended"
	warmClassRequests     = "requests"
	warmClassRequestsAway = "requests_away"
	warmClassRequestsCap  = "requests_cap"
	warmClassChat         = "chat"
	warmClassChatCap      = "chat_cap"
	warmClassFinished     = "finished"
	warmClassUnmerged     = "unmerged"
	warmClassOther        = "other"
)

// warmAction is how warm_decisions names a decision's action.
func warmAction(d warmRecord) string {
	switch {
	case d.News:
		return "news"
	case d.State == warmPinged:
		return "ping"
	case d.State == warmCompacting:
		return "compact"
	}
	return "cool"
}

// noteWarmDecision keeps a decision as evidence (in recordWarm's write).
func (s *Service) noteWarmDecision(ctx context.Context, t *tx, sessionID, userID, at int64, d warmRecord) error {
	if d.Class == "" {
		return nil
	}
	rule := ""
	if d.Rule != "" {
		rule = warmAction(warmRecord{State: d.Rule})
	}
	_, err := t.ExecContext(ctx, `INSERT INTO warm_decisions (session_id, user_id, decided_at, action, rule, class, model, context_tokens) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		sessionID, userID, at, warmAction(d), rule, d.Class, d.Model, d.Context)
	return err
}

// warmUsed: a real prompt started a turn; the session's open decisions were
// followed by a use.
func warmUsed(ctx context.Context, t *tx, sessionID, at int64) error {
	_, err := t.ExecContext(ctx, `UPDATE warm_decisions SET next_at = ? WHERE session_id = ? AND next_at IS NULL AND ended_at IS NULL`, at, sessionID)
	return err
}

// warmEnded: the session ended (a /clear, an exit) with decisions open: it
// wasn't used again after them.
func warmEnded(ctx context.Context, t *tx, sessionID, at int64, reason string) error {
	_, err := t.ExecContext(ctx, `UPDATE warm_decisions SET ended_at = ?, end_reason = ? WHERE session_id = ? AND next_at IS NULL AND ended_at IS NULL`,
		at, excerpt(reason, 40), sessionID)
	return err
}

// warmWeights are a model's prices as multiples of its input price.
type warmWeights struct {
	Read, Write, Output float64 // cache read, 1-hour cache write, output
}

// defaultWarmWeights: Anthropic's ratios, for a model with no price.
var defaultWarmWeights = warmWeights{Read: 0.1, Write: 2, Output: 5}

func weightsOf(p ModelPrice, ok bool) warmWeights {
	if !ok || p.Input <= 0 || p.CacheRead <= 0 || p.CacheWrite1h <= p.CacheRead || p.Output <= 0 {
		return defaultWarmWeights
	}
	return warmWeights{Read: p.CacheRead / p.Input, Write: p.CacheWrite1h / p.Input, Output: p.Output / p.Input}
}

func (s *Service) warmWeightsFor(ctx context.Context, model string) warmWeights {
	book, _, err := s.loadPrices(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "prices for keep-warm", "err", err)
		return defaultWarmWeights
	}
	return weightsOf(book.find(model))
}

// pingNeeds is the share of sessions used within the hour at which a ping
// pays for itself.
func (w warmWeights) pingNeeds() float64 {
	return w.Read / (w.Write - w.Read)
}

// compactNeeds is the share of sessions used again at which compacting
// ctxTokens of context pays for itself (above 1: never).
func (w warmWeights) compactNeeds(ctxTokens int64) float64 {
	return w.compactNeedsWith(ctxTokens, warmCompactKeeps, warmCompactOut)
}

func (w warmWeights) compactNeedsWith(ctxTokens, keeps, out int64) float64 {
	saved := float64(ctxTokens - keeps)
	if saved <= 0 {
		return math.Inf(1)
	}
	return (w.Read*float64(ctxTokens) + w.Output*float64(out)) / (w.Write * saved)
}

// compactFrom is the context from which a compaction pays at a use rate
// (0: at no size).
func (w warmWeights) compactFrom(rate float64) int64 {
	return w.compactFromWith(rate, warmCompactKeeps, warmCompactOut)
}

func (w warmWeights) compactFromWith(rate float64, keeps, out int64) int64 {
	d := rate*w.Write - w.Read
	if d <= 0 {
		return 0
	}
	return int64(math.Ceil((rate*w.Write*float64(keeps) + w.Output*float64(out)) / d))
}

// warmWilsonLower is the lower bound of a one-sided Wilson score interval at z,
// so marginal or single-hit samples don't count as provably above break-even.
func warmWilsonLower(k, n int, z float64) float64 {
	if n <= 0 || k <= 0 {
		return 0
	}
	nf := float64(n)
	p := float64(k) / nf
	z2 := z * z
	denom := 1 + z2/nf
	center := p + z2/(2*nf)
	margin := z * math.Sqrt((p*(1-p)+z2/(4*nf))/nf)
	if v := (center - margin) / denom; v > 0 {
		return v
	}
	return 0
}

// measuredCompactKeeps returns the median post-compaction context size from
// recent manual compactions in fact_compactions (for userID, or all users when
// userID == 0), and whether that figure came from measured rows rather than the
// warmCompactKeeps fallback. Read errors are logged and fall back cleanly.
func (s *Service) measuredCompactKeeps(ctx context.Context, userID int64) (int64, bool) {
	since := s.nowMS() - warmEvidenceDays*24*time.Hour.Milliseconds()
	q := `SELECT post_tokens FROM fact_compactions WHERE user_id = ? AND trigger = 'manual' AND post_tokens > 0 AND at >= ? ORDER BY at DESC LIMIT 200`
	args := []any{userID, since}
	if userID == 0 {
		q = `SELECT post_tokens FROM fact_compactions WHERE trigger = 'manual' AND post_tokens > 0 AND at >= ? ORDER BY at DESC LIMIT 200`
		args = []any{since}
	}
	rows, err := s.db.R.QueryContext(ctx, q, args...)
	if err != nil {
		s.log.WarnContext(ctx, "measured compact keeps: query", "user", userID, "err", err)
		return warmCompactKeeps, false
	}
	defer rows.Close()
	var vals []int64
	for rows.Next() {
		var v int64
		if err := rows.Scan(&v); err != nil {
			s.log.WarnContext(ctx, "measured compact keeps: scan", "user", userID, "err", err)
			return warmCompactKeeps, false
		}
		if v > 0 {
			vals = append(vals, v)
		}
	}
	if err := rows.Err(); err != nil {
		s.log.WarnContext(ctx, "measured compact keeps: rows", "user", userID, "err", err)
		return warmCompactKeeps, false
	}
	if len(vals) < warmEvidenceMin {
		return warmCompactKeeps, false
	}
	sort.Slice(vals, func(i, j int) bool { return vals[i] < vals[j] })
	med := vals[len(vals)/2]
	if med < warmCompactKeepsMin {
		return warmCompactKeepsMin, true
	}
	if med > warmCompactKeepsMax {
		return warmCompactKeepsMax, true
	}
	return med, true
}

// reviewCompactThresholdFor computes the minimum context tokens at which
// compacting a session for an adversarial review is cost-effective given model
// weights and measured post-compaction context size.
func reviewCompactThresholdFor(w warmWeights, keeps int64) int64 {
	floor := max(int64(DefaultReviewCompactMin), keeps+reviewCompactMinDrop)
	if be := w.compactFromWith(1, keeps, warmCompactOut); be > floor {
		floor = be
	}
	return floor
}

// reviewCompactThreshold is reviewCompactThresholdFor using the user's measured
// compaction size and the model's price weights.
func (s *Service) reviewCompactThreshold(ctx context.Context, userID int64, model string) int64 {
	keeps, _ := s.measuredCompactKeeps(ctx, userID)
	return reviewCompactThresholdFor(s.warmWeightsFor(ctx, model), keeps)
}

// warmEvidence is what a class's past decisions say.
type warmEvidence struct {
	// Soon of SoonOf: used again within the hour a ping buys, of the
	// decisions at least that old.
	Soon, SoonOf int
	// Later of LaterOf: used again at all, of the decisions whose outcome
	// is known (or that have waited warmOpenAfter).
	Later, LaterOf int
}

func warmShare(n, of int) float64 {
	if of == 0 {
		return 0
	}
	return float64(n) / float64(of)
}

// warmEvidenceSQL counts a set of decisions; ? are now − cacheWarm, the
// hour, and now − warmOpenAfter. News released early doesn't count: it
// starts the next turn itself.
const warmEvidenceSQL = `coalesce(sum(decided_at <= ?), 0),
	coalesce(sum(decided_at <= ? AND next_at IS NOT NULL AND next_at - decided_at <= ?), 0),
	coalesce(sum(next_at IS NOT NULL OR ended_at IS NOT NULL OR decided_at <= ?), 0),
	coalesce(sum(next_at IS NOT NULL), 0)`

func (s *Service) warmEvidenceArgs() []any {
	now := s.nowMS()
	soon := now - cacheWarm.Milliseconds()
	return []any{soon, soon, cacheWarm.Milliseconds(), now - warmOpenAfter.Milliseconds()}
}

// warmEvidenceFor counts the person's decisions of a class over days.
func (s *Service) warmEvidenceForDays(ctx context.Context, userID int64, class string, days int) (warmEvidence, error) {
	var ev warmEvidence
	args := append(s.warmEvidenceArgs(), userID, class, s.nowMS()-int64(days)*24*time.Hour.Milliseconds())
	err := s.db.R.QueryRowContext(ctx, `SELECT `+warmEvidenceSQL+` FROM warm_decisions WHERE user_id = ? AND class = ? AND decided_at >= ? AND action != 'news'`,
		args...).Scan(&ev.SoonOf, &ev.Soon, &ev.LaterOf, &ev.Later)
	return ev, err
}

// warmEvidenceFor counts the person's decisions of a class over warmEvidenceDays.
func (s *Service) warmEvidenceFor(ctx context.Context, userID int64, class string) (warmEvidence, error) {
	return s.warmEvidenceForDays(ctx, userID, class, warmEvidenceDays)
}

// warmPingVerdict decides whether a class's evidence proves pings pay:
// requires both a 90% Wilson lower bound above pingNeeds over the full window
// and (when the recent 7-day window has enough decisions) a recent share at
// least pingNeeds, so a sudden collapse in reuse stops pings within days.
func warmPingVerdict(ev, recent warmEvidence, w warmWeights) (known, pays bool, used, of, days int) {
	if ev.SoonOf < warmEvidenceMin {
		return false, false, 0, 0, 0
	}
	need := w.pingNeeds()
	if recent.SoonOf >= warmEvidenceMin && warmShare(recent.Soon, recent.SoonOf) < need {
		return true, false, recent.Soon, recent.SoonOf, warmRecentDays
	}
	if warmWilsonLower(ev.Soon, ev.SoonOf, warmConfidenceZ) < need {
		return true, false, ev.Soon, ev.SoonOf, warmEvidenceDays
	}
	return true, true, ev.Soon, ev.SoonOf, warmEvidenceDays
}

// warmCompactRate returns the conservative used-again rate for a class using
// the 90% one-sided Wilson lower bound (matching warmPingVerdict): the lesser
// of the full window and (when it has enough decisions) the recent 7-day
// window, so marginal samples and sudden drops in reuse adapt within days.
func warmCompactRate(ev, recent warmEvidence) (known bool, rate float64, used, of, days int) {
	if ev.LaterOf < warmEvidenceMin {
		return false, 0, 0, 0, 0
	}
	rate, used, of, days = warmWilsonLower(ev.Later, ev.LaterOf, warmConfidenceZ), ev.Later, ev.LaterOf, warmEvidenceDays
	if recent.LaterOf >= warmEvidenceMin {
		if r := warmWilsonLower(recent.Later, recent.LaterOf, warmConfidenceZ); r < rate {
			return true, r, recent.Later, recent.LaterOf, warmRecentDays
		}
	}
	return true, rate, used, of, days
}

// stripCompactClause removes affirmative compaction phrasing before appending
// a "let cool, not compacted" reason so the timeline never contradicts itself.
func stripCompactClause(why string) string {
	return strings.ReplaceAll(why, ", so compacted before its cache cools", "")
}

// weighWarm checks the rule's ping or compaction against its class's
// evidence: a ping that doesn't pay becomes a compaction, and a compaction
// that doesn't pay falls back to a ping when provably profitable for a small
// warm wait, or otherwise lets the cache cool.
func (s *Service) weighWarm(ctx context.Context, userID int64, w warmWeights, keeps int64, f warmFacts, c warmChoice) warmChoice {
	if c.Action == warmCool || c.Class == "" {
		return c
	}
	ev, err := s.warmEvidenceFor(ctx, userID, c.Class)
	if err != nil {
		// No evidence: pings stay as the rule chose them, but the size checks
		// below need none, so a too-small compaction still cools.
		s.log.WarnContext(ctx, "keep-warm evidence", "user", userID, "err", err)
		ev = warmEvidence{}
	}
	recent, err := s.warmEvidenceForDays(ctx, userID, c.Class, warmRecentDays)
	if err != nil {
		s.log.WarnContext(ctx, "keep-warm recent evidence", "user", userID, "err", err)
	}
	ctxTokens := f.ContextTokens
	limit := f.Limit
	if limit <= 0 {
		limit = compactAbove
	}
	overLimit := ctxTokens >= limit
	canFallbackPing := c.Warm && f.Pings == 0 && !f.CompactInstead && ctxTokens < pingBelow
	pingKnown, pingPays, pUsed, pOf, pDays := warmPingVerdict(ev, recent, w)
	if c.Action == warmPinged {
		if !pingKnown || pingPays {
			return c
		}
		c.Action = warmCompacting
		canFallbackPing = false
		c.Why += fmt.Sprintf("; compacted instead of a ping: in %d days %d of %d such waits were used within the hour (a ping pays from %s)",
			pDays, pUsed, pOf, pctText(w.pingNeeds()))
	}
	need := w.compactNeedsWith(ctxTokens, keeps, warmCompactOut)
	reviewFloor := reviewCompactThresholdFor(w, keeps)
	tooSmall := !overLimit && ctxTokens > 0 && (need > 1 || (c.Class == warmClassReview && ctxTokens < reviewFloor))
	if tooSmall {
		if canFallbackPing && pingKnown && pingPays {
			why, _, _ := strings.Cut(c.Why, "; compacted instead")
			return warmChoice{
				Action: warmPinged,
				Why:    fmt.Sprintf("%s; pinged instead of compacting: %dk is too small to compact (compaction leaves ~%dk) and pings pay (%d of %d used within the hour)", why, ctxTokens/1000, keeps/1000, pUsed, pOf),
				Warm:   true,
				Class:  c.Class,
			}
		}
		c.Action, c.Warm = warmCool, false
		c.Why = stripCompactClause(c.Why) + fmt.Sprintf("; let cool, not compacted: %dk is too small for compaction to pay (leaves ~%dk)", ctxTokens/1000, keeps/1000)
		return c
	}
	cKnown, cRate, cUsed, cOf, cDays := warmCompactRate(ev, recent)
	if !cKnown {
		return c
	}
	if cRate < need {
		if canFallbackPing && pingKnown && pingPays {
			why, _, _ := strings.Cut(c.Why, "; compacted instead")
			from := "at no size"
			if n := w.compactFromWith(cRate, keeps, warmCompactOut); n > 0 {
				from = fmt.Sprintf("from %dk of context", n/1000)
			}
			return warmChoice{
				Action: warmPinged,
				Why:    fmt.Sprintf("%s; pinged instead of compacting: in %d days %d of %d were used again (compaction pays %s), while pings pay (%d of %d within the hour)", why, cDays, cUsed, cOf, from, pUsed, pOf),
				Warm:   true,
				Class:  c.Class,
			}
		}
		c.Action, c.Warm = warmCool, false
		from := "at no size"
		if n := w.compactFromWith(cRate, keeps, warmCompactOut); n > 0 {
			from = fmt.Sprintf("from %dk of context", n/1000)
		}
		c.Why = stripCompactClause(c.Why) + fmt.Sprintf("; let cool, not compacted: in %d days %d of %d such waits were used again (a compaction pays %s)",
			cDays, cUsed, cOf, from)
	}
	return c
}

// pctText: 2.6%, 35%.
func pctText(x float64) string {
	if x < 0.1 {
		return fmt.Sprintf("%.1f%%", x*100)
	}
	return fmt.Sprintf("%.0f%%", x*100)
}

// WarmReport is what keep-warm decided and what became of the sessions,
// per class, with the shares a ping and a compaction need (WP-1000).
type WarmReport struct {
	Who   string `json:"who"`
	Days  int    `json:"days"`
	Model string `json:"model"` // whose prices the shares use: the most decided-for model
	// PingNeeds: a ping pays when at least this share of a class's
	// sessions is used within the hour.
	PingNeeds float64 `json:"ping_needs"`
	// CompactKeeps and CompactOut are the compaction's assumed or measured
	// figures; CompactKeepsMeasured is true when CompactKeeps came from
	// fact_compactions rather than the default fallback.
	CompactKeeps         int               `json:"compact_keeps"`
	CompactKeepsMeasured bool              `json:"compact_keeps_measured,omitempty"`
	CompactOut           int               `json:"compact_out"`
	MinSample            int               `json:"min_sample"`
	Classes              []WarmClassFigure `json:"classes"`
}

// WarmClassFigure is one class's decisions and outcomes.
type WarmClassFigure struct {
	Class     string `json:"class"`
	Decisions int    `json:"decisions"`
	Pings     int    `json:"pings"`
	Compacts  int    `json:"compactions"`
	Cools     int    `json:"cools"`
	News      int    `json:"news"`
	// Changed: decisions where the evidence changed the rule's action.
	Changed int `json:"changed"`
	// The evidence, as weighWarm counts it (news aside): used within the
	// hour of decisions at least that old, used again at all of those
	// whose outcome is known.
	Soon    int `json:"used_within_hour"`
	SoonOf  int `json:"used_within_hour_of"`
	Later   int `json:"used_again"`
	LaterOf int `json:"used_again_of"`
	Cleared int `json:"cleared"` // ended by /clear before being used again
	Ended   int `json:"ended"`   // ended otherwise
	Open    int `json:"open"`
	// PingPays, CompactFrom: what the evidence makes of this class now
	// (nil, 0 with fewer than MinSample decisions: the rules stand).
	// CompactFrom -1 means at no size.
	PingPays    *bool `json:"ping_pays,omitempty"`
	CompactFrom int64 `json:"compact_from,omitempty"`
}

// WarmDecisions reports keep-warm decisions and outcomes.
func (s *Service) WarmDecisions(ctx context.Context, actor *Actor, q UsageQuery) (*WarmReport, error) {
	uids, everyone, label, err := s.usageWho(ctx, actor, q.User)
	if err != nil {
		return nil, err
	}
	if q.Days <= 0 {
		q.Days = warmEvidenceDays
	}
	q.Days = min(q.Days, 365)
	who, whoArgs := "1", []any{}
	var keepsUser int64
	if !everyone {
		who, whoArgs = "user_id = ?", []any{uids[0]}
		keepsUser = uids[0]
	}
	since := s.nowMS() - int64(q.Days)*24*time.Hour.Milliseconds()
	where := who + " AND decided_at >= ?"
	args := append(whoArgs, since)
	keeps, measured := s.measuredCompactKeeps(ctx, keepsUser)
	rep := &WarmReport{Who: label, Days: q.Days, CompactKeeps: int(keeps), CompactKeepsMeasured: measured, CompactOut: warmCompactOut, MinSample: warmEvidenceMin, Classes: []WarmClassFigure{}}
	// #nosec G202 -- where is built from fixed conditions; values are bound
	_ = s.db.R.QueryRowContext(ctx, `SELECT model FROM warm_decisions WHERE `+where+` AND model != '' GROUP BY model ORDER BY count(*) DESC LIMIT 1`, args...).Scan(&rep.Model)
	w := s.warmWeightsFor(ctx, rep.Model)
	rep.PingNeeds = w.pingNeeds()
	// #nosec G202 -- where is built from fixed conditions; values are bound
	rows, err := s.db.R.QueryContext(ctx, `SELECT class, count(*), coalesce(sum(action = 'ping'), 0), coalesce(sum(action = 'compact'), 0), coalesce(sum(action = 'cool'), 0),
		coalesce(sum(action = 'news'), 0), coalesce(sum(rule != ''), 0),
		coalesce(sum(action != 'news' AND next_at IS NULL AND end_reason = 'clear'), 0), coalesce(sum(action != 'news' AND next_at IS NULL AND ended_at IS NOT NULL AND end_reason != 'clear'), 0),
		coalesce(sum(action != 'news' AND next_at IS NULL AND ended_at IS NULL), 0)
		FROM warm_decisions WHERE `+where+` GROUP BY class`, args...)
	if err != nil {
		return nil, err
	}
	byClass := map[string]*WarmClassFigure{}
	for rows.Next() {
		f := &WarmClassFigure{}
		if err := rows.Scan(&f.Class, &f.Decisions, &f.Pings, &f.Compacts, &f.Cools, &f.News, &f.Changed, &f.Cleared, &f.Ended, &f.Open); err != nil {
			rows.Close()
			return nil, err
		}
		byClass[f.Class] = f
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// #nosec G202 -- where is built from fixed conditions; values are bound
	rows, err = s.db.R.QueryContext(ctx, `SELECT class, `+warmEvidenceSQL+` FROM warm_decisions WHERE `+where+` AND action != 'news' GROUP BY class`,
		append(s.warmEvidenceArgs(), args...)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var class string
		var ev warmEvidence
		if err := rows.Scan(&class, &ev.SoonOf, &ev.Soon, &ev.LaterOf, &ev.Later); err != nil {
			rows.Close()
			return nil, err
		}
		if f := byClass[class]; f != nil {
			f.Soon, f.SoonOf, f.Later, f.LaterOf = ev.Soon, ev.SoonOf, ev.Later, ev.LaterOf
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	recentByClass := map[string]warmEvidence{}
	if q.Days > warmRecentDays {
		recentSince := s.nowMS() - warmRecentDays*24*time.Hour.Milliseconds()
		recentArgs := append(append([]any{}, whoArgs...), recentSince)
		// #nosec G202 -- where is built from fixed conditions; values are bound
		rrows, err := s.db.R.QueryContext(ctx, `SELECT class, `+warmEvidenceSQL+` FROM warm_decisions WHERE `+where+` AND action != 'news' GROUP BY class`,
			append(s.warmEvidenceArgs(), recentArgs...)...)
		if err != nil {
			return nil, err
		}
		for rrows.Next() {
			var class string
			var ev warmEvidence
			if err := rrows.Scan(&class, &ev.SoonOf, &ev.Soon, &ev.LaterOf, &ev.Later); err != nil {
				rrows.Close()
				return nil, err
			}
			recentByClass[class] = ev
		}
		rrows.Close()
		if err := rrows.Err(); err != nil {
			return nil, err
		}
	}
	for _, f := range byClass {
		ev := warmEvidence{Soon: f.Soon, SoonOf: f.SoonOf, Later: f.Later, LaterOf: f.LaterOf}
		recent := recentByClass[f.Class]
		if known, pays, _, _, _ := warmPingVerdict(ev, recent, w); known {
			f.PingPays = &pays
		}
		if known, rate, _, _, _ := warmCompactRate(ev, recent); known {
			if f.CompactFrom = w.compactFromWith(rate, keeps, warmCompactOut); f.CompactFrom == 0 {
				f.CompactFrom = -1
			}
		}
		rep.Classes = append(rep.Classes, *f)
	}
	sort.Slice(rep.Classes, func(i, j int) bool {
		a, b := rep.Classes[i], rep.Classes[j]
		if a.Decisions != b.Decisions {
			return a.Decisions > b.Decisions
		}
		return a.Class < b.Class
	})
	return rep, nil
}
