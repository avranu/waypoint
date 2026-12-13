package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// shipTranscriptFlushTimeout bounds the best-effort active-session transcript
// upload before wp ship runs preflight/open so the server has the live session's
// latest edits, test runs, and reasoning without delaying shipping (WP-1936).
var shipTranscriptFlushTimeout = 3 * time.Second

func (c *cli) flushShipTranscript() {
	if c == nil || c.agentHeader() == "" || strings.TrimSpace(os.Getenv("WAYPOINT_RUNNER_JOB")) != "" {
		return
	}
	path := c.activeShipTranscriptPath()
	if path == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), shipTranscriptFlushTimeout)
	defer cancel()
	for {
		res, err := usageSync(c, usageSyncOptions{
			Files:     []string{path},
			OnlyFiles: true,
			Ctx:       ctx,
		})
		busy := errors.Is(err, errUsageBusy) || (res != nil && res.Archive != nil && res.Archive.Stopped == archiveBusy)
		if !busy {
			if c.err != nil && (ctx.Err() != nil || (res != nil && res.Archive != nil && res.Archive.Stopped != "")) {
				why := "timed out"
				if res != nil && res.Archive != nil && res.Archive.Stopped != "" {
					why = res.Archive.Stopped
				}
				_, _ = fmt.Fprintf(c.err, "note: live transcript flush cut short (%s); tdd_transcript may use an earlier snapshot\n", why)
			}
			return
		}
		select {
		case <-ctx.Done():
			if c.err != nil {
				_, _ = fmt.Fprintf(c.err, "note: live transcript flush timed out waiting for archive lock; tdd_transcript may use an earlier snapshot\n")
			}
			return
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func regularTranscriptFile(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 { // #nosec G703 -- local transcript path
		return p
	}
	return ""
}

func lookupSessionTranscript(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return ""
	}
	if p := regularTranscriptFile(transcriptOfSession(id)); p != "" {
		return p
	}
	if p := regularTranscriptFile(antigravityTranscriptOfSession(id)); p != "" {
		return p
	}
	if p := regularTranscriptFile(codexTranscriptOfSession(id)); p != "" {
		return p
	}
	return ""
}

func (c *cli) activeShipTranscriptPath() string {
	if p := regularTranscriptFile(os.Getenv("WAYPOINT_TRANSCRIPT")); p != "" {
		return p
	}
	for _, id := range []string{
		strings.TrimSpace(os.Getenv("WAYPOINT_SESSION")),
		strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID")),
	} {
		if p := lookupSessionTranscript(id); p != "" {
			return p
		}
	}
	if sid := strings.TrimSpace(c.thisSession()); sid != "" {
		if p := lookupSessionTranscript(sid); p != "" {
			return p
		}
	}
	return ""
}
