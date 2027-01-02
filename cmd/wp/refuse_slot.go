package main

import (
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	shellparse "git.jmann.me/claude/waypoint/internal/transcript"
)

// unslottedHeavyMaxCap is the highest explicit concurrency setting
// (GOMAXPROCS, CARGO_BUILD_JOBS, --concurrency, -j) that counts as an
// intentional CPU cap for unslotted commands (WP-1385, WP-2551).
const (
	unslottedHeavyMaxCap   = 4
	unslottedHeavyMaxDepth = 8
	allowUnslottedEnv      = "WAYPOINT_ALLOW_UNSLOTTED"
)

// heavyShellState tracks shell-local vs exported variables per subshell group
// so unexported assignments (`GOMAXPROCS=2; go test`), subshells
// (`(export GOMAXPROCS=2); go test`), and pipelines (`export GOMAXPROCS=2 | go test`)
// follow real POSIX sh semantics (WP-1385, WP-2551).
type heavyShellState struct {
	vars     map[string]string
	exported map[string]string
}

func (s heavyShellState) clone() heavyShellState {
	return heavyShellState{
		vars:     maps.Clone(s.vars),
		exported: maps.Clone(s.exported),
	}
}

// unslottedHeavyRefusal refuses bare, uncapped heavy build/test/lint commands
// (go test, go build, go vet, golangci-lint run, gosec, cargo build/test/
// clippy/check/bench) executed outside `wp slot`/`wp test`/`wp testsum` and
// without an explicit CPU bound (WP-1385, WP-2551).
//
// Legitimate work is never blocked:
//   - Commands already wrapped in `wp slot`, `wp test`, `wp testsum`, `wp ship`,
//     `wp bench`, `wp preview`, `systemd-run -p CPUQuota=<=400%`, or `make`
//     pass through.
//   - Commands running when WAYPOINT_SLOTS_HELD is set in the process
//     environment or WAYPOINT_ALLOW_UNSLOTTED=1 is set pass through.
//   - Commands with an explicit small CPU cap (e.g. GOMAXPROCS=2 for Go,
//     GOMAXPROCS=2 + --concurrency=2/-j 2 for golangci-lint, CARGO_BUILD_JOBS=2
//     or -j 2 for Cargo) pass through.
//   - Uses parseShell so quoted text, commit messages, grep patterns, and
//     non-shell heredocs are never false-positived.
func unslottedHeavyRefusal(command string) string {
	if strings.TrimSpace(os.Getenv(slotHeldEnv)) != "" || os.Getenv(allowUnslottedEnv) == "1" {
		return ""
	}
	base := heavyShellState{
		vars:     map[string]string{},
		exported: map[string]string{},
	}
	for _, k := range []string{"GOMAXPROCS", "CARGO_BUILD_JOBS"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			base.vars[k] = v
			base.exported[k] = v
		}
	}
	return checkUnslottedHeavyCmds(parseShell(command), base, 0)
}

