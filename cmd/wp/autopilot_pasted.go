package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// pastedPrompt is one prompt autopilot pasted: the task, and a digest of
// its words (so the state file never holds the task's text).
type pastedPrompt struct {
	Key    string    `json:"key"`
	Sum    string    `json:"sum"`
	At     time.Time `json:"at"`
	UsedAt time.Time `json:"used_at,omitempty"`
}

// pastedKeep: a note older than this is dropped (the paste failed, or the
// session never sent it). pastedUsedGrace keeps a consumed pasted record
// visible to isPastedPrompt briefly so concurrent UserPromptSubmit hooks
// (e.g. Claude Code's claude-event and claude-slash) never race on deletion.
const (
	pastedKeep      = time.Hour
	pastedUsedGrace = 30 * time.Second
)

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
// Unlike pastedPromptKey it leaves the note for it (including within a short
// grace window after pastedPromptKey marked it used, so concurrent hooks see it).
func (c *cli) isPastedPrompt(session, prompt string) bool {
	if session == "" {
		return false
	}
	sum := promptSum(prompt)
	var matched bool
	c.readState(func(st *State) {
		p := st.Pasted[session]
		if p == nil || p.Sum != sum || time.Since(p.At) > pastedKeep {
			return
		}
		if !p.UsedAt.IsZero() && time.Since(p.UsedAt) > pastedUsedGrace {
			return
		}
		matched = true
	})
	return matched
}

// pastedPromptKey: the task autopilot pasted prompt for, when prompt, sent
// in session, is the one it pasted there. The note is used up.
func (c *cli) pastedPromptKey(session, prompt string) (string, bool) {
	if session == "" {
		return "", false
	}
	var has bool
	c.readState(func(st *State) {
		p := st.Pasted[session]
		has = p != nil && p.UsedAt.IsZero()
	})
	if !has {
		return "", false
	}
	var key string
	sum := promptSum(prompt)
	_ = c.updateState(func(s *State) {
		if p := s.Pasted[session]; p != nil && p.UsedAt.IsZero() && p.Sum == sum && time.Since(p.At) <= pastedKeep {
			key = p.Key
			p.UsedAt = time.Now()
		}
	})
	return key, key != ""
}

// postedMessage is one message Waypoint's runner posted to a session's inbox
// socket or tmux pane (WP-1359): its normalized digest and timestamp.
// UsedAt keeps a recently consumed record visible to non-consuming checks
// (isRunnerMessage in /wp exe) for postedUsedGrace so concurrent
// UserPromptSubmit hooks (e.g. Claude Code's claude-event and claude-slash)
// never race on deletion.
type postedMessage struct {
	Sum    string    `json:"sum"`
	At     time.Time `json:"at"`
	UsedAt time.Time `json:"used_at,omitempty"`
}

// postedMaxPerSession bounds the per-session list of in-flight automated
// runner messages in state.json (same bounded-queue pattern as guardTrips);
// postedKeep keeps them long enough for a busy session to drain its inbox.
const (
	postedMaxPerSession = 64
	postedKeep          = 24 * time.Hour
	postedUsedGrace     = 30 * time.Second
)

