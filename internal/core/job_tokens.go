package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// jobTokenPermissions is what a job's token may do: the work an agent does
// on a task, and nothing that runs code, spends credit or changes who can
// do what.
var jobTokenPermissions = []Permission{
	PermIssuesRead, PermIssuesCreate, PermIssuesEdit, PermIssuesComment, PermTimeTrack,
	PermSearch, PermPagesRead, PermPagesWrite, PermGlossaryRead, PermGlossaryWrite,
	PermDesignRead, PermDesignWrite, PermLinksWrite, PermAttachmentsRead, PermAttachmentsWrite,
	PermRequestsRead, PermRequestsCreate,
	PermTasksWork, PermAgentsRead, PermSessionsRead, PermSessionsReport,
	PermPullsRead, PermPullsWrite, PermPullsMerge,
	PermEnvironmentsRead, PermAutomationsRead, PermUsageRead,
}

// babysitJobTokenPermissions is the least-privilege permission set granted to
// babysitter rounds (source == babysitSource / babysitHeldSource): enough to
// read context, answer review comments, file follow-up tasks/requests, and
// report session progress, without merge, design-write, or pages-write
// authority (WP-2709).
var babysitJobTokenPermissions = []Permission{
	PermIssuesRead, PermIssuesCreate, PermIssuesComment,
	PermSearch, PermPagesRead, PermGlossaryRead, PermDesignRead,
	PermAttachmentsRead, PermRequestsRead, PermRequestsCreate,
	PermAgentsRead, PermSessionsRead, PermSessionsReport,
	PermPullsRead, PermPullsWrite,
	PermEnvironmentsRead, PermAutomationsRead, PermUsageRead,
}

// jobTokenReadPermissions is the read-only subset granted when AgentJob sets
// TokenReadOnly. The token is also read_only, so the API refuses it every
// write whatever its permissions say.
var jobTokenReadPermissions = []Permission{
	PermIssuesRead, PermSearch, PermPagesRead, PermGlossaryRead, PermDesignRead,
	PermAttachmentsRead, PermRequestsRead, PermAgentsRead, PermSessionsRead,
	PermPullsRead, PermEnvironmentsRead, PermAutomationsRead, PermUsageRead,
}

// JobTokenRateLimit is how many requests a job's token may make a minute.
const JobTokenRateLimit = 600

// jobAgentVendor is the vendor part of the agent identity of a CLI's jobs.
var jobAgentVendor = map[string]string{"claude": "anthropic", "codex": "openai", "cursor": "cursor", "opencode": "opencode", "antigravity": "google"}

// jobTokenAgent says whether a job gets its own token and, if so, the agent
// it acts as. Only jobs whose agent can run commands, and so run wp, get
// one: autopilot (the runner runs wp next for the new session) and agent
// jobs that may run commands. A job whose prompt carries text others wrote
// (Confine) never does: it can't read beyond its checkout today, and a
// token would hand it more than that.
func jobTokenAgent(kind string, input json.RawMessage) (string, bool) {
	switch kind {
	case JobAutopilot, JobAutopilotStart:
		var in AutopilotJob
		if json.Unmarshal(input, &in) != nil {
			return "", false
		}
		if a := strings.TrimSpace(in.Agent); a != "" {
			return excerpt(a, 100), true
		}
		return "anthropic/claude-code", true
	case JobAgent:
		var in AgentJob
		if json.Unmarshal(input, &in) != nil || in.Confine || in.ReadOnly || in.Permission != AgentEditRun {
			return "", false
		}
		return jobAgentID(in.CLI, in.Model), true
	}
	return "", false
}

// jobTokenAgentFor extends jobTokenAgent for confined babysitter rounds
// (WP-2711): babysitter rounds run with Confine=true AND still need their
// least-privilege babysitJobTokenPermissions token (WP-2709, without
// PermPullsMerge, PermDesignWrite, or PermPagesWrite) to run wp pr ack / todo /
// reply / audit mark / request. Every other Confine=true job remains strictly
// tokenless.
func jobTokenAgentFor(kind, source string, input json.RawMessage) (string, bool) {
	if kind == JobAgent && (source == babysitSource || source == babysitHeldSource) {
		var in AgentJob
		if json.Unmarshal(input, &in) != nil || in.ReadOnly || in.Permission != AgentEditRun {
			return "", false
		}
		return jobAgentID(in.CLI, in.Model), true
	}
	return jobTokenAgent(kind, input)
}

// jobTokenReadOnly reports whether a job's API token must be minted read-only
// (AgentJob.TokenReadOnly).
func jobTokenReadOnly(kind string, input json.RawMessage) bool {
	if kind != JobAgent {
		return false
	}
	var in AgentJob
	return json.Unmarshal(input, &in) == nil && in.TokenReadOnly
}