func checkUnslottedHeavyCmds(cmds []*guardCmd, initial heavyShellState, depth int) string {
	if depth > unslottedHeavyMaxDepth {
		return ""
	}
	// Map each *shellparse.ShellGroup (nil = top level) to its isolated state.
	groupState := map[*shellparse.ShellGroup]heavyShellState{
		nil: initial.clone(),
	}
	var stateFor func(g *shellparse.ShellGroup) heavyShellState
	stateFor = func(g *shellparse.ShellGroup) heavyShellState {
		if st, ok := groupState[g]; ok {
			return st
		}
		parent := stateFor(g.Parent)
		st := parent.clone()
		groupState[g] = st
		return st
	}

	for i, c := range cmds {
		inPipe := c.PipeIn || (i+1 < len(cmds) && cmds[i+1].PipeIn)
		st := stateFor(c.Group)
		// Pipeline stages execute in subshells, so their assignments/exports
		// never mutate the surrounding shell state.
		work := st
		if inPipe {
			work = st.clone()
		}

		// Check command substitutions $(...) / `...` with the current exported env.
		for _, sub := range c.Subs {
			subInit := heavyShellState{
				vars:     maps.Clone(work.exported),
				exported: maps.Clone(work.exported),
			}
			if msg := checkUnslottedHeavyCmds(sub, subInit, depth+1); msg != "" {
				return msg
			}
		}
		if len(c.Words) == 0 {
			continue
		}
		if updateShellEnvBuiltins(c.Words, &work) {
			if !inPipe {
				groupState[c.Group] = work
			}
			continue
		}

		cmdEnv := maps.Clone(work.exported)
		words, slotted := unwrapHeavyCommand(c.Words, cmdEnv)
		if slotted || len(words) == 0 {
			continue
		}
		if cmdEnv[allowUnslottedEnv] == "1" {
			continue
		}

		// Recurse into `sh -c` / `bash -lc` / `eval` bodies and shell heredocs
		// with inherited exported env.
		childState := heavyShellState{
			vars:     maps.Clone(cmdEnv),
			exported: maps.Clone(cmdEnv),
		}
		if bodies := shellBodies(words); len(bodies) > 0 {
			for _, body := range bodies {
				if msg := checkUnslottedHeavyCmds(body, childState, depth+1); msg != "" {
					return msg
				}
			}
			continue
		}
		if shellNames[path.Base(words[0])] && strings.TrimSpace(c.Heredoc) != "" {
			if msg := checkUnslottedHeavyCmds(parseShell(c.Heredoc), childState, depth+1); msg != "" {
				return msg
			}
			continue
		}
		if msg := checkHeavyInvocation(words, cmdEnv); msg != "" {
			return msg
		}
	}
	return ""
}

// updateShellEnvBuiltins handles pure shell assignments (`VAR=val`),
// `export VAR=val` / `export VAR` / `export -n VAR`, and `unset VAR`,
// returning true if the command is solely an env/variable mutation.
func updateShellEnvBuiltins(words []string, st *heavyShellState) bool {
	if len(words) == 0 {
		return true
	}
	allAssign := true
	for _, w := range words {
		if !isAssignment(w) {
			allAssign = false
			break
		}
	}
	if allAssign {
		for _, w := range words {
			k, v, ok := strings.Cut(w, "=")
			if !ok || !trackedHeavyEnvVar(k) {
				continue
			}
			st.vars[k] = v
			// POSIX: assigning to an already-exported variable updates its
			// exported value; assigning to an unexported variable does not
			// export it.
			if _, isExp := st.exported[k]; isExp {
				st.exported[k] = v
			}
		}
		return true
	}
	switch words[0] {
	case "export":
		unexport := false
		for _, w := range words[1:] {
			if w == "--" {
				continue
			}
			if strings.HasPrefix(w, "-") {
				if strings.ContainsRune(w[1:], 'n') {
					unexport = true
				}
				continue
			}
			if unexport {
				k, _, _ := strings.Cut(w, "=")
				delete(st.exported, k)
				continue
			}
			if k, v, ok := strings.Cut(w, "="); ok {
				if trackedHeavyEnvVar(k) {
					st.vars[k] = v
					st.exported[k] = v
				}
			} else if trackedHeavyEnvVar(w) {
				if v, ok := st.vars[w]; ok {
					st.exported[w] = v
				}
			}
		}
		return true
	case "unset":
		for _, w := range words[1:] {
			if strings.HasPrefix(w, "-") {
				continue
			}
			delete(st.vars, w)
			delete(st.exported, w)
		}
		return true
	}
	return false
}

func trackedHeavyEnvVar(k string) bool {
	switch k {
	case "GOMAXPROCS", "CARGO_BUILD_JOBS", allowUnslottedEnv:
		return true
	}
	return false
}

func applyEnvAssign(word string, env map[string]string) {
	k, v, ok := strings.Cut(word, "=")
	if !ok || !trackedHeavyEnvVar(k) {
		return
	}
	env[k] = v
}

