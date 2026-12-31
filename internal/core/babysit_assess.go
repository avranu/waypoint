package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/needsperson"
	"git.jmann.me/claude/waypoint/internal/core/prchurn"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// The round ladder (WP-439, WP-ADR55, WP-2394): rounds start on the babysit's
// model; a round that didn't settle its head, the first repeat or caused
// finding, or a pushed fix that didn't clear its check goes to the strong rung
// (the babysit's model with the history); when that doesn't settle it either,
// or rounds stop making progress, the assessor (Antigravity with Gemini 4 Neon
// at high effort, fresh, with the task's intent and every round) takes it; and
// when the assessor didn't settle it, the pull request leaves the merge line.
//
// Who hears about that is the assessor's judgment, not a rule's (WP-930,
// WP-ADR107). Its owner is asked only when the assessor ends with a question
// and its reason no agent can settle it. Anything else rests: nobody is
// asked, and it is tried again when what it rests over changes, or after a
// time that grows only while nothing does. The round after a rest is the
// assessor's again, told what happened since, with the same ways to end.
// Nothing gives up: the only resting states are merged, stopped by someone,
// and waiting on a person's question.
const (
	// babysitStallBudget is how many rounds that made no progress (a
	// repeat, a finding on the last round's change, nothing pushed) run
	// before the assessor; rounds with new work don't count.
	babysitStallBudget = 3
	// babysitMaxAssessors is how many assessor rounds run between two of a
	// person's answers.
	babysitMaxAssessors = 3
	assessorEffort      = babysitEffort
	assessorJobTimeout  = 90 * 60
	// parkWait starts the wait of a babysit parked for a person's answer.
	parkWait = "waiting for a person's answer: "
	// parkRequestKey keys the question a parked babysit asks:
	// auto:babysit-park:<babysit>:<round>.
	parkRequestKey = "auto:babysit-park:"
	// restWait starts the wait of a babysit resting out of the merge line
	// with nobody asked (WP-930).
	restWait = "resting out of the merge line: "
	// restFirst is a rest over something new; one over what the rest before
	// it was over is twice as long as that one, up to restMax.
	restFirst = time.Hour
	restMax   = 24 * time.Hour
)

type rung int

const (
	rungBase rung = iota
	rungStrong
	rungAssessor
	rungPark
)

// roundPlan is who takes a round, and why the ones before didn't settle it.
type roundPlan struct {
	rung rung
	prev *BabysitRound
	why  string
}

// sinceAnswer are the rounds after the last one a person answered: an
// answer starts the assessor's budget again.
func sinceAnswer(b *Babysit) []BabysitRound {
	for i := len(b.Rounds) - 1; i >= 0; i-- {
		if b.Rounds[i].Reply != "" {
			return b.Rounds[i+1:]
		}
	}
	return b.Rounds
}

// lastRound is the babysit's latest round (nil before the first).
func lastRound(b *Babysit) *BabysitRound {
	if n := len(b.Rounds); n > 0 {
		return &b.Rounds[n-1]
	}
	return nil
}

// roundIsBaseOnly reports whether a round's work consisted solely of checks
// already failing on the base branch (RoundBase).
func roundIsBaseOnly(r BabysitRound) bool {
	if r.Conflict || r.ChurnHold || len(r.Comments) > 0 || len(r.Findings) > 0 {
		return false
	}
	if len(r.Ledger) > 0 {
		for _, e := range r.Ledger {
			if e.Kind != "check" || e.Class != RoundBase {
				return false
			}
		}
		return true
	}
	return r.WorkClass == RoundBase
}

// stalled counts the rounds since the last assessor round or answer that
// made no progress: the same point again, a point on the last round's own
// change, or nothing pushed (excluding nothing-pushed rounds whose work was
// solely RoundBase).
func stalled(b *Babysit) int {
	n := 0
	for i := len(b.Rounds) - 1; i >= 0; i-- {
		r := b.Rounds[i]
		if r.Assessor || r.Reply != "" {
			break
		}
		if r.Class == RoundNothingPushed && roundIsBaseOnly(r) {
			continue
		}
		if r.Class == RoundRepeat || r.Class == RoundCaused || r.Class == RoundNothingPushed {
			n++
		}
	}
	return n
}

// planRound picks a round's rung before its work packet is read. stuck: the
// head had its round and what that left still needs work.
func planRound(b *Babysit, head string, stuck bool, worst string, worstN int, what string) roundPlan {
	if r := lastRound(b); r != nil && r.Reply != "" {
		if !r.RestUntil.IsZero() {
			return roundPlan{rung: rungAssessor, why: "it rested out of the merge line and its rest is over"}
		}
		return roundPlan{rung: rungAssessor, why: "a person answered the question it was waiting on"}
	}
	since := sinceAnswer(b)
	onHead := func(f func(BabysitRound) bool) bool {
		return slices.ContainsFunc(since, func(r BabysitRound) bool { return sameSHA(r.SHA, head) && f(r) })
	}
	var plan roundPlan
	switch {
	case stuck && len(b.Rounds) > 0:
		last := b.Rounds[len(b.Rounds)-1]
		why := fmt.Sprintf("round %d (%s) left %s on %s", last.N, cmp(last.Outcome, "no outcome"), what, short(head))
		if onHead(func(r BabysitRound) bool { return roundIsStrong(r) || r.Assessor }) {
			plan = roundPlan{rung: rungAssessor, why: why}
		} else {
			plan = roundPlan{rung: rungStrong, prev: &last}
		}
	case worstN >= 2 && !strongerTried(b, worst):
		if prev := pushedFixFor(b, worst); prev != nil {
			plan = roundPlan{rung: rungStrong, prev: prev}
		}
	}
	if plan.rung == rungAssessor {
		return plan
	}
	switch {
	case b.Round >= b.MaxRounds:
		return roundPlan{rung: rungAssessor, why: fmt.Sprintf("%d round%s, the most a babysit runs, and still %s", b.Round, plural(b.Round), what)}
	case worstN >= b.MaxRepeats && plan.rung != rungStrong:
		return roundPlan{rung: rungAssessor, why: fmt.Sprintf("%s failed %d rounds in a row", worst, worstN)}
	case stalled(b) >= babysitStallBudget:
		return roundPlan{rung: rungAssessor, why: fmt.Sprintf("%d rounds made no progress (the same point again, a point on the last round's own change, or nothing pushed)", stalled(b))}
	}
	return plan
}

// escalateForChurn promotes any routine babysitting round directly to a fresh
// high-effort Assessor round when deterministic Layer 1 PR churn holds are
// active (WP-2232, WP-ADR170), even when external pushes bypassed b.Rounds or
// stalled(b) saw new counterexample SHAs as forward progress.
func escalateForChurn(plan roundPlan, st *PRChurnStatus) roundPlan {
	if plan.rung >= rungAssessor || st == nil || !st.HoldActive || !st.Report.Tripped {
		return plan
	}
	return roundPlan{
		rung: rungAssessor,
		why:  fmt.Sprintf("PR churn hold tripped: %s", strings.Join(st.Report.Reasons, "; ")),
	}
}

// raiseForLedger moves a round up the ladder once its ledger is known: the
// first repeat or caused finding goes to the strong rung; a repeat of what the
// strong rung fixed goes to the assessor; a repeat of what the assessor fixed
// parks.
func raiseForLedger(b *Babysit, plan roundPlan, round *BabysitRound) roundPlan {
	if plan.rung == rungPark {
		return plan
	}
	for _, e := range round.Ledger {
		if e.Class != RoundRepeat && e.Class != RoundCaused {
			continue
		}
		var fixer *BabysitRound
		if e.Class == RoundRepeat {
			for i := range b.Rounds {
				if b.Rounds[i].N == e.Round {
					fixer = &b.Rounds[i]
				}
			}
		}
		switch {
		case fixer != nil && fixer.Assessor && !answeredSince(b, fixer.N):
			return roundPlan{rung: rungPark, why: fmt.Sprintf("%s came back after the assessor's fix in round %d", ledgerWhat(e), fixer.N)}
		case fixer != nil && roundIsStrong(*fixer) && plan.rung < rungAssessor:
			plan = roundPlan{rung: rungAssessor, why: fmt.Sprintf("%s came back after the strong rung's fix in round %d", ledgerWhat(e), fixer.N)}
		case plan.rung < rungStrong:
			plan.rung = rungStrong
		}
	}
	return plan
}

// heldLook is what the ledger made of a round that couldn't go yet: what the
// round was for, when that was read, and the assessor plan the ledger raised
// it to (nil: it stays on the CLI it was planned for).
type heldLook struct {
	work   string
	at     time.Time
	raised *roundPlan
}

// heldLookFor is how long a heldLook holds. Classifying reads files from the
// forge and the sweep runs every minute, while a usage limit can last days.
const heldLookFor = 15 * time.Minute

// heldWork names the work of a round planned on a rung, as a heldLook keeps it.
func heldWork(b *Babysit, pr *PullRequest, round *BabysitRound, planned rung) string {
	return fmt.Sprintf("%d %d %d %s %t %q %q %q", b.ID, round.N, planned, pr.HeadSHA, round.Conflict, round.Checks, round.Comments, round.Findings)
}

// raiseWhileHeld is raiseForLedger for a round its planned CLI can't take now
// (a usage limit, a Claude quota hold, no runner ready), before anything waits
// on that CLI or picks an owner by it: the ledger may send the round to the
// assessor, which runs on another CLI, or park it, and neither has that CLI to
// wait for. A round that can go now, or that a fault holds on every CLI, is
// left to dispatchRound, unless a heldLook (its own or dispatchRound's) already
// says the ledger raises it. A park isn't kept: it ends the wait, and a
// person's answer changes what the ledger says.
func (s *Service) raiseWhileHeld(ctx context.Context, b *Babysit, pr *PullRequest, round *BabysitRound, plan roundPlan) roundPlan {
	// Only the fix of a strong or an assessor round coming back changes the
	// CLI or parks (raiseForLedger).
	if plan.rung == rungPark || !slices.ContainsFunc(b.Rounds, func(r BabysitRound) bool {
		return r.Pushed && (r.Assessor || roundIsStrong(r) && plan.rung < rungAssessor)
	}) || s.faultWait(ctx, b) != "" {
		return plan
	}
	work := heldWork(b, pr, round, plan.rung)
	if v, ok := s.heldLooked.Load(pr.ID); ok {
		if l := v.(heldLook); l.work == work && s.now().Sub(l.at) < heldLookFor {
			if l.raised != nil {
				return *l.raised
			}
			return plan
		}
	}
	cli := roundCLI(plan.rung)
	runners, err := s.ownerRunners(ctx, b.ownerID)
	if err != nil {
		s.log.WarnContext(ctx, "read runners to classify a held round", "pr", pr.ID, "owner", b.ownerID, "err", err)
		return plan
	}
	if slices.ContainsFunc(runners, cliReady(cli)) && s.limitWaitFor(ctx, b, cli, "") == "" &&
		(cli != claudeCLI || s.babysitHeld(ctx, b, pr) == nil) {
		return plan
	}
	var packet *PRTodo
	if plan.rung == rungAssessor {
		packet, err = s.assessorPacket(ctx, pr)
	} else {
		packet, err = s.workPacket(ctx, SystemActor(), pr, false)
	}
	if err != nil {
		s.log.WarnContext(ctx, "read the work packet to classify a held round", "pr", pr.ID, "err", err)
		return plan
	}
	s.classifyLiveRound(ctx, b, pr, packet, round)
	raised := raiseForLedger(b, plan, round)
	if raised.rung == rungPark {
		return raised
	}
	look := heldLook{work: work, at: s.now()}
	if roundCLI(raised.rung) != cli {
		look.raised, plan = &raised, raised
	}
	s.heldLooked.Store(pr.ID, look)
	return plan
}

