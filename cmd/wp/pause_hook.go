package main

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

const (
	pauseFile      = "paused.json"
	pausePullEvery = 30 * time.Second
	pauseFresh     = 30 * time.Minute
)

// sessionPause is the server's AgentPause, as far as the hooks need it.
type sessionPause struct {
	ID   int64  `json:"id"`
	Spec string `json:"spec"`
	Note string `json:"note,omitempty"`
	By   *struct {
		Username    string `json:"username"`
		DisplayName string `json:"display_name"`
	} `json:"by"`
	CreatedAt time.Time `json:"created_at"`
}

// claudeServerQuota caches the server's latest SessionPulse verdict.
type claudeServerQuota struct {
	core.ClaudeQuotaStatus
	At  time.Time `json:"at"`            // when SessionPulse stored this verdict
	Seq uint64    `json:"seq,omitempty"` // monotonic write order within paused.json
}

// claudeLocalWindow is one active window reading captured from Claude Code's
// local statusline payload.
type claudeLocalWindow struct {
	Pct       float64   `json:"percent"`
	ResetsAt  time.Time `json:"resets_at"`
	SampledAt time.Time `json:"sampled_at"`
	Seq       uint64    `json:"seq,omitempty"`
}

// claudeLocalQuota caches the local statusline's latest 5-hour and 7-day readings.
type claudeLocalQuota struct {
	FiveHour *claudeLocalWindow `json:"five_hour,omitempty"`
	Week     *claudeLocalWindow `json:"seven_day,omitempty"`
	At       time.Time          `json:"at"` // when wp statusline last updated local windows
}

// claudeQuotaCopy stores server pulse verdicts and local statusline readings
// independently so each writer owns its own slot and localClaudeQuota resolves
// freshness and precedence purely at read time (WP-2722).
type claudeQuotaCopy struct {
	Server *claudeServerQuota `json:"server,omitempty"`
	Local  *claudeLocalQuota  `json:"local,omitempty"`
	Seq    uint64             `json:"seq,omitempty"`
}

// pauseCopy is the local file.
type pauseCopy struct {
	Pause   *sessionPause        `json:"pause"`
	Checked time.Time            `json:"checked"`        // the server last answered
	Tried   time.Time            `json:"tried"`          // the pull last asked
	Told    map[string]time.Time `json:"told,omitempty"` // session → when it was told of this pause
	// LateTold: session → late runs that told without marking (WP-1398).
	LateTold map[string]int   `json:"late_told,omitempty"`
	Guard    *guardCopy       `json:"guard,omitempty"`        // the live quota guard (WP-932)
	Quota    *claudeQuotaCopy `json:"claude_quota,omitempty"` // cached Claude Code 5h/7d quota (WP-2722)
}

func (c *cli) pausePath() string {
	if c.dir == "" {
		return ""
	}
	return filepath.Join(c.dir, pauseFile)
}

func (c *cli) readPause() pauseCopy {
	var p pauseCopy
	if path := c.pausePath(); path != "" {
		_ = readJSON(path, &p)
	}
	return p
}

func (c *cli) writePause(p pauseCopy) {
	if path := c.pausePath(); path != "" {
		_ = writeJSON(path, p)
	}
}

// savePause stores what the server said: raw is a pause or null. A
// different pause (or none) forgets which sessions were told.
func (c *cli) savePause(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	var p *sessionPause
	if json.Unmarshal(raw, &p) != nil {
		return
	}
	if path := c.pausePath(); path != "" {
		if unlock, err := lockFile(path + ".lock"); err == nil {
			defer unlock()
		}
	}
	cur := c.readPause()
	now := time.Now()
	if p == nil || cur.Pause == nil || cur.Pause.ID != p.ID {
		cur.Told, cur.LateTold = nil, nil
	}
	cur.Pause, cur.Checked, cur.Tried = p, now, now
	c.writePause(cur)
}

// activePause is the pause the local copy holds, if it is fresh.
func (c *cli) activePause() *sessionPause {
	p := c.readPause()
	if p.Pause == nil || time.Since(p.Checked) > pauseFresh {
		return nil
	}
	return p.Pause
}

// claimPull marks this round as taken, under the copy's lock so a concurrent
// savePause or pauseTell is not overwritten by this read. The lock is
// released before the HTTP call (savePause takes it again).
func (c *cli) claimPull() bool {
	if path := c.pausePath(); path != "" {
		unlock, err := lockFile(path + ".lock")
		if err != nil {
			return false
		}
		defer unlock()
	}
	cur := c.readPause()
	if time.Since(cur.Tried) < pausePullEvery {
		return false
	}
	cur.Tried = time.Now()
	c.writePause(cur)
	return true
}

