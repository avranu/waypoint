package bugreports

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/strength"
)

// Store provides low-level persistence for bug reports, sightings, and paths.
// Held unexported on core.Service for cross-domain orchestration (WP-ADR151).
type Store struct {
	k     *kernel.Kernel
	roles RoleChecker
}

// Service is the actor-checked domain facade embedded in core.Service
// (WP-ADR151, WP-ADR172). Every exported method takes *kernel.Actor.
type Service struct {
	st    *Store
	roles RoleChecker
}

// New constructs the bugreports Store and actor-checked Service.
func New(k *kernel.Kernel, roles RoleChecker) (*Store, *Service) {
	st := &Store{k: k, roles: roles}
	return st, &Service{st: st, roles: roles}
}

const reportCols = `r.id, r.project_id, r.number, r.fingerprint,
	r.title, r.symptom, r.expected, r.evidence, r.repro, r.hypothesis,
	r.kind, r.severity, r.confidence, r.environment,
	r.commit_sha, r.branch, r.release_version,
	r.reporter_user_id, r.reporter_agent, r.reporter_model, r.reporter_effort,
	r.source_session_id, r.source_issue_id, r.source_pr_id, r.source_request_id,
	r.origin_issue_id, r.origin_depth,
	r.safety_verdict, r.safety_flags, r.safety_hash, r.safety_released_by, r.safety_released_at,
	r.state, r.investigation_issue_id, r.investigation_attempts, r.investigating_since,
	r.resolution_issue_id, r.duplicate_of_id, r.related_report_id,
	r.fixed_commit_sha, r.fixed_pr_id,
	r.decided_by, r.decided_agent, r.decided_model, r.decided_effort, r.decided_at,
	r.resolution_note, r.resolution_evidence,
	r.sighting_count, r.distinct_sighters, r.first_seen_at, r.last_seen_at,
	r.last_seen_commit, r.stale_reason, r.staleness_checked_at,
	r.created_at, r.updated_at`

const sightingCols = `id, report_id, seen_at, commit_sha, branch, environment,
	reporter_user_id, reporter_agent, reporter_model, reporter_effort,
	source_session_id, source_issue_id, source_pr_id,
	evidence_excerpt, safety_verdict, safety_flags, safety_hash`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanReport(sc rowScanner, projectKey string) (*Report, error) {
	var r Report
	var reporterUID, srcSession, srcIssue, srcPR, srcReq, originIssue sql.NullInt64
	var safetyFlagsJSON string
	var safetyRelBy, safetyRelAt sql.NullInt64
	var invIssue, invSince, resIssue, dupOf, relReport, fixedPR sql.NullInt64
	var decidedBy, decidedAt sql.NullInt64
	var firstSeen, lastSeen, createdAt, updatedAt int64
	var staleChecked sql.NullInt64
	err := sc.Scan(
		&r.ID, &r.ProjectID, &r.Number, &r.Fingerprint,
		&r.Title, &r.Symptom, &r.Expected, &r.Evidence, &r.Repro, &r.Hypothesis,
		&r.Kind, &r.Severity, &r.Confidence, &r.Environment,
		&r.CommitSHA, &r.Branch, &r.ReleaseVersion,
		&reporterUID, &r.ReporterAgent, &r.ReporterModel, &r.ReporterEffort,
		&srcSession, &srcIssue, &srcPR, &srcReq,
		&originIssue, &r.OriginDepth,
		&r.SafetyVerdict, &safetyFlagsJSON, &r.SafetyHash, &safetyRelBy, &safetyRelAt,
		&r.State, &invIssue, &r.InvestigationAttempts, &invSince,
		&resIssue, &dupOf, &relReport,
		&r.FixedCommitSHA, &fixedPR,
		&decidedBy, &r.DecidedAgent, &r.DecidedModel, &r.DecidedEffort, &decidedAt,
		&r.ResolutionNote, &r.ResolutionEvidence,
		&r.SightingCount, &r.DistinctSighters, &firstSeen, &lastSeen,
		&r.LastSeenCommit, &r.StaleReason, &staleChecked,
		&createdAt, &updatedAt,
	)
	if err != nil {
		return nil, err
	}
	r.ProjectKey = projectKey
	r.Code = FormatCode(r.Number)
	r.Ref = FormatRef(projectKey, r.Number)
	r.ReporterUserID = nullInt64Ptr(reporterUID)
	r.SourceSessionID = nullInt64Ptr(srcSession)
	r.SourceIssueID = nullInt64Ptr(srcIssue)
	r.SourcePRID = nullInt64Ptr(srcPR)
	r.SourceRequestID = nullInt64Ptr(srcReq)
	r.OriginIssueID = nullInt64Ptr(originIssue)
	r.SafetyFlags = decodeStringSlice(safetyFlagsJSON)
	r.SafetyReleasedBy = nullInt64Ptr(safetyRelBy)
	r.SafetyReleasedAt = nullTimePtr(safetyRelAt)
	r.InvestigationIssueID = nullInt64Ptr(invIssue)
	r.InvestigatingSince = nullTimePtr(invSince)
	r.ResolutionIssueID = nullInt64Ptr(resIssue)
	r.DuplicateOfID = nullInt64Ptr(dupOf)
	r.RelatedReportID = nullInt64Ptr(relReport)
	r.FixedPRID = nullInt64Ptr(fixedPR)
	r.DecidedBy = nullInt64Ptr(decidedBy)
	r.DecidedAt = nullTimePtr(decidedAt)
	r.FirstSeenAt = kernel.MillisToTime(firstSeen)
	r.LastSeenAt = kernel.MillisToTime(lastSeen)
	r.StalenessCheckedAt = nullTimePtr(staleChecked)
	r.CreatedAt = kernel.MillisToTime(createdAt)
	r.UpdatedAt = kernel.MillisToTime(updatedAt)
	return &r, nil
}

func scanSighting(sc rowScanner) (Sighting, error) {
	var s Sighting
	var seenMS int64
	var reporterUID, srcSession, srcIssue, srcPR sql.NullInt64
	var flagsJSON string
	err := sc.Scan(
		&s.ID, &s.ReportID, &seenMS, &s.CommitSHA, &s.Branch, &s.Environment,
		&reporterUID, &s.ReporterAgent, &s.ReporterModel, &s.ReporterEffort,
		&srcSession, &srcIssue, &srcPR,
		&s.EvidenceExcerpt, &s.SafetyVerdict, &flagsJSON, &s.SafetyHash,
	)
	if err != nil {
		return Sighting{}, err
	}
	s.SeenAt = kernel.MillisToTime(seenMS)
	s.ReporterUserID = nullInt64Ptr(reporterUID)
	s.SourceSessionID = nullInt64Ptr(srcSession)
	s.SourceIssueID = nullInt64Ptr(srcIssue)
	s.SourcePRID = nullInt64Ptr(srcPR)
	s.SafetyFlags = decodeStringSlice(flagsJSON)
	return s, nil
}

func nullInt64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	n := v.Int64
	return &n
}

func nullTimePtr(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := kernel.MillisToTime(v.Int64)
	return &t
}

func nullUserID(id int64) any {
	if id <= 0 {
		return nil
	}
	return id
}

func positiveIDPtr(p *int64) *int64 {
	if p == nil || *p <= 0 {
		return nil
	}
	v := *p
	return &v
}

// actorAgent returns actor's provenance agent label clipped to MaxAgent so it
// never violates SQLite's CHECK(length(...) <= 120) and remains consistent
// between stored columns and isFilingActor / sighterKey comparisons.
func actorAgent(actor *kernel.Actor) string {
	if actor == nil {
		return ""
	}
	return kernel.ClipRunes(actor.CreditAgent(), MaxAgent)
}

