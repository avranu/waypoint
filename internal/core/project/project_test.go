package project

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/kernel/kerneltest"
	"git.jmann.me/claude/waypoint/internal/core/users"
)

type rig struct {
	*kerneltest.Env
	users *users.Store
	st    *Store
	svc   *Service
	admin *kernel.Actor
}

func newRig(t *testing.T, hooks Hooks) *rig {
	t.Helper()
	e := kerneltest.New(t)
	ust := users.NewStore(e.K, users.Options{}, users.Hooks{})
	pst := NewStore(e.K, ust, hooks)
	return &rig{Env: e, users: ust, st: pst, svc: New(pst), admin: e.User("admin", true)}
}

func (r *rig) createProject(t *testing.T, actor *kernel.Actor, name, key string) *Project {
	t.Helper()
	in := Input{Name: &name}
	if key != "" {
		in.Key = &key
	}
	p, err := r.svc.CreateProject(r.Ctx, actor, in)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProjectCRUDAndKeyRename(t *testing.T) {
	var autoCalled int64
	var beforeDelID int64
	r := newRig(t, Hooks{
		CreateDefaultAutomations: func(_ context.Context, _ *kernel.Tx, projectID int64) error {
			autoCalled = projectID
			return nil
		},
		BeforeDeleteProject: func(_ context.Context, _ *kernel.Tx, projectID int64) error {
			beforeDelID = projectID
			return nil
		},
	})

	p := r.createProject(t, r.admin, "Waypoint Core", "WC")
	if p.Key != "WC" || p.Name != "Waypoint Core" || autoCalled != p.ID {
		t.Fatalf("created = %+v autoCalled=%d", p, autoCalled)
	}
	if len(p.Statuses) != len(DefaultStatuses) {
		t.Errorf("statuses = %d, want %d", len(p.Statuses), len(DefaultStatuses))
	}
	if len(p.Labels) != len(DefaultTags) {
		t.Errorf("labels = %d, want %d", len(p.Labels), len(DefaultTags))
	}
	if !p.Settings.AutoTitle || !p.Settings.AutoPrep {
		t.Errorf("default settings = %+v", p.Settings)
	}

	// Auto key suggestion & deduplication.
	p2 := r.createProject(t, r.admin, "Waypoint Core", "")
	p3 := r.createProject(t, r.admin, "Waypoint Core", "")
	if p2.Key != "WC2" || p3.Key != "WC3" {
		t.Errorf("auto keys = %q, %q; want WC2, WC3", p2.Key, p3.Key)
	}

	// Rename & archive.
	newName, newKey, archived := "Waypoint Renamed", "WR", true
	updated, err := r.svc.UpdateProject(r.Ctx, r.admin, p.Key, Input{Name: &newName, Key: &newKey, Archived: &archived})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Name != newName || updated.Key != newKey || !updated.Archived {
		t.Errorf("updated = %+v", updated)
	}

	// ListProjects excludes archived unless asked.
	active, err := r.svc.ListProjects(r.Ctx, r.admin, false)
	if err != nil || len(active) != 2 {
		t.Fatalf("active = %d err=%v", len(active), err)
	}
	all, err := r.svc.ListProjects(r.Ctx, r.admin, true)
	if err != nil || len(all) != 3 {
		t.Fatalf("all = %d err=%v", len(all), err)
	}

	// DeleteProject calls BeforeDeleteProject and removes the project.
	if err := r.svc.DeleteProject(r.Ctx, r.admin, updated.Key); err != nil {
		t.Fatal(err)
	}
	if beforeDelID != updated.ID {
		t.Errorf("beforeDelID = %d, want %d", beforeDelID, updated.ID)
	}
	if _, err := r.svc.GetProject(r.Ctx, r.admin, updated.Key); !errors.Is(err, kernel.ErrNotFound) {
		t.Errorf("deleted project still found: %v", err)
	}
}

func TestProjectNestingAndCycleCheck(t *testing.T) {
	r := newRig(t, Hooks{})
	org := r.createProject(t, r.admin, "Acme Org", "ACME")
	childName, childKey := "Web App", "WEB"
	child, err := r.svc.CreateProject(r.Ctx, r.admin, Input{Name: &childName, Key: &childKey, Parent: kernel.Some(org.Key)})
	if err != nil {
		t.Fatal(err)
	}
	if child.ParentID == nil || *child.ParentID != org.ID {
		t.Fatalf("child.ParentID = %v, want %d", child.ParentID, org.ID)
	}

	// Self-nesting and ancestor cycle must be rejected.
	if _, err := r.svc.UpdateProject(r.Ctx, r.admin, org.Key, Input{Parent: kernel.Some(org.Key)}); !kernel.IsInvalid(err) {
		t.Errorf("self-nesting: %v", err)
	}
	if _, err := r.svc.UpdateProject(r.Ctx, r.admin, org.Key, Input{Parent: kernel.Some(child.Key)}); !kernel.IsInvalid(err) {
		t.Errorf("cycle nesting: %v", err)
	}

	// Path lookup via ByRef.
	got, err := r.st.ByRef(r.Ctx, r.K.DB.R, "ACME/WEB")
	if err != nil || got.ID != child.ID {
		t.Fatalf("ByRef path = %+v err=%v", got, err)
	}

	// Un-nest with Null.
	unnested, err := r.svc.UpdateProject(r.Ctx, r.admin, child.Key, Input{Parent: kernel.Null[string]()})
	if err != nil || unnested.ParentID != nil {
		t.Fatalf("un-nest = %+v err=%v", unnested, err)
	}
}

func TestFindProjectsAndSubProjects(t *testing.T) {
	r := newRig(t, Hooks{})
	org := r.createProject(t, r.admin, "Harbor", "HBR")
	subName, subKey := "Harbor API", "HAPI"
	sub, err := r.svc.CreateProject(r.Ctx, r.admin, Input{Name: &subName, Key: &subKey, Parent: kernel.Some(org.Key)})
	if err != nil {
		t.Fatal(err)
	}
	// Seed a forge + attached repo for repo/repo_name tiers.
	res, err := r.K.DB.W.ExecContext(r.Ctx, `INSERT INTO forges(name, kind, base_url, token, created_at) VALUES ('gh','github','https://github.com','x',1)`)
	if err != nil {
		t.Fatal(err)
	}
	forgeID, _ := res.LastInsertId()
	if _, err := r.K.DB.W.ExecContext(r.Ctx, `INSERT INTO project_repos(project_id, forge_id, repo, created_at) VALUES (?,?,?,1)`, sub.ID, forgeID, "acme/harbor-srv"); err != nil {
		t.Fatal(err)
	}

	// Match parent by key includes sub-project.
	hits, err := r.svc.FindProjects(r.Ctx, r.admin, "HBR", false)
	if err != nil || len(hits) != 2 || hits[0].MatchedBy != "key" || hits[1].ID != sub.ID || hits[1].MatchedBy != "sub-project" {
		t.Fatalf("find by key: %+v err=%v", hits, err)
	}

	// repoOnly matches owner/name and nothing else.
	if hits, err := r.svc.FindProjects(r.Ctx, r.admin, "acme/harbor-srv", true); err != nil || len(hits) != 1 || hits[0].MatchedBy != "repo" {
		t.Fatalf("find repoOnly: %+v err=%v", hits, err)
	}
	if hits, err := r.svc.FindProjects(r.Ctx, r.admin, "HBR", true); err != nil || len(hits) != 0 {
		t.Fatalf("find repoOnly on key: %+v err=%v", hits, err)
	}

	// repo_name tier.
	if hits, err := r.svc.FindProjects(r.Ctx, r.admin, "harbor-srv", false); err != nil || len(hits) != 1 || hits[0].MatchedBy != "repo_name" {
		t.Fatalf("find repo_name: %+v err=%v", hits, err)
	}
}

func TestRolesMembersAndHandOver(t *testing.T) {
	r := newRig(t, Hooks{})
	alice := r.User("alice", false)
	bob := r.User("bob", false)
	p := r.createProject(t, alice, "Team", "TM")

	if err := r.st.RequireRole(r.Ctx, r.K.DB.R, alice, p.ID, kernel.RoleOwner); err != nil {
		t.Fatalf("creator should be owner: %v", err)
	}
	if err := r.st.RequireRole(r.Ctx, r.K.DB.R, bob, p.ID, kernel.RoleViewer); !errors.Is(err, kernel.ErrNotFound) {
		t.Errorf("non-member error = %v, want ErrNotFound", err)
	}

	// Add bob as viewer; bob can read but not edit.
	if err := r.svc.SetMember(r.Ctx, alice, p.Key, "bob", "viewer"); err != nil {
		t.Fatal(err)
	}
	if err := r.st.RequireRole(r.Ctx, r.K.DB.R, bob, p.ID, kernel.RoleEditor); !errors.Is(err, kernel.ErrForbidden) {
		t.Errorf("viewer editor-check = %v, want ErrForbidden", err)
	}

	// Cannot demote or remove sole owner.
	if err := r.svc.SetMember(r.Ctx, alice, p.Key, "alice", "editor"); !kernel.IsInvalid(err) {
		t.Errorf("demote sole owner: %v", err)
	}
	if err := r.svc.RemoveMember(r.Ctx, alice, p.Key, "alice"); !kernel.IsInvalid(err) {
		t.Errorf("remove sole owner: %v", err)
	}

	// HandOver refuses system actor (by=0) when user is sole owner.
	err := r.K.Write(r.Ctx, kernel.SystemActor(), func(tx *kernel.Tx) error {
		return r.st.HandOver(r.Ctx, tx, alice.ID(), 0)
	})
	if !kernel.IsInvalid(err) {
		t.Errorf("HandOver by 0 = %v, want Invalid", err)
	}

	// HandOver to bob promotes bob to owner.
	if err := r.K.Write(r.Ctx, r.admin, func(tx *kernel.Tx) error {
		return r.st.HandOver(r.Ctx, tx, alice.ID(), bob.ID())
	}); err != nil {
		t.Fatal(err)
	}
	role, err := r.st.Role(r.Ctx, r.K.DB.R, bob, p.ID)
	if err != nil || role != kernel.RoleOwner {
		t.Fatalf("bob role after HandOver = %d err=%v", role, err)
	}

	// Now alice can leave.
	if err := r.svc.RemoveMember(r.Ctx, alice, p.Key, "alice"); err != nil {
		t.Fatal(err)
	}
	members, err := r.st.Members(r.Ctx, r.K.DB.R, p.ID)
	if err != nil || len(members) != 1 || members[0].User.Username != "bob" {
		t.Fatalf("members = %+v err=%v", members, err)
	}
}

func TestStatusesAndDeleteStatusHook(t *testing.T) {
	var movedFrom int64
	var movedTo string
	r := newRig(t, Hooks{
		MoveStatusIssues: func(ctx context.Context, tx *kernel.Tx, _ *kernel.Actor, statusID int64, targetName string) error {
			movedFrom, movedTo = statusID, targetName
			var targetID int64
			if err := tx.QueryRowContext(ctx, `SELECT id FROM statuses WHERE name = ?`, targetName).Scan(&targetID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `UPDATE issues SET status_id = ? WHERE status_id = ?`, targetID, statusID)
			return err
		},
	})
	p := r.createProject(t, r.admin, "Board", "BRD")

	stName, stCat, stColor := "QA", CatInProgress, "#14b8a6"
	qa, err := r.svc.CreateStatus(r.Ctx, r.admin, p.Key, StatusInput{Name: &stName, Category: &stCat, Color: &stColor})
	if err != nil {
		t.Fatal(err)
	}
	newName, pos := "Verification", 0
	if err := r.svc.UpdateStatus(r.Ctx, r.admin, qa.ID, StatusInput{Name: &newName, Position: &pos}); err != nil {
		t.Fatal(err)
	}
	sts, err := r.st.Statuses(r.Ctx, r.K.DB.R, p.ID)
	if err != nil || sts[0].ID != qa.ID || sts[0].Name != "Verification" {
		t.Fatalf("reordered statuses = %+v err=%v", sts, err)
	}

	// Insert an issue in the QA status to verify MoveStatusIssues is invoked.
	if _, err := r.K.DB.W.ExecContext(r.Ctx, `INSERT INTO issues(project_id, number, title, status_id, created_at, updated_at)
		VALUES (?, 1, 'Test', ?, 1, 1)`, p.ID, qa.ID); err != nil {
		t.Fatal(err)
	}
	// Missing target fails with Invalid.
	if err := r.svc.DeleteStatus(r.Ctx, r.admin, qa.ID, 0); !kernel.IsInvalid(err) {
		t.Errorf("DeleteStatus without moveTo = %v, want Invalid", err)
	}
	// Valid target invokes MoveStatusIssues hook and deletes status.
	target := sts[1]
	if err := r.svc.DeleteStatus(r.Ctx, r.admin, qa.ID, target.ID); err != nil {
		t.Fatal(err)
	}
	if movedFrom != qa.ID || movedTo != target.Name {
		t.Errorf("MoveStatusIssues got (%d, %q), want (%d, %q)", movedFrom, movedTo, qa.ID, target.Name)
	}
}

func TestLabelsAndPublishEvent(t *testing.T) {
	var published []*kernel.Event
	r := newRig(t, Hooks{
		PublishEvent: func(e *kernel.Event) { published = append(published, e) },
	})
	p := r.createProject(t, r.admin, "Tags", "TAG")

	name, color := "security", "#ef4444"
	lbl, err := r.svc.CreateLabel(r.Ctx, r.admin, p.Key, LabelInput{Name: &name, Color: &color})
	if err != nil || lbl.Name != name || lbl.Color != color {
		t.Fatalf("CreateLabel = %+v err=%v", lbl, err)
	}
	// Duplicate fails.
	if _, err := r.svc.CreateLabel(r.Ctx, r.admin, p.Key, LabelInput{Name: &name}); !kernel.IsInvalid(err) {
		t.Errorf("duplicate label = %v, want Invalid", err)
	}
	// Empty or whitespace rename is rejected.
	blank := "   "
	if err := r.svc.UpdateLabel(r.Ctx, r.admin, lbl.ID, LabelInput{Name: &blank}); !kernel.IsInvalid(err) {
		t.Errorf("blank label rename = %v, want Invalid", err)
	}
	renamed := "sec"
	if err := r.svc.UpdateLabel(r.Ctx, r.admin, lbl.ID, LabelInput{Name: &renamed}); err != nil {
		t.Fatal(err)
	}
	tags, err := r.svc.ListTags(r.Ctx, r.admin)
	if err != nil || len(tags) < 3 {
		t.Fatalf("ListTags = %+v err=%v", tags, err)
	}
	if err := r.svc.DeleteLabel(r.Ctx, r.admin, lbl.ID); err != nil {
		t.Fatal(err)
	}
	if len(published) != 3 {
		t.Errorf("published events = %d, want 3", len(published))
	}
}

// A rename that collides is the caller's mistake (Invalid); any other failure
// of the write is the store's and must reach the caller as it is.
func TestUpdateLabelRenameErrors(t *testing.T) {
	r := newRig(t, Hooks{})
	p := r.createProject(t, r.admin, "Tags", "TAG")
	a, b := "alpha", "beta"
	la, err := r.svc.CreateLabel(r.Ctx, r.admin, p.Key, LabelInput{Name: &a})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.svc.CreateLabel(r.Ctx, r.admin, p.Key, LabelInput{Name: &b}); err != nil {
		t.Fatal(err)
	}
	if err := r.svc.UpdateLabel(r.Ctx, r.admin, la.ID, LabelInput{Name: &b}); !kernel.IsInvalid(err) {
		t.Errorf("rename onto an existing label = %v, want Invalid", err)
	}

	if _, err := r.K.DB.W.ExecContext(r.Ctx, `CREATE TRIGGER labels_rename_fails BEFORE UPDATE OF name ON labels
		BEGIN SELECT RAISE(ABORT, 'disk on fire'); END`); err != nil {
		t.Fatal(err)
	}
	c := "gamma"
	err = r.svc.UpdateLabel(r.Ctx, r.admin, la.ID, LabelInput{Name: &c})
	if err == nil || kernel.IsInvalid(err) || !strings.Contains(err.Error(), "disk on fire") {
		t.Errorf("rename failing in the store = %v, want the store's own error", err)
	}
}

func TestStallPolicyValidateAndSettings(t *testing.T) {
	if err := DefaultStallPolicy.Validate(); err != nil {
		t.Fatalf("DefaultStallPolicy invalid: %v", err)
	}
	if desc := DefaultStallPolicy.Describe(); !strings.Contains(desc, MinText(DefaultStallPolicy.MinAge)) || !strings.Contains(desc, MinText(DefaultStallPolicy.Quiet)) {
		t.Errorf("Describe = %q", desc)
	}
	if off := (StallPolicy{Off: true}); off.Describe() == "" || off.Describe() == DefaultStallPolicy.Describe() {
		t.Errorf("off Describe = %q", off.Describe())
	}
	for name, bad := range map[string]StallPolicy{
		"min_age_low":   {MinAge: 4, Quiet: 15},
		"quiet_low":     {MinAge: 30, Quiet: 4},
		"skip_high":     {MinAge: 30, Quiet: 15, SkipTimeout: 24*60 + 1},
		"early_low":     {MinAge: 30, Quiet: 15, Early: 4},
		"early_above":   {MinAge: 30, Quiet: 15, Early: 20},
		"cold_below":    {MinAge: 30, Quiet: 15, ColdWake: 10},
		"cold_too_high": {MinAge: 30, Quiet: 15, ColdWake: 24*60 + 1},
	} {
		if err := bad.Validate(); !kernel.IsInvalid(err) {
			t.Errorf("%s: Validate() = %v, want Invalid", name, err)
		}
	}

	// Input strict JSON unmarshaling rejects unknown settings fields.
	var in Input
	if err := json.Unmarshal([]byte(`{"settings":{"unknown_field":true}}`), &in); err == nil {
		t.Error("expected unknown settings field to fail UnmarshalJSON")
	}
}

func TestSuggestKeyAlwaysValidASCII(t *testing.T) {
	for _, name := range []string{"Émile Dupont", "Émile Éclair", "α β", "123 Test", "Waypoint Core", "Alpha"} {
		k := SuggestKey(name)
		if !keyRE.MatchString(k) {
			t.Errorf("SuggestKey(%q) = %q, fails keyRE", name, k)
		}
	}
}

func TestUpdateProjectConcurrentKeyRenameAliasesCurrentKey(t *testing.T) {
	listAliases := func(t *testing.T, r *rig, issueID int64) []string {
		t.Helper()
		rows, err := r.K.DB.R.QueryContext(r.Ctx, `SELECT project_key FROM issue_aliases WHERE issue_id = ? ORDER BY project_key`, issueID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var keys []string
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				t.Fatal(err)
			}
			keys = append(keys, k)
		}
		return keys
	}

	seedProjectWithIssue := func(t *testing.T, r *rig, key string) (*Project, int64) {
		t.Helper()
		p := r.createProject(t, r.admin, "Alias Test "+key, key)
		res, err := r.K.DB.W.ExecContext(r.Ctx, `INSERT INTO issues(project_id, number, title, status_id, created_at, updated_at)
			VALUES (?, 1, 'Seed issue', ?, 1, 1)`, p.ID, p.Statuses[0].ID)
		if err != nil {
			t.Fatal(err)
		}
		issueID, err := res.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return p, issueID
	}

	// holdRename holds DB.W open while renaming p.ID from oldKey -> midKey,
	// lets an overlapping UpdateProject(ref, Input{Key: &nextKey}) read stale
	// oldKey on DB.R and queue behind DB.W, then commits the midKey rename.
	runOverlappingRename := func(t *testing.T, r *rig, p *Project, midKey, nextKey string) *Project {
		t.Helper()
		entered := make(chan struct{})
		release := make(chan struct{})
		txErr := make(chan error, 1)
		go func() {
			txErr <- r.K.Write(r.Ctx, r.admin, func(tx *kernel.Tx) error {
				if _, err := tx.ExecContext(r.Ctx, `INSERT OR IGNORE INTO issue_aliases(project_key, number, issue_id)
					SELECT ?, number, id FROM issues WHERE project_id = ?`, p.Key, p.ID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(r.Ctx, `UPDATE projects SET key = ? WHERE id = ?`, midKey, p.ID); err != nil {
					return err
				}
				close(entered)
				<-release
				return nil
			})
		}()
		<-entered

		baseWait := r.K.DB.W.Stats().WaitCount
		type result struct {
			proj *Project
			err  error
		}
		updCh := make(chan result, 1)
		go func() {
			// Key-only update (Settings == nil) using the stale key on DB.R.
			got, err := r.svc.UpdateProject(r.Ctx, r.admin, p.Key, Input{Key: &nextKey})
			updCh <- result{proj: got, err: err}
		}()

		deadline := time.Now().Add(2 * time.Second)
		for r.K.DB.W.Stats().WaitCount == baseWait {
			if time.Now().After(deadline) {
				close(release)
				t.Fatal("timed out waiting for UpdateProject to queue on DB.W")
			}
			time.Sleep(time.Millisecond)
		}
		close(release)

		if err := <-txErr; err != nil {
			t.Fatalf("concurrent rename tx: %v", err)
		}
		res := <-updCh
		if res.err != nil {
			t.Fatalf("UpdateProject(%q -> %q): %v", p.Key, nextKey, res.err)
		}
		return res.proj
	}

	t.Run("different target key aliases live DB key even when Settings is nil", func(t *testing.T) {
		r := newRig(t, Hooks{})
		p, issueID := seedProjectWithIssue(t, r, "AA")
		updated := runOverlappingRename(t, r, p, "BB", "CC")
		if updated.Key != "CC" {
			t.Fatalf("final key = %q, want CC", updated.Key)
		}
		got := listAliases(t, r, issueID)
		want := []string{"AA", "BB"}
		if !slices.Equal(got, want) {
			t.Fatalf("issue_aliases = %v, want %v (live DB key BB must be aliased)", got, want)
		}
	})

	t.Run("same target key does not create self-alias", func(t *testing.T) {
		r := newRig(t, Hooks{})
		p, issueID := seedProjectWithIssue(t, r, "DD")
		updated := runOverlappingRename(t, r, p, "EE", "EE")
		if updated.Key != "EE" {
			t.Fatalf("final key = %q, want EE", updated.Key)
		}
		got := listAliases(t, r, issueID)
		want := []string{"DD"}
		if !slices.Equal(got, want) {
			t.Fatalf("issue_aliases = %v, want %v (must not self-alias EE)", got, want)
		}
	})

	t.Run("whitespace-only key input does not create self-alias", func(t *testing.T) {
		r := newRig(t, Hooks{})
		p, issueID := seedProjectWithIssue(t, r, "FF")
		sameWithSpaces := " ff "
		updated, err := r.svc.UpdateProject(r.Ctx, r.admin, p.Key, Input{Key: &sameWithSpaces})
		if err != nil {
			t.Fatal(err)
		}
		if updated.Key != "FF" {
			t.Fatalf("final key = %q, want FF", updated.Key)
		}
		if got := listAliases(t, r, issueID); len(got) != 0 {
			t.Fatalf("issue_aliases = %v, want empty", got)
		}
	})
}