// pullPause asks the server for the pause, at most every pausePullEvery
// (now: at once, for a stop the guard made); the pulse carries the
// machine's sessions' spend and the guard's trips (WP-932).
func (c *cli) pullPause(now bool) {
	if c.server() == "" || c.token() == "" {
		return
	}
	if !c.claimPull() && !now {
		return
	}
	c.hookTimeout = hookHTTPTimeout
	if c.pulse() {
		return
	}
	b, err := c.call("GET", "/api/v1/sessions/pause", nil)
	if err != nil {
		return
	}
	var r struct {
		Pause json.RawMessage `json:"pause"`
	}
	if json.Unmarshal(b, &r) != nil || len(r.Pause) == 0 {
		return
	}
	c.savePause(r.Pause)
}

// hookClaudePause is the async PostToolUse hook: it keeps the copy current
// and reports the sessions' spend. now: the guard just stopped a session.
func hookClaudePause(c *cli, stdin io.Reader, now bool) {
	if !now {
		_, _ = io.Copy(io.Discard, io.LimitReader(stdin, 4<<20))
	}
	c.pullPause(now)
}

// pauseWho is who paused, for the agent.
func pauseWho(p *sessionPause) string {
	if p.By != nil {
		if n := strings.TrimSpace(p.By.DisplayName); n != "" {
			return n
		}
		if p.By.Username != "" {
			return p.By.Username
		}
	}
	return "your person"
}

// pauseHead is the first half of what the agent is told: who and why.
func pauseHead(p *sessionPause) string {
	s := fmt.Sprintf("Paused: %s paused agents, running sessions included, at %s", pauseWho(p), p.CreatedAt.Local().Format("15:04"))
	if p.Note != "" {
		s += " (" + strings.TrimSuffix(p.Note, ".") + ")"
	}
	return s + "."
}

// pauseText is what a session is told while paused.
func pauseText(p *sessionPause) string {
	return pauseHead(p) + " Start no agents and take no new work: finish the step you're on, note what is left (`wp comment KEY \"…\"`, else in your final message), then stop."
}

// pauseGateText is the gate's refusal of an Agent call while paused.
func pauseGateText(p *sessionPause) string {
	return pauseHead(p) + " No agents start until it is lifted."
}

// pauseTell is the pause's text for this session, once per pause: at its
// start or its first tool call after the pause reached it. A hook under a
// short deadline passes lateAfter: past it the run is presumably cancelled, so
// it tells without marking the pause told, up to lateTellsMax times, then
// marks (0: never late). Its lock wait is bounded by the time left before
// lateAfter; without the lock it tells nothing (WP-1398).
func (c *cli) pauseTell(session string, lateAfter time.Duration) string {
	if session == "" {
		return ""
	}
	if c.pauseTold(c.readPause(), session) {
		return ""
	}
	if path := c.pausePath(); path != "" {
		wait := 5 * time.Second
		if lateAfter > 0 {
			wait = min(wait, hookLockWait(lateAfter))
		}
		if unlock, err := lockFileWithin(path+".lock", wait); err == nil {
			defer unlock()
		} else if lateAfter > 0 {
			return ""
		}
	}
	cur := c.readPause()
	if c.pauseTold(cur, session) {
		return ""
	}
	now := time.Now()
	if lateAfter > 0 && hookLate(lateAfter) {
		if n := cur.LateTold[session] + 1; n < lateTellsMax {
			if cur.LateTold == nil {
				cur.LateTold = map[string]int{}
			}
			cur.LateTold[session] = n
			c.writePause(cur)
			return pauseText(cur.Pause)
		}
	}
	delete(cur.LateTold, session)
	if cur.Told == nil {
		cur.Told = map[string]time.Time{}
	}
	for sid, t := range cur.Told {
		if now.Sub(t) > 24*time.Hour {
			delete(cur.Told, sid)
		}
	}
	cur.Told[session] = now
	c.writePause(cur)
	return pauseText(cur.Pause)
}

// pauseTold reports that there is nothing to tell session: no live pause, or
// it already has been told.
func (c *cli) pauseTold(cur pauseCopy, session string) bool {
	if cur.Pause == nil || time.Since(cur.Checked) > pauseFresh {
		return true
	}
	_, ok := cur.Told[session]
	return ok
}

// joinParts joins the non-empty parts with a blank line.
func joinParts(parts ...string) string {
	var keep []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, "\n\n")
}
