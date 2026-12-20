package main

import (
	"encoding/json"
	"net/url"
	"os"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core"
)

var sessionCmd = &command{
	name:    "session",
	group:   "Tasks",
	args:    "SUBCOMMAND [FLAGS]",
	summary: "inspect or persist deterministic session handoff state",
	about: `Manage deterministic, zero-LLM session handoff snapshots (WP-2522, WP-1459).
Snapshots capture the active task, branch/worktree, PR & audit state, open findings,
tree-matched test evidence, uncommitted files, and linked tasks/decisions without
reading transcripts or calling any external LLM.`,
	examples: []string{"wp session state", "wp session state WP-2522 --json", "wp session state --no-save"},
	subs:     []*command{sessionStateCmd},
	run: func(c *cli, args []string) error {
		if len(args) == 0 {
			return cmdSessionState(c, nil)
		}
		return c.usage("unknown session subcommand %q (try: wp session state)", args[0])
	},
}

var sessionStateCmd = &command{
	name:    "state",
	args:    "[KEY] [--no-save] [--max-chars N]",
	summary: "show (and persist) the deterministic handoff snapshot for this session's task",
	about: `Builds a compact, token-budgeted handoff record combining Waypoint's live task,
PR/audit state, open findings, tree-matched test_evidence, and linked tasks/decisions
with the local checkout's branch, worktree, HEAD/tree hash, and uncommitted files.

By default, persists the snapshot on the server so a later pause, compaction, lapsed
claim, or resume carries it forward. Pass --no-save to inspect without writing.`,
	examples: []string{"wp session state", "wp session state WP-2522", "wp session state --no-save --json"},
	run:      cmdSessionState,
}

func cmdSessionState(c *cli, args []string) error {
	fs := c.flags()
	noSave := fs.Bool("no-save", false, "inspect the handoff state without persisting a new snapshot")
	maxChars := fs.Int("max-chars", 0, "maximum character budget for compact output (default 2400)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return c.usage("unexpected %q", joinArgs(pos[1:]))
	}

	var key string
	if len(pos) == 1 {
		key = strings.TrimSpace(pos[0])
	} else {
		// The task taken here. With none on record the server answers for
		// the session's own task; with several, which one this checkout's
		// snapshot belongs to is the caller's to say, not a guess to save
		// under (audit #5181.4).
		keys := c.heldKeys()
		if len(keys) > 1 {
			keys = c.stillHeld(keys)
		}
		switch len(keys) {
		case 0:
		case 1:
			key = keys[0]
		default:
			return c.usage("which issue? Give its KEY: you hold %s", strings.Join(keys, ", "))
		}
	}

	cwd, _ := os.Getwd()
	co := localHandoffCheckout(cwd)

	var raw []byte
	if *noSave {
		q := url.Values{}
		if key != "" {
			q.Set("key", key)
		}
		if *maxChars > 0 {
			q.Set("max_chars", strconv.Itoa(*maxChars))
		}
		if co != nil {
			if co.Repo != "" {
				q.Set("repo", co.Repo)
			}
			if co.Branch != "" {
				q.Set("branch", co.Branch)
			}
			if co.Worktree != "" {
				q.Set("worktree", co.Worktree)
			}
			if co.HeadSHA != "" {
				q.Set("head", co.HeadSHA)
			}
			if co.TreeHash != "" {
				q.Set("tree", co.TreeHash)
			}
			if co.HasStatus {
				q.Set("file_count", strconv.Itoa(co.FileCount))
				q.Set("unpushed", strconv.Itoa(co.Unpushed))
				for _, f := range co.Files {
					q.Add("file", f)
				}
			}
		}
		path := "/api/v1/sessions/state"
		if enc := q.Encode(); enc != "" {
			path += "?" + enc
		}
		raw, err = c.call("GET", path, nil)
	} else {
		in := core.SessionHandoffInput{
			IssueKey: key,
			Trigger:  core.HandoffTriggerManual,
			MaxChars: *maxChars,
			Checkout: co,
		}
		raw, err = c.call("POST", "/api/v1/sessions/state", in)
	}
	if err != nil {
		return err
	}
	var st core.SessionHandoffState
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	return c.emit(raw, func() string {
		if st.CompactText != "" {
			return st.CompactText + "\n"
		}
		text, _ := st.FormatCompact(*maxChars)
		return text + "\n"
	})
}

// localHandoffCheckout deterministically inspects the local git checkout in
// cwd (branch, worktree, HEAD, working tree hash, uncommitted files, unpushed
// count, and origin repo). Returns nil outside a git checkout.
func localHandoffCheckout(cwd string) *core.HandoffCheckout {
	if cwd == "" {
		return nil
	}
	top := gitTop(cwd)
	if top == "" {
		return nil
	}
	cs := checkoutState(top)
	if cs == nil {
		return nil
	}
	co := &core.HandoffCheckout{
		Repo:      originRepo(top),
		Branch:    cs.Branch,
		Worktree:  cs.Top,
		Files:     cs.Files,
		FileCount: cs.FileCount,
		Unpushed:  cs.Unpushed,
		HasStatus: true,
	}
	if head, err := gitIn(top, "rev-parse", "HEAD"); err == nil {
		co.HeadSHA = strings.TrimSpace(head)
	}
	// The tree the work is in now. When git can't write it, only a clean
	// checkout is known to be HEAD's tree: with files uncommitted the tree is
	// unknown, and HEAD's would mark evidence recorded on the commit as
	// matching work it never ran on (audit #5181.2).
	if tree := workingTree(); tree != "" {
		co.TreeHash = tree
	} else if cs.FileCount == 0 {
		if tree, err := gitIn(top, "rev-parse", "HEAD^{tree}"); err == nil {
			co.TreeHash = strings.TrimSpace(tree)
		}
	}
	return co
}