// unwrapHeavyCommand strips leading assignments and process wrappers (env,
// nice, timeout, nohup, time, ionice, setsid, stdbuf, exec, command, builtin,
// xargs, sudo, systemd-run) while updating env, and reports slotted=true when
// the command is already bounded by wp slot/test/testsum/ship/bench/preview,
// systemd-run with a bounded CPUQuota, or make.
func unwrapHeavyCommand(words []string, env map[string]string) (rest []string, slotted bool) {
	splits := 0
	for range 12 {
		for len(words) > 0 && isAssignment(words[0]) {
			applyEnvAssign(words[0], env)
			words = words[1:]
		}
		if len(words) == 0 {
			return nil, false
		}
		bin := path.Base(words[0])
		switch bin {
		case "wp":
			if wpIsSlottedCommand(words[1:]) {
				return nil, true
			}
			return words, false
		case "systemd-run":
			next, bounded := unwrapSystemdRun(words[1:], env)
			if bounded {
				return nil, true
			}
			words = next
		case "make":
			// Waypoint's Makefile targets slot internally via $(SLOT) / wp test.
			return nil, true
		case "env":
			i := 1
			spliced := false
			for i < len(words) {
				a := words[i]
				if a == "--" {
					i++
					break
				}
				if a == "-i" || a == "--ignore-environment" || a == "-" {
					clear(env)
					i++
					continue
				}
				if a == "-u" || a == "--unset" {
					if i+1 < len(words) {
						delete(env, words[i+1])
						i += 2
						continue
					}
					i++
					continue
				}
				if name, ok := strings.CutPrefix(a, "--unset="); ok {
					delete(env, name)
					i++
					continue
				}
				if strings.HasPrefix(a, "-u") && len(a) > 2 {
					delete(env, a[2:])
					i++
					continue
				}
				if a == "-S" || a == "--split-string" || strings.HasPrefix(a, "--split-string=") || (strings.HasPrefix(a, "-S") && len(a) > 2) {
					if splits >= 8 {
						return words[min(i, len(words)):], false
					}
					var payload string
					var after int
					switch {
					case a == "-S" || a == "--split-string":
						if i+1 >= len(words) {
							return nil, false
						}
						payload, after = words[i+1], i+2
					case strings.HasPrefix(a, "--split-string="):
						payload, after = strings.TrimPrefix(a, "--split-string="), i+1
					default:
						payload, after = a[2:], i+1
					}
					toks, ok := splitEnvString(payload)
					if !ok {
						return words[min(after, len(words)):], false
					}
					splits++
					merged := make([]string, 0, 1+len(toks)+len(words)-after)
					merged = append(merged, "env")
					merged = append(merged, toks...)
					merged = append(merged, words[after:]...)
					words = merged
					spliced = true
					break
				}
				if strings.HasPrefix(a, "-") {
					if a == "-C" || a == "--chdir" || a == "-a" || a == "--argv0" {
						i += 2
					} else {
						i++
					}
					continue
				}
				if isAssignment(a) {
					applyEnvAssign(a, env)
					i++
					continue
				}
				break
			}
			if spliced {
				continue
			}
			words = words[min(i, len(words)):]
		case "nice":
			words = skipValuedFlags(words[1:], "-n", "--adjustment")
		case "ionice":
			words = skipValuedFlags(words[1:], "-c", "-n", "-p", "-P", "-u", "--class", "--classdata", "--pid", "--pgid", "--uid")
		case "nohup", "setsid":
			words = skipValuedFlags(words[1:])
		case "stdbuf":
			words = skipValuedFlags(words[1:], "-i", "-o", "-e", "--input", "--output", "--error")
		case "exec":
			words = skipValuedFlags(words[1:], "-a")
		case "command":
			args := words[1:]
			i := 0
			for i < len(args) && strings.HasPrefix(args[i], "-") {
				a := args[i]
				if a == "--" {
					i++
					break
				}
				if strings.ContainsAny(a[1:], "vV") {
					// `command -v go` only queries PATH, does not run go.
					return nil, true
				}
				i++
			}
			words = args[min(i, len(args)):]
		case "builtin":
			words = skipValuedFlags(words[1:])
		case "xargs":
			words = skipValuedFlags(words[1:], "-a", "--arg-file", "-d", "--delimiter", "-E", "-e", "--eof",
				"-I", "-i", "--replace", "-L", "--max-lines", "-l", "-n", "--max-args",
				"-P", "--max-procs", "-s", "--max-chars", "--process-slot-var")
		case "time":
			words = skipValuedFlags(words[1:], "-o", "-f", "--output", "--format")
		case "timeout":
			rest := skipValuedFlags(words[1:], "-k", "-s", "--kill-after", "--signal")
			if len(rest) > 0 {
				rest = rest[1:] // skip DURATION
			}
			words = rest
		case "sudo", "doas", "run0":
			words = skipValuedFlags(words[1:], "-u", "-g", "-C", "-D", "-h", "-p", "-r", "-t", "-T", "-U",
				"--user", "--group", "--chdir", "--host", "--prompt", "--role", "--type", "--other-user")
		default:
			return words, false
		}
	}
	return words, false
}

