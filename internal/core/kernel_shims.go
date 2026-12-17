package core

import (
	"context"
	"database/sql"
	"strconv"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/escape"
	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/project"
	"git.jmann.me/claude/waypoint/internal/core/users"
)

var (
	ErrNotFound     = kernel.ErrNotFound
	ErrForbidden    = kernel.ErrForbidden
	ErrUnauthorized = kernel.ErrUnauthorized
	ErrConflict     = kernel.ErrConflict
	ErrUnavailable  = kernel.ErrUnavailable
)

type (
	InvalidError   = kernel.InvalidError
	forbiddenError = kernel.ForbiddenError
)

// IsInvalid reports whether err is a validation error.
func IsInvalid(err error) bool { return kernel.IsInvalid(err) }

func invalid(format string, args ...any) error   { return kernel.Invalid(format, args...) }
func forbidden(format string, args ...any) error { return kernel.Forbidden(format, args...) }
func notFound(what string) error                 { return kernel.NotFound(what) }
func readFault(err error) bool                   { return kernel.ReadFault(err) }
func missingOrDenied(err error) bool             { return kernel.MissingOrDenied(err) }
func excerpt(s string, n int) string             { return kernel.Excerpt(s, n) }

func placeholders(n int) string   { return kernel.Placeholders(n) }
func int64Args(ids []int64) []any { return kernel.Int64Args(ids) }

func (t *tx) audit(e AuditEntry)            { t.Audit(e) }
func auditable(a *Actor, e AuditEntry) bool { return kernel.Auditable(a, e) }

func ptrTime(n sql.NullInt64) *time.Time  { return kernel.PtrTime(n) }
func ptrInt(n sql.NullInt64) *int64       { return kernel.PtrInt(n) }
func ptrStr(n sql.NullString) *string     { return kernel.PtrStr(n) }
func ptrFloat(n sql.NullFloat64) *float64 { return kernel.PtrFloat(n) }
func queryIDs(ctx context.Context, q queryer, query string, args ...any) ([]int64, error) {
	return kernel.QueryIDs(ctx, q, query, args...)
}

// The users domain's unchecked helpers, under the names core used before the move.
func (s *Service) userByID(ctx context.Context, q queryer, id int64) (*User, error) {
	return s.users.ByID(ctx, q, id)
}
func (s *Service) userByName(ctx context.Context, q queryer, name string) (*User, error) {
	return s.users.ByName(ctx, q, name)
}
func (s *Service) resolveUser(ctx context.Context, q queryer, actor *Actor, ref string) (*User, error) {
	return s.users.Resolve(ctx, q, actor, ref)
}
func (s *Service) createToken(ctx context.Context, q queryer, actor *Actor, spec TokenSpec) (string, *APIToken, error) {
	return s.users.CreateToken(ctx, q, actor, spec)
}
func (s *Service) tokenActor(ctx context.Context, hash string, tokenID int64, touch bool) (*Actor, error) {
	return s.users.ActorFor(ctx, hash, tokenID, touch)
}
func (s *Service) userByCalendarToken(ctx context.Context, tok string) (*User, error) {
	return s.users.ByCalendarToken(ctx, tok)
}

func newToken(prefix string) string                  { return users.NewToken(prefix) }
func hashToken(tok string) string                    { return users.HashToken(tok) }
func avatarURL(id, version int64) string             { return users.AvatarURL(id, version) }
func permissionsJSON(ps []Permission) any            { return users.PermissionsJSON(ps) }
func parsePermissions(v sql.NullString) []Permission { return users.ParsePermissions(v) }
func permissionSet(ps []Permission) PermissionSet    { return users.NewPermissionSet(ps) }
func cmp(a, b string) string                         { return kernel.FirstNonEmpty(a, b) }
func msTime(ms int64) time.Time                      { return kernel.MillisToTime(ms) }
func boolInt(b bool) int                             { return kernel.BoolInt(b) }
func nullInt(v *int64) any                           { return kernel.NullInt(v) }
func itoa64(n int64) string                          { return kernel.Itoa64(n) }
func deref(p *string) string                         { return kernel.TrimDeref(p) }
func short(sha string) string                        { return kernel.ShortSHA(sha) }
func plural(n int) string                            { return kernel.PluralS(n) }
func plural1(n int, one string) string               { return kernel.CountNoun(n, one) }
func truncateBytes(s string, n int) string           { return kernel.TruncateBytes(s, n) }
func sameSHA(a, b string) bool                       { return kernel.SameSHA(a, b) }
func clipRunes(s string, n int) string               { return kernel.ClipRunes(s, n) }
func ptr[T any](v T) *T                              { return kernel.Ptr(v) }
func itoa(n int) string                              { return strconv.Itoa(n) }

// The project domain's unchecked helpers, under the names core used before the move.
var (
	roleNames  = project.RoleNames
	categories = project.Categories
)

func roleFromName(n string) (int, bool)                     { return project.RoleFromName(n) }
func validCategory(c string) bool                           { return project.ValidCategory(c) }
func isClosed(cat string) bool                              { return project.IsClosed(cat) }
func matchProjectRef(all []*Project, ref string) []*Project { return project.MatchRef(all, ref) }
func minText(m int) string                                  { return project.MinText(m) }

func (s *Service) projectByID(ctx context.Context, q queryer, id int64) (*Project, error) {
	return s.projects.ByID(ctx, q, id)
}
func (s *Service) projectByRef(ctx context.Context, q queryer, ref string) (*Project, error) {
	return s.projects.ByRef(ctx, q, ref)
}
func (s *Service) projectRole(ctx context.Context, q queryer, actor *Actor, projectID int64) (int, error) {
	return s.projects.Role(ctx, q, actor, projectID)
}
func (s *Service) requireProjectRole(ctx context.Context, q queryer, actor *Actor, projectID int64, min int) error {
	return s.projects.RequireRole(ctx, q, actor, projectID, min)
}
func (s *Service) hasShareInProject(ctx context.Context, q queryer, actor *Actor, projectID int64) bool {
	return s.projects.HasShare(ctx, q, actor, projectID)
}
func (s *Service) handOverProjects(ctx context.Context, t *kernel.Tx, userID, by int64) error {
	return s.projects.HandOver(ctx, t, userID, by)
}
func (s *Service) sweepLooks(ctx context.Context) { s.projects.SweepLooks(ctx) }
func (s *Service) statuses(ctx context.Context, q queryer, projectID int64) ([]Status, error) {
	return s.projects.Statuses(ctx, q, projectID)
}
func (s *Service) labels(ctx context.Context, q queryer, projectID int64) ([]Label, error) {
	return s.projects.Labels(ctx, q, projectID)
}
func (s *Service) members(ctx context.Context, q queryer, projectID int64) ([]Member, error) {
	return s.projects.Members(ctx, q, projectID)
}

// The escape domain's unexported SQL fragments and helpers, under the names
// core used before the move.
const (
	issueIsBugSQL       = escape.IssueIsBugSQL
	pullLinkSQL         = escape.PullLinkSQL
	pullLinkFromPullSQL = escape.PullLinkFromPullSQL
	pullLinkFromLinkSQL = escape.PullLinkFromLinkSQL
	fixUntracedSQL      = escape.FixUntracedSQL
)

type rowQueryer = escape.RowQueryer

func fixProofLine(ctx context.Context, q queryer, pr int64) (string, error) {
	return escape.FixProofLine(ctx, q, pr)
}