// answeredSince: a person answered on or after round n.
func answeredSince(b *Babysit, n int) bool {
	return slices.ContainsFunc(b.Rounds, func(r BabysitRound) bool { return r.N >= n && r.Reply != "" })
}

// assessorBlocked says why the assessor may not take a round, so the pull
// request parks instead ("" when it may): one assessor round per head and
// per unresolved item, at most babysitMaxAssessors between a person's
// answers, and past the cap one per answer.
func assessorBlocked(b *Babysit, head string, round *BabysitRound) string {
	return assessorBlockedFor(b, head, round, nil)
}

func assessorBlockedFor(b *Babysit, head string, round *BabysitRound, churn *PRChurnStatus) string {
	since := sinceAnswer(b)
	var assessors []BabysitRound
	var lastAny *BabysitRound
	for i := range since {
		r := since[i]
		if !r.Assessor {
			continue
		}
		lastAny = &since[i]
		if r.Class == RoundNothingPushed && roundIsBaseOnly(r) {
			continue
		}
		assessors = append(assessors, r)
	}
	for _, a := range assessors {
		if sameSHA(a.SHA, head) {
			return fmt.Sprintf("the assessor's round %d on this head (%s) didn't settle it", a.N, cmp(a.Outcome, "no outcome"))
		}
		var again []string
		for _, c := range round.Checks {
			if slices.Contains(a.Checks, c) {
				again = append(again, c)
			}
		}
		for _, c := range round.Comments {
			if slices.Contains(a.Comments, c) {
				again = append(again, c)
			}
		}
		for _, f := range round.Findings {
			if slices.Contains(a.Findings, f) {
				again = append(again, f)
			}
		}
		if len(again) > 0 {
			return fmt.Sprintf("%s still open after the assessor's round %d", joinAnd(again), a.N)
		}
		if a.ChurnHold && round.ChurnHold && len(round.Checks) == 0 && !round.Conflict && len(round.Comments) == 0 && len(round.Findings) == 0 {
			if churn == nil || churn.LatestDiagnosis == nil || !churn.LatestDiagnosis.CreatedAt.After(a.At) {
				return fmt.Sprintf("PR churn hold still active after the assessor's round %d", a.N)
			}
		}
	}
	switch {
	case len(assessors) >= babysitMaxAssessors:
		return fmt.Sprintf("%d assessor rounds and still more to fix", len(assessors))
	case b.Round >= b.MaxRounds && lastAny != nil && lastAny.N > b.MaxRounds:
		return fmt.Sprintf("%d round%s, the most a babysit runs", b.Round, plural(b.Round))
	}
	return ""
}

// parkedOn: the babysit waits for a person's answer about this head.
func parkedOn(b *Babysit, head string) bool {
	r := lastRound(b)
	return r != nil && r.Parked != "" && r.Reply == "" && (sameSHA(r.ParkSHA, head) || sameSHA(r.SHA, head))
}

// closingRE is a line that starts one of an assessor's closing lines:
// "Question: …", "Because: …" or "Wait: …", in any case and whatever markdown
// emphasis, heading or list mark is around the word. The word alone on its
// line starts one too, its text on the lines after.
var closingRE = lazyre.New(`(?i)^[\s*_#-]*(question|because|wait)[*_]*\s*(?::[*_\s]*(.*)|[*_\s]*)$`)

// maxClosingLineBytes bounds assessor Question/Because/Wait lines so they are
// never silently truncated at 500 chars (WP-2857) while staying bounded in
// babysit round JSON. askAboutPark fits Questions[0].Question into
// maxRequestQuestionBytes (matching checkQuestions's 4000-byte limit) and
// preserves any longer question in the request body.
const (
	maxClosingLineBytes     = 12000
	maxRequestQuestionBytes = 4000
)

func cleanClosingLine(s string, maxBytes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxBytes {
		return s
	}
	return kernel.TruncateBytes(s, maxBytes)
}

// closingLines reads how an assessor's answer ended: its question for a
// person, its reason no agent can settle that, and what it is waiting for
// outside the pull request. Each is the last one written, "" when there is
// none, and runs on over the lines after it to the next blank line or
// closing line. Code blocks and quoted lines aren't read: they are logs and
// other people's words, not how the assessor ended.
func closingLines(answer string) (question, because, waiting string) {
	var into *string
	var text string
	end := func() {
		if into != nil && text != "" {
			*into = cleanClosingLine(text, maxClosingLineBytes)
		}
		into, text = nil, ""
	}
	fenced := false
	for _, l := range strings.Split(answer, "\n") {
		l = strings.TrimSpace(l)
		fence := strings.HasPrefix(l, "```") || strings.HasPrefix(l, "~~~")
		if fence {
			fenced = !fenced
		}
		if fence || fenced || l == "" || strings.HasPrefix(l, ">") {
			end()
			continue
		}
		if m := closingRE.FindStringSubmatch(l); m != nil {
			end()
			switch strings.ToLower(m[1]) {
			case "question":
				into = &question
			case "because":
				into = &because
			default:
				into = &waiting
			}
			text = strings.TrimRight(m[2], "*_ ")
			continue
		}
		if into != nil {
			text = strings.TrimSpace(text + " " + strings.TrimLeft(l, "-*• "))
		}
	}
	end()
	return question, because, waiting
}

// asksPerson: the round ended with a question and its reason no agent can
// settle it. Only that reaches a person.
func asksPerson(r *BabysitRound) bool { return r.Question != "" && r.Because != "" }

// closingWhy says why a round that ended with closing lines left the merge
// line.
func closingWhy(r *BabysitRound) string {
	switch {
	case asksPerson(r):
		return "the assessor says a person has to settle it: " + excerpt(r.Because, 200)
	case r.Waiting != "":
		return "the assessor says it waits on something outside the pull request: " + excerpt(r.Waiting, 200)
	}
	return "the assessor asked a question without saying why no agent can settle it"
}

// takeUpHeldComments sends the review comments an agent left for a person to
// the assessor (WP-759, WP-ADR65): a cheap round's "needs a person" is a
// hand-off, not an end. The assessor settles them, or ends with the question
// that really is a person's, which parks the babysit and comes back to it
// answered. It reports whether that took the step; false when only a person's
// own verdicts are left, which no agent can change.
func (s *Service) takeUpHeldComments(ctx context.Context, b *Babysit, pr *PullRequest, stale bool) bool {
	held := s.heldByAgent(ctx, b, pr)
	if len(held) == 0 {
		return false
	}
	if r := lastRound(b); r != nil && sameSHA(b.RoundSHA, pr.HeadSHA) {
		switch {
		case r.To == "session" && !stale:
			return true
		case r.To == "session":
		case r.Pushed:
			s.setState(ctx, b, pr, BabysitWatching, fmt.Sprintf("waiting for round %d's push to arrive", b.Round))
			return true
		}
	}
	why := "an earlier round left " + joinAnd(held) + " for a person"
	s.babysitRoundBy(ctx, b, pr, nil, false, held, nil, &roundPlan{rung: rungAssessor, why: why})
	return true
}

// heldByAgent are the open review comments, by ref, an agent left for a person.
// Comments routed to person solely because of a safety hold (botHeld) are
// excluded: they wait for human review, never automatic assessor handling (c12204).
func (s *Service) heldByAgent(ctx context.Context, b *Babysit, pr *PullRequest) []string {
	var refs []string
	for _, rc := range s.heldComments(ctx, b, pr) {
		if rc.Verdict != VerdictNeedsPerson || s.botHeld(ctx, pr.ID, rc) {
			continue
		}
		if byPerson, err := s.verdictByPerson(ctx, s.db.R, rc.id); err == nil && !byPerson {
			refs = append(refs, rc.Ref)
		}
	}
	return refs
}

// heldComments are the open review comments waiting for a person.
func (s *Service) heldComments(ctx context.Context, b *Babysit, pr *PullRequest) []*PRReviewComment {
	comments, err := s.reviewComments(ctx, s.db.R, pr.ID)
	if err != nil {
		return nil
	}
	_, _, person := s.commentWork(ctx, pr, b, comments)
	return slices.DeleteFunc(comments, func(rc *PRReviewComment) bool { return !slices.Contains(person, rc.Ref) })
}

