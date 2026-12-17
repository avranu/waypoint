package core

import (
	"context"
	"encoding/json"
)

const stallPolicySetting = "stalled_jobs"

// StallPolicies is the policy for every project (Admin → AI), or as one
// project uses it.
type StallPolicies struct {
	// Policy is what applies.
	Policy StallPolicy `json:"policy"`
	// Default is the built-in policy.
	Default StallPolicy `json:"default"`
	// Custom: set where asked (the project's own for a project, the admins'
	// for every project).
	Custom bool `json:"custom"`
	// Inherited, for a project only: what applies without its own.
	Inherited *StallPolicy `json:"inherited,omitempty"`
}

// globalStallPolicy is the admins' policy, else the default. A failure to
// read it falls back to the default.
func (s *Service) globalStallPolicy(ctx context.Context, q queryer) (StallPolicy, bool) {
	raw, err := s.serverSetting(ctx, q, stallPolicySetting)
	if err != nil {
		s.log.WarnContext(ctx, "stalled jobs: read the policy", "err", err)
		return DefaultStallPolicy, false
	}
	if raw == "" {
		return DefaultStallPolicy, false
	}
	p := DefaultStallPolicy
	if json.Unmarshal([]byte(raw), &p) != nil || p.Validate() != nil {
		return DefaultStallPolicy, false
	}
	return p, true
}

// stallPolicyFor is the policy in project pid (0: none): its own, else the
// admins', else the default.
func (s *Service) stallPolicyFor(ctx context.Context, q queryer, pid int64) StallPolicy {
	g, _ := s.globalStallPolicy(ctx, q)
	if pid == 0 {
		return g
	}
	var raw string
	if err := q.QueryRowContext(ctx, `SELECT settings FROM projects WHERE id = ?`, pid).Scan(&raw); err != nil {
		return g
	}
	var st ProjectSettings
	if json.Unmarshal([]byte(raw), &st) != nil || st.StalledJobs == nil || st.StalledJobs.Validate() != nil {
		return g
	}
	return *st.StalledJobs
}

// GetStallPolicy is the policy for every project; any signed-in person may
// read it.
func (s *Service) GetStallPolicy(ctx context.Context, actor *Actor) (*StallPolicies, error) {
	if actor == nil || actor.User == nil {
		return nil, forbidden("sign in to see when stalled jobs are told")
	}
	p, custom := s.globalStallPolicy(ctx, s.db.R)
	return &StallPolicies{Policy: p, Default: DefaultStallPolicy, Custom: custom}, nil
}

// ProjectStallPolicy is the policy a project uses, with what it inherits.
func (s *Service) ProjectStallPolicy(ctx context.Context, actor *Actor, project string) (*StallPolicies, error) {
	p, err := s.GetProject(ctx, actor, project)
	if err != nil {
		return nil, err
	}
	g, err := s.GetStallPolicy(ctx, actor)
	if err != nil {
		return nil, err
	}
	out := &StallPolicies{Policy: g.Policy, Default: DefaultStallPolicy, Inherited: &g.Policy}
	if own := p.Settings.StalledJobs; own != nil && own.Validate() == nil {
		out.Policy, out.Custom = *own, true
	}
	return out, nil
}

// SetStallPolicy sets the policy for every project (admins, people only);
// nil goes back to the default.
func (s *Service) SetStallPolicy(ctx context.Context, actor *Actor, in *StallPolicy) (*StallPolicies, error) {
	if !actor.IsAdmin() {
		return nil, forbidden("only admins can set when stalled jobs are told for every project")
	}
	if err := actor.RequireHuman("setting when stalled jobs are told"); err != nil {
		return nil, err
	}
	val := ""
	if in != nil && *in != DefaultStallPolicy {
		if err := in.Validate(); err != nil {
			return nil, err
		}
		b, _ := json.Marshal(in)
		val = string(b)
	}
	err := s.write(ctx, actor, func(t *tx) error {
		before, err := s.serverSetting(ctx, t, stallPolicySetting)
		if err != nil || before == val {
			return err
		}
		if val == "" {
			_, err = t.ExecContext(ctx, `DELETE FROM server_settings WHERE key = ?`, stallPolicySetting)
		} else {
			_, err = t.ExecContext(ctx, `INSERT INTO server_settings(key, value) VALUES (?, ?)
				ON CONFLICT(key) DO UPDATE SET value = excluded.value`, stallPolicySetting, val)
		}
		if err != nil {
			return err
		}
		detail := "set when stalled background jobs are told back to the default"
		if val != "" {
			detail = "set when stalled background jobs are told: " + in.Describe()
		}
		t.audit(AuditEntry{Action: "settings.stalled_jobs", Category: AuditSettings, TargetType: "setting",
			Target: "Stalled background jobs", URL: "/admin?tab=ai", Detail: detail})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s.GetStallPolicy(ctx, actor)
}
