package slot

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/core/kernel/kerneltest"
)

type rig struct {
	*kerneltest.Env
	svc   *Service
	admin *kernel.Actor
}

func newRig(t *testing.T) *rig {
	t.Helper()
	e := kerneltest.New(t)
	return &rig{
		Env:   e,
		svc:   New(e.K),
		admin: e.User("robin", true),
	}
}

func slotHoldIn(id string, queued int64) Hold {
	return Hold{ID: id, Name: "tests", Repo: "/r/.git", Tree: "/r", Cmd: "go test", Class: "short", ThresholdSecs: 300, Slots: 4, LongSlots: 2,
		QueuedAt: queued, WaitMS: 10, HoldMS: 2000}
}

type slotMachineRow struct {
	pending, dropped, rejected int64
	since, stored              *int64
}

func slotMachine(t *testing.T, r *rig, a *kernel.Actor, machine string) slotMachineRow {
	t.Helper()
	var row slotMachineRow
	if err := r.K.DB.R.QueryRow(`SELECT pending, pending_since, dropped, rejected, last_stored_at FROM slot_machines WHERE user_id = ? AND machine = ?`,
		a.User.ID, machine).Scan(&row.pending, &row.since, &row.dropped, &row.rejected, &row.stored); err != nil {
		t.Fatal(err)
	}
	return row
}

func TestRecordSlotHoldsCountsAndIsIdempotent(t *testing.T) {
	r := newRig(t)
	now := r.K.NowMS()
	bad := slotHoldIn("bad", now)
	bad.Class = "medium"
	in := HoldsIn{Machine: "box", Pending: 5, Dropped: 2, Holds: []Hold{slotHoldIn("a", now), slotHoldIn("b", now+1), bad}}
	res, err := r.svc.RecordSlotHolds(r.Ctx, r.admin, in)
	if err != nil || *res != (HoldsResult{Stored: 2, Rejected: 1}) {
		t.Fatalf("first: %+v %v", res, err)
	}
	m := slotMachine(t, r, r.admin, "box")
	if m.pending != 2 || m.dropped != 2 || m.rejected != 1 || m.since == nil || m.stored == nil {
		t.Errorf("machine after first: %+v", m)
	}
	in.Pending, in.Holds = 2, in.Holds[:2]
	res, err = r.svc.RecordSlotHolds(r.Ctx, r.admin, in)
	if err != nil || *res != (HoldsResult{Duplicate: 2}) {
		t.Fatalf("resend: %+v %v", res, err)
	}
	if m := slotMachine(t, r, r.admin, "box"); m.pending != 0 || m.since != nil || m.rejected != 1 {
		t.Errorf("machine after resend: %+v", m)
	}
	got, err := r.svc.SlotHolds(r.Ctx, r.admin, HoldsFilter{})
	if err != nil || len(got) != 2 || got[0].ID != "a" || got[0].Machine != "box" || got[0].User != "robin" {
		t.Fatalf("read: %+v %v", got, err)
	}
}

func TestRecordSlotHoldsKeepsAllFields(t *testing.T) {
	r := newRig(t)
	h := slotHoldIn("a", r.K.NowMS())
	med, slot, exit := 612.5, 1, 3
	h.MedianSecs, h.Slot, h.Exit, h.Runs, h.Policy = &med, &slot, &exit, 5, "adr150-1"
	h.TreeWaitMS = 77
	h.Holders = []Holder{{Slot: 0, PID: 9, Since: 100}}
	h.Waiters = []Waiter{{PID: 10, Since: 101, Class: "long", BehindOwn: true}}
	if _, err := r.svc.RecordSlotHolds(r.Ctx, r.admin, HoldsIn{Machine: "box", Holds: []Hold{h}}); err != nil {
		t.Fatal(err)
	}
	got, err := r.svc.SlotHolds(r.Ctx, r.admin, HoldsFilter{})
	if err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	g := got[0]
	if *g.MedianSecs != 612.5 || *g.Slot != 1 || *g.Exit != 3 || g.Runs != 5 || g.Policy != "adr150-1" || g.TreeWaitMS != 77 ||
		len(g.Holders) != 1 || g.Holders[0].PID != 9 || len(g.Waiters) != 1 || !g.Waiters[0].BehindOwn || g.Cmd != "go test" || g.LongSlots != 2 {
		t.Errorf("read back %+v", g)
	}
}

