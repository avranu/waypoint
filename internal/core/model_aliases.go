package core

import (
	"context"

	"git.jmann.me/claude/waypoint/internal/core/strength"
)

// aliasCutover is when this server's records began to mean 5.6 by the claude
// CLI's short names "sonnet" and "opus": when it applied the migration that
// brought Claude 5.6, in Unix milliseconds. A record made before then keeps
// the 5.5 it was made with; no stored name is rewritten.
func aliasCutover(ctx context.Context, q queryer) (int64, error) {
	var at int64
	err := q.QueryRowContext(ctx, `SELECT applied_at FROM schema_migrations WHERE name = '0402_claude_5_6_prices.sql'`).Scan(&at)
	return at * 1000, err
}

// nameAt is a recorded model name as it stood when the record was made, at.
func nameAt(name string, at, cutover int64) string {
	if at < cutover {
		if prior, ok := strength.Before56(name); ok {
			return prior
		}
	}
	return name
}

// versionAt is currentVersion for a model recorded at at. The name stays as
// recorded.
func versionAt(m strength.Model, at, cutover int64) strength.Model {
	if m.Major == 0 && at < cutover {
		if prior, ok := strength.Before56(m.Name); ok {
			p := strength.Parse(prior, m.Effort)
			p.Name = m.Name
			return p
		}
	}
	return currentVersion(m)
}
