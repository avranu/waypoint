package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// antigravityInstalled says whether Antigravity (agy) is on this computer
// (tests swap it).
var antigravityInstalled = func() bool {
	home, _ := os.UserHomeDir()
	return harness.ByName("antigravity").Installed(home, os.Getenv, exec.LookPath)
}

// antigravityHooksPath is the hooks file agy enforces. Nothing points wp at
// another one: a read job's guard check must read what agy reads.
func antigravityHooksPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".gemini", "config", "hooks.json"), nil
}

// readJobTool says a read-only runner job may use the tool: it only reads,
// searches, or submits a structured output answer for --json-schema (e.g.
// Claude Code's StructuredOutput or agy's finish tool, normalized to
// ToolStructuredOutput; WP-2617).
func readJobTool(name string) bool {
	return name == harness.ToolRead || name == harness.ToolGrep || name == harness.ToolGlob || name == harness.ToolStructuredOutput
}

// confineReadPathAllowed verifies fail-closed that every path and pattern
// referenced by a Read/Grep/Glob tool call resolves strictly within
// confineRoot (after symlink resolution), denying traversal, external reads,
// missing path arguments, FollowSymlinks escapes, or unparseable payloads on
// confined read-only runner jobs (WP-2999).
func confineReadPathAllowed(confineRoot, toolName string, rawInput json.RawMessage) (bool, string) {
	if toolName == harness.ToolStructuredOutput {
		return true, ""
	}
	if toolName != harness.ToolRead && toolName != harness.ToolGrep && toolName != harness.ToolGlob {
		return false, "This is a confined read-only job: only read and search tools inside the checkout are allowed."
	}
	root, err := filepath.EvalSymlinks(confineRoot)
	if err != nil {
		return false, "This is a confined read-only job and its checkout root could not be resolved."
	}
	root = filepath.Clean(root)
	if len(bytes.TrimSpace(rawInput)) == 0 {
		return false, "This is a confined read-only job: tool arguments must specify a path inside the checkout."
	}
	var m map[string]any
	if json.Unmarshal(rawInput, &m) != nil || m == nil {
		return false, "This is a confined read-only job and its tool arguments could not be parsed."
	}
	checkPath := func(raw string) (bool, string) {
		p := strings.TrimSpace(raw)
		if p == "" {
			return false, "This is a confined read-only job: path arguments cannot be empty."
		}
		if strings.HasPrefix(p, "~") {
			return false, "This is a confined read-only job: reading outside the checkout is not allowed."
		}
		// Join and Clean drop "link/.." lexically, but the OS follows link
		// first, so a ".." can leave the checkout past the check below.
		if slices.Contains(strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }), "..") {
			return false, "This is a confined read-only job: paths cannot contain \"..\"; name the file inside the checkout directly."
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		p = filepath.Clean(p)
		resolved := resolveClosestSymlink(p)
		if resolved != root && !strings.HasPrefix(resolved, root+string(filepath.Separator)) {
			return false, "This is a confined read-only job: reading outside the checkout is not allowed."
		}
		return true, ""
	}
	checkPattern := func(raw string) (bool, string) {
		s := strings.TrimSpace(raw)
		if s == "" {
			return true, ""
		}
		if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "\\") || strings.HasPrefix(s, "~") || filepath.VolumeName(s) != "" {
			return false, "This is a confined read-only job: search patterns cannot target absolute or home paths."
		}
		for _, seg := range strings.FieldsFunc(s, func(r rune) bool { return r == '/' || r == '\\' }) {
			if seg == ".." {
				return false, "This is a confined read-only job: search patterns cannot traverse parent directories."
			}
		}
		return true, ""
	}

	pathKeys := map[string]bool{
		"file_path": true, "path": true, "Path": true, "paths": true, "Paths": true,
		"file": true, "File": true, "files": true, "Files": true,
		"directory": true, "Directory": true, "DirectoryPath": true, "directory_path": true,
		"dir": true, "Dir": true, "root": true, "Root": true,
		"SearchPath": true, "search_path": true, "SearchDirectory": true, "search_directory": true,
		"AbsolutePath": true, "absolute_path": true, "TargetFile": true, "target_file": true,
		"TargetDir": true, "target_dir": true, "cwd": true, "Cwd": true,
		"WorkingDirectory": true, "working_directory": true, "base": true, "Base": true,
		"BaseDir": true, "base_dir": true,
	}
	patternKeys := map[string]bool{
		"pattern": true, "Pattern": true, "glob": true, "Glob": true,
		"includes": true, "Includes": true, "include": true, "Include": true,
		"excludes": true, "Excludes": true, "exclude": true, "Exclude": true,
	}
	safeTextKeys := map[string]bool{
		"query": true, "Query": true, "match_per_line": true, "MatchPerLine": true,
		"fixed_strings": true, "FixedStrings": true, "case_insensitive": true, "CaseInsensitive": true,
		"case_sensitive": true, "CaseSensitive": true, "is_regex": true, "IsRegex": true,
		"max_depth": true, "MaxDepth": true, "type": true, "Type": true,
		"start_line": true, "StartLine": true,
		"end_line": true, "EndLine": true, "offset": true, "limit": true,
		"byte_offset": true, "ByteOffset": true, "context_lines": true, "ContextLines": true,
		"before_context": true, "BeforeContext": true, "after_context": true, "AfterContext": true,
		"head_limit": true, "HeadLimit": true, "multiline": true, "Multiline": true,
		"output_mode": true, "OutputMode": true, "ignore_case": true, "IgnoreCase": true,
		"include_hidden": true, "IncludeHidden": true, "extensions": true, "Extensions": true,
	}

	var checkUnknownValue func(v any) (bool, string)
	checkUnknownValue = func(v any) (bool, string) {
		switch x := v.(type) {
		case nil, bool, float64:
			return true, ""
		case string:
			s := strings.TrimSpace(x)
			if s == "" {
				return true, ""
			}
			// Any path-like string (absolute, home, traversal, relative path
			// containing a separator, or bare relative name that exists as an
			// entry/symlink in root) must resolve within confineRoot so symlinks
			// under unlisted keys cannot bypass confinement (Audit 7213.14, 7287.6, 7296.10).
			if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "\\") || strings.HasPrefix(s, "~") || strings.Contains(s, "..") || strings.ContainsAny(s, "/\\") {
				return checkPath(s)
			}
			if !strings.ContainsRune(s, 0) {
				if _, lerr := os.Lstat(filepath.Join(root, s)); lerr == nil { // #nosec G703 -- metadata only; s has no separator or "..", and checkPath then confines it
					return checkPath(s)
				}
			}
			return true, ""
		case []any:
			for _, elem := range x {
				if ok, why := checkUnknownValue(elem); !ok {
					return false, why
				}
			}
			return true, ""
		case map[string]any:
			for _, elem := range x {
				if ok, why := checkUnknownValue(elem); !ok {
					return false, why
				}
			}
			return true, ""
		default:
			return false, "This is a confined read-only job: unsupported tool argument type."
		}
	}

	sawPath := false
	for k, v := range m {
		if v == nil {
			continue
		}
		if strings.EqualFold(k, "FollowSymlinks") || strings.EqualFold(k, "follow_symlinks") {
			if b, ok := v.(bool); ok && b {
				return false, "This is a confined read-only job: following symlinks is not allowed."
			}
			continue
		}
		if pathKeys[k] {
			switch x := v.(type) {
			case string:
				sawPath = true
				if ok, why := checkPath(x); !ok {
					return false, why
				}
			case []any:
				if len(x) == 0 {
					return false, "This is a confined read-only job: path list cannot be empty."
				}
				sawPath = true
				for _, elem := range x {
					s, ok := elem.(string)
					if !ok {
						return false, "This is a confined read-only job: path list elements must be strings."
					}
					if ok, why := checkPath(s); !ok {
						return false, why
					}
				}
			default:
				return false, "This is a confined read-only job: path arguments must be strings inside the checkout."
			}
			continue
		}
		if patternKeys[k] {
			switch x := v.(type) {
			case string:
				if ok, why := checkPattern(x); !ok {
					return false, why
				}
			case []any:
				for _, elem := range x {
					s, ok := elem.(string)
					if !ok {
						return false, "This is a confined read-only job: pattern list elements must be strings."
					}
					if ok, why := checkPattern(s); !ok {
						return false, why
					}
				}
			default:
				return false, "This is a confined read-only job: pattern arguments must be strings."
			}
			continue
		}
		if safeTextKeys[k] {
			continue
		}
		if ok, why := checkUnknownValue(v); !ok {
			return false, why
		}
	}
	if !sawPath {
		return false, "This is a confined read-only job: read and search calls must specify an explicit path inside the checkout."
	}
	return true, ""
}