// skipValuedFlags skips leading POSIX/GNU flags up to `--` or the first
// positional word, consuming the following word for any flag in valued.
func skipValuedFlags(args []string, valued ...string) []string {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if slices.Contains(valued, a) {
			i += 2
		} else {
			i++
		}
	}
	return args[min(i, len(args)):]
}

// unwrapSystemdRun checks whether a `systemd-run` invocation carries a bounded
// CPUQuota (1..unslottedHeavyMaxCap*100%) before `--`. If bounded, returns
// bounded=true; otherwise returns the wrapped command words so they are checked.
func unwrapSystemdRun(args []string, env map[string]string) (rest []string, bounded bool) {
	maxQuotaPct := unslottedHeavyMaxCap * 100
	checkProp := func(prop string) {
		if q, ok := strings.CutPrefix(prop, "CPUQuota="); ok {
			if pct, ok := strings.CutSuffix(strings.TrimSpace(q), "%"); ok && boundedInt(pct, maxQuotaPct) {
				bounded = true
			}
		}
	}
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		switch {
		case a == "-p" || a == "--property":
			if i+1 < len(args) {
				checkProp(args[i+1])
				i += 2
			} else {
				i++
			}
		case strings.HasPrefix(a, "--property="):
			checkProp(strings.TrimPrefix(a, "--property="))
			i++
		case strings.HasPrefix(a, "-p") && len(a) > 2:
			checkProp(a[2:])
			i++
		case a == "-E" || a == "--setenv":
			if i+1 < len(args) {
				applyEnvAssign(args[i+1], env)
				i += 2
			} else {
				i++
			}
		case strings.HasPrefix(a, "--setenv="):
			applyEnvAssign(strings.TrimPrefix(a, "--setenv="), env)
			i++
		case a == "-u" || a == "--unit" || a == "--slice" || a == "--description" ||
			a == "--working-directory" || a == "-G" || a == "-M" || a == "--machine" ||
			a == "-H" || a == "--host" || a == "--uid" || a == "--gid":
			i += 2
		default:
			i++
		}
	}
	if bounded {
		return nil, true
	}
	return args[min(i, len(args)):], false
}

// wpIsSlottedCommand reports whether a `wp ...` invocation acquires its own
// host slot (so any command passed after `--` or inside it is already slotted).
func wpIsSlottedCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "slot", "test", "testsum", "ship", "done", "finish", "bench", "preview":
		return true
	}
	return false
}

// isGoBinary reports whether bin is `go` or a versioned Go toolchain binary
// such as `go1.24` or `go1.27.5`.
func isGoBinary(bin string) bool {
	if bin == "go" {
		return true
	}
	rest, ok := strings.CutPrefix(bin, "go1.")
	if !ok || rest == "" {
		return false
	}
	for _, r := range rest {
		if (r < '0' || r > '9') && r != '.' && (r < 'a' || r > 'z') {
			return false
		}
	}
	return true
}

func boundedInt(s string, maxAllowed int) bool {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	return err == nil && n >= 1 && n <= maxAllowed
}

func hasHelpFlag(args []string, stopAt ...string) bool {
	for _, a := range args {
		if a == "--" || slices.Contains(stopAt, a) {
			return false
		}
		if a == "-h" || a == "--help" || a == "-help" {
			return true
		}
	}
	return false
}