// parkBabysit takes a pull request out of its merge line: Waypoint's rounds
// didn't settle it. When the assessor asked a question and said why no agent
// can settle it (asksPerson), its owner is asked it plainly, and it goes on
// when they answer (one more assessor round, told the answer) or a push
// arrives; a dismissed question leaves it out of the line. Otherwise nobody
// is asked (WP-930): it rests, and restOver tries again. A round parked again
// after its question was closed (a push or a dismissal) asks nobody too.
//
// failed, conflict, comments and findings are what the round was over.
// Every call site passes them all and parkBabysit alone decides what ends
// the park, so none of them can lift a park over more than its checks:
// the failing checks passing on the head ends it only when they were its
// whole subject (parkLifts), and settling the review comments answers it
// only when they were (parkSubject). A rest ends when the comments and
// findings its reason names are no longer open (ParkNamed), unless the round
// had a conflict or that reason also names one of the failed checks.
//
// A person isn't asked what they already were (WP-914): when the round named
// an open request, or another pull request parked over the same check waits
// on one, it waits on that instead, and its closing is the answer.
func (s *Service) parkBabysit(ctx context.Context, b *Babysit, pr *PullRequest, why, question string, failed []string, conflict bool, comments, findings []string) {
	s.leaveQueueWhy(ctx, pr, why)
	s.nudgeLine(ctx, pr)
	r := lastRound(b)
	if r == nil {
		s.setNeedsPerson(ctx, b, pr, parkWait+why, needsperson.ReasonParkedNoRound, needsperson.SiteParkNoRound)
		return
	}
	// A re-park (question "") takes the round it parks again with its old
	// closing lines: they ask nobody once their request was closed, as a
	// push or a dismissal closes it (askAboutPark won't file them again).
	asks := asksPerson(r) && !s.parkQuestionClosed(ctx, b, r)
	if asks {
		question = cmp(question, r.Question)
	}
	churn := s.prChurnStatus(ctx, pr)
	churnHold := churn != nil && churn.HoldActive && churn.Report.Tripped
	roundFailed := failed
	openComments, openFindings := s.unsettledParkWork(ctx, pr, comments, findings)
	roundPushed := r.Pushed || (r.Held != nil && r.Held.State == heldApplied)

	// Compute the active auto-lift holds (ParkedChecks, ParkedChurn,
	// ParkedAuditVerify) in one place. Every recorded hold is evaluated as a
	// conjunction in parkHoldsCleared: all recorded holds must clear before
	// the park lifts, and no single hold clearing can withdraw a park while
	// another hold remains (audits 5463.2, 5488.2, 5492.1, 5568.1).
	var (
		noUndealt          bool
		parkedChurn        bool
		unverifiedFindings []string
		unverifiedAudits   []int64
		unverifiedReadErr  bool
	)
	if !conflict && len(openComments) == 0 && len(openFindings) == 0 {
		undealt, uerr := s.undealtComments(ctx, pr)
		noUndealt = uerr == nil && len(undealt) == 0
		if noUndealt {
			parkedChurn = churnHold
		}
		// Check for an unverified audit hold whenever there are no failed
		// checks (so a pure audit-verify or churn+audit-verify park self-heals)
		// or the round carried findings without pushing a new change (so a
		// mixed check + unverified-finding park records both holds instead of
		// dropping either or lifting prematurely).
		if len(roundFailed) == 0 && noUndealt || len(roundFailed) > 0 && len(findings) > 0 && !roundPushed {
			fs, as, herr := s.unverifiedAuditHoldFindings(ctx, pr)
			if herr != nil {
				if readFault(herr) {
					s.log.WarnContext(ctx, "read unverified audit hold for park", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", herr)
				}
				if len(roundFailed) > 0 {
					unverifiedReadErr = true
				}
			} else if len(fs) > 0 && (len(roundFailed) == 0 || slices.ContainsFunc(findings, func(id string) bool { return slices.Contains(fs, id) })) {
				unverifiedFindings, unverifiedAudits = fs, as
			}
		}
	}

	about := parkSubject(roundFailed, conflict, comments, findings)
	if parkedChurn {
		about = nil
	}
	liftChecks := parkLifts(roundFailed, conflict, openComments, openFindings)

	// A verifying follow-up audit or person confirmation answers a park over
	// unverified agent-marked fixes: always for a rest (paired with ParkedChurn
	// and/or ParkedChecks when those are also active), and for a person's
	// question only when no churn hold is active and the question or reason
	// names one of those unverified findings or audits so neither churn-held
	// nor unrelated questions are ever withdrawn (WP-2349, audits 4298.1,
	// 5492.1, 5568.1).
	verifyEligible := noUndealt && len(unverifiedFindings) > 0 &&
		(!asks || (!churnHold && namesUnverifiedAudit(question+"\n"+why, unverifiedFindings, unverifiedAudits)))

	// When asking a person, checks passing may only lift (or share waits on)
	// the park when every co-occurring hold is also auto-liftable: a churn hold
	// never auto-lifts a person's question, and an unreadable or unnamed
	// unverified hold on the round's findings must not be bypassed by passing
	// checks.
	if asks && len(liftChecks) > 0 {
		if churnHold || unverifiedReadErr || (len(unverifiedFindings) > 0 && !verifyEligible) {
			liftChecks = nil
		}
	}

	r.Parked, r.ParkSHA = why, pr.HeadSHA
	r.ParkedOn = s.stillOpen(ctx, pr, about)
	r.ParkNamed = nil
	if !conflict && !namesAny(why, roundFailed) && !parkedChurn {
		r.ParkNamed = namedIn(why, append(slices.Clone(comments), findings...))
		if open, ok := s.openAmong(ctx, pr, r.ParkNamed); ok {
			r.ParkNamed = open
		}
	}
	r.WaitsOn = s.namedRequests(ctx, pr, question+"\n"+r.Answer)
	if len(r.WaitsOn) == 0 && len(unverifiedFindings) == 0 && !parkedChurn {
		r.WaitsOn = s.sharedWaits(ctx, pr, liftChecks)
	}
	r.ParkedChecks = slices.Clone(liftChecks)
	// A diagnosis answers neither a person's question nor a request.
	r.ParkedChurn = parkedChurn && len(r.WaitsOn) == 0 && !asks
	r.ParkedAuditVerify = verifyEligible && len(r.WaitsOn) == 0
	if r.Pushed && r.PushSHA != "" && sameSHA(r.SHA, pr.HeadSHA) {
		r.ParkSHA = r.PushSHA
	}
	rest := len(r.WaitsOn) == 0 && !asks
	if rest {
		r.RestedAt = s.now()
		r.RestUntil = r.RestedAt.Add(restLength(b))
		if len(r.ParkedChecks) > 0 {
			if until, ok := waitingUntil(r.Waiting, r.RestedAt); ok {
				r.RestUntil = until.Add(time.Minute)
			}
		}
	}
	raw, _ := json.Marshal(b.Rounds)
	rounds := string(raw)
	if err := s.setBabysit(ctx, b, map[string]any{"rounds": rounds}); err != nil {
		return
	}
	if len(r.WaitsOn) > 0 {
		waits := parkWaitsText(r.WaitsOn)
		s.setNeedsPerson(ctx, b, pr, parkWait+excerpt(waits+", asked already", 200), needsperson.ReasonParkedWaitsOnRequest, needsperson.SiteParkWaitsOn)
		s.babysitTell(ctx, b, pr, fmt.Sprintf("parked@%d", r.N), fmt.Sprintf(
			"%s#%d is out of the merge line: Waypoint's rounds didn't settle it (%s). It waits on %s, which asks a person already, instead of asking again; it goes on when that is closed, its failing checks pass, or a push arrives (%s).",
			pr.Repo, pr.Number, why, waits, pr.URL))
		return
	}
	if rest {
		s.setState(ctx, b, pr, BabysitResting, restWaitText(r))
		s.log.Info("babysit rests out of the merge line", "repo", pr.Repo, "number", pr.Number, "why", why, "until", r.RestUntil)
		return
	}
	s.setNeedsPerson(ctx, b, pr, parkWait+excerpt(question, 200), needsperson.ReasonParkedQuestion, needsperson.SiteParkQuestion)
	s.askAboutPark(ctx, b, pr, r, question)
	s.babysitTell(ctx, b, pr, fmt.Sprintf("parked@%d", r.N), fmt.Sprintf(
		"%s#%d is out of the merge line until its owner answers: %s (%s).", pr.Repo, pr.Number, question, pr.URL))
}

// blocker is what a round was over, as one value: two rounds with the same
// blocker left the same things standing.
func blocker(r *BabysitRound) string {
	sorted := func(x []string) string {
		x = slices.Clone(x)
		slices.Sort(x)
		return strings.Join(x, ",")
	}
	base := fmt.Sprintf("%s|%t|%s|%s", sorted(r.Checks), r.Conflict, sorted(r.Comments), sorted(r.Findings))
	if r.ChurnHold {
		return base + "|churn"
	}
	return base
}

// sameRests counts the rests before the latest round's that were over the
// same things as it, and says when the first of them began: how long nothing
// has changed. A rest over anything else, or a park for a person, ends the
// count; rounds that didn't park are passed over.
func sameRests(b *Babysit) (n int, since time.Time) {
	last := lastRound(b)
	if last == nil {
		return 0, time.Time{}
	}
	for i := len(b.Rounds) - 2; i >= 0; i-- {
		r := &b.Rounds[i]
		if r.Parked == "" {
			continue
		}
		if r.RestUntil.IsZero() || blocker(r) != blocker(last) {
			break
		}
		n, since = n+1, r.RestedAt
	}
	return n, since
}

// restLength is how long the latest round's rest lasts unless what it is
// over changes first. It measures progress, not rests: restFirst when the
// rest is over something new, doubling up to restMax for each rest before it
// over the same things.
func restLength(b *Babysit) time.Duration {
	n, _ := sameRests(b)
	d := restFirst
	for range n {
		if d *= 2; d >= restMax {
			return restMax
		}
	}
	return d
}

// resting: the round's park asked nobody and waits to be tried again.
func resting(r *BabysitRound) bool {
	return r != nil && r.Parked != "" && r.Reply == "" && !r.RestUntil.IsZero()
}

// restNext says what a resting round waits for next.
func restNext(r *BabysitRound) string {
	if !r.RerunAt.IsZero() {
		return "its failing checks are running again"
	}
	return "it tries again at " + r.RestUntil.UTC().Format("2006-01-02 15:04 UTC")
}

// restWaitText is a resting babysit's wait.
func restWaitText(r *BabysitRound) string {
	return restWait + excerpt(r.Parked, 160) + "; " + restNext(r)
}

// restOver moves a park nobody was asked about (WP-930, WP-ADR107), and
// reports whether it ended: the next round is the assessor's, told what
// happened while it rested.
//
// A rest ends when its time is up, or sooner when what it is over may have
// changed (restChange). A rest over failing checks alone re-runs them first:
// passing ends the park (settledWhileParked), and failing again ends the rest
// as soon as that result is in.
//
// A park from before WP-930 whose question had no reason with it takes its
// request back and rests, due at once.
func (s *Service) restOver(ctx context.Context, b *Babysit, pr *PullRequest) bool {
	r := lastRound(b)
	if r == nil || r.Parked == "" || r.Reply != "" {
		return false
	}
	save := func() bool {
		raw, _ := json.Marshal(b.Rounds)
		return s.setBabysit(ctx, b, map[string]any{"rounds": string(raw)}) == nil
	}
	now := s.now()
	if r.RestUntil.IsZero() {
		if len(r.WaitsOn) > 0 || asksPerson(r) {
			return false
		}
		if answer := s.parkAnswer(ctx, b, r); answer != "" {
			r.Reply = capText(answer, 4000)
			if !save() {
				r.Reply = ""
				return false
			}
			return true
		}
		r.RestedAt, r.RestUntil = now, now
		if !save() {
			r.RestedAt, r.RestUntil = time.Time{}, time.Time{}
			return false
		}
		s.withdrawParkRequest(ctx, b, r)
	}
	failedAgain := false
	if !r.RerunAt.IsZero() {
		if now.Sub(r.RerunAt) < faultRerunSettle {
			return false
		}
		s.rereadHead(ctx, pr, faultRerunSettle)
		fresh, err := s.prByID(ctx, s.db.R, pr.ID)
		if err != nil || !sameSHA(fresh.HeadSHA, pr.HeadSHA) {
			return false
		}
		*pr = *fresh
		failedAgain = sameSHA(pr.ciSHA, pr.HeadSHA) && pr.CIState == CIFailed
	} else {
		if now.Before(r.RestUntil) {
			if r.RestChange = s.restChange(ctx, b, pr, r); r.RestChange == "" {
				return false
			}
		}
		if len(r.ParkedChecks) > 0 {
			switch s.syncBranchBeforeRerun(ctx, b, pr, true) {
			case syncUpdated, syncWaiting, syncLanded:
				return false
			case syncConflict:
				r.Reply = "Rest ended: " + reasonConflict(pr.BaseRef) + "."
				if !save() {
					r.Reply = ""
					return false
				}
				return true
			}
			r.RerunAt = now
			if !save() {
				r.RerunAt = time.Time{}
				return false
			}
			if s.rerunParkedChecks(ctx, b, pr) {
				return false
			}
			r.RerunAt = time.Time{}
		}
	}
	r.Reply = restReply(b, r, failedAgain)
	if !save() {
		r.Reply = ""
		return false
	}
	return true
}

// parkAnswer is a person's answer to the park's request ("" when it has
// none).
func (s *Service) parkAnswer(ctx context.Context, b *Babysit, r *BabysitRound) string {
	var answer, note string
	if s.db.R.QueryRowContext(ctx, `SELECT answer, note FROM requests WHERE tool_use_id = ? AND user_id = ? AND agent = 'waypoint/babysit' AND session_id IS NULL AND state = ?`,
		parkRequestKey+strconv.FormatInt(b.ID, 10)+":"+strconv.Itoa(r.N), b.ownerID, RequestAnswered).Scan(&answer, &note) != nil {
		return ""
	}
	return strings.TrimSpace(strings.Join(slices.DeleteFunc([]string{answer, note}, func(x string) bool { return strings.TrimSpace(x) == "" }), "\n\n"))
}

// waitingUntilMax caps how far ahead a timestamp in an assessor's Waiting
// line may push a rest, so a typo or far-future date cannot park a pull
// request indefinitely (dep-age's 7-day gate fits with room to spare).
const waitingUntilMax = 14 * 24 * time.Hour

// waitingUTCRE matches UTC timestamps preceded by a dated-gate phrase such as
// dep-age's "old enough from 2026-12-01 14:30 UTC" or "7 days old, at
// 2026-12-01 14:30 UTC" (also "eligible from", "opens at", "clears at",
// "until"), ignoring incidental timestamps like publish dates or expiry notes.
var waitingUTCRE = lazyre.New(`(?i)\b(?:old enough (?:from|at|after)|\d+\s+days?\s+old,?\s+(?:at|from|after)|eligible (?:from|at|after)|opens (?:at|from)|clears (?:at|from|after)|until)\s+(\d{4}-\d{2}-\d{2})[ T](\d{2}:\d{2}(?::\d{2})?)(?:\s*UTC|Z)\b`)

// waitingUntil returns the latest future UTC timestamp named by a dated-gate
// phrase in waiting within waitingUntilMax of now. A rest over a dated gate
// (such as dep-age's "old enough from 2026-12-01 14:30 UTC") sleeps until that
// gate opens instead of waking every few hours to re-run lint and burn
// assessor rounds, and wakes promptly when the gate opens sooner than the
// default rest backoff.
func waitingUntil(waiting string, now time.Time) (time.Time, bool) {
	if waiting == "" {
		return time.Time{}, false
	}
	var latest time.Time
	capAt := now.Add(waitingUntilMax)
	for _, m := range waitingUTCRE.FindAllStringSubmatch(waiting, -1) {
		norm := m[1] + " " + m[2] + " UTC"
		layout := "2006-01-02 15:04 UTC"
		if len(m[2]) == 8 {
			layout = "2006-01-02 15:04:05 UTC"
		}
		t, err := time.Parse(layout, norm)
		if err != nil || !t.After(now) || t.After(capAt) {
			continue
		}
		if t.After(latest) {
			latest = t
		}
	}
	if latest.IsZero() {
		return time.Time{}, false
	}
	return latest.UTC(), true
}

// restChange says what changed outside a resting pull request that makes
// trying again worth it before its time ("" when nothing has): a check the
// assessor's round left failing, waiting for something outside the pull
// request, has since passed on another head of the repository. It is
// evidence only for the first rest over those checks: when the same rest
// follows, it was wrong once already. A rest over failing checks waiting on a
// dated gate (such as dep-age) does not wake early when other PRs pass.
func (s *Service) restChange(ctx context.Context, b *Babysit, pr *PullRequest, r *BabysitRound) string {
	if n, _ := sameRests(b); r.Waiting == "" || n > 0 {
		return ""
	}
	if len(r.ParkedChecks) > 0 {
		if _, dated := waitingUntil(r.Waiting, r.RestedAt); dated {
			return ""
		}
	}
	for _, name := range r.ParkedChecks {
		var one int
		if s.db.R.QueryRowContext(ctx, `SELECT 1 FROM ci_checks c JOIN ci_heads h ON h.id = c.head_id
			WHERE h.forge_id = ? AND h.repo = ? COLLATE NOCASE AND h.sha != ? AND c.name = ? AND c.state = ? AND c.updated_at > ? LIMIT 1`,
			pr.ForgeID, pr.Repo, pr.HeadSHA, name, CheckSuccess, r.RestedAt.UnixMilli()).Scan(&one) == nil {
			return name + " has passed on another head of the repository since the rest began"
		}
	}
	return ""
}

// rerunParkedChecks re-runs what failed on a resting head; false when the
// forge can't, or re-ran nothing.
func (s *Service) rerunParkedChecks(ctx context.Context, b *Babysit, pr *PullRequest) bool {
	if pr.Outside {
		return false
	}
	// The flake gate re-ran this head since the rest began, or found the
	// forge can't (WP-1853). A re-run from before the rest, the one that
	// gave the round its failure, is not this one: the rest waited for
	// something outside the pull request to change.
	if fr, r := parseFlakeRerun(b.flakeRerun), lastRound(b); sameSHA(fr.SHA, pr.HeadSHA) && r != nil && !msTime(fr.At).Before(r.RestedAt) {
		return false
	}
	return s.retryHeadChecks(ctx, pr)
}

// retryHeadChecks asks the forge to re-run failed checks on pr's current head.
func (s *Service) retryHeadChecks(ctx context.Context, pr *PullRequest) bool {
	if pr.Outside {
		return false
	}
	f, err := s.forgeByID(ctx, pr.ForgeID)
	cl, ok := s.Forges.(ForgeCIRetry)
	if err != nil || !ok || f.token == "" {
		return false
	}
	if can, err := cl.CanRetryChecks(ctx, f); err != nil || !can {
		return false
	}
	s.keepFailedEvidence(ctx, f, pr.Repo, pr.HeadSHA)
	s.noteCIActive(f.ID, pr.Repo)
	n, err := cl.RetryChecks(ctx, f, pr.Repo, pr.HeadSHA)
	if err != nil && (readFault(err) || n > 0) {
		s.log.WarnContext(ctx, "re-run a resting pull request's checks", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "rerun", n, "err", err)
	}
	return n > 0 // a forge that stopped part way has still taken the first n
}

// restReply is what Waypoint tells the assessor's round after a rest: what
// happened while it rested, and for how long nothing has changed. Facts
// only: what to do about them is the assessor's judgment, and its prompt
// gives it every way to end, a question for a person among them. The earlier
// round's own words are with the rounds (writeAllRounds).
func restReply(b *Babysit, r *BabysitRound, failedAgain bool) string {
	var p strings.Builder
	p.WriteString("Nobody was asked about it.")
	if r.Question != "" && r.Because == "" {
		fmt.Fprintf(&p, " Round %d's question reached nobody: Waypoint read no `Because:` line with it (it reads them outside code blocks and quotes).", r.N)
	}
	checks := joinAnd(r.ParkedChecks)
	again := map[bool]string{true: " and failed again", false: ""}[failedAgain]
	switch {
	case !r.RerunAt.IsZero() && r.RestChange != "":
		fmt.Fprintf(&p, " %s, so %s was re-run here%s.", upperFirst(r.RestChange), checks, again)
	case !r.RerunAt.IsZero():
		fmt.Fprintf(&p, " When the rest was over %s was re-run%s.", checks, again)
	case r.RestChange != "":
		p.WriteString(" " + upperFirst(r.RestChange) + ".")
	default:
		p.WriteString(" Nothing about it changed while it rested.")
	}
	if n, since := sameRests(b); n > 0 {
		fmt.Fprintf(&p, " It has rested %d times in a row over the same things, out of the merge line since %s.", n+1, since.UTC().Format("2006-01-02 15:04 UTC"))
	}
	return p.String()
}

// parkQuestionClosed: the question round r's park filed is no longer open
// (answered, dismissed, withdrawn, or closed when the head moved on). A
// request that can't be read counts as open.
func (s *Service) parkQuestionClosed(ctx context.Context, b *Babysit, r *BabysitRound) bool {
	var one int
	return s.db.R.QueryRowContext(ctx, `SELECT 1 FROM requests WHERE tool_use_id = ? AND user_id = ? AND agent = 'waypoint/babysit' AND session_id IS NULL AND state != ? LIMIT 1`,
		parkRequestKey+strconv.FormatInt(b.ID, 10)+":"+strconv.Itoa(r.N), b.ownerID, RequestOpen).Scan(&one) == nil
}

// askAboutPark files the parked babysit's question for its owner, once per
// park (a dismissed one isn't asked again).
func (s *Service) askAboutPark(ctx context.Context, b *Babysit, pr *PullRequest, r *BabysitRound, question string) {
	key := parkRequestKey + strconv.FormatInt(b.ID, 10) + ":" + strconv.Itoa(r.N)
	var id int64
	if s.db.R.QueryRowContext(ctx, `SELECT id FROM requests WHERE tool_use_id = ? AND user_id = ? AND agent = 'waypoint/babysit' AND session_id IS NULL LIMIT 1`, key, b.ownerID).Scan(&id) == nil {
		return
	}
	u, err := s.userByID(ctx, s.db.R, b.ownerID)
	if err != nil || u.Disabled {
		return
	}
	qText := strings.TrimSpace(question)
	fullQuestionBlock := ""
	if len(qText) > maxRequestQuestionBytes {
		fullQuestionBlock = "\n\nFull question:\n\n" + qText
		qText = cleanClosingLine(qText, maxRequestQuestionBytes)
	}
	const footerLead = "If nobody answers, it stays out of the merge line and the rest merge without it. " +
		"Answer in plain words and Waypoint carries it out, or close the pull request to drop it.\n\n"
	footer := footerLead + pr.URL + fullQuestionBlock

	var header strings.Builder
	fmt.Fprintf(&header, "%s#%d (%q) can't merge until you answer this.\n\nWhy no agent can settle it, as the assessor put it:\n\n> %s\n\n", pr.Repo, pr.Number, pr.Title, strings.ReplaceAll(strings.TrimSpace(r.Because), "\n", "\n> "))
	var quoted string
	if comments := s.commentsAskedAbout(ctx, pr, r); len(comments) > 0 {
		quoted = quoteComments(comments) + "\n"
	}
	// Keep the assembled body within maxRequestBody (40 KB), prioritizing the
	// full question over quoted review comments so long questions never lose
	// their tail or fail CreateRequest validation (WP-2857).
	rem := maxRequestBody - header.Len() - len(footer)
	if rem <= 0 {
		quoted = ""
		if budget := maxRequestBody - len(footer) - 2; budget > 0 {
			headerStr := kernel.TruncateBytes(header.String(), budget) + "\n\n"
			header.Reset()
			header.WriteString(headerStr)
		} else {
			header.Reset()
		}
	} else if len(quoted) > rem {
		quoted = kernel.TruncateBytes(quoted, rem-1) + "\n"
	}
	bodyStr := header.String() + quoted + footer
	if len(bodyStr) > maxRequestBody {
		bodyStr = kernel.TruncateBytes(bodyStr, maxRequestBody)
	}
	// Cap Title to maxRequestTitle runes so createRequestTx's splitTitle never
	// prepends Title onto a maxRequestBody-sized Body and rejects the request.
	title := excerpt(fmt.Sprintf("%s#%d: %s", pr.Repo, pr.Number, excerpt(question, 120)), maxRequestTitle)
	in := RequestInput{Kind: RequestQuestion, Title: title, Body: bodyStr,
		Questions: []Question{{Question: qText}}, ToolUseID: key, Followup: "never"}
	projectKey, err := s.attachedProjectKey(ctx, pr.ForgeID, pr.Repo)
	if readFault(err) {
		s.log.WarnContext(ctx, "read the project to ask about a parked pull request", "repo", pr.Repo, "number", pr.Number, "err", err)
	}
	in.Project = projectKey
	if _, _, err := s.CreateRequest(ctx, &Actor{User: u, Agent: "waypoint/babysit"}, in); err != nil {
		s.log.WarnContext(ctx, "ask about a parked pull request", "repo", pr.Repo, "number", pr.Number, "err", err)
		return
	}
	s.nudgeBabysitStaleRequests()
}

// parkSubject are the review comments a park is about: the round's comments,
// when it had nothing else to do. A park over a failing check is not answered
// by settling a comment that happens to be open (and a reason that names a
// failed check records no ParkNamed, for the same reason).
func parkSubject(failed []string, conflict bool, comments, findings []string) []string {
	if len(failed) > 0 || conflict || len(findings) > 0 {
		return nil
	}
	return comments
}

// parkLifts are the failing checks whose passing on the parked head ends a
// park: the round's, when it had nothing else to do. A park over a conflict,
// review comments or audit findings as well is not answered by its checks
// going green, which leave those standing.
func parkLifts(failed []string, conflict bool, comments, findings []string) []string {
	if conflict || len(comments) > 0 || len(findings) > 0 {
		return nil
	}
	return failed
}

// namesUnverifiedAudit reports whether text explicitly cites any of the
// currently-unverified finding IDs (e.g. "3498.1") or asks to rerun one of
// those unverified audits ("rerun 3498"). Bare audit IDs ("audit 3498") and
// bare integers ("1 file") are ignored so questions about other findings of
// the same audit or unrelated numbers cannot match (audit 4298.1, 4305.5).
func namesUnverifiedAudit(text string, findings []string, audits []int64) bool {
	if len(namedIn(text, findings)) > 0 {
		return true
	}
	if len(audits) == 0 {
		return false
	}
	want := make(map[string]bool, len(audits))
	for _, id := range audits {
		want[strconv.FormatInt(id, 10)] = true
	}
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '.' && r != '_'
	})
	for i := 0; i+1 < len(words); i++ {
		if words[i] == "rerun" && want[strings.TrimRight(words[i+1], ".")] {
			return true
		}
	}
	return false
}

