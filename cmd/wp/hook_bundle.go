package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/harness"
)

const (
	bundleFile        = "bundle.json"
	bundleEntryMaxAge = 24 * time.Hour
	bundleMinRoom     = 200
)

// Variables so tests can control bundle polling cadence and timeouts.
var (
	bundleNow         = time.Now
	bundlePollEvery   = 15 * time.Second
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
// /api/v1/sessions/bundle for session. Under the bundle file lock it stamps
// Checked = now and clears Pending so concurrent PostToolUse hooks from
// parallel tool calls never race or duplicate the fetch.
func (c *cli) claimBundleCheck(session string) bool {
	if session == "" || c.dir == "" {
		return false
	}
	claimed := false
	c.withBundleCache(func(cache *bundleCache) bool {
		now := bundleNow()
		e := cache.Sessions[session]
		if e != nil && !e.Pending && !e.Checked.IsZero() && now.Sub(e.Checked) < bundlePollEvery {
			return false
		}
		cache.Sessions[session] = &bundleEntry{Checked: now, Updated: now, Pending: false}
		claimed = true
		return true
	})
	return claimed
}

// markBundleChecked records that another hook (SessionStart, UserPromptSubmit,
// Stop, or hookWait) just talked to the server for session, so the immediately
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
	room := maxSessionContext - 1000 - existingLen
	if existingLen > 0 {
		room -= 2
	}
	if room < bundleMinRoom {
		return "", nil
	}
	if !c.claimBundleCheck(in.SessionID) {
		return "", nil
	}
	prevSession, prevTimeout := c.session, c.hookTimeout
	c.session, c.hookTimeout = in.SessionID, bundleHTTPTimeout
	raw, err := c.call("POST", "/api/v1/sessions/bundle", map[string]any{"room": room})
	c.session, c.hookTimeout = prevSession, prevTimeout
	if err != nil {
		return "", nil
	}
	var b core.SessionBundle
	if json.Unmarshal(raw, &b) != nil {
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
		return "", nil
	}
	reqIDs, msgIDs, sid := b.RequestIDs, b.MessageIDs, in.SessionID
	ack := func() {
		if len(reqIDs) == 0 && len(msgIDs) == 0 {
			return
		}
		prevS, prevT := c.session, c.hookTimeout
		c.session, c.hookTimeout = sid, bundleHTTPTimeout
		defer func() { c.session, c.hookTimeout = prevS, prevT }()
		_, _ = c.call("POST", "/api/v1/sessions/bundle/ack", struct {
			Requests []int64 `json:"requests,omitempty"`
			Messages []int64 `json:"messages,omitempty"`
		}{reqIDs, msgIDs})
	}
	return txt, ack
}
