package requestsafety

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// ContentHash returns a stable 24-hex-character SHA-256 digest of the
// request's own security-relevant stored content: kind, title, body, commit
// message, filing agent, file diffs/flags, command cells, questions (including
// headers, defaults, and choices), tool call, environment addresses, and watch
// definitions. Changing any request-owned field produces a different hash so
// stale safety assessments are detected.
//
// Live external reference metadata (linked issue metadata and live
// agent_sessions fields such as Repo, Branch, Cwd, Machine) is intentionally
// excluded: those rows mutate independently without updating requests.updated_at
// or emitting request events, so hashing them would strand open requests in
// pending forever (WP-2498). Command cells snapshot their own Dir and Machine
// on request_cells and ARE hashed.
func ContentHash(in Input) string {
	h := sha256.New()
	writeField := func(tag, val string) {
		_, _ = fmt.Fprintf(h, "%s:%d:%s\x00", tag, len(val), val)
	}
	writeField("kind", in.Kind)
	writeField("title", in.Title)
	writeField("body", in.Body)
	writeField("message", in.Message)
	writeField("agent", in.Agent)

	_, _ = fmt.Fprintf(h, "files:%d\x00", len(in.Files))
	for _, f := range in.Files {
		writeField("path", f.Path)
		_, _ = fmt.Fprintf(h, "new:%t\x00del:%t\x00outside:%t\x00", f.New, f.Delete, f.Outside)
		writeField("diff", f.Diff)
	}

	_, _ = fmt.Fprintf(h, "cells:%d\x00", len(in.Cells))
	for _, c := range in.Cells {
		_, _ = fmt.Fprintf(h, "n:%d\x00", c.N)
		writeField("cmd", c.Command)
		writeField("dir", c.Dir)
		writeField("machine", c.Machine)
	}

	_, _ = fmt.Fprintf(h, "questions:%d\x00", len(in.Questions))
	for _, q := range in.Questions {
		writeField("q_header", q.Header)
		writeField("q", q.Question)
		writeField("q_default", q.Default)
		_, _ = fmt.Fprintf(h, "choices:%d\x00", len(q.Choices))
		for _, ch := range q.Choices {
			writeField("ch_label", ch.Label)
			writeField("ch_desc", ch.Description)
		}
	}

	if in.Tool != nil {
		writeField("tool_name", in.Tool.Name)
		writeField("tool_input", in.Tool.Input)
		writeField("tool_reason", in.Tool.Reason)
	} else {
		_, _ = h.Write([]byte("tool:nil\x00"))
	}

	if in.EnvRead != nil {
		writeField("env_name", in.EnvRead.Environment)
		_, _ = fmt.Fprintf(h, "env_addrs:%d\x00", len(in.EnvRead.Addresses))
		for _, a := range in.EnvRead.Addresses {
			writeField("addr", a)
		}
	} else {
		_, _ = h.Write([]byte("env:nil\x00"))
	}

	_, _ = fmt.Fprintf(h, "watches:%d\x00", len(in.Watches))
	for _, w := range in.Watches {
		writeField("watch_kind", w.Kind)
		writeField("watch_target", w.Target)
	}

	return hex.EncodeToString(h.Sum(nil))[:24]
}
