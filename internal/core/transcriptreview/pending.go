package transcriptreview

import "container/list"

// pendingCall is a tool call waiting for its result: the edit/test events it
// made, or the plain shell command it ran.
type pendingCall struct {
	id   string
	core []*Event
	cmd  *Event
	// background is a test command started in the background (Claude Code
	// run_in_background): its result is the start, not how the tests ended.
	background bool
	// earlier is what a Codex command still running printed in the chunks
	// before the one it ends in.
	earlier string
}

// pendingCalls holds the calls whose results haven't arrived, oldest first.
// It is bounded: when full, only the oldest call gives way, since a call
// that has waited behind maxPendingCalls newer ones is one whose result the
// transcript never holds. A call that gives way, is replaced by a call of
// the same id, or is still waiting at the end is unsettled (settleUnknown):
// what it did is not known, which is never the same as a pass.
type pendingCalls struct {
	order *list.List // of *pendingCall, oldest at the front
	byID  map[string]*list.Element
}

func newPendingCalls() pendingCalls {
	return pendingCalls{order: list.New(), byID: map[string]*list.Element{}}
}

func (pc *pendingCalls) add(c *pendingCall) {
	if old, ok := pc.byID[c.id]; ok {
		settleUnknown(pc.remove(old))
	}
	for len(pc.byID) >= maxPendingCalls {
		settleUnknown(pc.remove(pc.order.Front()))
	}
	pc.byID[c.id] = pc.order.PushBack(c)
}

// take removes and returns the call waiting under id.
func (pc *pendingCalls) take(id string) (*pendingCall, bool) {
	el, ok := pc.byID[id]
	if !ok {
		return nil, false
	}
	return pc.remove(el), true
}

func (pc *pendingCalls) remove(el *list.Element) *pendingCall {
	c := pc.order.Remove(el).(*pendingCall)
	delete(pc.byID, c.id)
	return c
}

// drain settles every call still waiting as unknown.
func (pc *pendingCalls) drain() {
	for pc.order.Len() > 0 {
		settleUnknown(pc.remove(pc.order.Front()))
	}
}

// settleUnknown marks the test runs of a call with no result as unsettled.
// Edits stand as made (as a write in a test command does), and a plain
// command with no result has no failure to record.
func settleUnknown(c *pendingCall) {
	if c == nil {
		return
	}
	for _, ev := range c.core {
		if ev.Kind == KindTestRun && !ev.Failed {
			ev.Unsettled = true
		}
	}
}