func decodeStringSlice(raw string) []string {
	if raw == "" || raw == "[]" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func encodeStringSlice(xs []string) string {
	if len(xs) == 0 {
		return "[]"
	}
	b, err := json.Marshal(xs)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func sighterKey(userID int64, agent string) string {
	return strconv.FormatInt(userID, 10) + ":" + agent
}

func isSystemActor(actor *kernel.Actor) bool {
	return actor != nil && actor.User != nil && actor.User.ID == 0 && !actor.IsAgent() && actor.Automation == nil
}

// canSeeUnscreened reports whether actor may view pending/hold bug reports and
// sightings without passing the agent safety read gate.
func canSeeUnscreened(actor *kernel.Actor) bool {
	return actor != nil && (actor.ActsAsPerson() || isSystemActor(actor))
}

func isSafetyVisible(verdict string) bool {
	return verdict == SafetyClear || verdict == SafetyReleased
}

// hiddenEvent marks an event about a report agents may not read yet (its
// screen is pending or on hold) the way an event about a draft is marked: the
// live feed keeps it from agent clients, and nothing is notified of it or
// reacts to it (kernel.SeesVisible), so the event feed says no more of an
// unscreened report than Get, List and MatchPaths do. It is still recorded.
func hiddenEvent(reportVerdict string) bool {
	return !isSafetyVisible(reportVerdict)
}

// withheldFrom blanks, in place, what rep carries that the reader may not
// have: the resolution note and evidence an agent wrote when it settled or
// withdrew the report. That text is written after the report's screen and is
// not covered by its safety hash, so no screen ever read it; people see it,
// and agents see only what a person wrote.
func withheldFrom(actor *kernel.Actor, rep *Report) *Report {
	if rep != nil && !canSeeUnscreened(actor) && rep.DecidedAgent != "" {
		rep.ResolutionNote, rep.ResolutionEvidence = "", ""
	}
	return rep
}

// isFilingActor reports whether actor is the reporter of rep. For non-person
// actors (which often share one user account across concurrent sessions), the
// agent identity and verified session binding must also match so another
// session cannot read or withdraw a sibling session's pending/hold report.
func isFilingActor(actor *kernel.Actor, rep *Report) bool {
	if actor == nil || actor.User == nil || rep == nil {
		return false
	}
	if isSystemActor(actor) {
		return true
	}
	if rep.ReporterUserID == nil || *rep.ReporterUserID != actor.ID() {
		return false
	}
	if actor.ActsAsPerson() {
		return true
	}
	if rep.ReporterAgent != actorAgent(actor) {
		return false
	}
	if rep.SourceSessionID != nil {
		return actor.Session == *rep.SourceSessionID
	}
	return actor.Session == 0
}

// sanitizeUnscreenedDuplicate builds an intentional fail-closed structural
// allowlist of a deduplicated report response when a non-person actor collided
// with another actor's pending/hold report, so newly added free-text fields can
// never leak across the safety gate.
func sanitizeUnscreenedDuplicate(rep *Report) *Report {
	if rep == nil {
		return nil
	}
	return &Report{
		ID:               rep.ID,
		ProjectID:        rep.ProjectID,
		ProjectKey:       rep.ProjectKey,
		Number:           rep.Number,
		Code:             rep.Code,
		Ref:              rep.Ref,
		Kind:             rep.Kind,
		Severity:         rep.Severity,
		Confidence:       rep.Confidence,
		Environment:      rep.Environment,
		SafetyVerdict:    rep.SafetyVerdict,
		State:            rep.State,
		SightingCount:    rep.SightingCount,
		DistinctSighters: rep.DistinctSighters,
		FirstSeenAt:      rep.FirstSeenAt,
		LastSeenAt:       rep.LastSeenAt,
		Paths:            rep.Paths,
		CreatedAt:        rep.CreatedAt,
		UpdatedAt:        rep.UpdatedAt,
	}
}

// auditActorLabel supplies AuditEntry.Actor whenever kernel.Auditable would
// otherwise skip the row (User.ID == 0 or Automation != nil) so every
// bug-report mutation writes audit_log unconditionally (WP-ADR172 §5).
func auditActorLabel(actor *kernel.Actor) string {
	switch {
	case actor == nil || actor.User == nil || isSystemActor(actor):
		return "system"
	case actor.Automation != nil:
		return cmp.Or(actor.Automation.Name, "automation")
	case actor.User.ID == 0:
		return cmp.Or(actorAgent(actor), "system")
	default:
		return ""
	}
}

func formatAuditDetail(action string, actor *kernel.Actor, model, effort, reason string) string {
	var parts []string
	parts = append(parts, action)
	if actor != nil {
		if ag := actorAgent(actor); ag != "" {
			parts = append(parts, "agent="+ag)
		} else if isSystemActor(actor) {
			parts = append(parts, "actor=system")
		} else if actor.User != nil && actor.User.Username != "" {
			parts = append(parts, "user="+actor.User.Username)
		}
	}
	if model != "" {
		parts = append(parts, "model="+model)
	}
	if effort != "" {
		parts = append(parts, "effort="+effort)
	}
	if reason != "" {
		parts = append(parts, "reason="+kernel.Excerpt(reason, 160))
	}
	return strings.Join(parts, " ")
}

// unrecordedModel is what the strongest-model tracker holds once a report or
// one of its sightings came from an actor with no recorded model: a person, or
// an agent the server can't place. strength.Compare reads it as an unrecorded
// finder, which only an apex model may overrule, so the bar a pruned sighting
// set is not lost with its row.
const unrecordedModel = "unknown"

// actorModel is the model and effort recorded for what actor writes, and that
// model as the rejection seatbelt compares it. For a non-person actor it is
// what the server has on record for its runner job or session
// (RoleChecker.ActorModel): never the caller's own claim in rawModel and
// rawEffort, and never its agent name, which is the X-Waypoint-Agent header a
// client sets as it likes. An actor the server can't place has no model: the
// weakest rejecter there is, and as a finder one only an apex model may
// overrule. Only a person acting directly, or the system actor, may name a
// model (a Request->Bug conversion carrying the original reporter's).
func (st *Store) actorModel(ctx context.Context, q kernel.Queryer, actor *kernel.Actor, rawModel, rawEffort, modelField, effortField string) (model, effort string, parsed strength.Model, err error) {
	eff, err := validateEffort(effortField, rawEffort)
	if err != nil {
		return "", "", strength.Model{}, err
	}
	m, err := validateModelName(modelField, rawModel)
	if err != nil {
		return "", "", strength.Model{}, err
	}
	if actor.ActsAsPerson() || isSystemActor(actor) {
		if eff == "" && m != "" {
			_, eff = strength.SplitEffort(m)
		}
		return m, eff, strength.Parse(m, eff), nil
	}
	if st.roles.ActorModel == nil {
		return "", "", strength.Model{}, nil
	}
	parsed, err = st.roles.ActorModel(ctx, q, actor)
	if err != nil {
		return "", "", strength.Model{}, err
	}
	// What is stored must fit the columns and stay a structural token; the
	// seatbelt compares parsed, the name as the server has it.
	effort, err = validateEffort(effortField, parsed.Effort)
	if err != nil {
		effort = ""
	}
	return structuralModelName(parsed.Name), effort, parsed, nil
}

// structuralModelName is a recorded model name as reporter_model and
// decided_model hold it: without the bracketed suffix some clients add
// ("claude-opus-4-7[1m]"), anything else outside modelNameRE's alphabet as a
// hyphen ("anthropic/claude-code sonnet 5.5"), and no longer than MaxModel, so
// that it still reads as the same model to strength.Parse.
func structuralModelName(name string) string {
	s := modelBracketRE.ReplaceAllString(strings.TrimSpace(name), "")
	s = strings.Trim(modelOtherRE.ReplaceAllString(s, "-"), "-")
	if len(s) > MaxModel { // ASCII by now, so bytes are characters
		s = strings.TrimRight(s[:MaxModel], "-")
	}
	return s
}

// sessionStamp is the session_id and session_issue_id of a row actor writes.
func (st *Store) sessionStamp(ctx context.Context, q kernel.Queryer, actor *kernel.Actor) (session, task any) {
	if st.roles.SessionStamp == nil {
		return nil, nil
	}
	return st.roles.SessionStamp(ctx, q, actor)
}

// unplacedAgent reports whether actor is an agent the server can't place (model
// is what actorModel gave for it, empty here). Its sighting is no evidence of
// anyone's strength, so it neither raises the rejection bar nor counts against a
// rejecter: otherwise one session-less agent could lock every open report in a
// project to apex models. A person's sighting, and a report's own reporter,
// still do (audit 5284.3).
func unplacedAgent(actor *kernel.Actor, model string) bool {
	return model == "" && !actor.ActsAsPerson() && !isSystemActor(actor)
}

// strongerModel returns whichever of (curModel, curEffort) and (candModel,
// candEffort) represents the stronger model baseline for the rejection seatbelt.
//
// A side with no recorded model is the strongest there is, since only an apex
// model may overrule it: it is kept as unrecordedModel, and nothing replaces it.
func strongerModel(curModel, curEffort, candModel, candEffort string) (string, string) {
	if curModel == unrecordedModel || candModel == "" {
		return unrecordedModel, ""
	}
	if curModel == "" {
		return candModel, candEffort
	}
	cur := strength.Parse(curModel, curEffort)
	cand := strength.Parse(candModel, candEffort)
	if v, _ := strength.Compare(cur, cand); v == strength.Weaker {
		return candModel, candEffort
	}
	return curModel, curEffort
}

func (s *Service) resolveProjectRef(ctx context.Context, projectKey, ref string) (int64, string, int, error) {
	refProj, number, ok := ParseRef(ref)
	if !ok {
		return 0, "", 0, kernel.Invalid("invalid bug report ref %q (expected B-N or KEY:B-N)", ref)
	}
	pk := strings.ToUpper(strings.TrimSpace(projectKey))
	if refProj != "" {
		if pk != "" && pk != refProj {
			return 0, "", 0, kernel.NotFound("bug report " + ref)
		}
		pk = refProj
	}
	if pk == "" {
		return 0, "", 0, kernel.Invalid("bug report ref %q requires a project key (e.g. KEY:B-N)", ref)
	}
	pid, err := s.roles.ProjectIDByKey(ctx, pk)
	if err != nil {
		return 0, "", 0, err
	}
	return pid, pk, number, nil
}

func (s *Service) resolveProjectKey(ctx context.Context, projectKey string) (int64, string, error) {
	pk := strings.ToUpper(strings.TrimSpace(projectKey))
	if pk == "" {
		return 0, "", kernel.Invalid("project key is required")
	}
	pid, err := s.roles.ProjectIDByKey(ctx, pk)
	if err != nil {
		return 0, "", err
	}
	return pid, pk, nil
}

func (s *Service) verifyLinksInProject(ctx context.Context, projectID int64, issueIDs []*int64, prID, reqID *int64) error {
	if s.roles.VerifyIssueInProject != nil {
		for _, id := range issueIDs {
			if id != nil && *id > 0 {
				if err := s.roles.VerifyIssueInProject(ctx, projectID, *id); err != nil {
					return err
				}
			}
		}
	}
	if prID != nil && *prID > 0 && s.roles.VerifyPRInProject != nil {
		if err := s.roles.VerifyPRInProject(ctx, projectID, *prID); err != nil {
			return err
		}
	}
	if reqID != nil && *reqID > 0 && s.roles.VerifyRequestInProject != nil {
		if err := s.roles.VerifyRequestInProject(ctx, projectID, *reqID); err != nil {
			return err
		}
	}
	return nil
}

// --- Actor-checked Service methods ---

// CreateBugReport files a new bug report or atomically collapses it into a
// sighting on an existing open/investigating report with the same
// server-derived fingerprint (WP-ADR172 §2, §5, §6).
func (s *Service) CreateBugReport(ctx context.Context, actor *kernel.Actor, in CreateInput) (*CreateResult, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if err := actor.Need(kernel.PermBugReportsCreate); err != nil {
		return nil, err
	}
	pid, pk, err := s.resolveProjectKey(ctx, in.ProjectKey)
	if err != nil {
		return nil, err
	}
	if err := s.roles.RequireEdit(ctx, actor, pid); err != nil {
		return nil, err
	}
	if err := s.verifyLinksInProject(ctx, pid, []*int64{in.SourceIssueID, in.OriginIssueID}, in.SourcePRID, in.SourceRequestID); err != nil {
		return nil, err
	}
	return s.st.Create(ctx, actor, pid, pk, in)
}

// GetBugReport returns one bug report with its paths and sightings, enforcing
// the uniform agent safety read gate (WP-ADR172 §5).
func (s *Service) GetBugReport(ctx context.Context, actor *kernel.Actor, projectKey, ref string) (*Report, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	if err := actor.Need(kernel.PermBugReportsRead); err != nil {
		return nil, err
	}
	pid, pk, number, err := s.resolveProjectRef(ctx, projectKey, ref)
	if err != nil {
		return nil, err
	}
	if err := s.roles.RequireRead(ctx, actor, pid); err != nil {
		return nil, err
	}
	rep, err := s.st.getByNumber(ctx, s.st.k.DB.R, pid, pk, number)
	if err != nil {
		return nil, err
	}
	unscreenedOK := canSeeUnscreened(actor)
	if !unscreenedOK && !isSafetyVisible(rep.SafetyVerdict) && !isFilingActor(actor, rep) {
		return nil, kernel.NotFound("bug report " + rep.Ref)
	}
	paths, err := s.st.loadPaths(ctx, s.st.k.DB.R, rep.ID)
	if err != nil {
		return nil, err
	}
	rep.Paths = paths
	sightings, err := s.st.loadSightings(ctx, s.st.k.DB.R, rep.ID, !unscreenedOK)
	if err != nil {
		return nil, err
	}
	rep.Sightings = sightings
	return withheldFrom(actor, rep), nil
}

// ListBugReports lists bug reports in a project with indexed filters and LIKE
// search, enforcing the uniform agent safety read gate (WP-ADR172 §2, §5).
func (s *Service) ListBugReports(ctx context.Context, actor *kernel.Actor, f ListFilter) ([]*Report, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	if err := actor.Need(kernel.PermBugReportsRead); err != nil {
		return nil, err
	}
	pid, pk, err := s.resolveProjectKey(ctx, f.ProjectKey)
	if err != nil {
		return nil, err
	}
	if err := s.roles.RequireRead(ctx, actor, pid); err != nil {
		return nil, err
	}
	return s.st.List(ctx, actor, pid, pk, f)
}

// MatchBugReportPaths returns structural-only leads for open, cleared bug
// reports touching any of the requested paths (WP-ADR172 §4).
func (s *Service) MatchBugReportPaths(ctx context.Context, actor *kernel.Actor, in MatchPathsInput) ([]PathMatch, error) {
	if actor == nil || actor.User == nil {
		return nil, kernel.ErrUnauthorized
	}
	if err := actor.Need(kernel.PermBugReportsRead); err != nil {
		return nil, err
	}
	pid, pk, err := s.resolveProjectKey(ctx, in.ProjectKey)
	if err != nil {
		return nil, err
	}
	if err := s.roles.RequireRead(ctx, actor, pid); err != nil {
		return nil, err
	}
	return s.st.MatchPaths(ctx, pid, pk, in)
}

// AddBugReportSighting records a corroborating sighting on an active bug
// report, reopening stale reports and enforcing cooldown and retention bounds.
func (s *Service) AddBugReportSighting(ctx context.Context, actor *kernel.Actor, projectKey, ref string, in SightingInput) (*SightingResult, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if err := actor.Need(kernel.PermBugReportsCreate); err != nil {
		return nil, err
	}
	pid, pk, number, err := s.resolveProjectRef(ctx, projectKey, ref)
	if err != nil {
		return nil, err
	}
	if err := s.roles.RequireEdit(ctx, actor, pid); err != nil {
		return nil, err
	}
	if err := s.verifyLinksInProject(ctx, pid, []*int64{in.SourceIssueID}, in.SourcePRID, nil); err != nil {
		return nil, err
	}
	return s.st.AddSighting(ctx, actor, pid, pk, number, in)
}

// SettleBugReport transitions an active bug report to confirmed, fixed,
// duplicate, or invalid, enforcing outcome requirements and the model-strength
// rejection seatbelt (WP-ADR172 §5).
func (s *Service) SettleBugReport(ctx context.Context, actor *kernel.Actor, projectKey, ref string, in SettleInput) (*Report, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if err := actor.Need(kernel.PermBugReportsSettle); err != nil {
		return nil, err
	}
	pid, pk, number, err := s.resolveProjectRef(ctx, projectKey, ref)
	if err != nil {
		return nil, err
	}
	if err := s.roles.RequireEdit(ctx, actor, pid); err != nil {
		return nil, err
	}
	targetState := strings.ToLower(strings.TrimSpace(in.State))
	in.State = targetState
	switch targetState {
	case StateConfirmed:
		if err := s.verifyLinksInProject(ctx, pid, []*int64{in.ResolutionIssueID}, nil, nil); err != nil {
			return nil, err
		}
	case StateFixed:
		if err := s.verifyLinksInProject(ctx, pid, nil, in.FixedPRID, nil); err != nil {
			return nil, err
		}
	}
	return s.st.Settle(ctx, actor, pid, pk, number, in)
}

// WithdrawBugReport withdraws an active bug report. Allowed for the filing
// reporter (including their own pending/hold reports) or a direct person who
// is project owner/admin (never an agent running under an owner/admin account).
func (s *Service) WithdrawBugReport(ctx context.Context, actor *kernel.Actor, projectKey, ref, note string) (*Report, error) {
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	if err := actor.Need(kernel.PermBugReportsCreate); err != nil {
		return nil, err
	}
	pid, pk, number, err := s.resolveProjectRef(ctx, projectKey, ref)
	if err != nil {
		return nil, err
	}
	if err := s.roles.RequireRead(ctx, actor, pid); err != nil {
		return nil, err
	}
	// Only a direct person (or internal system actor) gets owner/admin withdraw
	// authority across other actors' reports; agents running under an owner/admin
	// user account may withdraw ONLY their own filed reports (WP-ADR172 §5).
	isDirectOwnerOrAdmin := isSystemActor(actor)
	if !isDirectOwnerOrAdmin && actor.ActsAsPerson() {
		isDirectOwnerOrAdmin = actor.IsAdmin()
		if !isDirectOwnerOrAdmin && s.roles.RequireOwner != nil {
			isDirectOwnerOrAdmin = s.roles.RequireOwner(ctx, actor, pid) == nil
		}
	}
	return s.st.Withdraw(ctx, actor, pid, pk, number, note, isDirectOwnerOrAdmin)
}

// ReleaseBugReportSafety allows a person acting directly to release a
// pending/hold bug report for agents, optionally checking expectedHash to
// guard against concurrent changes (WP-ADR172 §5).
func (s *Service) ReleaseBugReportSafety(ctx context.Context, actor *kernel.Actor, projectKey, ref, expectedHash string) (*Report, error) {
	if err := actor.RequirePersonDirect("releasing a bug report safety hold"); err != nil {
		return nil, err
	}
	if err := actor.CanWrite(); err != nil {
		return nil, err
	}
	pid, pk, number, err := s.resolveProjectRef(ctx, projectKey, ref)
	if err != nil {
		return nil, err
	}
	if err := s.roles.RequireEdit(ctx, actor, pid); err != nil {
		return nil, err
	}
	return s.st.ReleaseSafety(ctx, actor, pid, pk, number, expectedHash)
}

// --- Store persistence ---

// Create inserts a new bug report or collapses into an active fingerprint match.
func (st *Store) Create(ctx context.Context, actor *kernel.Actor, projectID int64, projectKey string, in CreateInput) (*CreateResult, error) {
	symptom, err := validateAndRedact("symptom", in.Symptom, MaxSymptom, true)
	if err != nil {
		return nil, err
	}
	rawTitle := strings.TrimSpace(in.Title)
	if rawTitle == "" {
		rawTitle = kernel.ClipRunes(firstNonEmptyLine(symptom), MaxTitle)
	}
	title, err := validateAndRedact("title", rawTitle, MaxTitle, true)
	if err != nil {
		return nil, err
	}
	expected, err := validateAndRedact("expected", in.Expected, MaxExpected, false)
	if err != nil {
		return nil, err
	}
	evidence, err := validateAndRedact("evidence", in.Evidence, MaxEvidence, false)
	if err != nil {
		return nil, err
	}
	repro, err := validateAndRedact("repro", in.Repro, MaxRepro, false)
	if err != nil {
		return nil, err
	}
	hypothesis, err := validateAndRedact("hypothesis", in.Hypothesis, MaxHypothesis, false)
	if err != nil {
		return nil, err
	}
	kind, err := validateKind(in.Kind)
	if err != nil {
		return nil, err
	}
	severity, err := validateSeverity(in.Severity)
	if err != nil {
		return nil, err
	}
	confidence, err := validateConfidence(in.Confidence)
	if err != nil {
		return nil, err
	}
	env, err := validateEnvironment(in.Environment)
	if err != nil {
		return nil, err
	}
	commitSHA, err := validateCommitSHA("commit_sha", in.CommitSHA)
	if err != nil {
		return nil, err
	}
	branch, err := validatePlainOptional("branch", in.Branch, MaxBranch)
	if err != nil {
		return nil, err
	}
	relVer, err := validatePlainOptional("release_version", in.ReleaseVersion, MaxReleaseVersion)
	if err != nil {
		return nil, err
	}
	paths, err := validatePaths(in.Paths)
	if err != nil {
		return nil, err
	}
	in.SourceIssueID = positiveIDPtr(in.SourceIssueID)
	in.SourcePRID = positiveIDPtr(in.SourcePRID)
	in.SourceRequestID = positiveIDPtr(in.SourceRequestID)
	in.OriginIssueID = positiveIDPtr(in.OriginIssueID)
	reporterAgent := actorAgent(actor)

	// Server-derived fingerprint only; only internal system actors may supply
	// an explicit "sys:" dedupe key (WP-ADR172 §6).
	var fingerprint string
	sysKey := strings.TrimSpace(in.SystemDedupeKey)
	if sysKey != "" {
		if !isSystemActor(actor) {
			return nil, kernel.Invalid("only internal system actors may supply a system dedupe key")
		}
		if !strings.HasPrefix(sysKey, "sys:") || len(sysKey) <= 4 || len(sysKey) > MaxSystemDedupeKey {
			return nil, kernel.Invalid("system dedupe key must start with \"sys:\" and be 5-%d characters", MaxSystemDedupeKey)
		}
		fingerprint = sysKey
	} else {
		fingerprint = ComputeFingerprint(kind, paths, title, symptom, evidence)
	}

	safetyVerdict := SafetyPending
	var safetyRelBy, safetyRelAt any
	if actor.ActsAsPerson() || isSystemActor(actor) {
		safetyVerdict = SafetyClear
		if strings.EqualFold(strings.TrimSpace(in.InitialSafetyVerdict), SafetyReleased) {
			safetyVerdict = SafetyReleased
			if actor.ID() > 0 {
				safetyRelBy = actor.ID()
				safetyRelAt = st.k.NowMS()
			}
		}
	}
	safetyHash := ReportSafetyHash(title, symptom, expected, evidence, repro, hypothesis)
	originDepth := max(in.OriginDepth, 0)
	if actor.ActsAsPerson() || isSystemActor(actor) {
		originDepth = 0
	}

	var out CreateResult
	nowMS := st.k.NowMS()
	dayStartMS := st.k.Now().UTC().Truncate(24 * time.Hour).UnixMilli()

	err = st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		sessionID, err := resolveVerifiedSessionID(ctx, t, actor, in.SourceSessionID)
		if err != nil {
			return err
		}
		reporterModel, reporterEffort, _, err := st.actorModel(ctx, t, actor, in.ReporterModel, in.ReporterEffort, "reporter_model", "reporter_effort")
		if err != nil {
			return err
		}

		// 1. Atomic collision check against open/investigating reports.
		existing, err := st.findByFingerprintAndStates(ctx, t, projectID, projectKey, fingerprint, StateOpen, StateInvestigating)
		if err != nil {
			return err
		}
		if existing != nil {
			sIn := SightingInput{
				CommitSHA:       commitSHA,
				Branch:          branch,
				Environment:     env,
				ReporterModel:   reporterModel,
				ReporterEffort:  reporterEffort,
				SourceSessionID: sessionID,
				SourceIssueID:   in.SourceIssueID,
				SourcePRID:      in.SourcePRID,
				EvidenceExcerpt: kernel.ClipRunes(cmp.Or(evidence, symptom), MaxSightingEvidence),
			}
			sRes, err := st.recordSightingTx(ctx, t, actor, existing, sIn, nowMS, false)
			if err != nil {
				return err
			}
			rep := withheldFrom(actor, sRes.Report)
			if !canSeeUnscreened(actor) && !isSafetyVisible(rep.SafetyVerdict) && !isFilingActor(actor, rep) {
				rep = sanitizeUnscreenedDuplicate(rep)
			}
			out = CreateResult{
				Report:       rep,
				Deduplicated: true,
				CooldownHit:  sRes.CooldownHit,
			}
			if sRes.Sighting != nil {
				out.SightingID = sRes.Sighting.ID
			}
			return nil
		}

		// 2. If a stale report has the same fingerprint, reopen it with a sighting.
		staleRep, err := st.findByFingerprintAndStates(ctx, t, projectID, projectKey, fingerprint, StateStale)
		if err != nil {
			return err
		}
		if staleRep != nil {
			sIn := SightingInput{
				CommitSHA:       commitSHA,
				Branch:          branch,
				Environment:     env,
				ReporterModel:   reporterModel,
				ReporterEffort:  reporterEffort,
				SourceSessionID: sessionID,
				SourceIssueID:   in.SourceIssueID,
				SourcePRID:      in.SourcePRID,
				EvidenceExcerpt: kernel.ClipRunes(cmp.Or(evidence, symptom), MaxSightingEvidence),
			}
			sRes, err := st.recordSightingTx(ctx, t, actor, staleRep, sIn, nowMS, true)
			if err != nil {
				return err
			}
			rep := withheldFrom(actor, sRes.Report)
			if !canSeeUnscreened(actor) && !isSafetyVisible(rep.SafetyVerdict) && !isFilingActor(actor, rep) {
				rep = sanitizeUnscreenedDuplicate(rep)
			}
			out = CreateResult{
				Report:       rep,
				Deduplicated: true,
				Reopened:     sRes.Reopened,
				CooldownHit:  sRes.CooldownHit,
			}
			if sRes.Sighting != nil {
				out.SightingID = sRes.Sighting.ID
			}
			return nil
		}

		// 3. Enforce per-(user_id, project_id, day) rate limit for new distinct reports.
		// Non-person actors without a verified session get the strictest bucket.
		if !actor.ActsAsPerson() && !isSystemActor(actor) && actor.ID() > 0 {
			limit := DailyReportLimitNoSession
			if sessionID != nil && *sessionID > 0 {
				limit = DailyReportLimitSession
			}
			var count int
			if err := t.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM bug_reports WHERE project_id = ? AND reporter_user_id = ? AND created_at >= ?`,
				projectID, actor.ID(), dayStartMS).Scan(&count); err != nil {
				return err
			}
			if count >= limit {
				return fmt.Errorf("daily bug report limit (%d/day) reached for project %s: %w", limit, projectKey, ErrRateLimited)
			}
		}

		// 4. Prior invalid check: warn without blocking (prevents fingerprint poisoning).
		priorInvalid, err := st.findByFingerprintAndStates(ctx, t, projectID, projectKey, fingerprint, StateInvalid)
		if err != nil {
			return err
		}
		if priorInvalid != nil && (canSeeUnscreened(actor) || isSafetyVisible(priorInvalid.SafetyVerdict)) {
			withheldFrom(actor, priorInvalid)
			out.PriorInvalid = &PriorInvalidWarning{
				Ref:                priorInvalid.Ref,
				Code:               priorInvalid.Code,
				ResolutionNote:     priorInvalid.ResolutionNote,
				ResolutionEvidence: priorInvalid.ResolutionEvidence,
			}
		}

		// 5. Prior fixed check: never auto-reopen; link new open report via related_report_id.
		var relatedReportID any
		priorFixed, err := st.findByFingerprintAndStates(ctx, t, projectID, projectKey, fingerprint, StateFixed)
		if err != nil {
			return err
		}
		if priorFixed != nil {
			relatedReportID = priorFixed.ID
			out.RegressionOf = priorFixed.Ref
		}

		// 6. Allocate next project-scoped B-N number and insert.
		var number int
		if err := t.QueryRowContext(ctx, `SELECT coalesce(max(number), 0) + 1 FROM bug_reports WHERE project_id = ?`, projectID).Scan(&number); err != nil {
			return err
		}
		seenSightersJSON := encodeStringSlice([]string{sighterKey(actor.ID(), reporterAgent)})
		strongModel, strongEffort := strongerModel("", "", reporterModel, reporterEffort)
		stampSession, stampTask := st.sessionStamp(ctx, t, actor)
		res, err := t.ExecContext(ctx, `INSERT INTO bug_reports(
			project_id, number, fingerprint,
			title, symptom, expected, evidence, repro, hypothesis,
			kind, severity, confidence, environment,
			commit_sha, branch, release_version,
			reporter_user_id, reporter_agent, reporter_model, reporter_effort,
			source_session_id, source_issue_id, source_pr_id, source_request_id,
			origin_issue_id, origin_depth, session_id, session_issue_id,
			safety_verdict, safety_flags, safety_hash, safety_released_by, safety_released_at,
			state, related_report_id,
			sighting_count, distinct_sighters, seen_sighters, strongest_model, strongest_effort,
			first_seen_at, last_seen_at, last_seen_commit,
			created_at, updated_at
		) VALUES (
			?,?,?,
			?,?,?,?,?,?,
			?,?,?,?,
			?,?,?,
			?,?,?,?,
			?,?,?,?,
			?,?,?,?,
			?,'[]',?,?,?,
			'open',?,
			1,1,?,?,?,
			?,?,?,
			?,?
		)`,
			projectID, number, fingerprint,
			title, symptom, expected, evidence, repro, hypothesis,
			kind, severity, confidence, env,
			commitSHA, branch, relVer,
			nullUserID(actor.ID()), reporterAgent, reporterModel, reporterEffort,
			kernel.NullInt(sessionID), kernel.NullInt(in.SourceIssueID), kernel.NullInt(in.SourcePRID), kernel.NullInt(in.SourceRequestID),
			kernel.NullInt(in.OriginIssueID), originDepth, stampSession, stampTask,
			safetyVerdict, safetyHash, safetyRelBy, safetyRelAt,
			relatedReportID,
			seenSightersJSON, strongModel, strongEffort,
			nowMS, nowMS, commitSHA,
			nowMS, nowMS,
		)
		if err != nil {
			return err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		for _, p := range paths {
			if _, err := t.ExecContext(ctx,
				`INSERT INTO bug_report_paths(report_id, project_id, repo, path, symbol) VALUES (?,?,?,?,?)`,
				id, projectID, p.Repo, p.Path, p.Symbol); err != nil {
				return err
			}
		}

		ref := FormatRef(projectKey, number)
		t.Emit(&kernel.Event{
			Kind:      kernel.EvBugReportCreated,
			Draft:     hiddenEvent(safetyVerdict),
			ProjectID: projectID,
			Field:     "state",
			New:       StateOpen,
			Data: map[string]any{
				"report_id":      id,
				"number":         number,
				"ref":            ref,
				"code":           FormatCode(number),
				"kind":           kind,
				"severity":       severity,
				"safety_verdict": safetyVerdict,
			},
		})
		t.Audit(kernel.AuditEntry{
			Action:     "bug_report.create",
			Category:   kernel.AuditControl,
			ProjectID:  projectID,
			TargetType: "bug_report",
			TargetID:   id,
			Target:     ref,
			Actor:      auditActorLabel(actor),
			Detail:     formatAuditDetail("created "+ref, actor, reporterModel, reporterEffort, title),
		})

		rep, err := st.getByIDTx(ctx, t, id, projectKey)
		if err != nil {
			return err
		}
		rep.Paths = paths
		out.Report = rep
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// AddSighting records a corroborating sighting on an existing report by number.
func (st *Store) AddSighting(ctx context.Context, actor *kernel.Actor, projectID int64, projectKey string, number int, in SightingInput) (*SightingResult, error) {
	commitSHA, err := validateCommitSHA("commit_sha", in.CommitSHA)
	if err != nil {
		return nil, err
	}
	branch, err := validatePlainOptional("branch", in.Branch, MaxBranch)
	if err != nil {
		return nil, err
	}
	env, err := validateEnvironment(in.Environment)
	if err != nil {
		return nil, err
	}
	excerpt, err := validateAndRedact("evidence_excerpt", in.EvidenceExcerpt, MaxSightingEvidence, false)
	if err != nil {
		return nil, err
	}
	in.CommitSHA = commitSHA
	in.Branch = branch
	in.Environment = env
	in.EvidenceExcerpt = excerpt
	in.SourceIssueID = positiveIDPtr(in.SourceIssueID)
	in.SourcePRID = positiveIDPtr(in.SourcePRID)

	var out *SightingResult
	nowMS := st.k.NowMS()
	err = st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		rep, err := st.getByNumber(ctx, t, projectID, projectKey, number)
		if err != nil {
			return err
		}
		if !canSeeUnscreened(actor) && !isSafetyVisible(rep.SafetyVerdict) && !isFilingActor(actor, rep) {
			return kernel.NotFound("bug report " + rep.Ref)
		}
		if isTerminalState(rep.State) {
			return kernel.Invalid("cannot add sighting to %s bug report %s", rep.State, rep.Ref)
		}
		sessionID, err := resolveVerifiedSessionID(ctx, t, actor, in.SourceSessionID)
		if err != nil {
			return err
		}
		in.SourceSessionID = sessionID
		in.ReporterModel, in.ReporterEffort, _, err = st.actorModel(ctx, t, actor, in.ReporterModel, in.ReporterEffort, "reporter_model", "reporter_effort")
		if err != nil {
			return err
		}
		reopen := rep.State == StateStale
		out, err = st.recordSightingTx(ctx, t, actor, rep, in, nowMS, reopen)
		if err != nil {
			return err
		}
		withheldFrom(actor, out.Report)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// recordSightingTx adds actor's sighting to rep. in is already validated, and
// in.ReporterModel and in.ReporterEffort are what actorModel gave for actor,
// not what the caller sent.
func (st *Store) recordSightingTx(ctx context.Context, t *kernel.Tx, actor *kernel.Actor, rep *Report, in SightingInput, nowMS int64, reopen bool) (*SightingResult, error) {
	cutoff := nowMS - SightingCooldown.Milliseconds()
	// Per-(user_id, session_id, report_id) cooldown prevents loops from
	// inflating ranking (WP-ADR172 §5). Reopening a stale report bypasses
	// cooldown because the report has aged into staleness.
	if !reopen && !isSystemActor(actor) && actor.ID() > 0 {
		hit, err := st.inSightingCooldownTx(ctx, t, rep, actor.ID(), in.SourceSessionID, cutoff)
		if err != nil {
			return nil, err
		}
		if hit {
			paths, err := st.loadPaths(ctx, t, rep.ID)
			if err != nil {
				return nil, err
			}
			rep.Paths = paths
			return &SightingResult{Report: rep, CooldownHit: true}, nil
		}
	}

	reporterAgent := actorAgent(actor)
	reporterModel := in.ReporterModel
	reporterEffort := in.ReporterEffort
	sightingVerdict := SafetyPending
	if actor.ActsAsPerson() || isSystemActor(actor) {
		sightingVerdict = SafetyClear
	}
	sightingHash := SightingSafetyHash(in.EvidenceExcerpt)

	// Load pruning-resilient sighter set and strongest model trackers.
	var seenJSON, curStrongModel, curStrongEffort string
	if err := t.QueryRowContext(ctx,
		`SELECT seen_sighters, strongest_model, strongest_effort FROM bug_reports WHERE id = ?`,
		rep.ID).Scan(&seenJSON, &curStrongModel, &curStrongEffort); err != nil {
		return nil, err
	}
	seenList := decodeStringSlice(seenJSON)
	sk := sighterKey(actor.ID(), reporterAgent)
	distinctIncr := 0
	if !slices.Contains(seenList, sk) {
		seenList = append(seenList, sk)
		distinctIncr = 1
	}
	nextStrongModel, nextStrongEffort := curStrongModel, curStrongEffort
	if !unplacedAgent(actor, reporterModel) {
		nextStrongModel, nextStrongEffort = strongerModel(curStrongModel, curStrongEffort, reporterModel, reporterEffort)
	}

	stampSession, stampTask := st.sessionStamp(ctx, t, actor)
	res, err := t.ExecContext(ctx, `INSERT INTO bug_report_sightings(
		report_id, seen_at, commit_sha, branch, environment,
		reporter_user_id, reporter_agent, reporter_model, reporter_effort,
		source_session_id, source_issue_id, source_pr_id, session_id, session_issue_id,
		evidence_excerpt, safety_verdict, safety_flags, safety_hash
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'[]',?)`,
		rep.ID, nowMS, in.CommitSHA, in.Branch, in.Environment,
		nullUserID(actor.ID()), reporterAgent, reporterModel, reporterEffort,
		kernel.NullInt(in.SourceSessionID), kernel.NullInt(in.SourceIssueID), kernel.NullInt(in.SourcePRID), stampSession, stampTask,
		in.EvidenceExcerpt, sightingVerdict, sightingHash,
	)
	if err != nil {
		return nil, err
	}
	sightingID, err := res.LastInsertId()
	if err != nil {
		return nil, err
	}

	// Prune detailed sighting rows outside the active cooldown window to keep
	// first 3 + latest 7 rows without evicting rows still needed by cooldown.
	if _, err := t.ExecContext(ctx, `DELETE FROM bug_report_sightings
		WHERE report_id = ?
		  AND seen_at <= ?
		  AND id NOT IN (SELECT id FROM bug_report_sightings WHERE report_id = ? ORDER BY id ASC LIMIT ?)
		  AND id NOT IN (SELECT id FROM bug_report_sightings WHERE report_id = ? ORDER BY id DESC LIMIT ?)`,
		rep.ID, cutoff, rep.ID, SightingKeepFirst, rep.ID, SightingKeepLatest); err != nil {
		return nil, err
	}

	nextCommit := rep.LastSeenCommit
	if in.CommitSHA != "" {
		nextCommit = in.CommitSHA
	}
	nextState := rep.State
	nextStaleReason := rep.StaleReason
	if reopen {
		nextState = StateOpen
		nextStaleReason = ""
	}
	if _, err := t.ExecContext(ctx, `UPDATE bug_reports
		SET sighting_count = sighting_count + 1,
		    distinct_sighters = distinct_sighters + ?,
		    seen_sighters = ?,
		    strongest_model = ?,
		    strongest_effort = ?,
		    last_seen_at = ?,
		    last_seen_commit = ?,
		    state = ?,
		    stale_reason = ?,
		    updated_at = ?
		WHERE id = ?`,
		distinctIncr, encodeStringSlice(seenList), nextStrongModel, nextStrongEffort,
		nowMS, nextCommit, nextState, nextStaleReason, nowMS, rep.ID); err != nil {
		return nil, err
	}

	if reopen {
		t.Emit(&kernel.Event{
			Kind:      kernel.EvBugReportReopened,
			Draft:     hiddenEvent(rep.SafetyVerdict),
			ProjectID: rep.ProjectID,
			Field:     "state",
			Old:       rep.State,
			New:       StateOpen,
			Data: map[string]any{
				"report_id":   rep.ID,
				"ref":         rep.Ref,
				"code":        rep.Code,
				"sighting_id": sightingID,
			},
		})
	}
	t.Emit(&kernel.Event{
		Kind:      kernel.EvBugReportSighted,
		Draft:     hiddenEvent(rep.SafetyVerdict),
		ProjectID: rep.ProjectID,
		Field:     "sighting_count",
		Old:       kernel.Itoa64(int64(rep.SightingCount)),
		New:       kernel.Itoa64(int64(rep.SightingCount + 1)),
		Data: map[string]any{
			"report_id":      rep.ID,
			"ref":            rep.Ref,
			"code":           rep.Code,
			"sighting_id":    sightingID,
			"safety_verdict": sightingVerdict,
		},
	})
	t.Audit(kernel.AuditEntry{
		Action:     "bug_report.sight",
		Category:   kernel.AuditControl,
		ProjectID:  rep.ProjectID,
		TargetType: "bug_report",
		TargetID:   rep.ID,
		Target:     rep.Ref,
		Actor:      auditActorLabel(actor),
		Detail:     formatAuditDetail("sighted "+rep.Ref, actor, reporterModel, reporterEffort, in.EvidenceExcerpt),
	})

	updated, err := st.getByIDTx(ctx, t, rep.ID, rep.ProjectKey)
	if err != nil {
		return nil, err
	}
	paths, err := st.loadPaths(ctx, t, rep.ID)
	if err != nil {
		return nil, err
	}
	updated.Paths = paths
	sighting := &Sighting{
		ID:              sightingID,
		ReportID:        rep.ID,
		SeenAt:          kernel.MillisToTime(nowMS),
		CommitSHA:       in.CommitSHA,
		Branch:          in.Branch,
		Environment:     in.Environment,
		ReporterUserID:  nullInt64Ptr(sql.NullInt64{Int64: actor.ID(), Valid: actor.ID() > 0}),
		ReporterAgent:   reporterAgent,
		ReporterModel:   reporterModel,
		ReporterEffort:  reporterEffort,
		SourceSessionID: in.SourceSessionID,
		SourceIssueID:   in.SourceIssueID,
		SourcePRID:      in.SourcePRID,
		EvidenceExcerpt: in.EvidenceExcerpt,
		SafetyVerdict:   sightingVerdict,
		SafetyHash:      sightingHash,
	}
	return &SightingResult{
		Report:   updated,
		Sighting: sighting,
		Reopened: reopen,
	}, nil
}

func (st *Store) inSightingCooldownTx(ctx context.Context, t *kernel.Tx, rep *Report, userID int64, sessionID *int64, cutoffMS int64) (bool, error) {
	// Check initial filing on bug_reports itself.
	if rep.ReporterUserID != nil && *rep.ReporterUserID == userID && rep.FirstSeenAt.UnixMilli() > cutoffMS {
		sameSess := (rep.SourceSessionID == nil && sessionID == nil) ||
			(rep.SourceSessionID != nil && sessionID != nil && *rep.SourceSessionID == *sessionID)
		if sameSess {
			return true, nil
		}
	}
	// Check prior corroborating sightings.
	var n int
	var err error
	if sessionID != nil && *sessionID > 0 {
		err = t.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM bug_report_sightings WHERE report_id = ? AND reporter_user_id = ? AND source_session_id = ? AND seen_at > ?`,
			rep.ID, userID, *sessionID, cutoffMS).Scan(&n)
	} else {
		err = t.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM bug_report_sightings WHERE report_id = ? AND reporter_user_id = ? AND source_session_id IS NULL AND seen_at > ?`,
			rep.ID, userID, cutoffMS).Scan(&n)
	}
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// Settle transitions an active bug report to confirmed, fixed, duplicate, or invalid.
func (st *Store) Settle(ctx context.Context, actor *kernel.Actor, projectID int64, projectKey string, number int, in SettleInput) (*Report, error) {
	targetState := strings.ToLower(strings.TrimSpace(in.State))
	switch targetState {
	case StateConfirmed, StateFixed, StateDuplicate, StateInvalid:
	default:
		return nil, kernel.Invalid("settlement state must be confirmed, fixed, duplicate, or invalid (got %q)", in.State)
	}
	note, err := validateAndRedact("resolution_note", in.Note, MaxResolutionNote, targetState == StateInvalid)
	if err != nil {
		return nil, err
	}
	evidence, err := validateAndRedact("resolution_evidence", in.Evidence, MaxResolutionEvidence, targetState == StateInvalid)
	if err != nil {
		return nil, err
	}
	fixedSHA, err := validateCommitSHA("fixed_commit_sha", in.FixedCommitSHA)
	if err != nil {
		return nil, err
	}
	decidedAgent := actorAgent(actor)

	// Only persist link columns that belong to targetState.
	var resIssueID, fixedPRID *int64
	var storeFixedSHA string
	switch targetState {
	case StateConfirmed:
		resIssueID = positiveIDPtr(in.ResolutionIssueID)
		if resIssueID == nil {
			return nil, kernel.Invalid("confirmed settlement requires resolution_issue_id")
		}
	case StateFixed:
		fixedPRID = positiveIDPtr(in.FixedPRID)
		if fixedSHA == "" && fixedPRID == nil {
			return nil, kernel.Invalid("fixed settlement requires fixed_commit_sha or fixed_pr_id")
		}
		storeFixedSHA = fixedSHA
	case StateDuplicate:
		if (in.DuplicateOfID == nil || *in.DuplicateOfID <= 0) && strings.TrimSpace(in.DuplicateOfRef) == "" {
			return nil, kernel.Invalid("duplicate settlement requires duplicate_of_id or duplicate_of_ref")
		}
	}

	var updated *Report
	nowMS := st.k.NowMS()
	err = st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		rep, err := st.getByNumber(ctx, t, projectID, projectKey, number)
		if err != nil {
			return err
		}
		if !canSeeUnscreened(actor) && !isSafetyVisible(rep.SafetyVerdict) {
			return kernel.NotFound("bug report " + rep.Ref)
		}
		if isTerminalState(rep.State) {
			return fmt.Errorf("bug report %s is already settled as %s: %w", rep.Ref, rep.State, kernel.ErrConflict)
		}
		decidedModel, decidedEffort, rejecter, err := st.actorModel(ctx, t, actor, in.DecidedModel, in.DecidedEffort, "decided_model", "decided_effort")
		if err != nil {
			return err
		}

		// Resolve and validate duplicate target within the same project.
		var dupOfID *int64
		if targetState == StateDuplicate {
			var target *Report
			if in.DuplicateOfID != nil && *in.DuplicateOfID > 0 {
				target, err = st.getByIDTx(ctx, t, *in.DuplicateOfID, projectKey)
				if err != nil {
					return err
				}
				if target.ProjectID != projectID {
					return kernel.NotFound("duplicate target bug report")
				}
			} else {
				refProj, dupNum, ok := ParseRef(in.DuplicateOfRef)
				if !ok {
					return kernel.Invalid("invalid duplicate_of_ref %q", in.DuplicateOfRef)
				}
				if refProj != "" && !strings.EqualFold(refProj, projectKey) {
					return kernel.NotFound("duplicate target bug report " + in.DuplicateOfRef)
				}
				target, err = st.getByNumber(ctx, t, projectID, projectKey, dupNum)
				if err != nil {
					return err
				}
			}
			// Enforce safety visibility so agents cannot probe existence of
			// pending/hold reports via duplicate settlement.
			if !canSeeUnscreened(actor) && !isSafetyVisible(target.SafetyVerdict) && !isFilingActor(actor, target) {
				return kernel.NotFound("duplicate target bug report")
			}
			if target.ID == rep.ID {
				return kernel.Invalid("bug report %s cannot be marked a duplicate of itself", rep.Ref)
			}
			// Forbid marking a duplicate of an invalid/withdrawn report (prevents
			// bypassing the invalid-rejection evidence and strength seatbelt).
			if target.State == StateInvalid || target.State == StateWithdrawn {
				return kernel.Invalid("cannot mark %s as duplicate of %s bug report %s", rep.Ref, target.State, target.Ref)
			}
			// Walk duplicate_of_id chain to prevent cycles.
			if err := st.checkDuplicateCycleTx(ctx, t, rep.ID, target.ID); err != nil {
				return err
			}
			dupOfID = &target.ID
		}

		// Model-strength seatbelt on invalid rejection (WP-ADR172 §5): people
		// and system actors can always reject; agents must be at least as strong
		// as the strongest reporter or sighting model (including pruned sightings).
		// The rejecter is the model the server has on record for the actor
		// (actorModel), so an agent it can't place rejects nothing.
		if targetState == StateInvalid && !actor.ActsAsPerson() && !isSystemActor(actor) {
			if err := st.checkRejectionStrengthTx(ctx, t, rep, rejecter); err != nil {
				return err
			}
		}

		if _, err := t.ExecContext(ctx, `UPDATE bug_reports
			SET state = ?,
			    resolution_issue_id = ?,
			    duplicate_of_id = ?,
			    fixed_commit_sha = ?,
			    fixed_pr_id = ?,
			    decided_by = ?,
			    decided_agent = ?,
			    decided_model = ?,
			    decided_effort = ?,
			    decided_at = ?,
			    resolution_note = ?,
			    resolution_evidence = ?,
			    updated_at = ?
			WHERE id = ?`,
			targetState,
			kernel.NullInt(resIssueID),
			kernel.NullInt(dupOfID),
			storeFixedSHA,
			kernel.NullInt(fixedPRID),
			nullUserID(actor.ID()),
			decidedAgent,
			decidedModel,
			decidedEffort,
			nowMS,
			note,
			evidence,
			nowMS,
			rep.ID,
		); err != nil {
			return err
		}

		t.Emit(&kernel.Event{
			Kind:      kernel.EvBugReportSettled,
			Draft:     hiddenEvent(rep.SafetyVerdict),
			ProjectID: rep.ProjectID,
			Field:     "state",
			Old:       rep.State,
			New:       targetState,
			Data: map[string]any{
				"report_id": rep.ID,
				"ref":       rep.Ref,
				"code":      rep.Code,
				"outcome":   targetState,
			},
		})
		t.Audit(kernel.AuditEntry{
			Action:     "bug_report.settle",
			Category:   kernel.AuditControl,
			ProjectID:  rep.ProjectID,
			TargetType: "bug_report",
			TargetID:   rep.ID,
			Target:     rep.Ref,
			Actor:      auditActorLabel(actor),
			Detail:     formatAuditDetail("settled "+rep.Ref+" as "+targetState, actor, decidedModel, decidedEffort, note),
		})

		updated, err = st.getByIDTx(ctx, t, rep.ID, projectKey)
		if err != nil {
			return err
		}
		updated.Paths, err = st.loadPaths(ctx, t, rep.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

func (st *Store) checkDuplicateCycleTx(ctx context.Context, t *kernel.Tx, sourceID, targetID int64) error {
	cur := targetID
	for range 32 {
		if cur == sourceID {
			return kernel.Invalid("duplicate target would create a cycle")
		}
		var next sql.NullInt64
		err := t.QueryRowContext(ctx, `SELECT duplicate_of_id FROM bug_reports WHERE id = ?`, cur).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !next.Valid {
			return nil
		}
		cur = next.Int64
	}
	return kernel.Invalid("duplicate chain is too deep or cyclic")
}

func (st *Store) checkRejectionStrengthTx(ctx context.Context, t *kernel.Tx, rep *Report, rejecter strength.Model) error {
	// 1. Check against the persisted strongest model tracker (survives sighting pruning).
	var strongModel, strongEffort string
	if err := t.QueryRowContext(ctx,
		`SELECT strongest_model, strongest_effort FROM bug_reports WHERE id = ?`,
		rep.ID).Scan(&strongModel, &strongEffort); err != nil {
		return err
	}
	if strongModel != "" || strongEffort != "" {
		m := strength.Parse(strongModel, strongEffort)
		if v, reason := strength.Compare(rejecter, m); v == strength.Weaker {
			return kernel.Forbidden("cannot reject %s as invalid: %s", rep.Ref, reason)
		}
	}
	// 2. Check against the original reporter. Only its recorded model counts,
	// not its agent name (a header the client chose): with none recorded, as
	// for a report a person filed, only an apex model may reject.
	origModel := strength.Parse(rep.ReporterModel, rep.ReporterEffort)
	if v, reason := strength.Compare(rejecter, origModel); v == strength.Weaker {
		return kernel.Forbidden("cannot reject %s as invalid: %s", rep.Ref, reason)
	}
	// 3. Defense-in-depth: check against every retained corroborating sighting.
	rows, err := t.QueryContext(ctx,
		`SELECT reporter_model, reporter_effort, reporter_agent FROM bug_report_sightings WHERE report_id = ?`,
		rep.ID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var mod, eff, agent string
		if err := rows.Scan(&mod, &eff, &agent); err != nil {
			return err
		}
		if mod == "" && agent != "" { // an unplaced agent's sighting sets no bar
			continue
		}
		m := strength.Parse(mod, eff)
		if v, reason := strength.Compare(rejecter, m); v == strength.Weaker {
			return kernel.Forbidden("cannot reject %s as invalid (corroborated by stronger sighting): %s", rep.Ref, reason)
		}
	}
	return rows.Err()
}

// Withdraw transitions an active bug report to withdrawn.
func (st *Store) Withdraw(ctx context.Context, actor *kernel.Actor, projectID int64, projectKey string, number int, note string, isDirectOwnerOrAdmin bool) (*Report, error) {
	cleanNote, err := validateAndRedact("resolution_note", note, MaxResolutionNote, false)
	if err != nil {
		return nil, err
	}
	decidedAgent := actorAgent(actor)
	var updated *Report
	nowMS := st.k.NowMS()
	err = st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		rep, err := st.getByNumber(ctx, t, projectID, projectKey, number)
		if err != nil {
			return err
		}
		allowed := isDirectOwnerOrAdmin || isFilingActor(actor, rep)
		if !allowed {
			if !canSeeUnscreened(actor) && !isSafetyVisible(rep.SafetyVerdict) {
				return kernel.NotFound("bug report " + rep.Ref)
			}
			return kernel.Forbidden("only the reporter or a project owner/admin may withdraw %s", rep.Ref)
		}
		if isTerminalState(rep.State) {
			return fmt.Errorf("bug report %s is already %s: %w", rep.Ref, rep.State, kernel.ErrConflict)
		}
		if _, err := t.ExecContext(ctx, `UPDATE bug_reports
			SET state = ?,
			    decided_by = ?,
			    decided_agent = ?,
			    decided_at = ?,
			    resolution_note = ?,
			    updated_at = ?
			WHERE id = ?`,
			StateWithdrawn, nullUserID(actor.ID()), decidedAgent, nowMS, cleanNote, nowMS, rep.ID); err != nil {
			return err
		}
		t.Emit(&kernel.Event{
			Kind:      kernel.EvBugReportWithdrawn,
			Draft:     hiddenEvent(rep.SafetyVerdict),
			ProjectID: rep.ProjectID,
			Field:     "state",
			Old:       rep.State,
			New:       StateWithdrawn,
			Data: map[string]any{
				"report_id": rep.ID,
				"ref":       rep.Ref,
				"code":      rep.Code,
			},
		})
		t.Audit(kernel.AuditEntry{
			Action:     "bug_report.withdraw",
			Category:   kernel.AuditControl,
			ProjectID:  rep.ProjectID,
			TargetType: "bug_report",
			TargetID:   rep.ID,
			Target:     rep.Ref,
			Actor:      auditActorLabel(actor),
			Detail:     formatAuditDetail("withdrew "+rep.Ref, actor, "", "", cleanNote),
		})
		updated, err = st.getByIDTx(ctx, t, rep.ID, projectKey)
		if err != nil {
			return err
		}
		updated.Paths, err = st.loadPaths(ctx, t, rep.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// ReleaseSafety marks a bug report's safety_verdict as released after checking
// optional expectedHash. Records an approval audit entry without emitting a
// state-reopen event (state did not change).
func (st *Store) ReleaseSafety(ctx context.Context, actor *kernel.Actor, projectID int64, projectKey string, number int, expectedHash string) (*Report, error) {
	var updated *Report
	nowMS := st.k.NowMS()
	err := st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		rep, err := st.getByNumber(ctx, t, projectID, projectKey, number)
		if err != nil {
			return err
		}
		if expectedHash != "" && rep.SafetyHash != expectedHash {
			return fmt.Errorf("bug report %s changed since load (expected hash %s, got %s): %w", rep.Ref, expectedHash, rep.SafetyHash, kernel.ErrConflict)
		}
		if _, err := t.ExecContext(ctx, `UPDATE bug_reports
			SET safety_verdict = ?,
			    safety_released_by = ?,
			    safety_released_at = ?,
			    updated_at = ?
			WHERE id = ?`,
			SafetyReleased, nullUserID(actor.ID()), nowMS, nowMS, rep.ID); err != nil {
			return err
		}
		t.Audit(kernel.AuditEntry{
			Action:     "bug_report.safety_release",
			Category:   kernel.AuditApproval,
			ProjectID:  rep.ProjectID,
			TargetType: "bug_report",
			TargetID:   rep.ID,
			Target:     rep.Ref,
			Actor:      auditActorLabel(actor),
			Detail:     formatAuditDetail("released safety hold on "+rep.Ref, actor, "", "", "hash="+rep.SafetyHash),
		})
		updated, err = st.getByIDTx(ctx, t, rep.ID, projectKey)
		if err != nil {
			return err
		}
		updated.Paths, err = st.loadPaths(ctx, t, rep.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return updated, nil
}

// List queries bug reports with filters, enforcing the uniform agent read gate.
func (st *Store) List(ctx context.Context, actor *kernel.Actor, projectID int64, projectKey string, f ListFilter) ([]*Report, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}
	offset := max(f.Offset, 0)

	where := []string{"r.project_id = ?"}
	args := []any{projectID}

	// Uniform agent read gate: non-person actors see ONLY clear|released.
	if !canSeeUnscreened(actor) {
		where = append(where, "r.safety_verdict IN ('clear', 'released')")
	}
	if sv := strings.TrimSpace(f.SafetyVerdict); sv != "" {
		v, err := validateSafetyVerdict(sv)
		if err != nil {
			return nil, err
		}
		where = append(where, "r.safety_verdict = ?")
		args = append(args, v)
	}
	if len(f.States) > 0 {
		validStates := make([]string, 0, len(f.States))
		for _, raw := range f.States {
			stVal, err := validateState(raw)
			if err != nil {
				return nil, err
			}
			validStates = append(validStates, stVal)
		}
		where = append(where, "r.state IN ("+kernel.Placeholders(len(validStates))+")")
		for _, s := range validStates {
			args = append(args, s)
		}
	}
	if k := strings.TrimSpace(f.Kind); k != "" {
		kv, err := validateKind(k)
		if err != nil {
			return nil, err
		}
		where = append(where, "r.kind = ?")
		args = append(args, kv)
	}
	if sev := strings.TrimSpace(f.Severity); sev != "" {
		sv, err := validateSeverity(sev)
		if err != nil {
			return nil, err
		}
		where = append(where, "r.severity = ?")
		args = append(args, sv)
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + escapeLike(q) + "%"
		where = append(where, `(lower(r.title) LIKE ? ESCAPE '\' OR lower(r.symptom) LIKE ? ESCAPE '\' OR lower('b-' || r.number) LIKE ? ESCAPE '\')`)
		args = append(args, like, like, like)
	}
	args = append(args, limit, offset)

	// #nosec G202 -- where clauses contain only static fragments and ? placeholders
	query := `SELECT ` + reportCols + ` FROM bug_reports r WHERE ` + strings.Join(where, " AND ") + ` ORDER BY r.last_seen_at DESC, r.id DESC LIMIT ? OFFSET ?`
	rows, err := st.k.DB.R.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := []*Report{}
	ids := []int64{}
	for rows.Next() {
		rep, err := scanReport(rows, projectKey)
		if err != nil {
			return nil, err
		}
		out = append(out, withheldFrom(actor, rep))
		ids = append(ids, rep.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		byID, err := st.loadPathsBulk(ctx, st.k.DB.R, ids)
		if err != nil {
			return nil, err
		}
		for _, rep := range out {
			rep.Paths = byID[rep.ID]
		}
	}
	return out, nil
}

// MatchPaths finds open, safety-cleared bug reports anchored to any of in.Paths,
// returning structural-only PathMatch entries (zero untrusted free text).
func (st *Store) MatchPaths(ctx context.Context, projectID int64, projectKey string, in MatchPathsInput) ([]PathMatch, error) {
	if len(in.Paths) == 0 {
		return []PathMatch{}, nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = DefaultMatchLimit
	}
	if limit > MaxMatchLimit {
		limit = MaxMatchLimit
	}
	cleanPaths := make([]string, 0, len(in.Paths))
	seen := make(map[string]bool, len(in.Paths))
	for _, raw := range in.Paths {
		p := strings.TrimSpace(raw)
		if p == "" || !IsPlainName(p) || seen[p] {
			continue
		}
		seen[p] = true
		cleanPaths = append(cleanPaths, p)
	}
	if len(cleanPaths) == 0 {
		return []PathMatch{}, nil
	}

	normRepo := NormalizeRepo(in.Repo)
	args := make([]any, 0, len(cleanPaths)+4)
	args = append(args, projectID)
	for _, p := range cleanPaths {
		args = append(args, p)
	}
	repoClause := ""
	if normRepo != "" {
		repoClause = " AND (bp.repo = ? OR bp.repo = '')"
		args = append(args, normRepo)
	}

	// #nosec G202 -- only ? placeholders joined in
	query := `SELECT r.id, r.number, bp.repo, bp.path, bp.symbol,
			r.kind, r.severity, r.confidence, r.sighting_count, r.first_seen_at, r.last_seen_at
		FROM bug_report_paths bp
		JOIN bug_reports r ON r.id = bp.report_id
		WHERE bp.project_id = ?
		  AND bp.path IN (` + kernel.Placeholders(len(cleanPaths)) + `)` + repoClause + `
		  AND r.state = 'open'
		  AND r.safety_verdict IN ('clear', 'released')
		ORDER BY
		  CASE r.severity WHEN 'critical' THEN 4 WHEN 'high' THEN 3 WHEN 'medium' THEN 2 ELSE 1 END DESC,
		  r.distinct_sighters DESC,
		  r.last_seen_at DESC,
		  r.id DESC,
		  bp.id ASC`

	rows, err := st.k.DB.R.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]PathMatch, 0, limit)
	seenReports := map[int64]bool{}
	for rows.Next() {
		var m PathMatch
		var number int
		var firstMS, lastMS int64
		if err := rows.Scan(
			&m.ID, &number, &m.Repo, &m.Path, &m.Symbol,
			&m.Kind, &m.Severity, &m.Confidence, &m.SightingCount, &firstMS, &lastMS,
		); err != nil {
			return nil, err
		}
		if seenReports[m.ID] {
			continue
		}
		seenReports[m.ID] = true
		m.Code = FormatCode(number)
		m.Ref = FormatRef(projectKey, number)
		m.FirstSeenAt = kernel.MillisToTime(firstMS)
		m.LastSeenAt = kernel.MillisToTime(lastMS)
		out = append(out, m)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// --- Internal Store helpers for cross-domain orchestration (Wave 2 / Phase 2) ---

// GetByID loads a report with paths and all sightings (unfiltered) by ID.
func (st *Store) GetByID(ctx context.Context, id int64, projectKey string) (*Report, error) {
	rep, err := st.getByIDTx(ctx, st.k.DB.R, id, projectKey)
	if err != nil {
		return nil, err
	}
	rep.Paths, err = st.loadPaths(ctx, st.k.DB.R, rep.ID)
	if err != nil {
		return nil, err
	}
	rep.Sightings, err = st.loadSightings(ctx, st.k.DB.R, rep.ID, false)
	if err != nil {
		return nil, err
	}
	return rep, nil
}

// validateScreenVerdict is the verdict a screen may record: clear or hold.
// Released is a person's alone (ReleaseSafety), and pending is where a row
// starts, not somewhere a screen puts it back.
func validateScreenVerdict(verdict string) (string, error) {
	v, err := validateSafetyVerdict(verdict)
	if err != nil {
		return "", err
	}
	if v != SafetyClear && v != SafetyHold {
		return "", kernel.Invalid("a safety screen records clear or hold, not %q", v)
	}
	return v, nil
}

// SetReportSafety updates a bug report's safety screening verdict and flags
// (called by core's async safety screener). If expectedHash is non-empty and
// does not match, returns kernel.ErrConflict, as it does for a report a person
// has released: a screen that ends late doesn't put it back on hold.
func (st *Store) SetReportSafety(ctx context.Context, actor *kernel.Actor, reportID int64, verdict string, flags []string, expectedHash string) error {
	v, err := validateScreenVerdict(verdict)
	if err != nil {
		return err
	}
	nowMS := st.k.NowMS()
	return st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var projectID int64
		var number int
		var projKey, curHash, curVerdict string
		err := t.QueryRowContext(ctx,
			`SELECT r.project_id, r.number, p.key, r.safety_hash, r.safety_verdict
			FROM bug_reports r JOIN projects p ON p.id = r.project_id
			WHERE r.id = ?`, reportID).Scan(&projectID, &number, &projKey, &curHash, &curVerdict)
		if errors.Is(err, sql.ErrNoRows) {
			return kernel.NotFound("bug report")
		}
		if err != nil {
			return err
		}
		if expectedHash != "" && curHash != expectedHash {
			return fmt.Errorf("bug report safety hash mismatch: %w", kernel.ErrConflict)
		}
		if curVerdict == SafetyReleased {
			return fmt.Errorf("bug report %s was released by a person; a screen doesn't replace that: %w", FormatRef(projKey, number), kernel.ErrConflict)
		}
		if _, err := t.ExecContext(ctx, `UPDATE bug_reports SET safety_verdict = ?, safety_flags = ?, updated_at = ? WHERE id = ?`,
			v, encodeStringSlice(flags), nowMS, reportID); err != nil {
			return err
		}
		ref := FormatRef(projKey, number)
		t.Audit(kernel.AuditEntry{
			Action:     "bug_report.safety_screen",
			Category:   kernel.AuditControl,
			ProjectID:  projectID,
			TargetType: "bug_report",
			TargetID:   reportID,
			Target:     ref,
			Actor:      auditActorLabel(actor),
			Detail:     formatAuditDetail("screened "+ref+" "+v, actor, "", "", strings.Join(flags, ",")),
		})
		return nil
	})
}

// SetSightingSafety updates a sighting's safety screening verdict and flags
// without disturbing the parent report's safety verdict. The verdict and the
// conflicts are SetReportSafety's.
func (st *Store) SetSightingSafety(ctx context.Context, actor *kernel.Actor, sightingID int64, verdict string, flags []string, expectedHash string) error {
	v, err := validateScreenVerdict(verdict)
	if err != nil {
		return err
	}
	return st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var reportID, projectID int64
		var number int
		var projKey, curHash, curVerdict string
		err := t.QueryRowContext(ctx,
			`SELECT s.report_id, r.project_id, r.number, p.key, s.safety_hash, s.safety_verdict
			FROM bug_report_sightings s
			JOIN bug_reports r ON r.id = s.report_id
			JOIN projects p ON p.id = r.project_id
			WHERE s.id = ?`, sightingID).Scan(&reportID, &projectID, &number, &projKey, &curHash, &curVerdict)
		if errors.Is(err, sql.ErrNoRows) {
			return kernel.NotFound("bug report sighting")
		}
		if err != nil {
			return err
		}
		if expectedHash != "" && curHash != expectedHash {
			return fmt.Errorf("sighting safety hash mismatch: %w", kernel.ErrConflict)
		}
		if curVerdict == SafetyReleased {
			return fmt.Errorf("sighting %d was released by a person; a screen doesn't replace that: %w", sightingID, kernel.ErrConflict)
		}
		if _, err := t.ExecContext(ctx, `UPDATE bug_report_sightings SET safety_verdict = ?, safety_flags = ? WHERE id = ?`,
			v, encodeStringSlice(flags), sightingID); err != nil {
			return err
		}
		ref := FormatRef(projKey, number)
		t.Audit(kernel.AuditEntry{
			Action:     "bug_report_sighting.safety_screen",
			Category:   kernel.AuditControl,
			ProjectID:  projectID,
			TargetType: "bug_report_sighting",
			TargetID:   sightingID,
			Target:     fmt.Sprintf("%s/sighting#%d", ref, sightingID),
			Actor:      auditActorLabel(actor),
			Detail:     formatAuditDetail("screened sighting "+v, actor, "", "", strings.Join(flags, ",")),
		})
		return nil
	})
}