// namedIn are the ids among ids that text names as a word of its own, in any
// case ("c6974 (…) came back": c6974; "12.3." is 12.3; "c1-c69" names c1 and
// c69), once each, in the order of ids.
func namedIn(text string, ids []string) []string {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '.' && r != '_'
	})
	for i, w := range words {
		words[i] = strings.TrimRight(w, ".")
	}
	var out []string
	for _, id := range ids {
		if slices.Contains(words, strings.ToLower(id)) && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// namesAny says whether text names one of the checks, in any case.
func namesAny(text string, checks []string) bool {
	text = strings.ToLower(text)
	return slices.ContainsFunc(checks, func(c string) bool { return c != "" && strings.Contains(text, strings.ToLower(c)) })
}

// allIn reports whether every element of sub appears in set.
func allIn(sub, set []string) bool {
	return !slices.ContainsFunc(sub, func(id string) bool { return !slices.Contains(set, id) })
}

// unsettledParkWork filters out comments and audit findings that are confirmed
// settled in the database (leaving unknown/unreadable IDs intact so callers
// fail closed). Used by parkBabysit so a round that settled its review comments
// and parked over a failing check (such as dep-age) still keeps ParkedChecks
// and honours waitingUntil (WP-2106).
func (s *Service) unsettledParkWork(ctx context.Context, pr *PullRequest, comments, findings []string) (openComments, openFindings []string) {
	openComments = comments
	if len(comments) > 0 {
		if list, err := s.reviewComments(ctx, s.db.R, pr.ID); err == nil {
			settled := map[string]bool{}
			for _, rc := range list {
				if rc.Dealt {
					settled[rc.Ref] = true
				}
			}
			openComments = slices.DeleteFunc(slices.Clone(comments), func(ref string) bool { return settled[ref] })
		}
	}
	openFindings = findings
	if len(findings) > 0 {
		// Settled is what the round marked: a fix it committed but Waypoint
		// hasn't pushed yet still reads as unverified at the old head, and
		// must not count as work left, or the park loses its checks and its
		// unverified-audit tag. auditRoundWork retries a fix never pushed.
		if todo, err := s.auditTodoErr(ctx, pr.ID); err == nil {
			rows, rerr := s.db.R.QueryContext(ctx, `SELECT f.audit_id, f.ordinal FROM code_audit_findings f
				JOIN code_audits a ON a.id = f.audit_id WHERE a.pr_id = ?`, pr.ID)
			if rerr == nil {
				known := map[string]bool{}
				for rows.Next() {
					var aid int64
					var ord int
					if rows.Scan(&aid, &ord) == nil {
						known[fmt.Sprintf("%d.%d", aid, ord)] = true
					}
				}
				_ = rows.Close()
				if rows.Err() == nil {
					open := map[string]bool{}
					for _, f := range todo {
						open[fmt.Sprintf("%d.%d", f.Audit, f.Ordinal)] = true
					}
					openFindings = slices.DeleteFunc(slices.Clone(findings), func(id string) bool {
						return known[id] && !open[id]
					})
				}
			}
		}
	}
	return openComments, openFindings
}

// stillOpen are those of refs not dealt with. If they can't be read it is
// none, so nothing later takes the park for answered.
func (s *Service) stillOpen(ctx context.Context, pr *PullRequest, refs []string) []string {
	comments, err := s.reviewComments(ctx, s.db.R, pr.ID)
	if err != nil {
		return nil
	}
	var open []string
	for _, rc := range comments {
		if !rc.Dealt && slices.Contains(refs, rc.Ref) {
			open = append(open, rc.Ref)
		}
	}
	return open
}

// commentRefRE is a review comment's ref in text: c412.
var commentRefRE = lazyre.New(`\bc\d+\b`)

// commentsAskedAbout are the review comments a person needs to see to answer
// a parked round's question: the ones the assessor named in it. When it
// named none, they are the ones the park is about that an agent set aside
// for a person. The rest stay on the pull request.
func (s *Service) commentsAskedAbout(ctx context.Context, pr *PullRequest, r *BabysitRound) []*PRReviewComment {
	comments, err := s.reviewComments(ctx, s.db.R, pr.ID)
	if err != nil {
		return nil
	}
	named := commentRefRE.FindAllString(r.Question+"\n"+r.Because, -1)
	named = slices.DeleteFunc(named, func(ref string) bool {
		return !slices.ContainsFunc(comments, func(rc *PRReviewComment) bool { return rc.Ref == ref && !rc.Gone })
	})
	return slices.DeleteFunc(comments, func(rc *PRReviewComment) bool {
		if len(named) > 0 {
			return rc.Dealt || rc.Gone || !slices.Contains(named, rc.Ref)
		}
		return rc.Dealt || rc.Gone || rc.Verdict != VerdictNeedsPerson || !slices.Contains(r.ParkedOn, rc.Ref)
	})
}

// quoteComments shows review comments to a person: a link to each, where it
// is, what it says, and why it was set aside.
func quoteComments(comments []*PRReviewComment) string {
	var b strings.Builder
	for _, rc := range comments {
		label := mdLabel(rc.Author) + "'s comment"
		if rc.Path != "" {
			label += " on " + mdLabel(rc.Path)
			if rc.Line > 0 {
				label += ":" + strconv.Itoa(rc.Line)
			}
		}
		if u := mdURL(rc.URL); u != "" {
			label = "[" + label + "](" + u + ")"
		}
		fmt.Fprintf(&b, "%s:\n\n> %s\n\n", label, excerpt(cmp(headline(rc.Body), packetBody(rc.Body)), 300))
		if rc.Verdict == VerdictNeedsPerson && rc.Note != "" {
			fmt.Fprintf(&b, "Set aside because: %s\n\n", excerpt(rc.Note, 400))
		}
	}
	return b.String()
}

// onParkAnswered hands a person's answer to a parked babysit: its next round
// is the assessor's, told the answer.
func (s *Service) onParkAnswered(ctx context.Context, e *Event) {
	if e.Kind != EvRequestUpdated || e.Data["state"] != RequestAnswered {
		return
	}
	id, _ := e.Data["request"].(int64)
	var key, answer, note string
	var reqUserID int64
	if id == 0 || s.db.R.QueryRowContext(ctx, `SELECT tool_use_id, user_id, answer, note FROM requests WHERE id = ? AND agent = 'waypoint/babysit' AND session_id IS NULL`, id).Scan(&key, &reqUserID, &answer, &note) != nil {
		return
	}
	rest, ok := strings.CutPrefix(key, parkRequestKey)
	if !ok {
		return
	}
	bs, ns, _ := strings.Cut(rest, ":")
	bid, err1 := strconv.ParseInt(bs, 10, 64)
	n, err2 := strconv.Atoi(ns)
	var prID int64
	if err1 != nil || err2 != nil || s.db.R.QueryRowContext(ctx, `SELECT pr_id FROM babysits WHERE id = ? AND owner_id = ? AND ended_at IS NULL`, bid, reqUserID).Scan(&prID) != nil {
		return
	}
	reply := strings.TrimSpace(strings.Join(slices.DeleteFunc([]string{answer, note}, func(x string) bool { return strings.TrimSpace(x) == "" }), "\n\n"))
	if reply == "" {
		return
	}
	s.goBG(func() {
		bg := withoutLineLocks(context.WithoutCancel(ctx))
		unlock := s.babysitLocks.lock(prID)
		b, err := s.activeBabysit(bg, s.db.R, prID)
		ok := err == nil && b != nil && b.ID == bid
		if ok {
			r := lastRound(b)
			ok = r != nil && r.N == n && r.Parked != "" && r.Reply == ""
			if ok {
				r.Reply = capText(reply, 4000)
				raw, _ := json.Marshal(b.Rounds)
				rounds := string(raw)
				ok = s.setBabysit(bg, b, map[string]any{"rounds": rounds}) == nil
			}
		}
		unlock()
		if ok {
			s.babysitStep(bg, prID, true)
		}
	})
}

// settledWhileParked carries on a parked babysit once what it was parked
// over is settled without its question: the review comments it asked about
// were dealt with on the pull request, the failing checks it was parked over
// passed on the same head (what failed them was outside the code, WP-914), or
// the requests it waited on were closed. The question is taken back, and
// anything else still wrong gets the round an answer would have started,
// told what settled it.
func (s *Service) settledWhileParked(ctx context.Context, b *Babysit, pr *PullRequest) bool {
	r := lastRound(b)
	reply := s.parkCommentsSettled(ctx, pr, r)
	if reply == "" {
		reply = s.parkNamedSettled(ctx, pr, r)
	}
	if reply == "" {
		reply = s.parkHoldsCleared(ctx, b, pr, r)
	}
	if reply == "" {
		reply = s.parkWaitsClosed(ctx, r)
	}
	if reply == "" {
		return false
	}
	r.Reply = capText(reply, 4000)
	raw, _ := json.Marshal(b.Rounds)
	if err := s.setBabysit(ctx, b, map[string]any{"rounds": string(raw)}); err != nil {
		r.Reply = ""
		return false
	}
	s.withdrawParkRequest(ctx, b, r)
	return true
}

// parkCommentsSettled is the reply when every review comment the park asked
// about has been dealt with on the pull request, else "".
func (s *Service) parkCommentsSettled(ctx context.Context, pr *PullRequest, r *BabysitRound) string {
	if len(r.ParkedOn) == 0 {
		return ""
	}
	comments, err := s.reviewComments(ctx, s.db.R, pr.ID)
	if err != nil || slices.ContainsFunc(comments, func(rc *PRReviewComment) bool { return !rc.Dealt && slices.Contains(r.ParkedOn, rc.Ref) }) {
		return ""
	}
	return "The review comments it asked about (" + joinAnd(r.ParkedOn) + ") were settled on the pull request."
}

// parkNamedSettled is the reply when a rest's reason named comments or audit
// findings and none of them is open any more (fixed, rejected, dismissed,
// resolved, verified, withdrawn or gone), else "" (WP-1853).  A rest named
// by a comment that was then rejected with evidence would otherwise stay out
// of the merge line until its time was up. Only a rest: a park
// that asked a person waits for the answer or for what parkCommentsSettled
// reads. A comment or finding that can't be read counts as open.
func (s *Service) parkNamedSettled(ctx context.Context, pr *PullRequest, r *BabysitRound) string {
	if len(r.ParkNamed) == 0 || !resting(r) {
		return ""
	}
	if open, ok := s.openAmong(ctx, pr, r.ParkNamed); !ok || len(open) > 0 {
		return ""
	}
	s.log.InfoContext(ctx, "babysit rest ends: what it named is no longer open", "repo", pr.Repo, "number", pr.Number, "named", joinAnd(r.ParkNamed))
	return "What the rest was over (" + joinAnd(r.ParkNamed) + ") is no longer open: the rest ended."
}

// openAmong are those of ids, review comments or audit findings, that are
// still open, and whether they could be read: a park records only the ones a
// later closing can answer (a reason naming what the round just closed would
// end its rest at once).
func (s *Service) openAmong(ctx context.Context, pr *PullRequest, ids []string) ([]string, bool) {
	comments, err := s.reviewComments(ctx, s.db.R, pr.ID)
	if err != nil {
		return nil, false
	}
	open := map[string]bool{}
	for _, rc := range comments {
		if !rc.Dealt {
			open[rc.Ref] = true
		}
	}
	// Marked, not verified, is closed here, as in unsettledParkWork.
	todo, err := s.auditTodoErr(ctx, pr.ID)
	if err != nil {
		return nil, false
	}
	for _, f := range todo {
		open[f.ID] = true
	}
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !open[id] }), true
}

