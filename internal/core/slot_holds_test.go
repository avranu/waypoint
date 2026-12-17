package core

import (
	"strconv"
	"testing"
	"time"
)

func slotHoldIn(id string, queued int64) SlotHold {
	return SlotHold{ID: id, Name: "tests", Repo: "/r/.git", Tree: "/r", Cmd: "go test", Class: "short", ThresholdSecs: 300, Slots: 4, LongSlots: 2,
		QueuedAt: queued, WaitMS: 10, HoldMS: 2000}
}

// Every report emits one quiet event, live to the owner only via Hub and not
// kept in history; a batch refused as too big emits one as well.
func TestRecordSlotHoldsHubDelivery(t *testing.T) {
	e := newEnv(t)
	jo := e.user("jo", false)
	mine, theirs := e.s.Hub.Subscribe(e.admin.User.ID), e.s.Hub.Subscribe(jo.User.ID)
	defer e.s.Hub.Unsubscribe(mine)
	defer e.s.Hub.Unsubscribe(theirs)
	next := func(sub *Subscription) *Event {
		for {
			select {
			case ev := <-sub.C:
				if ev.Kind == EvSlotHoldsRecorded {
					return ev
				}
			case <-time.After(500 * time.Millisecond):
				return nil
			}
		}
	}
	now := e.clockNow().UnixMilli()
	if _, err := e.s.RecordSlotHolds(e.ctx, e.admin, SlotHoldsIn{Machine: "box", Pending: 3, Holds: []SlotHold{slotHoldIn("a", now)}}); err != nil {
		t.Fatal(err)
	}
	ev := next(mine)
	if ev == nil || !ev.Quiet || ev.UserID != e.admin.User.ID || ev.Data["machine"] != "box" || ev.Data["stored"] != 1 ||
		ev.Data["pending"] != int64(2) || ev.Data["refused"] != false {
		t.Fatalf("event %+v", ev)
	}
	var hs []SlotHold
	for i := range SlotHoldsMax + 1 {
		hs = append(hs, slotHoldIn("h"+strconv.Itoa(i), now))
	}
	if _, err := e.s.RecordSlotHolds(e.ctx, e.admin, SlotHoldsIn{Machine: "box", Pending: 501, Holds: hs}); !IsInvalid(err) {
		t.Fatalf("err = %v", err)
	}
	if ev := next(mine); ev == nil || ev.Data["refused"] != true || ev.Data["pending"] != int64(501) {
		t.Errorf("refused batch: %+v", ev)
	}
	if ev := next(theirs); ev != nil {
		t.Errorf("another person heard %+v", ev)
	}
	var n int
	if err := e.s.db.R.QueryRow(`SELECT COUNT(*) FROM events WHERE kind = ?`, EvSlotHoldsRecorded).Scan(&n); err != nil || n != 0 {
		t.Errorf("history rows %d %v", n, err)
	}
}

func TestSlotHoldsCollector(t *testing.T) {
	e := newEnv(t)
	const name = "slot holds"
	get := func() CollectorHealth {
		e.s.CheckCollectorHealth(e.ctx)
		got, err := e.s.CollectorHealthList(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range got {
			if h.Name == name {
				return h
			}
		}
		t.Fatalf("no collector %q", name)
		return CollectorHealth{}
	}
	e.setClock(time.Now().Add(-72 * time.Hour))
	if _, err := e.s.RecordSlotHolds(e.ctx, e.admin, SlotHoldsIn{Machine: "stuck", Pending: 3, Dropped: 4, Holds: []SlotHold{{ID: "bad"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.RecordSlotHolds(e.ctx, e.admin, SlotHoldsIn{Machine: "fine", Pending: 1, Holds: []SlotHold{slotHoldIn("a", e.clockNow().UnixMilli())}}); err != nil {
		t.Fatal(err)
	}
	e.setClock(time.Now())
	h := get()
	if h.Waiting != 1 || !h.Stalled || h.LastOutputAt == nil {
		t.Errorf("health %+v", h)
	}
	if h.Dropped == nil || *h.Dropped != 5 {
		t.Errorf("dropped = %v", h.Dropped)
	}
	if c := collectorByName(t, name); c.unit != "machines" || c.group != "machine" {
		t.Errorf("collector %+v", c)
	}
}

// A machine that reported pending holds an hour ago is waiting but not stalled
// (a stall needs 48 hours); one not heard from for 31 days is not counted.
func TestSlotHoldsCollectorRecentAndRetired(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	report := func(machine string, ago time.Duration) {
		e.setClock(now.Add(-ago))
		if _, err := e.s.RecordSlotHolds(e.ctx, e.admin, SlotHoldsIn{Machine: machine, Pending: 2, Holds: []SlotHold{{ID: "bad"}}}); err != nil {
			t.Fatal(err)
		}
	}
	report("old", 31*24*time.Hour)
	e.setClock(now)
	e.s.CheckCollectorHealth(e.ctx)
	health := func() CollectorHealth {
		got, err := e.s.CollectorHealthList(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range got {
			if h.Name == "slot holds" {
				return h
			}
		}
		t.Fatal("no slot holds collector")
		return CollectorHealth{}
	}
	if h := health(); h.Waiting != 0 || h.Stalled {
		t.Errorf("retired machine counted: %+v", h)
	}
	report("recent", time.Hour)
	e.setClock(now)
	e.s.CheckCollectorHealth(e.ctx)
	if h := health(); h.Waiting != 1 || h.Stalled {
		t.Errorf("recent machine: %+v", h)
	}
}