// noteRunnerMessage records that the runner is about to deliver body to
// session via inbox or tmux, so UserPromptSubmit does not treat it as a
// person typing. An error means nothing was recorded: the caller must not
// deliver body, or the hook would take it for a person's prompt and lift a
// quota guard stop (3081.1).
func (c *cli) noteRunnerMessage(session, body string) error {
	if session == "" || strings.TrimSpace(body) == "" || core.IsKeepWarmPing(body) {
		return nil
	}
	sum := promptSum(body)
	return c.updateState(func(s *State) {
		c.applyPostedTaken(s)
		if s.Posted == nil {
			s.Posted = map[string][]postedMessage{}
		}
		now := time.Now()
		for id, list := range s.Posted {
			kept := list[:0]
			for _, m := range list {
				if now.Sub(m.At) <= postedKeep && (m.UsedAt.IsZero() || now.Sub(m.UsedAt) <= postedUsedGrace) {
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
		c.applyPostedTaken(s)
		list := s.Posted[session]
		for i := len(list) - 1; i >= 0; i-- {
			if list[i].UsedAt.IsZero() && list[i].Sum == sum {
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

// postedTaken is a runner message a prompt hook matched while the state lock
// was busy, left as a file in postedTakenDir for the next holder of the lock
// to use up (3081.2): the hook runs before the prompt reaches the model, so it
// doesn't wait out a busy lock, and until the record is used up matching
// counts the file as having used it.
type postedTaken struct {
	Session string    `json:"session"`
	Sum     string    `json:"sum"`
	At      time.Time `json:"at"`
}

func (c *cli) postedTakenDir() string { return filepath.Join(c.dir, "posted-taken") }

// pendingPostedTaken lists the runner messages hooks matched and couldn't
// use up: files are every one found (an unreadable one too, so it is
// cleared), ts the readable ones.
func (c *cli) pendingPostedTaken() (files []string, ts []postedTaken) {
	if c.dir == "" {
		return nil, nil
	}
	files, _ = filepath.Glob(filepath.Join(c.postedTakenDir(), "*.json"))
	slices.Sort(files)
	for _, f := range files {
		var t postedTaken
		if readJSON(f, &t) == nil {
			ts = append(ts, t)
		}
	}
	return files, ts
}

// usePosted marks the oldest unused record matching sum as used (keeping it
// for postedUsedGrace so concurrent UserPromptSubmit hooks can still see it).
func usePosted(s *State, session, sum string, now time.Time) {
	marked := false
	var kept []postedMessage
	for _, m := range s.Posted[session] {
		if now.Sub(m.At) > postedKeep {
			continue
		}
		if !m.UsedAt.IsZero() && now.Sub(m.UsedAt) > postedUsedGrace {
			continue
		}
		if !marked && m.UsedAt.IsZero() && m.Sum == sum {
			marked = true
			m.UsedAt = now
		}
		kept = append(kept, m)
	}
	if len(kept) == 0 {
		delete(s.Posted, session)
	} else {
		s.Posted[session] = kept
	}
}

// applyPostedTaken uses up the records pending postedTaken files name and
// removes the files. It runs under the state lock, so no other holder applies
// the same file twice.
func (c *cli) applyPostedTaken(s *State) {
	files, ts := c.pendingPostedTaken()
	for _, t := range ts {
		at := t.At
		if at.IsZero() {
			at = time.Now()
		}
		usePosted(s, t.Session, t.Sum, at)
	}
	for _, f := range files {
		_ = os.Remove(f)
	}
}

// matchRunnerMessage checks whether prompt matches a message the runner posted
// to session (or to the enclosing T3 thread key "t3:<T3CODE_THREAD_ID>" for
// T3-only jobs whose CLIID was empty). When includeUsed is true, records
// consumed within postedUsedGrace still match so concurrent UserPromptSubmit
// hooks (/wp exe vs claude-event) never race. Returns the matching Posted key
// and prompt digest without mutating state.
func (c *cli) matchRunnerMessage(session, prompt string, includeUsed bool) (key, sum string, ok bool) {
	keys := make([]string, 0, 2)
	if session != "" {
		keys = append(keys, session)
	}
	if t3 := strings.TrimSpace(os.Getenv("T3CODE_THREAD_ID")); t3 != "" {
		t3Key := "t3:" + t3
		if t3Key != session {
			keys = append(keys, t3Key)
		}
	}
	if len(keys) == 0 {
		return "", "", false
	}
	byKey := make(map[string][]postedMessage, len(keys))
	c.readState(func(st *State) {
		for _, k := range keys {
			if len(st.Posted[k]) > 0 {
				byKey[k] = slices.Clone(st.Posted[k])
			}
		}
	})
	if len(byKey) == 0 {
		return "", "", false
	}
	sum = promptSum(prompt)
	now := time.Now()
	// Records a hook already matched behind a busy lock are marked used on a
	// local copy so the readState callback stays read-only in every mode.
	tmp := State{Posted: byKey}
	_, ts := c.pendingPostedTaken()
	for _, t := range ts {
		if _, exists := byKey[t.Session]; exists {
			at := t.At
			if at.IsZero() {
				at = now
			}
			usePosted(&tmp, t.Session, t.Sum, at)
		}
	}
	for _, k := range keys {
		if slices.ContainsFunc(tmp.Posted[k], func(m postedMessage) bool {
			if now.Sub(m.At) > postedKeep || m.Sum != sum {
				return false
			}
			if m.UsedAt.IsZero() {
				return true
			}
			return includeUsed && now.Sub(m.UsedAt) <= postedUsedGrace
		}) {
			return k, sum, true
		}
	}
	return "", "", false
}

// isRunnerMessage reports whether prompt matches a message the runner posted
// to session without consuming the record (for non-consuming checks like /wp exe),
// including records just consumed by a concurrent UserPromptSubmit hook within
// postedUsedGrace.
func (c *cli) isRunnerMessage(session, prompt string) bool {
	_, _, ok := c.matchRunnerMessage(session, prompt, true)
	return ok
}

// takeRunnerMessage reports whether prompt matches an unused message the runner
// posted to session and marks that record used.
func (c *cli) takeRunnerMessage(session, prompt string) bool {
	key, sum, ok := c.matchRunnerMessage(session, prompt, false)
	if !ok {
		return false
	}
	now := time.Now()
	// The unlocked read matched, so this is the runner's message whether or
	// not the record can be used up now: behind a busy state lock, leave
	// that to the next holder rather than hold up the prompt (c8273, 3081.2).
	if c.updateState(func(s *State) {
		c.applyPostedTaken(s)
		usePosted(s, key, sum, time.Now())
	}) != nil {
		c.notePostedTaken(postedTaken{Session: key, Sum: sum, At: now})
	}
	return true
}

// notePostedTaken leaves t for the next holder of the state lock.
func (c *cli) notePostedTaken(t postedTaken) {
	if c.dir == "" {
		return
	}
	b, err := json.Marshal(t)
	if err != nil {
		return
	}
	dir := c.postedTakenDir()
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	name := fmt.Sprintf("%020d-%s.json", max(t.At.UnixNano(), 0), newNonce())
	// The temporary name sits outside the glob pendingPostedTaken reads, so
	// a reader never sees a half-written file.
	tmp := filepath.Join(dir, ".tmp-"+name)
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, filepath.Join(dir, name))
	}
}