// flagBoundedInt looks for flag names (e.g. "--concurrency", "-concurrency", "-j",
// "--jobs") before `--` and reports whether one carries a bounded integer 1..maxAllowed.
func flagBoundedInt(args []string, maxAllowed int, names ...string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return false
		}
		for _, name := range names {
			if a == name {
				if i+1 < len(args) && boundedInt(args[i+1], maxAllowed) {
					return true
				}
				continue
			}
			if val, ok := strings.CutPrefix(a, name+"="); ok {
				if boundedInt(val, maxAllowed) {
					return true
				}
				continue
			}
			// Attached short flag such as `-j2`.
			if len(name) == 2 && strings.HasPrefix(name, "-") && strings.HasPrefix(a, name) && len(a) > 2 {
				if boundedInt(a[2:], maxAllowed) {
					return true
				}
			}
		}
	}
	return false
}

// subcommandAfterFlags finds the first non-flag subcommand token after global
// flags (skipping the value of any flag in valued).
func subcommandAfterFlags(args []string, valued ...string) (sub string, rest []string) {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			return "", nil
		}
		if strings.HasPrefix(a, "+") {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			if slices.Contains(valued, a) {
				i += 2
			} else {
				i++
			}
			continue
		}
		return a, args[i+1:]
	}
	return "", nil
}

func checkHeavyInvocation(words []string, env map[string]string) string {
	if len(words) == 0 {
		return ""
	}
	bin := path.Base(words[0])
	args := words[1:]
	goCapped := boundedInt(env["GOMAXPROCS"], unslottedHeavyMaxCap)
	switch {
	case isGoBinary(bin):
		if len(args) == 0 || hasHelpFlag(args, "-args", "--args") {
			return ""
		}
		switch args[0] {
		case "test":
			if goCapped {
				return ""
			}
			return "Run Go tests through a Waypoint slot (`wp testsum -- " + shellJoin(words) + "` or `wp test` for diff-scoped checks), or set an explicit CPU cap (`GOMAXPROCS=2 nice -n 10 ...`) so concurrent compiles don't overload the host (WP-1385, WP-2551)."
		case "build", "vet":
			if goCapped {
				return ""
			}
			return "Run `go " + args[0] + "` through a Waypoint slot (`wp slot run tests -- " + shellJoin(words) + "` or `wp test`), or set an explicit CPU cap (`GOMAXPROCS=2 nice -n 10 ...`) so concurrent compiles don't overload the host (WP-1385, WP-2551)."
		}
	case bin == "golangci-lint":
		if hasHelpFlag(args) {
			return ""
		}
		sub, subArgs := subcommandAfterFlags(args, "--color", "-c", "--config")
		if sub != "run" {
			return ""
		}
		if goCapped && flagBoundedInt(subArgs, unslottedHeavyMaxCap, "--concurrency", "-concurrency", "-j") {
			return ""
		}
		return "Run `golangci-lint` through a Waypoint slot (`wp slot run tests -- golangci-lint run --allow-parallel-runners --concurrency=2 ...` or `wp test` for diff-scoped checks), or cap both `GOMAXPROCS` and `--concurrency`/`-j` (<=4) so it doesn't thrash host CPU/RAM (WP-2551)."
	case bin == "gosec":
		if hasHelpFlag(args) || slices.Contains(args, "-version") || slices.Contains(args, "--version") {
			return ""
		}
		if goCapped && flagBoundedInt(args, unslottedHeavyMaxCap, "-concurrency", "--concurrency") {
			return ""
		}
		return "Run `gosec` through a Waypoint slot (`wp slot run tests -- " + shellJoin(words) + "` or `make sast`), or cap both `GOMAXPROCS` and `-concurrency` (<=4) so it doesn't overload the host (WP-2551)."
	case bin == "cargo":
		if hasHelpFlag(args) {
			return ""
		}
		sub, subArgs := subcommandAfterFlags(args, "--config", "-Z", "-C", "--color")
		switch sub {
		case "build", "b", "test", "t", "clippy", "check", "c", "bench":
			if boundedInt(env["CARGO_BUILD_JOBS"], unslottedHeavyMaxCap) ||
				flagBoundedInt(subArgs, unslottedHeavyMaxCap, "-j", "--jobs") {
				return ""
			}
			return "Run `cargo " + sub + "` through a Waypoint slot (`wp slot run tests -- " + shellJoin(words) + "`), or cap parallelism (`CARGO_BUILD_JOBS=2 nice -n 10 ...` or `-j 2`) so rustc doesn't overload the host (WP-2551)."
		}
	}
	return ""
}