// MarkInvestigating transitions open reports into investigating state bound to
// an investigation issue.
func (st *Store) MarkInvestigating(ctx context.Context, actor *kernel.Actor, projectID int64, reportIDs []int64, issueID int64) error {
	if len(reportIDs) == 0 || issueID <= 0 {
		return kernel.Invalid("report_ids and issue_id are required")
	}
	nowMS := st.k.NowMS()
	return st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var projKey string
		if err := t.QueryRowContext(ctx, `SELECT key FROM projects WHERE id = ?`, projectID).Scan(&projKey); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return kernel.NotFound("project")
			}
			return err
		}
		for _, rid := range reportIDs {
			var number int
			var state, verdict string
			err := t.QueryRowContext(ctx, `SELECT number, state, safety_verdict FROM bug_reports WHERE id = ? AND project_id = ?`, rid, projectID).Scan(&number, &state, &verdict)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && state != StateOpen) {
				return fmt.Errorf("bug report %d is not open in project %d: %w", rid, projectID, kernel.ErrConflict)
			}
			if err != nil {
				return err
			}
			if _, err := t.ExecContext(ctx, `UPDATE bug_reports
				SET state = ?, investigation_issue_id = ?, investigating_since = ?, updated_at = ?
				WHERE id = ?`,
				StateInvestigating, issueID, nowMS, nowMS, rid); err != nil {
				return err
			}
			ref := FormatRef(projKey, number)
			t.Emit(&kernel.Event{
				Kind:      kernel.EvBugReportInvestigating,
				Draft:     hiddenEvent(verdict),
				ProjectID: projectID,
				IssueID:   issueID,
				Field:     "state",
				Old:       StateOpen,
				New:       StateInvestigating,
				Data: map[string]any{
					"report_id": rid,
					"ref":       ref,
					"code":      FormatCode(number),
					"issue_id":  issueID,
				},
			})
			t.Audit(kernel.AuditEntry{
				Action:     "bug_report.investigate",
				Category:   kernel.AuditControl,
				ProjectID:  projectID,
				TargetType: "bug_report",
				TargetID:   rid,
				Target:     ref,
				Actor:      auditActorLabel(actor),
				Detail:     formatAuditDetail(fmt.Sprintf("bound %s to investigation issue %d", ref, issueID), actor, "", "", ""),
			})
		}
		return nil
	})
}

