package views

import (
	"errors"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/kernel/kerneltest"
	"git.jmann.me/claude/waypoint/internal/core/project"
	"git.jmann.me/claude/waypoint/internal/core/users"
)

type rig struct {
	*kerneltest.Env
	users    *users.Store
	projects *project.Store
	projSvc  *project.Service
	svc      *Service
	admin    *kernel.Actor
}

func newRig(t *testing.T) *rig {
	t.Helper()
	e := kerneltest.New(t)
	ust := users.NewStore(e.K, users.Options{}, users.Hooks{})
	pst := project.NewStore(e.K, ust, project.Hooks{})
	return &rig{
		Env:      e,
		users:    ust,
		projects: pst,
		projSvc:  project.New(pst),
		svc:      New(e.K, pst),
		admin:    e.User("admin", true),
	}
}

func (r *rig) createProject(t *testing.T, actor *kernel.Actor, name, key string) *project.Project {
	t.Helper()
	p, err := r.projSvc.CreateProject(r.Ctx, actor, project.Input{
		Name: kernel.Ptr(name),
		Key:  kernel.Ptr(key),
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCreateAndListViews(t *testing.T) {
	r := newRig(t)
	p := r.createProject(t, r.admin, "Waypoint Core", "WC")

	// Nil / unauthenticated actor is rejected on ListViews.
	if _, err := r.svc.ListViews(r.Ctx, nil); !errors.Is(err, kernel.ErrUnauthorized) {
		t.Fatalf("ListViews(nil) err = %v, want ErrUnauthorized", err)
	}
	if _, err := r.svc.ListViews(r.Ctx, &kernel.Actor{}); !errors.Is(err, kernel.ErrUnauthorized) {
		t.Fatalf("ListViews(empty actor) err = %v, want ErrUnauthorized", err)
	}

	// Empty list initially.
	initial, err := r.svc.ListViews(r.Ctx, r.admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(initial) != 0 {
		t.Fatalf("initial views = %d, want 0", len(initial))
	}

	// Global view with defaults (layout=list, pinned=true).
	v1, err := r.svc.CreateView(r.Ctx, r.admin, Input{
		Name:  kernel.Ptr("  My Open Issues  "),
		Query: kernel.Ptr("  is:open  "),
	})
	if err != nil {
		t.Fatal(err)
	}
	if v1.Name != "My Open Issues" || v1.Query != "is:open" || v1.Layout != "list" || !v1.Pinned || v1.Position != 1 || v1.ProjectID != nil || v1.ProjectKey != "" {
		t.Fatalf("v1 = %+v", v1)
	}

	// Project-scoped board view, unpinned.
	v2, err := r.svc.CreateView(r.Ctx, r.admin, Input{
		Project: kernel.Ptr(p.Key),
		Name:    kernel.Ptr("WC Board"),
		Query:   kernel.Ptr("priority:high"),
		Layout:  kernel.Ptr("board"),
		Pinned:  kernel.Ptr(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if v2.ProjectID == nil || *v2.ProjectID != p.ID || v2.ProjectKey != "WC" || v2.Layout != "board" || v2.Pinned || v2.Position != 2 {
		t.Fatalf("v2 = %+v", v2)
	}

	// ListViews returns ordered by position, with ProjectKey joined.
	got, err := r.svc.ListViews(r.Ctx, r.admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("len(got) = %d, want 2", len(got))
	}
	if got[0].ID != v1.ID || got[0].ProjectKey != "" || got[0].Position != 1 {
		t.Errorf("got[0] = %+v", got[0])
	}
	if got[1].ID != v2.ID || got[1].ProjectKey != "WC" || got[1].Position != 2 {
		t.Errorf("got[1] = %+v", got[1])
	}

	// Other user sees only their own views.
	sam := r.User("sam", false)
	samViews, err := r.svc.ListViews(r.Ctx, sam)
	if err != nil {
		t.Fatal(err)
	}
	if len(samViews) != 0 {
		t.Fatalf("sam views = %d, want 0", len(samViews))
	}
}

func TestCreateViewValidationAndProjectAccess(t *testing.T) {
	r := newRig(t)
	p := r.createProject(t, r.admin, "Secret", "SEC")
	sam := r.User("sam", false)
	viewer := r.User("viewer", false)

	// Missing name.
	if _, err := r.svc.CreateView(r.Ctx, r.admin, Input{Name: kernel.Ptr("   ")}); !kernel.IsInvalid(err) {
		t.Errorf("blank name err = %v, want Invalid", err)
	}
	// Invalid layout.
	if _, err := r.svc.CreateView(r.Ctx, r.admin, Input{Name: kernel.Ptr("x"), Layout: kernel.Ptr("grid")}); !kernel.IsInvalid(err) {
		t.Errorf("bad layout err = %v, want Invalid", err)
	}
	// Invalid WQL.
	if _, err := r.svc.CreateView(r.Ctx, r.admin, Input{Name: kernel.Ptr("x"), Query: kernel.Ptr("status:")}); !kernel.IsInvalid(err) {
		t.Errorf("bad WQL err = %v, want Invalid", err)
	}
	// Read-only actor refused.
	ro := &kernel.Actor{User: r.admin.User, ReadOnly: true}
	if _, err := r.svc.CreateView(r.Ctx, ro, Input{Name: kernel.Ptr("x")}); !errors.Is(err, kernel.ErrForbidden) {
		t.Errorf("read-only CreateView err = %v, want ErrForbidden", err)
	}

	// Non-member cannot create a project-scoped view.
	if _, err := r.svc.CreateView(r.Ctx, sam, Input{Project: kernel.Ptr(p.Key), Name: kernel.Ptr("Snoop")}); !errors.Is(err, kernel.ErrNotFound) {
		t.Errorf("non-member project view err = %v, want ErrNotFound", err)
	}

	// Viewer member can create a project-scoped view.
	if err := r.projSvc.SetMember(r.Ctx, r.admin, p.Key, viewer.User.Username, "viewer"); err != nil {
		t.Fatal(err)
	}
	v, err := r.svc.CreateView(r.Ctx, viewer, Input{Project: kernel.Ptr(p.Key), Name: kernel.Ptr("Viewer View")})
	if err != nil {
		t.Fatalf("viewer project view: %v", err)
	}
	if v.ProjectID == nil || *v.ProjectID != p.ID || v.ProjectKey != "SEC" {
		t.Errorf("viewer view = %+v", v)
	}
}

func TestUpdateView(t *testing.T) {
	r := newRig(t)
	sam := r.User("sam", false)

	v, err := r.svc.CreateView(r.Ctx, r.admin, Input{
		Name:   kernel.Ptr("Initial"),
		Query:  kernel.Ptr("is:open"),
		Layout: kernel.Ptr("list"),
		Pinned: kernel.Ptr(true),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Atomic multi-field update.
	if err := r.svc.UpdateView(r.Ctx, r.admin, v.ID, Input{
		Name:   kernel.Ptr("  Updated  "),
		Query:  kernel.Ptr("  is:closed  "),
		Layout: kernel.Ptr("board"),
		Pinned: kernel.Ptr(false),
	}); err != nil {
		t.Fatal(err)
	}
	got, err := r.svc.ListViews(r.Ctx, r.admin)
	if err != nil || len(got) != 1 {
		t.Fatalf("ListViews = %v, err=%v", got, err)
	}
	if got[0].Name != "Updated" || got[0].Query != "is:closed" || got[0].Layout != "board" || got[0].Pinned {
		t.Fatalf("updated view = %+v", got[0])
	}

	// Invalid WQL / invalid layout rejected without modifying fields.
	if err := r.svc.UpdateView(r.Ctx, r.admin, v.ID, Input{
		Name:  kernel.Ptr("Should Not Apply"),
		Query: kernel.Ptr("status:"),
	}); !kernel.IsInvalid(err) {
		t.Errorf("bad WQL UpdateView err = %v, want Invalid", err)
	}
	if err := r.svc.UpdateView(r.Ctx, r.admin, v.ID, Input{
		Name:   kernel.Ptr("Should Not Apply"),
		Layout: kernel.Ptr("kanban"),
	}); !kernel.IsInvalid(err) {
		t.Errorf("bad layout UpdateView err = %v, want Invalid", err)
	}
	got, err = r.svc.ListViews(r.Ctx, r.admin)
	if err != nil || len(got) != 1 || got[0].Name != "Updated" {
		t.Fatalf("view mutated after invalid update: %+v err=%v", got, err)
	}

	// Another user gets ErrNotFound.
	if err := r.svc.UpdateView(r.Ctx, sam, v.ID, Input{Name: kernel.Ptr("Hijack")}); !errors.Is(err, kernel.ErrNotFound) {
		t.Errorf("other-user UpdateView err = %v, want ErrNotFound", err)
	}
	// Missing view gets ErrNotFound.
	if err := r.svc.UpdateView(r.Ctx, r.admin, 999999, Input{Name: kernel.Ptr("Ghost")}); !errors.Is(err, kernel.ErrNotFound) {
		t.Errorf("missing UpdateView err = %v, want ErrNotFound", err)
	}
	// Read-only actor refused.
	ro := &kernel.Actor{User: r.admin.User, ReadOnly: true}
	if err := r.svc.UpdateView(r.Ctx, ro, v.ID, Input{Name: kernel.Ptr("RO")}); !errors.Is(err, kernel.ErrForbidden) {
		t.Errorf("read-only UpdateView err = %v, want ErrForbidden", err)
	}
}

func TestDeleteView(t *testing.T) {
	r := newRig(t)
	sam := r.User("sam", false)

	v, err := r.svc.CreateView(r.Ctx, r.admin, Input{Name: kernel.Ptr("Temp")})
	if err != nil {
		t.Fatal(err)
	}

	// Another user cannot delete it.
	if err := r.svc.DeleteView(r.Ctx, sam, v.ID); !errors.Is(err, kernel.ErrNotFound) {
		t.Errorf("other-user DeleteView err = %v, want ErrNotFound", err)
	}

	// Read-only actor refused.
	ro := &kernel.Actor{User: r.admin.User, ReadOnly: true}
	if err := r.svc.DeleteView(r.Ctx, ro, v.ID); !errors.Is(err, kernel.ErrForbidden) {
		t.Errorf("read-only DeleteView err = %v, want ErrForbidden", err)
	}

	// Owner succeeds.
	if err := r.svc.DeleteView(r.Ctx, r.admin, v.ID); err != nil {
		t.Fatal(err)
	}

	// Second delete returns ErrNotFound.
	if err := r.svc.DeleteView(r.Ctx, r.admin, v.ID); !errors.Is(err, kernel.ErrNotFound) {
		t.Errorf("repeat DeleteView err = %v, want ErrNotFound", err)
	}

	got, err := r.svc.ListViews(r.Ctx, r.admin)
	if err != nil || len(got) != 0 {
		t.Fatalf("views after delete = %+v, err=%v", got, err)
	}
}
