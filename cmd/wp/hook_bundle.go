package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
)

const (
	bundleFile        = "bundle.json"
	bundleEntryMaxAge = 24 * time.Hour
	// bundleInFlightMax bounds how long an InFlight claim from a crashed hook
	// can suppress decisions/messages in a parallel wait hook.
	bundleInFlightMax = 3 * time.Second
	// bundleContextReserve keeps mid-turn hook bundles within Claude Code's
	// 10,000-byte additionalContext budget (matching core.outstandingRoom = 9000)
	// with headroom for other hook output.
	bundleContextReserve = 1000
	bundleMinRoom        = 200
)

// hookContextRoom returns the remaining mid-turn room for server bundle/wait
// replies given existingLen bytes already queued for the same hook reply.
func hookContextRoom(existingLen int) int {
	room := maxSessionContext - bundleContextReserve - existingLen
	if existingLen > 0 {
		room -= 2
	}
	return room
}

// hookContextTotal returns the byte length of adding addLen bytes onto
// existingLen bytes joined by "\n\n".
func hookContextTotal(existingLen, addLen int) int {
	if existingLen <= 0 {
		return addLen
	}
	return existingLen + 2 + addLen
}

// Variables so tests can control bundle polling cadence, retry backoff, and timeouts.
var (
	bundleNow         = time.Now
	bundlePollEvery   = 15 * time.Second
	bundleRetryAfter  = 3 * time.Second
	bundleHTTPTimeout = 1500 * time.Millisecond
)

type bundleEntry struct {
	Checked      time.Time `json:"checked,omitzero"`
	Updated      time.Time `json:"updated,omitzero"`
	Pending      bool      `json:"pending,omitempty"`
	WantFindings bool      `json:"want_findings,omitempty"`
	InFlight     time.Time `json:"in_flight,omitzero"`
}

type bundleCache struct {
	Sessions map[string]*bundleEntry `json:"sessions,omitempty"`
}

// callForSession performs one HTTP call scoped to session with timeout,
// restoring c.session and c.hookTimeout on return so hooks sharing a *cli
// instance never leak timeout or session state.
func (c *cli) callForSession(session string, timeout time.Duration, method, path string, body any) ([]byte, error) {
	prevS, prevT := c.session, c.hookTimeout
	c.session, c.hookTimeout = session, timeout
	defer func() { c.session, c.hookTimeout = prevS, prevT }()
	return c.call(method, path, body)
}

func (c *cli) bundlePath() string {
	if c.dir == "" {
		return ""
	}
	return filepath.Join(c.dir, bundleFile)
}

func (e *bundleEntry) lastActivity() time.Time {
	if !e.Updated.IsZero() {
		return e.Updated
	}
	return e.Checked
}

func (c *cli) withBundleCache(change func(*bundleCache) bool) {
	path := c.bundlePath()
	if path == "" {
		return
	}
	unlock, err := lockFile(path + ".lock")
	if err != nil {
		return
	}
	defer unlock()
	var cache bundleCache
	_ = readJSON(path, &cache)
	if cache.Sessions == nil {
		cache.Sessions = map[string]*bundleEntry{}
	}
	now := bundleNow()
	pruned := false
	for sid, e := range cache.Sessions {
		if e == nil {
			delete(cache.Sessions, sid)
			pruned = true
			continue
		}
		at := e.lastActivity()
		if at.IsZero() || now.Sub(at) > bundleEntryMaxAge {
			delete(cache.Sessions, sid)
			pruned = true
		}
	}
	if change(&cache) || pruned {
		_ = writeJSON(path, cache)
	}
}

// claimBundleCheck reports whether this hook invocation should poll the server
// for session, whether a server Pending hint was armed, and whether a
// deferred Antigravity background-wait requested review-round findings too.
// Under the bundle file lock it stamps Checked = now, InFlight = now, and
// clears Pending/WantFindings so concurrent PostToolUse hooks from parallel
// tool calls never race or duplicate the fetch.
func (c *cli) claimBundleCheck(session string) (claimed, wasPending, wantFindings bool) {
	if session == "" || c.dir == "" {
		return false, false, false
	}
	c.withBundleCache(func(cache *bundleCache) bool {
		now := bundleNow()
		e := cache.Sessions[session]
		if e != nil && !e.Pending && !e.Checked.IsZero() && now.Sub(e.Checked) < bundlePollEvery {
			return false
		}
		wasPending = e != nil && e.Pending
		wantFindings = e != nil && e.WantFindings
		cache.Sessions[session] = &bundleEntry{Checked: now, Updated: now, InFlight: now}
		claimed = true
		return true
	})
	return claimed, wasPending, wantFindings
}