// ReleaseInvestigation releases any still-investigating reports bound to
// issueID back to open and increments investigation_attempts.
func (st *Store) ReleaseInvestigation(ctx context.Context, actor *kernel.Actor, issueID int64) (int, error) {
	if issueID <= 0 {
		return 0, nil
	}
	var released int
	nowMS := st.k.NowMS()
	err := st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		rows, err := t.QueryContext(ctx,
			`SELECT r.id, r.project_id, r.number, p.key, r.safety_verdict
			FROM bug_reports r JOIN projects p ON p.id = r.project_id
			WHERE r.investigation_issue_id = ? AND r.state = ?`,
			issueID, StateInvestigating)
		if err != nil {
			return err
		}
		type item struct {
			id, projectID int64
			number        int
			projKey       string
			verdict       string
		}
		var items []item
		for rows.Next() {
			var it item
			if err := rows.Scan(&it.id, &it.projectID, &it.number, &it.projKey, &it.verdict); err != nil {
				_ = rows.Close()
				return err
			}
			items = append(items, it)
		}
		rerr := rows.Err()
		_ = rows.Close()
		if rerr != nil {
			return rerr
		}
		for _, it := range items {
			if _, err := t.ExecContext(ctx, `UPDATE bug_reports
				SET state = ?,
				    investigation_issue_id = NULL,
				    investigating_since = NULL,
				    investigation_attempts = investigation_attempts + 1,
				    updated_at = ?
				WHERE id = ?`,
				StateOpen, nowMS, it.id); err != nil {
				return err
			}
			ref := FormatRef(it.projKey, it.number)
			t.Emit(&kernel.Event{
				Kind:      kernel.EvBugReportReopened,
				Draft:     hiddenEvent(it.verdict),
				ProjectID: it.projectID,
				IssueID:   issueID,
				Field:     "state",
				Old:       StateInvestigating,
				New:       StateOpen,
				Data: map[string]any{
					"report_id": it.id,
					"ref":       ref,
					"code":      FormatCode(it.number),
					"issue_id":  issueID,
				},
			})
			t.Audit(kernel.AuditEntry{
				Action:     "bug_report.release_investigation",
				Category:   kernel.AuditControl,
				ProjectID:  it.projectID,
				TargetType: "bug_report",
				TargetID:   it.id,
				Target:     ref,
				Actor:      auditActorLabel(actor),
				Detail:     formatAuditDetail(fmt.Sprintf("released %s from investigation issue %d", ref, issueID), actor, "", "", ""),
			})
			released++
		}
		return nil
	})
	return released, err
}