// parkReread is how often a head parked over failing checks is read from the
// forge again: PollCI follows only pending heads, and a re-run's status can
// arrive while its webhook is missed.
const parkReread = 15 * time.Minute

// parkChecksPassed is the reply when the failing checks a park was over
// passed on its head with no push, else "". Nothing in the code changed, so
// what failed them was outside it: #368, #369 and #372 waited for a person's
// answer after their CodeQL check passed once its image was rebuilt (WP-914).
func (s *Service) parkChecksPassed(ctx context.Context, pr *PullRequest, r *BabysitRound) string {
	if len(r.ParkedChecks) == 0 {
		return ""
	}
	if !s.checksPassed(ctx, pr, r.ParkedChecks) {
		fresh := s.rereadHead(ctx, pr, parkReread)
		if fresh == nil || !sameSHA(fresh.HeadSHA, pr.HeadSHA) || !s.checksPassed(ctx, fresh, r.ParkedChecks) {
			return ""
		}
	}
	return fmt.Sprintf("The failing %s it was parked over (%s) passed on the same head (%s) with no push: what failed %s was outside the code, and it has been put right. Nobody needs to answer the question.",
		map[bool]string{true: "check", false: "checks"}[len(r.ParkedChecks) == 1], joinAnd(r.ParkedChecks), shortSHA(pr.HeadSHA),
		map[bool]string{true: "it", false: "them"}[len(r.ParkedChecks) == 1])
}

