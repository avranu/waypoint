package main

import (
	"context"
	"errors"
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
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func (c *cli) activeShipTranscriptPath() string {
	regular := func(p string) string {
		p = strings.TrimSpace(p)
		if p == "" {
			return ""
		}
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 { // #nosec G703 -- local transcript path
			return p
		}
		return ""
	}
	if p := regular(os.Getenv("WAYPOINT_TRANSCRIPT")); p != "" {
		return p
	}
	for _, id := range []string{
		strings.TrimSpace(os.Getenv("WAYPOINT_SESSION")),
		strings.TrimSpace(os.Getenv("CLAUDE_CODE_SESSION_ID")),
	} {
		if id == "" {
			continue
		}
		if p := regular(transcriptOfSession(id)); p != "" {
			return p
		}
		if p := regular(antigravityTranscriptOfSession(id)); p != "" {
			return p
		}
		if p := regular(codexTranscriptOfSession(id)); p != "" {
			return p
		}
	}
	if sid := strings.TrimSpace(c.thisSession()); sid != "" {
		if p := regular(transcriptOfSession(sid)); p != "" {
			return p
		}
		if p := regular(antigravityTranscriptOfSession(sid)); p != "" {
			return p
		}
		if p := regular(codexTranscriptOfSession(sid)); p != "" {
			return p
		}
	}
	return ""
}