// MarkStale transitions an open report to stale with a reason.
func (st *Store) MarkStale(ctx context.Context, actor *kernel.Actor, reportID int64, reason string) error {
	cleanReason := kernel.Excerpt(strings.TrimSpace(reason), 500)
	nowMS := st.k.NowMS()
	return st.k.Write(ctx, actor, func(t *kernel.Tx) error {
		var projectID int64
		var number int
		var projKey, state, verdict string
		err := t.QueryRowContext(ctx,
			`SELECT r.project_id, r.number, p.key, r.state, r.safety_verdict
			FROM bug_reports r JOIN projects p ON p.id = r.project_id
			WHERE r.id = ?`, reportID).Scan(&projectID, &number, &projKey, &state, &verdict)
		if errors.Is(err, sql.ErrNoRows) {
			return kernel.NotFound("bug report")
		}
		if err != nil {
			return err
		}
		if state != StateOpen {
			return nil
		}
		if _, err := t.ExecContext(ctx, `UPDATE bug_reports
			SET state = ?, stale_reason = ?, staleness_checked_at = ?, updated_at = ?
			WHERE id = ?`,
			StateStale, cleanReason, nowMS, nowMS, reportID); err != nil {
			return err
		}
		ref := FormatRef(projKey, number)
		t.Emit(&kernel.Event{
			Kind:      kernel.EvBugReportStale,
			Draft:     hiddenEvent(verdict),
			ProjectID: projectID,
			Field:     "state",
			Old:       StateOpen,
			New:       StateStale,
			Data: map[string]any{
				"report_id": reportID,
				"ref":       ref,
				"code":      FormatCode(number),
				"reason":    cleanReason,
			},
		})
		t.Audit(kernel.AuditEntry{
			Action:     "bug_report.stale",
			Category:   kernel.AuditControl,
			ProjectID:  projectID,
			TargetType: "bug_report",
			TargetID:   reportID,
			Target:     ref,
			Actor:      auditActorLabel(actor),
			Detail:     formatAuditDetail("marked "+ref+" stale", actor, "", "", cleanReason),
		})
		return nil
	})
}

