package core

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

var (
	depAgeTooNewRE    = lazyre.New(`^\s*TOO NEW\s+(\S+\s+\S+)`)
	depAgeUnknownRE   = lazyre.New(`^\s*UNKNOWN\s+`)
	depAgeErrorRE     = lazyre.New(`^::error\b[^:]*title=Dependency age::`)
	depAgeGHAErrorRE  = lazyre.New(`^##\[error\].*\bold enough from \d{4}-\d{2}-\d{2}\s+\d{2}:\d{2}(?::\d{2})?\s+UTC\b`)
	depAgeHeadRE      = lazyre.New(`^dep-age:\s+\d+\s+new dependency version`)
	depAgeOldEnoughRE = lazyre.New(`(?i)\bold enough from (\d{4}-\d{2}-\d{2})\s+(\d{2}:\d{2}(?::\d{2})?)\s+UTC\b`)
)

// parseDepAgeClear extracts the "old enough from YYYY-MM-DD HH:MM UTC" gate
// clear timestamp from a dep-age problem line. Returns zero if the line has
// no valid clear time within capAt (e.g. undated Go checksum-db or UNKNOWN
// entries that will not clear on a known schedule).
func parseDepAgeClear(l string, capAt time.Time) (time.Time, bool) {
	m := depAgeOldEnoughRE.FindStringSubmatch(l)
	if m == nil {
		return time.Time{}, false
	}
	norm := m[1] + " " + m[2] + " UTC"
	layout := "2006-01-02 15:04 UTC"
	if len(m[2]) == 8 {
		layout = "2006-01-02 15:04:05 UTC"
	}
	t, err := time.Parse(layout, norm)
	if err != nil || t.After(capAt) {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// logDepAgeWait inspects a failed CI check's log and returns the latest gate
// clear time when the check failed solely because of a dated dep-age
// ("TOO NEW ... old enough from YYYY-MM-DD HH:MM UTC") gate. If any non-dep-age
// failure, UNKNOWN dependency, or undated TOO NEW line is present in the log,
// ok is false so a normal babysitting round still runs to handle it.
//
// When all dep-age gates in the log are already in the past (cleared), until
// is returned with cleared=true so the caller can re-run the check once.
func logDepAgeWait(log string, now time.Time) (until time.Time, detail string, cleared, ok bool) {
	lines := cleanLog(log)
	if len(lines) == 0 {
		return time.Time{}, "", false, false
	}
	var latest time.Time
	var pkgs []string
	foundDepAge := false
	capAt := now.Add(waitingUntilMax)
	for _, l := range lines {
		if l == "" {
			continue
		}
		if depAgeUnknownRE.MatchString(l) {
			return time.Time{}, "", false, false
		}
		if depAgeHeadRE.MatchString(l) {
			continue
		}
		if m := depAgeTooNewRE.FindStringSubmatch(l); m != nil {
			t, ok := parseDepAgeClear(l, capAt)
			if !ok {
				return time.Time{}, "", false, false
			}
			foundDepAge = true
			pkg := strings.TrimSpace(m[1])
			if !slices.Contains(pkgs, pkg) {
				pkgs = append(pkgs, pkg)
			}
			if t.After(latest) {
				latest = t
			}
			continue
		}
		if depAgeErrorRE.MatchString(l) || depAgeGHAErrorRE.MatchString(l) {
			t, ok := parseDepAgeClear(l, capAt)
			if !ok {
				return time.Time{}, "", false, false
			}
			foundDepAge = true
			if t.After(latest) {
				latest = t
			}
			continue
		}
		for _, r := range logRules {
			if !r.re.MatchString(l) {
				continue
			}
			if r.closing {
				break
			}
			return time.Time{}, "", false, false
		}
	}
	if !foundDepAge || latest.IsZero() {
		return time.Time{}, "", false, false
	}
	summary := "dep-age"
	if len(pkgs) > 0 {
		summary = strings.Join(pkgs[:min(3, len(pkgs))], ", ")
		if len(pkgs) > 3 {
			summary += fmt.Sprintf(" (+%d more)", len(pkgs)-3)
		}
	}
	return latest, summary, !latest.After(now), true
}

// headDepAgeWait returns the dependency-age wait for pr's head when every
// failed check on that head failed solely due to dep-age (ignoring aggregator
// jobs whose failure is derived from another check).
func (s *Service) headDepAgeWait(ctx context.Context, pr *PullRequest) (until time.Time, detail string, checks []string, cleared, ok bool) {
	rows, err := s.db.R.QueryContext(ctx, `SELECT c.name, c.log FROM ci_checks c JOIN ci_heads h ON h.id = c.head_id
		WHERE h.forge_id = ? AND h.repo = ? COLLATE NOCASE AND h.sha = ? AND c.state = 'failed'`, pr.ForgeID, pr.Repo, pr.HeadSHA)
	if err != nil {
		return time.Time{}, "", nil, false, false
	}
	defer rows.Close()
	now := s.now()
	var parts []string
	for rows.Next() {
		var name, log string
		if err := rows.Scan(&name, &log); err != nil {
			return time.Time{}, "", nil, false, false
		}
		u, det, _, matched := logDepAgeWait(log, now)
		if !matched {
			if derivedFailure(log) {
				continue
			}
			return time.Time{}, "", nil, false, false
		}
		checks = append(checks, name)
		if u.After(until) {
			until = u
		}
		if det != "" && !slices.Contains(parts, det) {
			parts = append(parts, det)
		}
	}
	if rows.Err() != nil || len(checks) == 0 || until.IsZero() {
		return time.Time{}, "", nil, false, false
	}
	return until, strings.Join(parts, "; "), checks, !until.After(now), true
}

const (
	depAgeSettingPrefix = "ci_dep_age_rerun:"
	depAgeWaitPrefix    = "waiting for dependency age gate ("
	depAgeRerunPrefix   = "re-running after dependency age gate ("
)

type depAgeRerun struct {
	SHA string `json:"sha"`
	At  int64  `json:"at"`
}

func depAgeSettingKey(babysitID int64) string {
	return depAgeSettingPrefix + strconv.FormatInt(babysitID, 10)
}

func (s *Service) depAgeRerunState(ctx context.Context, b *Babysit) depAgeRerun {
	var st depAgeRerun
	if v, err := s.serverSetting(ctx, s.db.R, depAgeSettingKey(b.ID)); err == nil && v != "" {
		_ = json.Unmarshal([]byte(v), &st)
	}
	return st
}

func (s *Service) saveDepAgeRerun(ctx context.Context, b *Babysit, st depAgeRerun) {
	if v, err := json.Marshal(st); err == nil {
		s.putSetting(ctx, depAgeSettingKey(b.ID), string(v))
	}
}

// depAgeOver forgets a babysit's dep-age rerun record once its checks pass.
func (s *Service) depAgeOver(ctx context.Context, b *Babysit) {
	if st := s.depAgeRerunState(ctx, b); st.SHA != "" || st.At > 0 {
		s.dropSetting(ctx, depAgeSettingKey(b.ID))
	}
}

// waitForDepAge handles a head whose only failing checks failed on dep-age
// ("TOO NEW ... old enough from YYYY-MM-DD HH:MM UTC") without burning LLM
// babysitting rounds (WP-2106). While the gate is still in the future it leaves
// the merge line and rests until gate+1m; once the gate opens it triggers a
// single automatic re-run on that head and waits faultRerunSettle for the
// forge's fresh status before handing off if it still fails.
func (s *Service) waitForDepAge(ctx context.Context, b *Babysit, pr *PullRequest, failed []string) bool {
	if pr.Outside {
		return false
	}
	until, detail, checks, cleared, ok := s.headDepAgeWait(ctx, pr)
	if !ok {
		return false
	}
	// Ensure every failed check from prChecks was accounted for in ci_checks logs.
	for _, f := range failed {
		if !slices.Contains(checks, f) {
			var log string
			if err := s.db.R.QueryRowContext(ctx, `SELECT c.log FROM ci_checks c JOIN ci_heads h ON h.id = c.head_id
				WHERE h.forge_id = ? AND h.repo = ? COLLATE NOCASE AND h.sha = ? AND c.name = ? AND c.state = 'failed' LIMIT 1`,
				pr.ForgeID, pr.Repo, pr.HeadSHA, f).Scan(&log); err != nil || !derivedFailure(log) {
				return false
			}
		}
	}
	wakeAt := until.Add(time.Minute)
	if pr.QueuedAt != nil {
		s.leaveQueueWhy(ctx, pr, fmt.Sprintf("waiting on dependency age gate (%s) until %s", detail, wakeAt.UTC().Format("2006-01-02 15:04 UTC")))
		pr.QueuedAt = nil
		s.nudgeLine(ctx, pr)
	}
	if cleared && !s.now().Before(wakeAt) {
		st := s.depAgeRerunState(ctx, b)
		if sameSHA(st.SHA, pr.HeadSHA) && st.At > 0 {
			if s.now().Sub(msTime(st.At)) < faultRerunSettle {
				return true
			}
			s.rereadHead(ctx, pr, faultRerunSettle)
			if fresh, err := s.prByID(ctx, s.db.R, pr.ID); err == nil {
				if !sameSHA(fresh.HeadSHA, pr.HeadSHA) || fresh.CIState != CIFailed {
					return true
				}
			}
			// Re-run settled and still failed; hand off to normal babysitting.
			return false
		}
		base := cmp(pr.BaseRef, "its base")
		switch s.syncBranchBeforeRerun(ctx, b, pr, true) {
		case syncUpdated, syncWaiting:
			s.setState(ctx, b, pr, BabysitWatching, checksWait+" after merging "+base+" into it")
			return true
		case syncLanded:
			s.setState(ctx, b, pr, BabysitWatching, "its work is already on "+base+"; finishing it")
			return true
		case syncConflict:
			s.dropLineForConflict(ctx, b, pr)
			return true
		}
		if s.retryHeadChecks(ctx, pr) {
			s.saveDepAgeRerun(ctx, b, depAgeRerun{SHA: pr.HeadSHA, At: s.nowMS()})
			s.setState(ctx, b, pr, BabysitResting, fmt.Sprintf("%s%s) opened: %s", depAgeRerunPrefix, detail, joinAnd(checks)))
			return true
		}
		return false
	}
	s.setState(ctx, b, pr, BabysitResting, fmt.Sprintf("%s%s); re-runs at %s", depAgeWaitPrefix, detail, wakeAt.UTC().Format("2006-01-02 15:04 UTC")))
	return true
}