// claimWaitBundle coordinates a PostToolUse(background Bash) wait hook with
// any concurrently running foreground bundle hook. If a foreground hook's
// InFlight claim is currently active, claimWaitBundle returns claimBundle=false
// so the wait hook asks only for audit findings and never duplicates decisions
// or messages. Otherwise (even inside bundlePollEvery after an earlier finished
// tool call or prompt), it claims the bundle so ready decisions and news are
// always delivered when a background command starts (WP-1571, WP-1869).
func (c *cli) claimWaitBundle(session string) (claimBundle, wasPending bool) {
	if session == "" || c.dir == "" {
		return true, false
	}
	c.withBundleCache(func(cache *bundleCache) bool {
		now := bundleNow()
		e := cache.Sessions[session]
		if e != nil && !e.InFlight.IsZero() && now.Sub(e.InFlight) < bundleInFlightMax {
			return false
		}
		wasPending = e != nil && e.Pending
		cache.Sessions[session] = &bundleEntry{Checked: now, Updated: now, InFlight: now}
		claimBundle = true
		return true
	})
	return claimBundle, wasPending
}

// clearBundleInFlight clears the active InFlight marker once a bundle or wait
// fetch finishes (or fails) so a subsequent background wait fetches fresh
// decisions immediately without waiting for bundleInFlightMax.
func (c *cli) clearBundleInFlight(session string) {
	if session == "" || c.dir == "" {
		return
	}
	c.withBundleCache(func(cache *bundleCache) bool {
		e := cache.Sessions[session]
		if e == nil || e.InFlight.IsZero() {
			return false
		}
		e.InFlight = time.Time{}
		return true
	})
}

// rearmBundleRetry re-arms a session after a transient fetch failure. soon
// schedules a short retry backoff (bundleRetryAfter) for a session that had a
// Pending hint, so one timeout does not stall delivery for the full
// bundlePollEvery; otherwise the next poll keeps its normal cadence.
// wantFindings re-arms awaited findings either way: claimBundleCheck cleared
// that hint, and nothing else sets it again.
func (c *cli) rearmBundleRetry(session string, soon, wantFindings bool) {
	if session == "" || c.dir == "" {
		return
	}
	c.withBundleCache(func(cache *bundleCache) bool {
		now := bundleNow()
		if e := cache.Sessions[session]; e != nil && e.Pending {
			if wantFindings && !e.WantFindings {
				e.WantFindings = true
				return true
			}
			return false
		}
		checked := now
		if soon {
			checked = now.Add(-max(bundlePollEvery-bundleRetryAfter, 0))
		}
		cache.Sessions[session] = &bundleEntry{Checked: checked, Updated: now, WantFindings: wantFindings}
		return true
	})
}

// markBundleChecked records that another hook (SessionStart, UserPromptSubmit,
// or Stop) confirmed nothing bundleable remains for session, so the immediately
// following tool call doesn't re-poll unnecessarily.
func (c *cli) markBundleChecked(session string) {
	if session == "" || c.dir == "" {
		return
	}
	c.withBundleCache(func(cache *bundleCache) bool {
		now := bundleNow()
		// Findings aren't part of what the hooks report as pending, so a
		// hint armed for them stays until /outstanding has been read.
		want := cache.Sessions[session] != nil && cache.Sessions[session].WantFindings
		cache.Sessions[session] = &bundleEntry{Checked: now, Updated: now, WantFindings: want}
		return true
	})
}

// markBundlePending arms the Pending hint for session (e.g. when SessionHook
// reports bundleable items remain after a prompt or start hook) so the very
// next tool call fetches them immediately instead of waiting bundlePollEvery.
func (c *cli) markBundlePending(session string) {
	if session == "" || c.dir == "" {
		return
	}
	c.withBundleCache(func(cache *bundleCache) bool {
		now := bundleNow()
		e := cache.Sessions[session]
		if e == nil {
			cache.Sessions[session] = &bundleEntry{Updated: now, Pending: true}
			return true
		}
		e.Updated = now
		e.Pending = true
		return true
	})
}