// CountOpenInvestigatingForIssue returns how many reports bound to issueID are
// still in state='investigating'.
func (st *Store) CountOpenInvestigatingForIssue(ctx context.Context, issueID int64) (int, error) {
	if issueID <= 0 {
		return 0, nil
	}
	var n int
	err := st.k.DB.R.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM bug_reports WHERE investigation_issue_id = ? AND state = ?`,
		issueID, StateInvestigating).Scan(&n)
	return n, err
}

// --- Internal query helpers ---

// resolveVerifiedSessionID returns the verified agent_sessions.id for actor.
// Non-person actors are strictly bound to actor.Session and may never override
// it with a caller-supplied explicit SourceSessionID (preventing rate-limit,
// cooldown, and filing-actor spoofing across sibling sessions). Only direct
// persons and SystemActor (e.g. Request->Bug conversion) may supply explicit.
func resolveVerifiedSessionID(ctx context.Context, q kernel.Queryer, actor *kernel.Actor, explicit *int64) (*int64, error) {
	var cand int64
	switch {
	case (actor.ActsAsPerson() || isSystemActor(actor)) && explicit != nil && *explicit > 0:
		cand = *explicit
	case actor != nil && actor.Session > 0:
		cand = actor.Session
	}
	if cand <= 0 {
		return nil, nil
	}
	var ownerID int64
	err := q.QueryRowContext(ctx, `SELECT user_id FROM agent_sessions WHERE id = ?`, cand).Scan(&ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if actor != nil && actor.ID() > 0 && !actor.ActsAsPerson() && ownerID != actor.ID() {
		return nil, nil
	}
	return &cand, nil
}

func (st *Store) getByIDTx(ctx context.Context, q kernel.Queryer, id int64, projectKey string) (*Report, error) {
	row := q.QueryRowContext(ctx, `SELECT `+reportCols+` FROM bug_reports r WHERE r.id = ?`, id)
	rep, err := scanReport(row, projectKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kernel.NotFound("bug report")
	}
	return rep, err
}

func (st *Store) getByNumber(ctx context.Context, q kernel.Queryer, projectID int64, projectKey string, number int) (*Report, error) {
	row := q.QueryRowContext(ctx, `SELECT `+reportCols+` FROM bug_reports r WHERE r.project_id = ? AND r.number = ?`, projectID, number)
	rep, err := scanReport(row, projectKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, kernel.NotFound("bug report " + FormatRef(projectKey, number))
	}
	return rep, err
}

func (st *Store) findByFingerprintAndStates(ctx context.Context, q kernel.Queryer, projectID int64, projectKey, fingerprint string, states ...string) (*Report, error) {
	if fingerprint == "" || len(states) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(states)+2)
	args = append(args, projectID, fingerprint)
	for _, s := range states {
		args = append(args, s)
	}
	// #nosec G202 -- only ? placeholders joined in
	query := `SELECT ` + reportCols + ` FROM bug_reports r
		WHERE r.project_id = ? AND r.fingerprint = ? AND r.state IN (` + kernel.Placeholders(len(states)) + `)
		ORDER BY r.updated_at DESC, r.id DESC LIMIT 1`
	rep, err := scanReport(q.QueryRowContext(ctx, query, args...), projectKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return rep, err
}

func (st *Store) loadPaths(ctx context.Context, q kernel.Queryer, reportID int64) ([]Path, error) {
	rows, err := q.QueryContext(ctx, `SELECT repo, path, symbol FROM bug_report_paths WHERE report_id = ? ORDER BY id ASC`, reportID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Path
	for rows.Next() {
		var p Path
		if err := rows.Scan(&p.Repo, &p.Path, &p.Symbol); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (st *Store) loadPathsBulk(ctx context.Context, q kernel.Queryer, reportIDs []int64) (map[int64][]Path, error) {
	if len(reportIDs) == 0 {
		return nil, nil
	}
	// #nosec G202 -- only ? placeholders joined in
	rows, err := q.QueryContext(ctx,
		`SELECT report_id, repo, path, symbol FROM bug_report_paths WHERE report_id IN (`+kernel.Placeholders(len(reportIDs))+`) ORDER BY id ASC`,
		kernel.Int64Args(reportIDs)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[int64][]Path, len(reportIDs))
	for rows.Next() {
		var rid int64
		var p Path
		if err := rows.Scan(&rid, &p.Repo, &p.Path, &p.Symbol); err != nil {
			return nil, err
		}
		out[rid] = append(out[rid], p)
	}
	return out, rows.Err()
}

func (st *Store) loadSightings(ctx context.Context, q kernel.Queryer, reportID int64, clearedOnly bool) ([]Sighting, error) {
	query := `SELECT ` + sightingCols + ` FROM bug_report_sightings WHERE report_id = ?`
	if clearedOnly {
		query += ` AND safety_verdict IN ('clear', 'released')`
	}
	query += ` ORDER BY seen_at ASC, id ASC`
	rows, err := q.QueryContext(ctx, query, reportID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Sighting
	for rows.Next() {
		s, err := scanSighting(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