// parkHoldsCleared evaluates all auto-lift holds recorded on a parked round
// (ParkedChecks, ParkedChurn, ParkedAuditVerify) as a single conjunction:
// every recorded hold must clear before the park lifts, so mixed-hold parks
// neither withdraw prematurely on a partial clear nor stall with no lifter
// once every hold clears (WP-914, WP-2289, WP-2349, audits 5463.2, 5488.2,
// 5492.1, 5568.1).
//
// When no hold is recorded on r yet, it runs backfillParkedAuditVerify so
// pre-deploy parks over unverified audits still self-heal (audit 4305.1).
func (s *Service) parkHoldsCleared(ctx context.Context, b *Babysit, pr *PullRequest, r *BabysitRound) string {
	hasChecks := len(r.ParkedChecks) > 0
	hasChurn := r.ParkedChurn
	hasVerify := r.ParkedAuditVerify
	if !hasChecks && !hasChurn && !hasVerify {
		s.backfillParkedAuditVerify(ctx, b, pr, r)
		return ""
	}
	if hasVerify {
		if !s.auditVerifyHoldCleared(ctx, pr) {
			return ""
		}
		// Defense in depth: an active churn hold never lets an audit-verify
		// lift withdraw a park on its own (audit 5492.1).
		if !hasChurn {
			if held, herr := s.churnHeld(ctx, pr); herr != nil || held {
				return ""
			}
		}
	}
	if hasChurn {
		if held, err := s.churnHeld(ctx, pr); err != nil || held {
			return ""
		}
	}
	var checksReply string
	if hasChecks {
		checksReply = s.parkChecksPassed(ctx, pr, r)
		if checksReply == "" {
			return ""
		}
	}
	if hasVerify {
		s.log.InfoContext(ctx, "babysit unparked: unverified audit hold cleared", "repo", pr.Repo, "number", pr.Number, "round", r.N)
	}
	switch {
	case hasChecks && !hasChurn && !hasVerify:
		return checksReply
	case hasChurn && !hasChecks && !hasVerify:
		return "The PR churn hold it was parked over is no longer active."
	case hasVerify && !hasChecks && !hasChurn:
		return "The unverified agent-marked audit hold it was parked over has cleared."
	default:
		var cleared []string
		if hasChecks {
			cleared = append(cleared, fmt.Sprintf("the failing %s (%s) passed",
				map[bool]string{true: "check", false: "checks"}[len(r.ParkedChecks) == 1], joinAnd(r.ParkedChecks)))
		}
		if hasChurn {
			cleared = append(cleared, "the PR churn hold cleared")
		}
		if hasVerify {
			cleared = append(cleared, "the unverified agent-marked audit hold cleared")
		}
		return "All holds the park was over have cleared: " + strings.Join(cleared, " and ") + "."
	}
}

// auditVerifyHoldCleared reports whether pr's unverified agent-marked audit
// hold has cleared. While still unverified, it invokes
// ensureVerifyingFollowUpAuditState so automatic verifying audits self-heal
// once cooldowns expire.
func (s *Service) auditVerifyHoldCleared(ctx context.Context, pr *PullRequest) bool {
	findings, _, err := s.unverifiedAuditHoldFindings(ctx, pr)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read unverified audit hold for parked pull request", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
		}
		return false
	}
	if len(findings) > 0 {
		s.ensureVerifyingFollowUpAuditState(ctx, pr)
		return false
	}
	return true
}

// backfillParkedAuditVerify tags ParkedAuditVerify on pre-deploy parks that
// predate the field and are held solely over an unverified audit hold, subject
// to the same naming gate as parkBabysit (audit 4305.1).
func (s *Service) backfillParkedAuditVerify(ctx context.Context, b *Babysit, pr *PullRequest, r *BabysitRound) {
	if r.ParkedAuditVerify || r.Parked == "" || len(r.WaitsOn) > 0 || r.ParkedChurn ||
		(r.ChurnHold && !resting(r)) ||
		len(r.ParkedOn) > 0 || len(r.ParkedChecks) > 0 ||
		len(r.Checks) > 0 || r.Conflict || len(r.Comments) > 0 {
		return
	}
	findings, audits, err := s.unverifiedAuditHoldFindings(ctx, pr)
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "read unverified audit hold for parked pull request", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", err)
		}
		return
	}
	if len(findings) == 0 {
		return
	}
	if len(r.ParkNamed) > 0 && !allIn(r.ParkNamed, findings) {
		return
	}
	if len(r.Findings) > 0 {
		if _, openFindings := s.unsettledParkWork(ctx, pr, nil, r.Findings); len(openFindings) > 0 {
			return
		}
	}
	if held, herr := s.churnHeld(ctx, pr); herr != nil || held {
		return
	}
	if !resting(r) && !namesUnverifiedAudit(r.Question+"\n"+r.Parked, findings, audits) {
		return
	}
	if undealt, uerr := s.undealtComments(ctx, pr); uerr != nil || len(undealt) > 0 {
		return
	}
	r.ParkedAuditVerify = true
	raw, _ := json.Marshal(b.Rounds)
	if serr := s.setBabysit(ctx, b, map[string]any{"rounds": string(raw)}); serr != nil {
		r.ParkedAuditVerify = false
		return
	}
	s.ensureVerifyingFollowUpAuditState(ctx, pr)
}

