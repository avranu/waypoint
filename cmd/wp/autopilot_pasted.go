package main

import (
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// pastedPrompt is one prompt autopilot pasted: the task, and a digest of
// its words (so the state file never holds the task's text).
type pastedPrompt struct {
	Key string    `json:"key"`
	Sum string    `json:"sum"`
	At  time.Time `json:"at"`
}

// pastedKeep: a note older than this is dropped (the paste failed, or the
// session never sent it).
const pastedKeep = time.Hour

// promptSum digests a prompt's words (core.PromptSum, the server's own), so
// whitespace the terminal changed in the paste doesn't matter.
func promptSum(p string) string { return core.PromptSum(p) }

// notePastedPrompt records that autopilot is about to paste prompt, for
// task key, into session.
func (c *cli) notePastedPrompt(session, key, prompt string) {
	_ = c.updateState(func(s *State) {
		if s.Pasted == nil {
			s.Pasted = map[string]*pastedPrompt{}
		}
		for id, p := range s.Pasted {
			if time.Since(p.At) > pastedKeep {
				delete(s.Pasted, id)
			}
		}
		s.Pasted[session] = &pastedPrompt{Key: key, Sum: promptSum(prompt), At: time.Now()}
	})
}

// isPastedPrompt: prompt, sent in session, is the one autopilot pasted there.
// Unlike pastedPromptKey it leaves the note for it.
func (c *cli) isPastedPrompt(session, prompt string) bool {
	if session == "" {
		return false
	}
	st := c.state
	if c.dir != "" {
		st = c.loadState()
	}
	p := st.Pasted[session]
	return p != nil && p.Sum == promptSum(prompt) && time.Since(p.At) <= pastedKeep
}

// pastedPromptKey: the task autopilot pasted prompt for, when prompt, sent
// in session, is the one it pasted there. The note is used up.
func (c *cli) pastedPromptKey(session, prompt string) (string, bool) {
	if session == "" {
		return "", false
	}
	st := c.state
	if c.dir != "" {
		st = c.loadState()
	}
	if st.Pasted[session] == nil {
		return "", false
	}
	var key string
	sum := promptSum(prompt)
	_ = c.updateState(func(s *State) {
		if p := s.Pasted[session]; p != nil && p.Sum == sum && time.Since(p.At) <= pastedKeep {
			key = p.Key
			delete(s.Pasted, session)
		}
	})
	return key, key != ""
}

// postedMessage is one message Waypoint's runner posted to a session's inbox
// socket or tmux pane (WP-1359): its normalized digest and timestamp.
type postedMessage struct {
	Sum string    `json:"sum"`
	At  time.Time `json:"at"`
}

// postedMaxPerSession bounds the per-session list of in-flight automated
// runner messages in state.json (same bounded-queue pattern as guardTrips);
// postedKeep keeps them long enough for a busy session to drain its inbox.
const (
	postedMaxPerSession = 64
	postedKeep          = 24 * time.Hour
)

// takeRunnerRetry is how long takeRunnerMessage waits again for a busy
// state lock: past staleLockAge, so an abandoned lock is taken over (a test
// shortens it).
var takeRunnerRetry = staleLockAge + time.Second

// noteRunnerMessage records that the runner is about to deliver body to
// session via inbox or tmux, so UserPromptSubmit does not treat it as a
// person typing.
func (c *cli) noteRunnerMessage(session, body string) {
	if session == "" || strings.TrimSpace(body) == "" || core.IsKeepWarmPing(body) {
		return
	}
	sum := promptSum(body)
	_ = c.updateState(func(s *State) {
		if s.Posted == nil {
			s.Posted = map[string][]postedMessage{}
		}
		now := time.Now()
		for id, list := range s.Posted {
			kept := list[:0]
			for _, m := range list {
				if now.Sub(m.At) <= postedKeep {
					kept = append(kept, m)
				}
			}
			if len(kept) == 0 {
				delete(s.Posted, id)
			} else {
				s.Posted[id] = kept
			}
		}
		list := append(s.Posted[session], postedMessage{Sum: sum, At: now})
		if len(list) > postedMaxPerSession {
			list = list[len(list)-postedMaxPerSession:]
		}
		s.Posted[session] = list
	})
}

// unnoteRunnerMessage removes the newest matching recorded message for session
// after a failed delivery, so a person later typing the same text is not
// misclassified as automation.
func (c *cli) unnoteRunnerMessage(session, body string) {
	if session == "" || strings.TrimSpace(body) == "" || core.IsKeepWarmPing(body) {
		return
	}
	sum := promptSum(body)
	_ = c.updateState(func(s *State) {
		list := s.Posted[session]
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].Sum == sum {
				list = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(list) == 0 {
			delete(s.Posted, session)
		} else {
			s.Posted[session] = list
		}
	})
}

// takeRunnerMessage reports whether prompt matches a message the runner
// posted to session and consumes that record.
func (c *cli) takeRunnerMessage(session, prompt string) bool {
	if session == "" {
		return false
	}
	st := c.state
	if c.dir != "" {
		st = c.loadState()
	}
	list := st.Posted[session]
	if len(list) == 0 {
		return false
	}
	sum := promptSum(prompt)
	now := time.Now()
	found := false
	for _, m := range list {
		if now.Sub(m.At) <= postedKeep && m.Sum == sum {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	take := func(s *State) {
		cur := s.Posted[session]
		now := time.Now()
		removed := false
		var kept []postedMessage
		for _, m := range cur {
			if now.Sub(m.At) > postedKeep {
				continue
			}
			if !removed && m.Sum == sum {
				removed = true
				continue
			}
			kept = append(kept, m)
		}
		if len(kept) == 0 {
			delete(s.Posted, session)
		} else {
			s.Posted[session] = kept
		}
	}
	// The unlocked read matched, so this is the runner's message whether or
	// not the record can be used up. Wait out a busy state lock (a holder
	// past staleLockAge is taken over) rather than leave the record for a
	// person typing the same text later to match (c8273).
	if c.updateState(take) != nil {
		_ = c.updateStateWithin(takeRunnerRetry, take)
	}
	return true
}