// markBundleWaitFindings records that a non-PostToolContext harness
// (Antigravity) started a background command, so its next PreInvocation fetches
// /api/v1/sessions/outstanding (findings + decisions + messages) directly and
// acks only after stdout write succeeds.
func (c *cli) markBundleWaitFindings(session string) {
	if session == "" || c.dir == "" {
		return
	}
	c.withBundleCache(func(cache *bundleCache) bool {
		now := bundleNow()
		e := cache.Sessions[session]
		if e == nil {
			cache.Sessions[session] = &bundleEntry{Updated: now, Pending: true, WantFindings: true}
			return true
		}
		e.Updated = now
		e.Pending = true
		e.WantFindings = true
		return true
	})
}

// noteBundlePulse updates the local bundle cache from POST /api/v1/sessions/pulse's
// pending session hints. startedAt is captured before the pulse HTTP call so a
// Pending or WantFindings hint armed while the pulse was in flight is preserved
// rather than overwritten by a stale clean response.
func (c *cli) noteBundlePulse(sent, pending []string, startedAt time.Time) {
	if c.dir == "" || pending == nil {
		return
	}
	pendSet := make(map[string]bool, len(pending))
	for _, sid := range pending {
		if sid != "" {
			pendSet[sid] = true
		}
	}
	c.withBundleCache(func(cache *bundleCache) bool {
		now := bundleNow()
		changed := false
		for _, sid := range sent {
			if sid == "" {
				continue
			}
			e := cache.Sessions[sid]
			if pendSet[sid] {
				if e == nil {
					e = &bundleEntry{Updated: now}
					cache.Sessions[sid] = e
				} else {
					e.Updated = now
				}
				if !e.Pending {
					e.Pending = true
					changed = true
				}
				continue
			}
			// Preserve hints armed while this pulse request was in flight.
			if e != nil && (e.Pending || e.WantFindings) && !startedAt.IsZero() && !e.Updated.Before(startedAt) {
				continue
			}
			var inFlight time.Time
			want := false
			if e != nil {
				inFlight, want = e.InFlight, e.WantFindings // findings aren't in the pulse's view
			}
			cache.Sessions[sid] = &bundleEntry{Checked: now, Updated: now, InFlight: inFlight, WantFindings: want}
			changed = true
		}
		for sid := range pendSet {
			e := cache.Sessions[sid]
			if e == nil {
				cache.Sessions[sid] = &bundleEntry{Updated: now, Pending: true}
				changed = true
			} else {
				e.Updated = now
				if !e.Pending {
					e.Pending = true
					changed = true
				}
			}
		}
		return changed
	})
}

// deferredNotesLen reports the byte length of queued deferred hook notes for
// session so evalHookBundle leaves headroom inside maxSessionContext.
func (c *cli) deferredNotesLen(session string) int {
	if session == "" || c.dir == "" {
		return 0
	}
	return len(strings.Join(c.loadState().DeferredNotes[session], "\n\n"))
}

// evalHookBundle fetches any pending decided requests and Waypoint news to
// bundle into an active session's tool output or pre-invocation context
// (WP-1869). existingLen is the byte length of context already queued for the
// same hook reply; the requested server budget stays inside maxSessionContext
// so Claude Code never truncates acked content. Returns the text to emit and
// an ack callback that MUST be called only after the text has been written to
// stdout. Always fails open on unreachable or older servers.
func evalHookBundle(c *cli, in hookEventInput, existingLen int) (string, func()) {
	if in.SessionID == "" || in.AgentID != "" || c.server() == "" || c.token() == "" {
		return "", nil
	}
	if c.activePause() != nil || c.guardStopped(in.SessionID) != "" {
		return "", nil
	}
	// Backgrounded Bash calls are handled by evalHookWait (which runs in
	// parallel on Claude Code); skip here so both hooks don't double-deliver.
	if in.HookEventName == harness.EventPostToolUse && in.ToolName == harness.ToolBash && waitStarts(in.ToolInput, in.ToolResponse) {
		return "", nil
	}
	room := hookContextRoom(existingLen)
	if room < bundleMinRoom {
		return "", nil
	}
	claimed, wasPending, wantFindings := c.claimBundleCheck(in.SessionID)
	if !claimed {
		return "", nil
	}
	eventName := cmpStr(in.HookEventName, harness.EventPostToolUse)
	if wantFindings {
		return evalHookBundleOutstanding(c, in.SessionID, eventName, wasPending, existingLen, room)
	}
	raw, err := c.callForSession(in.SessionID, bundleHTTPTimeout, "POST", "/api/v1/sessions/bundle", map[string]any{"room": room})
	if err != nil {
		c.clearBundleInFlight(in.SessionID)
		var ae *apiError
		if !errors.As(err, &ae) || ae.status != http.StatusNotFound {
			c.countDrop("bundle_error", eventName, 1)
			if wasPending {
				c.rearmBundleRetry(in.SessionID, true, false)
			}
		}
		return "", nil
	}
	var b core.SessionBundle
	if json.Unmarshal(raw, &b) != nil {
		c.clearBundleInFlight(in.SessionID)
		c.countDrop("bundle_decode", eventName, 1)
		return "", nil
	}
	txt := strings.TrimSpace(b.Text)
	if txt == "" {
		c.clearBundleInFlight(in.SessionID)
		return "", nil
	}
	if hookContextTotal(existingLen, len(txt)) > maxSessionContext {
		c.clearBundleInFlight(in.SessionID)
		c.countDrop("bundle_oversize", eventName, 1)
		return "", nil
	}
	reqIDs, msgIDs, sid := b.RequestIDs, b.MessageIDs, in.SessionID
	ack := func() {
		defer c.clearBundleInFlight(sid)
		if len(reqIDs) == 0 && len(msgIDs) == 0 {
			return
		}
		if _, err := c.callForSession(sid, bundleHTTPTimeout, "POST", "/api/v1/sessions/bundle/ack", struct {
			Requests []int64 `json:"requests,omitempty"`
			Messages []int64 `json:"messages,omitempty"`
		}{reqIDs, msgIDs}); err != nil {
			c.countDrop("bundle_ack_error", eventName, 1)
		}
	}
	return txt, ack
}

