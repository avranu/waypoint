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
	// bundleContextReserve keeps mid-turn hook bundles within Claude Code's
	// 10,000-byte additionalContext budget (matching core.outstandingRoom = 9000)
	// with headroom for other hook output.
	bundleContextReserve = 1000
	bundleMinRoom        = 200
)

// Variables so tests can control bundle polling cadence, retry backoff, and timeouts.
var (
	bundleNow         = time.Now
	bundlePollEvery   = 15 * time.Second
	bundleRetryAfter  = 3 * time.Second
	bundleHTTPTimeout = 1500 * time.Millisecond
)

type bundleEntry struct {
	Checked time.Time `json:"checked,omitzero"`
	Updated time.Time `json:"updated,omitzero"`
	Pending bool      `json:"pending,omitempty"`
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

// claimBundleCheck reports whether this hook invocation should poll
// /api/v1/sessions/bundle for session, and whether a server Pending hint was
// armed. Under the bundle file lock it stamps Checked = now and clears Pending
// so concurrent PostToolUse hooks from parallel tool calls never race or
// duplicate the fetch.
func (c *cli) claimBundleCheck(session string) (claimed, wasPending bool) {
	if session == "" || c.dir == "" {
		return false, false
	}
	c.withBundleCache(func(cache *bundleCache) bool {
		now := bundleNow()
		e := cache.Sessions[session]
		if e != nil && !e.Pending && !e.Checked.IsZero() && now.Sub(e.Checked) < bundlePollEvery {
			return false
		}
		wasPending = e != nil && e.Pending
		cache.Sessions[session] = &bundleEntry{Checked: now, Updated: now, Pending: false}
		claimed = true
		return true
	})
	return claimed, wasPending
}

// rearmBundleRetry schedules a short retry backoff (bundleRetryAfter) after a
// transient fetch failure on a session that had a Pending hint, so a single
// timeout does not stall delivery for the full bundlePollEvery interval.
func (c *cli) rearmBundleRetry(session string) {
	if session == "" || c.dir == "" {
		return
	}
	c.withBundleCache(func(cache *bundleCache) bool {
		now := bundleNow()
		if e := cache.Sessions[session]; e != nil && e.Pending {
			return false
		}
		backoff := max(bundlePollEvery-bundleRetryAfter, 0)
		cache.Sessions[session] = &bundleEntry{Checked: now.Add(-backoff), Updated: now, Pending: false}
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
		cache.Sessions[session] = &bundleEntry{Checked: now, Updated: now, Pending: false}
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

// noteBundlePulse updates the local bundle cache from POST /api/v1/sessions/pulse's
// pending session hints. Sessions reported pending have Pending=true set so the
// very next tool call pulls immediately; sessions reported clean have Checked
// refreshed so rapid tool bursts require zero synchronous HTTP calls.
func (c *cli) noteBundlePulse(sent, pending []string) {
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
			cache.Sessions[sid] = &bundleEntry{Checked: now, Updated: now, Pending: false}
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
	if c.activePause() != nil {
		return "", nil
	}
	// Backgrounded Bash calls are handled by evalHookWait (which runs in
	// parallel on Claude Code); skip here so both hooks don't double-deliver.
	if in.HookEventName == harness.EventPostToolUse && in.ToolName == harness.ToolBash && waitStarts(in.ToolInput, in.ToolResponse) {
		return "", nil
	}
	room := maxSessionContext - bundleContextReserve - existingLen
	if existingLen > 0 {
		room -= 2
	}
	if room < bundleMinRoom {
		return "", nil
	}
	claimed, wasPending := c.claimBundleCheck(in.SessionID)
	if !claimed {
		return "", nil
	}
	eventName := cmpStr(in.HookEventName, harness.EventPostToolUse)
	raw, err := c.callForSession(in.SessionID, bundleHTTPTimeout, "POST", "/api/v1/sessions/bundle", map[string]any{"room": room})
	if err != nil {
		var ae *apiError
		if !errors.As(err, &ae) || ae.status != http.StatusNotFound {
			c.countDrop("bundle_error", eventName, 1)
			if wasPending {
				c.rearmBundleRetry(in.SessionID)
			}
		}
		return "", nil
	}
	var b core.SessionBundle
	if json.Unmarshal(raw, &b) != nil {
		c.countDrop("bundle_decode", eventName, 1)
		return "", nil
	}
	txt := strings.TrimSpace(b.Text)
	if txt == "" {
		return "", nil
	}
	total := len(txt)
	if existingLen > 0 {
		total += existingLen + 2
	}
	if total > maxSessionContext {
		c.countDrop("bundle_oversize", eventName, 1)
		return "", nil
	}
	reqIDs, msgIDs, sid := b.RequestIDs, b.MessageIDs, in.SessionID
	ack := func() {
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