// resolveClosestSymlink resolves symlinks for path or its deepest existing
// ancestor (including dangling symlinks via os.Readlink) so non-existent
// targets beneath or pointed to by a symlink outside the root are caught
// accurately (Audit 7296.3).
func resolveClosestSymlink(p string) string {
	return resolveClosestSymlinkDepth(p, 0)
}

func resolveClosestSymlinkDepth(p string, depth int) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(r)
	}
	cur := p
	var tail []string
	for {
		if depth < 8 {
			if fi, err := os.Lstat(cur); err == nil && fi.Mode()&os.ModeSymlink != 0 { // #nosec G703 -- metadata only; the resolved path is what gets confined
				if target, rerr := os.Readlink(cur); rerr == nil {
					if !filepath.IsAbs(target) {
						target = filepath.Join(filepath.Dir(cur), target)
					}
					for i := len(tail) - 1; i >= 0; i-- {
						target = filepath.Join(target, tail[i])
					}
					return resolveClosestSymlinkDepth(filepath.Clean(target), depth+1)
				}
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return filepath.Clean(r)
		}
	}
}

// Legacy `wp hook antigravity-*` forwarding shims keep hooks.json entries
// written before unified `wp hook run --harness antigravity --kind ...`
// working seamlessly until the next Stop hook refreshes hooks.json.