// evalHookBundleOutstanding fetches /api/v1/sessions/outstanding (findings +
// decisions + messages) on PreInvocation for harnesses that cannot emit
// PostToolUse context directly (Antigravity) after a background command starts,
// acking /outstanding/told only after stdout write succeeds.
func evalHookBundleOutstanding(c *cli, sid, eventName string, wasPending bool, existingLen, room int) (string, func()) {
	raw, err := c.callForSession(sid, bundleHTTPTimeout, "POST", "/api/v1/sessions/outstanding", map[string]any{"with_messages": true, "room": room})
	if err != nil {
		c.clearBundleInFlight(sid)
		var ae *apiError
		if !errors.As(err, &ae) || ae.status != http.StatusNotFound {
			c.countDrop("bundle_error", eventName, 1)
			c.rearmBundleRetry(sid, wasPending, true)
		}
		return "", nil
	}
	var o core.SessionOutstanding
	if json.Unmarshal(raw, &o) != nil {
		c.clearBundleInFlight(sid)
		c.countDrop("bundle_decode", eventName, 1)
		c.rearmBundleRetry(sid, wasPending, true)
		return "", nil
	}
	lines := strings.TrimSpace(o.Lines)
	if lines == "" {
		c.clearBundleInFlight(sid)
		return "", nil
	}
	head := "Work of yours to do while it runs (leave anything that needs its result):\n"
	if len(o.Findings) == 0 && len(o.RequestIDs) == 0 && len(o.MessageIDs) > 0 {
		head = "Updates from Waypoint while it runs:\n"
	}
	// Nothing is acked that Claude Code would cut off: the reply plus the
	// context already queued for this hook must fit its cap.
	if hookContextTotal(existingLen, len(head)+len(lines)) > maxSessionContext {
		c.clearBundleInFlight(sid)
		c.countDrop("bundle_oversize", eventName, 1)
		// Re-arm WantFindings so findings aren't permanently lost when an
		// older server ignores room or existingLen on this invocation pushed
		// the reply over the cap. Short retry backoff applies when existingLen
		// is draining on this reply; otherwise keep the normal poll cadence.
		c.rearmBundleRetry(sid, existingLen > 0, true)
		return "", nil
	}
	reqIDs, msgIDs, findings := o.RequestIDs, o.MessageIDs, o.Findings
	ack := func() {
		defer c.clearBundleInFlight(sid)
		if len(reqIDs)+len(msgIDs)+len(findings) == 0 {
			return
		}
		if _, err := c.callForSession(sid, bundleHTTPTimeout, "POST", "/api/v1/sessions/outstanding/told", struct {
			Requests []int64  `json:"requests,omitempty"`
			Findings []string `json:"findings,omitempty"`
			Messages []int64  `json:"messages,omitempty"`
		}{reqIDs, findings, msgIDs}); err != nil {
			c.countDrop("bundle_ack_error", eventName, 1)
		}
	}
	return head + lines, ack
}
