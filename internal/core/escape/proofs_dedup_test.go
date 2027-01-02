package escape

import (
	"slices"
	"strconv"
	"testing"
)

func TestEscapeProofsDueDeduplicatesPlacesAndPreservesDirs(t *testing.T) {
	r := newRig(t)
	now := r.K.Now()
	bugPR := r.mergedPR(t, 1, now, "aaa")
	r.bug(t, "broken", 1)
	r.record(t, bugPR, FixIntroducerInput{}, "none")

	places := []MachinePlace{
		{ProjectID: r.proj.ID, Repo: "o/r", Dir: ""},
		{ProjectID: r.proj.ID, Repo: "O/R", Dir: "/work/primary"},
		{ProjectID: r.proj.ID, Repo: "o/r", Dir: "/work/wt-2"},
		{ProjectID: r.proj.ID, Repo: "o/r", Dir: "/work/wt-2"},
	}
	wantDirs := []string{"/work/wt-2"}
	for i := 3; i <= 16; i++ {
		dir := "/work/wt-" + strconv.Itoa(i)
		repo := "o/r"
		if i%2 == 0 {
			repo = "O/R"
		}
		places = append(places, MachinePlace{ProjectID: r.proj.ID, Repo: repo, Dir: dir})
		wantDirs = append(wantDirs, dir)
	}
	r.places["my-box"] = places

	qc := r.attachReadQueryCounter(t, "FROM fix_traces ft JOIN pull_requests p")
	due, err := r.svc.EscapeProofsDue(r.Ctx, r.admin, "MY-BOX", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := qc.dueQueries.Load(); got != 1 {
		t.Fatalf("proofsDueIn executed %d times for 16 duplicate (project, repo) places; want 1", got)
	}
	if len(due) != 1 || due[0].PR != bugPR {
		t.Fatalf("due = %+v", due)
	}
	if due[0].Dir != "/work/primary" {
		t.Fatalf("due[0].Dir = %q, want /work/primary (dirs=%v)", due[0].Dir, due[0].Dirs)
	}
	if !slices.Equal(due[0].Dirs, wantDirs) {
		t.Fatalf("due[0].Dirs = %v, want %v", due[0].Dirs, wantDirs)
	}
}

func TestEscapeProofsDueStopsAtLimit(t *testing.T) {
	r := newRig(t)
	now := r.K.Now()
	for i, repo := range []string{"o/a", "o/b", "o/c"} {
		pr := r.mergedPRForRepo(t, repo, i+1, now, "m"+strconv.Itoa(i+1))
		bug := r.insertIssue(t, r.proj, r.admin, "bug "+repo, "bug")
		r.linkRepo(t, bug.id, repo, i+1)
		r.record(t, pr, FixIntroducerInput{}, "none")
		r.places["my-box"] = append(r.places["my-box"], MachinePlace{
			ProjectID: r.proj.ID,
			Repo:      repo,
			Dir:       "/work/" + repo,
		})
	}

	qc := r.attachReadQueryCounter(t, "FROM fix_traces ft JOIN pull_requests p")
	due, err := r.svc.EscapeProofsDue(r.Ctx, r.admin, "MY-BOX", "", 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 {
		t.Fatalf("len(due) = %d, want 1", len(due))
	}
	if got := qc.dueQueries.Load(); got != 1 {
		t.Fatalf("proofsDueIn executed %d times with limit=1; want 1", got)
	}
}