func TestRecordSlotHoldsBounds(t *testing.T) {
	r := newRig(t)
	now := r.K.NowMS()
	mk := func(f func(h *Hold)) Hold {
		h := slotHoldIn("x", now)
		f(&h)
		return h
	}
	many := make([]Holder, 65)
	for name, h := range map[string]Hold{
		"no id":        mk(func(h *Hold) { h.ID = "" }),
		"no name":      mk(func(h *Hold) { h.Name = "" }),
		"no queued_at": mk(func(h *Hold) { h.QueuedAt = 0 }),
		"negative":     mk(func(h *Hold) { h.HoldMS = -1 }),
		"huge":         mk(func(h *Hold) { h.WaitMS = slotDurMaxMS + 1 }),
		"65 holders":   mk(func(h *Hold) { h.Holders = many }),
	} {
		res, err := r.svc.RecordSlotHolds(r.Ctx, r.admin, HoldsIn{Machine: "box", Holds: []Hold{h}})
		if err != nil || res.Rejected != 1 || res.Stored != 0 {
			t.Errorf("%s: %+v %v", name, res, err)
		}
	}
	long := mk(func(h *Hold) { h.Cmd = string(make([]byte, 5000)) })
	if _, err := r.svc.RecordSlotHolds(r.Ctx, r.admin, HoldsIn{Machine: "box", Holds: []Hold{long}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.svc.SlotHolds(r.Ctx, r.admin, HoldsFilter{}); len(got) != 1 || len(got[0].Cmd) > 4000 {
		t.Errorf("a long cmd is cut, not refused: %d holds", len(got))
	}
}

func TestRecordSlotHoldsTooManyKeepsMachineRow(t *testing.T) {
	r := newRig(t)
	var hs []Hold
	for i := range HoldsMax + 1 {
		hs = append(hs, slotHoldIn("h"+strconv.Itoa(i), r.K.NowMS()))
	}
	if _, err := r.svc.RecordSlotHolds(r.Ctx, r.admin, HoldsIn{Machine: "box", Pending: 501, Dropped: 4, Holds: hs}); !kernel.IsInvalid(err) {
		t.Fatalf("err = %v", err)
	}
	if m := slotMachine(t, r, r.admin, "box"); m.pending != 501 || m.dropped != 4 {
		t.Errorf("machine row %+v", m)
	}
	if got, _ := r.svc.SlotHolds(r.Ctx, r.admin, HoldsFilter{}); len(got) != 0 {
		t.Errorf("stored %d", len(got))
	}
}

// Every report emits one quiet event, targeted to the owner and not kept in
// history; a batch refused as too big emits one as well.
func TestRecordSlotHoldsEmitsQuietEvent(t *testing.T) {
	r := newRig(t)
	now := r.K.NowMS()
	if _, err := r.svc.RecordSlotHolds(r.Ctx, r.admin, HoldsIn{Machine: "box", Pending: 3, Holds: []Hold{slotHoldIn("a", now)}}); err != nil {
		t.Fatal(err)
	}
	evs := r.Events()
	if len(evs) != 1 {
		t.Fatalf("events = %d, want 1", len(evs))
	}
	ev := evs[0]
	if ev.Kind != EvHoldsRecorded || !ev.Quiet || ev.UserID != r.admin.User.ID || ev.Data["machine"] != "box" || ev.Data["stored"] != 1 ||
		ev.Data["pending"] != int64(2) || ev.Data["refused"] != false {
		t.Fatalf("event %+v", ev)
	}
	var hs []Hold
	for i := range HoldsMax + 1 {
		hs = append(hs, slotHoldIn("h"+strconv.Itoa(i), now))
	}
	if _, err := r.svc.RecordSlotHolds(r.Ctx, r.admin, HoldsIn{Machine: "box", Pending: 501, Holds: hs}); !kernel.IsInvalid(err) {
		t.Fatalf("err = %v", err)
	}
	evs = r.Events()
	if len(evs) != 1 || evs[0].Kind != EvHoldsRecorded || !evs[0].Quiet || evs[0].UserID != r.admin.User.ID ||
		evs[0].Data["refused"] != true || evs[0].Data["pending"] != int64(501) {
		t.Errorf("refused batch events: %+v", evs)
	}
	var n int
	if err := r.K.DB.R.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = ?`, EvHoldsRecorded).Scan(&n); err != nil || n != 0 {
		t.Errorf("history rows %d %v", n, err)
	}
}

func TestSlotHoldsAreSeparatePerUserAndAccess(t *testing.T) {
	r := newRig(t)
	jo := r.User("jo", false)
	now := r.K.NowMS()
	for _, a := range []*kernel.Actor{r.admin, jo} {
		if res, err := r.svc.RecordSlotHolds(r.Ctx, a, HoldsIn{Machine: "box", Holds: []Hold{slotHoldIn("same", now)}}); err != nil || res.Stored != 1 {
			t.Fatalf("%s: %+v %v", a.User.Username, res, err)
		}
	}
	if got, _ := r.svc.SlotHolds(r.Ctx, jo, HoldsFilter{}); len(got) != 1 || got[0].User != "jo" {
		t.Errorf("jo reads %+v", got)
	}
	if _, err := r.svc.SlotHolds(r.Ctx, jo, HoldsFilter{User: "robin"}); !errors.Is(err, kernel.ErrForbidden) {
		t.Errorf("another person's holds: %v", err)
	}
	if got, err := r.svc.SlotHolds(r.Ctx, r.admin, HoldsFilter{User: "all"}); err != nil || len(got) != 2 {
		t.Errorf("admin all: %+v %v", got, err)
	}
	if got, _ := r.svc.SlotHolds(r.Ctx, r.admin, HoldsFilter{User: "jo", Machine: "nope"}); len(got) != 0 {
		t.Errorf("machine filter: %+v", got)
	}
	ro := *jo
	ro.ReadOnly = true
	for name, a := range map[string]*kernel.Actor{"read-only": &ro, "nobody": nil} {
		if _, err := r.svc.RecordSlotHolds(r.Ctx, a, HoldsIn{Machine: "box"}); err == nil {
			t.Errorf("%s may send", name)
		}
	}
	rojob := &kernel.Actor{User: jo.User, RunnerJob: 5, ReadOnly: true, Scope: map[int64]int{1: kernel.RoleEditor}}
	if _, err := r.svc.RecordSlotHolds(r.Ctx, rojob, HoldsIn{Machine: "box"}); !errors.Is(err, kernel.ErrForbidden) {
		t.Errorf("a read-only job token may send: %v", err)
	}
	if _, err := r.svc.RecordSlotHolds(r.Ctx, jo, HoldsIn{}); !kernel.IsInvalid(err) {
		t.Errorf("no machine: %v", err)
	}
}

// A runner job's token stores holds, as it reports usage: its holds are the
// machine's, and refusing them would lose a job's slot history.
func TestSlotHoldsRunnerJobStores(t *testing.T) {
	r := newRig(t)
	jo := r.User("jo", false)
	job := &kernel.Actor{User: jo.User, RunnerJob: 5, Scope: map[int64]int{1: kernel.RoleEditor}}
	res, err := r.svc.RecordSlotHolds(r.Ctx, job, HoldsIn{Machine: "box", Holds: []Hold{slotHoldIn("j1", r.K.NowMS())}})
	if err != nil || res.Stored != 1 {
		t.Fatalf("job: %+v %v", res, err)
	}
	if got, _ := r.svc.SlotHolds(r.Ctx, jo, HoldsFilter{}); len(got) != 1 || got[0].ID != "j1" {
		t.Errorf("stored %+v", got)
	}
}

// Pending with no usable oldest keeps the since the machine already had.
func TestRecordSlotHoldsKeepsPendingSince(t *testing.T) {
	r := newRig(t)
	now := r.K.NowMS()
	report := func(pending, oldest int64) {
		t.Helper()
		if _, err := r.svc.RecordSlotHolds(r.Ctx, r.admin, HoldsIn{Machine: "box", Pending: pending, Oldest: oldest}); err != nil {
			t.Fatal(err)
		}
	}
	report(3, now-5000)
	if m := slotMachine(t, r, r.admin, "box"); m.since == nil || *m.since != now-5000 {
		t.Fatalf("first: %+v", m)
	}
	r.Advance(time.Hour)
	report(3, 0)
	if m := slotMachine(t, r, r.admin, "box"); m.since == nil || *m.since != now-5000 {
		t.Errorf("no oldest: since %v, want %d", m.since, now-5000)
	}
	report(3, r.K.NowMS()+1000)
	if m := slotMachine(t, r, r.admin, "box"); m.since == nil || *m.since != now-5000 {
		t.Errorf("oldest in the future: since %v", m.since)
	}
	report(3, now-1000)
	if m := slotMachine(t, r, r.admin, "box"); m.since == nil || *m.since != now-1000 {
		t.Errorf("usable oldest: since %v", m.since)
	}
	if _, err := r.svc.RecordSlotHolds(r.Ctx, r.admin, HoldsIn{Machine: "new", Pending: 1}); err != nil {
		t.Fatal(err)
	}
	if m := slotMachine(t, r, r.admin, "new"); m.since == nil || *m.since != r.K.NowMS() {
		t.Errorf("new machine: since %v", m.since)
	}
}

func TestSlotHoldsReadKeepsNewestOverLimit(t *testing.T) {
	r := newRig(t)
	base := r.K.NowMS()
	var hs []Hold
	for i := range 3 {
		hs = append(hs, slotHoldIn("h"+strconv.Itoa(i), base+int64(i)*1000))
	}
	if _, err := r.svc.RecordSlotHolds(r.Ctx, r.admin, HoldsIn{Machine: "box", Holds: hs}); err != nil {
		t.Fatal(err)
	}
	got, err := r.svc.SlotHolds(r.Ctx, r.admin, HoldsFilter{Limit: 2})
	if err != nil || len(got) != 2 || got[0].ID != "h1" || got[1].ID != "h2" {
		t.Errorf("limit 2 of 3: %+v %v", got, err)
	}
}

// Every way slotHoldRow refuses a hold, and the id clip.
func TestSlotHoldRowRefusals(t *testing.T) {
	const now = int64(1_700_000_000_000)
	ok := func() Hold { return slotHoldIn("x", now) }
	big := slotDurMaxMS + 1
	neg := -1.0
	two := func(f func(h *Hold)) Hold { h := ok(); f(&h); return h }
	for name, h := range map[string]Hold{
		"queued far ahead":    two(func(h *Hold) { h.QueuedAt = now + int64(25*time.Hour/time.Millisecond) }),
		"negative wait":       two(func(h *Hold) { h.WaitMS = -1 }),
		"negative tree wait":  two(func(h *Hold) { h.TreeWaitMS = -1 }),
		"negative threshold":  two(func(h *Hold) { h.ThresholdSecs = -1 }),
		"negative runs":       two(func(h *Hold) { h.Runs = -1 }),
		"negative slots":      two(func(h *Hold) { h.Slots = -1 }),
		"negative long slots": two(func(h *Hold) { h.LongSlots = -1 }),
		"tree wait too long":  two(func(h *Hold) { h.TreeWaitMS = big }),
		"hold too long":       two(func(h *Hold) { h.HoldMS = big }),
		"negative slot":       two(func(h *Hold) { n := -1; h.Slot = &n }),
		"negative median":     two(func(h *Hold) { h.MedianSecs = &neg }),
		"65 waiters":          two(func(h *Hold) { h.Waiters = make([]Waiter, 65) }),
		"id over 64":          two(func(h *Hold) { h.ID = strings.Repeat("i", 65) }),
		"bad class":           two(func(h *Hold) { h.Class = "" }),
	} {
		if _, _, _, got := slotHoldRow(h, now); got {
			t.Errorf("%s: accepted", name)
		}
	}
	edge := two(func(h *Hold) {
		h.QueuedAt, h.WaitMS, h.HoldMS, h.TreeWaitMS = now+int64(24*time.Hour/time.Millisecond), slotDurMaxMS, slotDurMaxMS, slotDurMaxMS
		h.ID = strings.Repeat("i", 64)
		h.Waiters = make([]Waiter, 64)
	})
	got, _, _, accepted := slotHoldRow(edge, now)
	if !accepted || len(got.ID) != 64 {
		t.Errorf("edge: accepted %v, id length %d", accepted, len(got.ID))
	}
}

func TestSlotHoldsReadWindow(t *testing.T) {
	r := newRig(t)
	base := r.K.NowMS()
	var hs []Hold
	for i := range 4 {
		hs = append(hs, slotHoldIn("h"+strconv.Itoa(i), base+int64(i)*1000))
	}
	if _, err := r.svc.RecordSlotHolds(r.Ctx, r.admin, HoldsIn{Machine: "box", Holds: hs}); err != nil {
		t.Fatal(err)
	}
	got, _ := r.svc.SlotHolds(r.Ctx, r.admin, HoldsFilter{Since: time.UnixMilli(base + 1000), Until: time.UnixMilli(base + 3000)})
	if len(got) != 2 || got[0].ID != "h1" || got[1].ID != "h2" {
		t.Errorf("window: %+v", got)
	}
	if got, _ := r.svc.SlotHolds(r.Ctx, r.admin, HoldsFilter{Limit: 3}); len(got) != 3 {
		t.Errorf("limit: %d", len(got))
	}
}