func hookAntigravityEvent(c *cli, stdin io.Reader, stdout io.Writer, noPrompts bool) {
	raw, err := io.ReadAll(io.LimitReader(stdin, 4<<20))
	if err != nil {
		_, _ = stdout.Write([]byte("{\"decision\":\"allow\"}\n")) // valid for PreToolUse and Stop; never a bare {}
		return
	}
	var head struct {
		HookEventName string `json:"hookEventName"`
	}
	_ = json.Unmarshal(raw, &head)
	kind := harness.KindEvent
	switch head.HookEventName {
	case harness.EventPreInvocation:
		kind = harness.KindPreInvocation
	case harness.EventPreToolUse:
		kind = harness.KindPreTool
	case harness.EventPostToolUse:
		kind = harness.KindPostTool
	case harness.EventStop:
		kind = harness.KindStop
	}
	hookRun(c, harness.ByName("antigravity"), kind, bytes.NewReader(raw), stdout, noPrompts)
}

func hookAntigravityGuard(c *cli, stdin io.Reader, stdout io.Writer) {
	hookRun(c, harness.ByName("antigravity"), harness.KindPreTool, stdin, stdout, false)
}

func hookAntigravityNudge(_ *cli, _ io.Reader, stdout io.Writer) {
	// PreToolUse nudges and auto-allows run inside hookAntigravityGuard / KindPreTool.
	writeAdapterReply(stdout, harness.ByName("antigravity"), harness.Reply{Event: harness.EventPreToolUse})
}

func hookAntigravityBurn(c *cli, stdin io.Reader, stdout io.Writer) {
	hookRun(c, harness.ByName("antigravity"), harness.KindPostTool, stdin, stdout, false)
}

func hookAntigravityReport(c *cli, stdin io.Reader, stdout io.Writer) {
	defer func() {
		writeAdapterReply(stdout, harness.ByName("antigravity"), harness.Reply{Event: harness.EventStop})
	}()
	raw, err := io.ReadAll(io.LimitReader(stdin, 4<<20))
	if err != nil {
		return
	}
	ev, err := harness.ByName("antigravity").Decode(raw)
	if err != nil || ev.SessionID == "" {
		return
	}
	tp := ev.TranscriptPath
	if tp != "" {
		tp = canonicalAntigravityUsagePath(tp)
	}
	c.reportTaskUsage(ev.SessionID, tp, ev.Cwd)
}

func hookAntigravityResume(c *cli, stdin io.Reader, stdout io.Writer) {
	defer func() { _, _ = stdout.Write([]byte("{}\n")) }()
	raw, err := io.ReadAll(io.LimitReader(stdin, 4<<20))
	if err != nil {
		return
	}
	ev, err := harness.ByName("antigravity").Decode(raw)
	if err != nil || ev.SessionID == "" {
		return
	}
	// This shim's own reply carries no context: the handoff of a real resume
	// waits for the next PreInvocation, which delivers deferred notes.
	if handoff := c.resumeTaskClock(ev.SessionID, ev.Cwd, ev.Prompt); handoff != "" {
		c.addDeferredHookNote(ev.SessionID, handoff)
	}
}

func hookAntigravitySync(c *cli, stdin io.Reader, stdout io.Writer) {
	defer func() {
		writeAdapterReply(stdout, harness.ByName("antigravity"), harness.Reply{Event: harness.EventStop})
	}()
	raw, err := io.ReadAll(io.LimitReader(stdin, 4<<20))
	if err != nil {
		return
	}
	ev, err := harness.ByName("antigravity").Decode(raw)
	if err != nil || ev.SessionID == "" || ev.TranscriptPath == "" {
		return
	}
	c.detachUsageSync(ev.SessionID, canonicalAntigravityUsagePath(ev.TranscriptPath))
}