// jobTokenUnreported reports whether a job's session must stay unreported
// (AgentJob.Unreported), so its minted token omits PermSessionsReport even
// when writes are allowed.
func jobTokenUnreported(kind string, input json.RawMessage) bool {
	if kind != JobAgent {
		return false
	}
	var in AgentJob
	return json.Unmarshal(input, &in) == nil && in.Unreported
}

// jobAgentID is the agent identity of a CLI running a model:
// anthropic/claude-opus-5-5, opencode/muse-spark-1.3 (opencode's models
// already name their provider), the maker of a model Antigravity runs
// (anthropic/claude-sonnet-5-5-medium), or the vendor and the CLI when no
// model is named (google/antigravity).
func jobAgentID(cli, model string) string {
	vendor := jobAgentVendor[cli]
	if vendor == "" {
		vendor = "runner"
	}
	model, _, _ = strings.Cut(model, "[")
	switch {
	case model == "":
		model = map[string]string{"claude": "claude-code", "cursor": "cursor-agent"}[cli]
		if model == "" {
			model = cli
		}
	case strings.Contains(model, "/"):
		return excerpt(model, 100)
	case cli == "antigravity":
		return excerpt(antigravityModelAgent(model), 100)
	}
	return excerpt(vendor+"/"+model, 100)
}

// jobTokenPermissionsFor computes the read-only flag and permission list for a
// runner job token, scoping babysitter jobs to least-privilege permissions
// without merge, design-write, or pages-write authority (WP-2709).
func jobTokenPermissionsFor(kind, source string, input json.RawMessage) (readOnly bool, perms []Permission) {
	if jobTokenReadOnly(kind, input) {
		return true, jobTokenReadPermissions
	}
	base := jobTokenPermissions
	if source == babysitSource || source == babysitHeldSource {
		base = babysitJobTokenPermissions
	}
	if jobTokenUnreported(kind, input) {
		filtered := make([]Permission, 0, len(base))
		for _, p := range base {
			if p != PermSessionsReport {
				filtered = append(filtered, p)
			}
		}
		return false, filtered
	}
	return false, base
}

// mintJobToken makes the token of job id, which the runner owner's runner
// has just claimed. It lives as long as the job may: its timeout plus the
// grace before an unreported job expires.
func (t *tx) mintJobToken(ctx context.Context, id, owner int64, agent string, timeout int, readOnly bool, perms []Permission) (string, error) {
	tok := newToken("wpt_")
	now := t.s.nowMS()
	exp := now + (time.Duration(timeout)*time.Second + runnerExpireAfter).Milliseconds()
	ro := 0
	if readOnly {
		ro = 1
	}
	_, err := t.ExecContext(ctx, `INSERT INTO api_tokens(user_id, name, token_hash, prefix, read_only, agent, permissions, created_at, expires_at, runner_job_id)
		VALUES (?,?,?,?,?,?,?,?,?,?)`, owner, fmt.Sprintf("runner job %d", id), hashToken(tok), tok[:12], ro, agent, permissionsJSON(perms), now, exp, id)
	if err != nil {
		return "", err
	}
	return tok, nil
}

// dropJobTokens deletes the tokens of a job that has ended.
func (t *tx) dropJobTokens(ctx context.Context, id int64) error {
	_, err := t.ExecContext(ctx, `DELETE FROM api_tokens WHERE runner_job_id = ?`, id)
	return err
}

// jobScope is what a job's token reaches: the job's project and its
// sub-projects, each with the role the job's owner has there (an admin's is
// editor), at most editor, so it can't change a project's settings or
// members. Shares don't count, and a job for no project reaches none.
func (s *Service) jobScope(ctx context.Context, jobID int64, u *User) (map[int64]int, error) {
	rows, err := s.db.R.QueryContext(ctx, `WITH RECURSIVE tree(id) AS (
			SELECT project_id FROM runner_jobs WHERE id = ? AND project_id IS NOT NULL
			UNION SELECT p.id FROM projects p JOIN tree t ON p.parent_id = t.id)
		SELECT t.id, coalesce(m.role, '') FROM tree t LEFT JOIN project_members m ON m.project_id = t.id AND m.user_id = ?`, jobID, u.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	scope := map[int64]int{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		r, _ := roleFromName(name)
		if u.IsAdmin {
			r = RoleEditor
		}
		if r = min(r, RoleEditor); r > RoleNone {
			scope[id] = r
		}
	}
	return scope, rows.Err()
}