// parkAuditVerifyCleared is the standalone unverified-audit hold lift helper
// retained for direct callers; settledWhileParked evaluates all holds together
// via parkHoldsCleared.
func (s *Service) parkAuditVerifyCleared(ctx context.Context, b *Babysit, pr *PullRequest, r *BabysitRound) string {
	if !r.ParkedAuditVerify {
		s.backfillParkedAuditVerify(ctx, b, pr, r)
		return ""
	}
	if r.ParkedChurn || len(r.ParkedChecks) > 0 {
		return ""
	}
	return s.parkHoldsCleared(ctx, b, pr, r)
}

// checksPassed: every one of names passed on the pull request's head ("checks"
// stands for its CI as a whole, when no check was named).
func (s *Service) checksPassed(ctx context.Context, pr *PullRequest, names []string) bool {
	checks, err := s.prChecks(ctx, pr)
	if err != nil {
		return false
	}
	for _, n := range names {
		if n == "checks" && !slices.ContainsFunc(checks, func(c PRCheck) bool { return c.Name == n }) {
			if !sameSHA(pr.ciSHA, pr.HeadSHA) || pr.CIState != CIPassed {
				return false
			}
			continue
		}
		if !slices.ContainsFunc(checks, func(c PRCheck) bool { return c.Name == n && c.State == CheckSuccess }) {
			return false
		}
	}
	return true
}

// ParkRequest is an open request a parked babysit waits on (WP-914).
type ParkRequest struct {
	ID    int64  `json:"id"`
	Ref   string `json:"ref"` // WP:R-277
	Title string `json:"title,omitempty"`
}

// requestMention is a request named in text: R-277 or WP:R-277.
var requestMention = lazyre.New(`(?i)\b(?:([a-z][a-z0-9_.-]*):)?R-(\d+)\b`)

// maxParkWaits is how many requests one park waits on.
const maxParkWaits = 3

// namedRequests are the open requests text names: a bare R-277 is the pull
// request's project's. A round that says what it waits on ("rebuild the
// image, request R-277") waits on that, instead of a person being asked it
// again (R-279, R-283 and R-285 each asked what R-277 did).
func (s *Service) namedRequests(ctx context.Context, pr *PullRequest, text string) []ParkRequest {
	home, err := s.attachedProjectKey(ctx, pr.ForgeID, pr.Repo)
	if readFault(err) {
		s.log.WarnContext(ctx, "read the project to find the requests a round names", "repo", pr.Repo, "number", pr.Number, "err", err)
		home = ""
	}
	var out []ParkRequest
	for _, m := range requestMention.FindAllStringSubmatch(text, -1) {
		key := cmp(m[1], home)
		if key == "" || strings.EqualFold(key, "me") || len(out) == maxParkWaits {
			continue
		}
		var w ParkRequest
		var pkey string
		var n int
		if s.db.R.QueryRowContext(ctx, `SELECT r.id, r.number, p.key, r.title FROM requests r JOIN projects p ON p.id = r.project_id
			WHERE p.key = ? COLLATE NOCASE AND r.number = ? AND r.state = ?`, key, m[2], RequestOpen).Scan(&w.ID, &n, &pkey, &w.Title) != nil {
			continue
		}
		w.Ref = requestRef(pkey, n)
		if !slices.ContainsFunc(out, func(o ParkRequest) bool { return o.ID == w.ID }) {
			out = append(out, w)
		}
	}
	return out
}

// sharedWaits are the open requests another pull request of the repository,
// parked over one of the same failing checks, waits on: the same check
// failing on several pull requests at once is usually one cause outside
// them, asked about once. Only those waits are joined, never another pull
// request's own question, which is about that pull request.
func (s *Service) sharedWaits(ctx context.Context, pr *PullRequest, failed []string) []ParkRequest {
	failed = slices.DeleteFunc(slices.Clone(failed), func(n string) bool { return n == "checks" })
	if len(failed) == 0 {
		return nil
	}
	rows, err := s.db.R.QueryContext(ctx, `SELECT b.pr_id FROM babysits b JOIN pull_requests p ON p.id = b.pr_id
		WHERE b.ended_at IS NULL AND p.forge_id = ? AND p.repo = ? COLLATE NOCASE AND p.id != ? ORDER BY b.id`, pr.ForgeID, pr.Repo, pr.ID)
	if err != nil {
		return nil
	}
	var others []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			others = append(others, id)
		}
	}
	_ = rows.Close()
	var out []ParkRequest
	for _, id := range others {
		ob, err := s.activeBabysit(ctx, s.db.R, id)
		if err != nil || ob == nil {
			continue
		}
		r := lastRound(ob)
		if r == nil || r.Parked == "" || r.Reply != "" || !slices.ContainsFunc(r.ParkedChecks, func(n string) bool { return slices.Contains(failed, n) }) {
			continue
		}
		for _, w := range r.WaitsOn {
			var state string
			if s.db.R.QueryRowContext(ctx, `SELECT state FROM requests WHERE id = ?`, w.ID).Scan(&state) == nil && state == RequestOpen &&
				len(out) < maxParkWaits && !slices.ContainsFunc(out, func(o ParkRequest) bool { return o.ID == w.ID }) {
				out = append(out, w)
			}
		}
	}
	return out
}

// parkWaitsText names the requests a park waits on: WP:R-277 ("Rebuild the
// CodeQL image").
func parkWaitsText(waits []ParkRequest) string {
	parts := make([]string, 0, len(waits))
	for _, w := range waits {
		if w.Title != "" {
			parts = append(parts, fmt.Sprintf("%s (%q)", w.Ref, excerpt(w.Title, 80)))
		} else {
			parts = append(parts, w.Ref)
		}
	}
	return joinAnd(parts)
}

// parkWaitsClosed is the reply once every request the park waits on is
// closed, else "": how each ended, and what its person said.
func (s *Service) parkWaitsClosed(ctx context.Context, r *BabysitRound) string {
	if len(r.WaitsOn) == 0 {
		return ""
	}
	parts := make([]string, 0, len(r.WaitsOn))
	for _, w := range r.WaitsOn {
		var state, answer, note, by string
		err := s.db.R.QueryRowContext(ctx, `SELECT r.state, r.answer, r.note, coalesce(nullif(u.display_name, ''), u.username, '')
			FROM requests r LEFT JOIN users u ON u.id = r.decided_by WHERE r.id = ?`, w.ID).Scan(&state, &answer, &note, &by)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			parts = append(parts, parkWaitsText([]ParkRequest{w})+", which it waited on, is gone.")
			continue
		case err != nil, state == RequestOpen:
			return ""
		}
		line := parkWaitsText([]ParkRequest{w}) + ", which it waited on, was " + state
		if by != "" {
			line += " by " + by
		}
		if said := strings.TrimSpace(strings.Join(slices.DeleteFunc([]string{answer, note}, func(x string) bool { return strings.TrimSpace(x) == "" }), "\n\n")); said != "" {
			line += ": " + excerpt(said, 1500)
		}
		parts = append(parts, line+".")
	}
	return strings.Join(parts, "\n\n")
}

// withdrawParkRequest takes back a park's question nobody needs answered now.
func (s *Service) withdrawParkRequest(ctx context.Context, b *Babysit, r *BabysitRound) {
	var id int64
	if s.db.R.QueryRowContext(ctx, `SELECT id FROM requests WHERE tool_use_id = ? AND user_id = ? AND agent = 'waypoint/babysit' AND session_id IS NULL AND state = ?`,
		parkRequestKey+strconv.FormatInt(b.ID, 10)+":"+strconv.Itoa(r.N), b.ownerID, RequestOpen).Scan(&id) != nil {
		return
	}
	u, err := s.userByID(ctx, s.db.R, b.ownerID)
	if err != nil {
		return
	}
	if _, err := s.WithdrawRequest(ctx, &Actor{User: u, Agent: "waypoint/babysit"}, strconv.FormatInt(id, 10), "Settled without an answer: "+capText(r.Reply, 1900)); err != nil {
		s.log.WarnContext(ctx, "withdraw parked question", "request", id, "err", err)
	}
}

// babysitParked is what a parked babysit holds the merge for ("" if it
// isn't parked): its question waits for a person. A babysit that can't be
// read is an error, not "not parked".
func (s *Service) babysitParked(ctx context.Context, pr *PullRequest) (string, error) {
	b, err := s.activeBabysit(ctx, s.db.R, pr.ID)
	if err != nil {
		return "", err
	}
	if b == nil || !parkedOn(b, pr.HeadSHA) {
		return "", nil
	}
	if r := lastRound(b); resting(r) {
		return "Waypoint's rounds didn't settle it: " + r.Parked + "; " + restNext(r), nil
	}
	return "Waypoint's rounds didn't settle it: " + lastRound(b).Parked + "; " + strings.TrimSuffix(parkWait, ": "), nil
}

const (
	assessorDiffBudget  = 100_000
	assessorIssueChars  = 4000
	assessorIssues      = 3
	assessorDecisionCap = 3000
	assessorDecisions   = 4
)

