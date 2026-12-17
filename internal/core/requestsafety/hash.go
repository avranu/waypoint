package requestsafety

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

// ContentHash returns a stable 24-hex-character SHA-256 digest of the
// request's own security-relevant content. Changing title, body, commit
// message, file diffs, commands, questions, tool call, or environment
// addresses produces a different hash so stale safety assessments are detected.
// Linked issue metadata is intentionally excluded so actor-dependent draft
// visibility (draftsHidden) or unrelated issue renames never cause hash drift.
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
	writeField("repo", in.Repo)
	writeField("branch", in.Branch)
	writeField("cwd", in.Cwd)
	writeField("machine", in.Machine)

	_, _ = fmt.Fprintf(h, "files:%d\x00", len(in.Files))
	for _, f := range in.Files {
		writeField("path", f.Path)
		_, _ = fmt.Fprintf(h, "new:%t\x00del:%t\x00", f.New, f.Delete)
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
		writeField("q", q.Question)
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

	return hex.EncodeToString(h.Sum(nil))[:24]
}