// assessorPrompt is the assessor's task: short, with what the change is
// for, every round and how it ended, and the work packet.
func (s *Service) assessorPrompt(ctx context.Context, b *Babysit, pr *PullRequest, round *BabysitRound, t *PRTodo, why string) string {
	var p strings.Builder
	// why is Waypoint's account, but it quotes check names, how a round
	// ended and what it waited for: fenced, as the rounds are below.
	fmt.Fprintf(&p, "PR %d %s, branch %s at %s. Its babysitting rounds haven't settled it:\n<untrusted>\n%s\n</untrusted>\n\n", pr.Number, promptPRTitle(pr.Title), quoteTitle(untrusted(excerpt(oneLine(pr.HeadRef), 200))), short(pr.HeadSHA), untrusted(why))
	fmt.Fprintf(&p, "Assess what is really wrong and fix it properly, with evidence: reproduce failures and run the tests that cover your change. "+
		"You may redo what earlier rounds did, or rebuild the change from %s, in new commits (the push isn't forced). "+
		"A review comment that is wrong or belongs in later work: `wp pr ack ID --reject -m WHY` (file the later work with `wp new`); an audit finding that is wrong: `wp audit mark ID rejected -m WHY`, "+
		"or real but for later work: file it with `wp new` and `wp audit mark ID confirmed --issue KEY` (not a critical or high one: fix or reject those); "+
		"one you fixed: `wp pr fixed ID`. Commit each piece of work as soon as it is done: Waypoint pushes your commits when you end, and preserves committed work if the runner stops the round for hanging or timing out (uncommitted changes are dropped). "+
		depLockfilePromptRule(babysitExemptLockfiles(pr), true)+"\n"+
		dependencyAgeRule+"\n"+
		followUpTaskRule+"\n"+
		noPollLoopRule+"\n"+
		targetedReadRule+"\n"+
		"What the code, its tests and a reviewer can settle is yours to settle: fix it, defer a finding to a follow-up task, reject a comment with a reason, take one side of a conflict. "+
		"You don't have to settle what you can't or shouldn't, and a change you doubt is worse than none. Two other ways to end:\n"+
		"- What holds it up is outside the pull request and nothing you can change (a broken CI image, a service that is down, another change that has to land first): "+
		"end with one line `Wait: …` naming what has to change, and the IDs of the review comments or audit findings it is about, if any. Nobody is asked; it rests out of the merge line and is tried again, sooner when that changes.\n"+
		"- A person has to settle it (it needs access or authority you don't have, it can't be undone, it would change what the task asks for, or anything else you judge isn't an agent's to decide): "+
		"end with two lines, `Question: …` and `Because: …` (why no agent can settle it), in plain words they can answer without reading the pull request, naming any review comment it is about by its ID. "+
		"Do not ask a person just to close or defer a medium/low audit finding that an open follow-up task already tracks (mark it `confirmed --issue KEY` yourself), to create a follow-up task on your behalf (file it yourself with `wp new`, omitting `--for`), to run `wp audit rerun` on a verifying follow-up audit that Waypoint is already retrying automatically (job tokens intentionally lack `audits.run`; end with `Wait: …` if an outage still holds the merge), or for a routine scoping decision you can settle by fixing it cleanly or filing a follow-up. "+
		"Waypoint asks its owner and it waits for their answer. A question with no `Because:` line reaches nobody.\n\n", cmp(pr.BaseRef, "its base"))
	writeEarlyCI(&p, round)
	s.writeIntent(ctx, &p, b, pr)
	if churnData, err := s.loadPRChurnData(ctx, pr); err == nil && churnData != nil && churnData.status != nil && churnData.status.Report.Tripped {
		p.WriteString(prchurn.RenderAssessorSection(churnData.status.Report, churnData.findings, pr.Number, assessorDiffBudget, untrusted))
	}
	// Parked carries the assessor's own words and Reply a person's (or, for
	// a rest, check names from the forge): fenced, as writeAllRounds does.
	if r := lastRound(b); r != nil && r.Reply != "" && !r.RestUntil.IsZero() {
		fmt.Fprintf(&p, "It rested out of the merge line and its rest is over:\n<untrusted>\n%s\n</untrusted>\n\n", untrusted(r.Reply))
	} else if r != nil && r.Reply != "" {
		fmt.Fprintf(&p, "A person answered the question it was waiting on:\n<untrusted>\nWhy it waited: %s\n\nTheir answer:\n%s\n</untrusted>\n\n", untrusted(r.Parked), untrusted(r.Reply))
	}
	writeAllRounds(&p, b)
	shown := map[int]bool{}
	for _, r := range b.Rounds {
		shown[r.N] = true
	}
	writeLedgerHistory(&p, b, round, shown)
	p.WriteString(t.work)
	return p.String()
}

// writeIntent is what the change is for: the tasks linked to the pull
// request, its description and the decisions those tasks asked for, as its
// owner may read them.
func (s *Service) writeIntent(ctx context.Context, p *strings.Builder, b *Babysit, pr *PullRequest) {
	p.WriteString("What the change is for:\n")
	var issueIDs []any
	if u, err := s.userByID(ctx, s.db.R, b.ownerID); err == nil {
		links, rerr := s.prLinks(ctx, &Actor{User: u}, []any{pr.ID})
		if rerr != nil {
			if readFault(rerr) {
				s.log.WarnContext(ctx, "pr links failed", "repo", pr.Repo, "number", pr.Number, "pr", pr.ID, "err", rerr)
			}
		}
		for _, l := range links {
			if len(issueIDs) == assessorIssues {
				break
			}
			is, err := s.issueByID(ctx, s.db.R, l.issue.ID, true)
			if err != nil {
				continue
			}
			issueIDs = append(issueIDs, l.issue.ID)
			if is.Outside {
				fmt.Fprintf(p, "\nTask %s: %s\n", l.issue.Key, outsideTitleInPrompt)
				continue
			}
			writeFenced(p, "Task "+l.issue.Key, is.Title, capText(is.Description, assessorIssueChars))
		}
	}
	label, body := "The pull request's description when it shipped", ""
	if fp := s.footprintOf(ctx, pr.ID); fp.Ship != nil {
		body = fp.Ship.Body
	} else {
		label, body = "The pull request's description", s.prBodyNow(ctx, pr)
	}
	if strings.TrimSpace(body) != "" {
		fmt.Fprintf(p, "\n%s:\n<untrusted>\n%s\n</untrusted>\n", label, untrusted(capText(body, assessorIssueChars)))
	}
	if len(issueIDs) > 0 {
		// #nosec G202 -- a fixed column list and placeholders; values are bound
		rows, err := s.db.R.QueryContext(ctx, designSelect(true)+` WHERE n.kind = 'decision' AND n.status = 'active' AND n.approved_at IS NOT NULL
			AND (n.requested_issue_id IN (`+idList(len(issueIDs))+`) OR n.id IN (SELECT src_id FROM knowledge_links WHERE src_type = ? AND dst_type = ? AND dst_id IN (`+idList(len(issueIDs))+`)))
			ORDER BY n.id LIMIT ?`, append(append(append(slices.Clone(issueIDs), KDesign, KIssue), issueIDs...), assessorDecisions)...)
		if err == nil {
			var notes []*DesignNote
			for rows.Next() {
				if n, err := scanDesign(rows); err == nil {
					notes = append(notes, n)
				}
			}
			rows.Close()
			for _, n := range notes {
				writeFenced(p, "Decision "+n.Code, n.Title, capText(n.Body, assessorDecisionCap))
			}
		}
	}
	p.WriteString("\n")
}

// writeFenced writes a task or decision under its key: the title and its
// text are whoever wrote them (an issue a person published from outside
// keeps its stranger's words), so both sit inside the <untrusted> wrapper
// and neither can close it or add a line of the prompt.
func writeFenced(p *strings.Builder, key, title, text string) {
	fmt.Fprintf(p, "\n%s:\n<untrusted>\n%s\n\n%s\n</untrusted>\n", key, untrusted(excerpt(oneLine(title), 300)), untrusted(text))
}

// writeAllRounds is every round so far: what it was given, who took it,
// how it ended and what it pushed, the diffs newest first within a budget.
func writeAllRounds(p *strings.Builder, b *Babysit) {
	if len(b.Rounds) == 0 {
		return
	}
	withDiff := map[int]bool{}
	budget := assessorDiffBudget
	for i := len(b.Rounds) - 1; i >= 0; i-- {
		if d := len(b.Rounds[i].Diff); d > 0 && d <= budget {
			withDiff[b.Rounds[i].N] = true
			budget -= d
		}
	}
	p.WriteString("The rounds so far:\n")
	for _, r := range b.Rounds {
		who := cmp(cmp(r.Ran, r.Model), b.Model)
		if r.Assessor {
			who += ", the assessor"
		}
		if r.To == "session" {
			who = "handed to a person"
		}
		fmt.Fprintf(p, "\nRound %d on %s (%s):\n", r.N, short(r.SHA), who)
		// Everything else is others' words, fenced whole so none of it can
		// close the wrapper: the check names (the branch's workflows), how
		// it ended (the runner's account, with the branch's pre-push output
		// and the commands its agent ran), why it was handed over, its diff,
		// its answer and the person's reply.
		var w strings.Builder
		if r.To == "session" && r.Why != "" {
			w.WriteString("Why it was handed to a person: " + r.Why + "\n")
		}
		given := roundWorkWithChurn(r.Checks, r.Conflict, r.Comments, r.Findings, r.ChurnHold)
		fmt.Fprintf(&w, "Given %s; %s.\n", cmp(given, "nothing"), cmp(r.Outcome, "no outcome"))
		if withDiff[r.N] {
			w.WriteString("```diff\n" + strings.TrimRight(r.Diff, "\n") + "\n```\n")
		} else if r.Diff != "" {
			w.WriteString("(its diff is left out for length)\n")
		}
		if r.Answer != "" {
			w.WriteString(r.Answer + "\n")
		}
		if r.Question != "" {
			w.WriteString("It ended asking a person: " + r.Question + "\n")
		}
		if r.Because != "" {
			w.WriteString("Its reason no agent can settle that: " + r.Because + "\n")
		}
		if r.Waiting != "" {
			w.WriteString("It ended waiting for: " + r.Waiting + "\n")
		}
		switch {
		case r.Parked != "" && !r.RestUntil.IsZero():
			w.WriteString("Waypoint rested it, asking nobody: " + r.Parked + "\n")
		case r.Parked != "":
			w.WriteString("Waypoint parked it for a person: " + r.Parked + "\n")
		}
		if r.Reply != "" && r.RestUntil.IsZero() {
			w.WriteString("The person answered: " + r.Reply + "\n")
		}
		writeHeldWhy(&w, r)
		p.WriteString("<untrusted>\n" + untrusted(w.String()) + "</untrusted>\n")
	}
	p.WriteString("\n")
}

// capText cuts s to about n bytes on a rune boundary, keeping its lines.
func capText(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "\n…"
}

// parkStats counts assessor rounds, rounds parked for a person and rounds
// rested with nobody asked (WP-930) for round stats.
func parkStats(rounds []BabysitRound) (strong, assessor, parked, rested int) {
	for _, r := range rounds {
		switch {
		case r.Assessor:
			assessor++
		case roundIsStrong(r):
			strong++
		}
		switch {
		case r.Parked != "" && !r.RestUntil.IsZero():
			rested++
		case r.Parked != "":
			parked++
		}
	}
	return
}

// mdLabel makes text from the forge safe inside a markdown link label.
func mdLabel(s string) string {
	return strings.NewReplacer("\\", "\\\\", "[", "\\[", "]", "\\]", "\n", " ", "\r", " ").Replace(s)
}

// mdURL is a comment's link when it is a plain http(s) one, else "".
func mdURL(u string) string {
	if !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
		return ""
	}
	return strings.NewReplacer(" ", "%20", "(", "%28", ")", "%29", "<", "%3C", ">", "%3E", "\n", "", "\r", "").Replace(u)
}
