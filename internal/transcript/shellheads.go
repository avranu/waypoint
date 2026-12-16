package transcript

// The command-head reader the usage report (cmd/wp) and the write recogniser share.

import (
	"path"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

var (
	AssignRE   = lazyre.New(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)
	redirectRE = lazyre.New(`^(\d*|&)(>>?|<)(&\d*|.*)$`)
	subcmdRE   = lazyre.New(`^[a-z][a-z0-9:_.-]*$`)
)

// controlWords start or end shell constructs; the command inside follows.
var skipWords = map[string]bool{"if": true, "then": true, "else": true, "elif": true, "do": true, "while": true, "until": true, "!": true,
	"builtin": true, "coproc": true}

// dropSegment: these words alone don't run anything.
var dropWords = map[string]bool{"fi": true, "done": true, "esac": true, "for": true, "case": true, "select": true, "function": true, "in": true, "}": true, "{": true, "[[": true, "[": true, "break": true, "continue": true}

// SubcommandTools take a subcommand as their first word that is not a flag.
// valueFlags are the flags that take a value, which must be skipped.
var SubcommandTools = map[string]map[string]bool{
	"git": {"-C": true, "-c": true, "--git-dir": true, "--work-tree": true, "--namespace": true}, "go": {"-C": true},
	"npm": {"--prefix": true, "-w": true, "--workspace": true}, "pnpm": {"-C": true, "--dir": true, "--filter": true, "-F": true}, "yarn": {"--cwd": true},
	"npx": nil, "bun": nil, "deno": nil, "make": {"-C": true, "-f": true, "-I": true, "-o": true, "-W": true}, "gmake": {"-C": true, "-f": true, "-I": true, "-o": true, "-W": true},
	"docker": {"-H": true, "--host": true, "--context": true, "-c": true}, "docker-compose": {"-f": true, "-p": true, "--project-name": true, "--file": true},
	"podman": nil, "kubectl": {"-n": true, "--namespace": true, "--context": true, "--kubeconfig": true, "-s": true, "--server": true, "--cluster": true, "--user": true, "--token": true, "--as": true}, "k3s": nil, "helm": {"-n": true, "--namespace": true, "--kube-context": true, "--kubeconfig": true},
	"wp": {"-p": true, "--project": true, "--agent": true}, "gh": {"-R": true, "--repo": true}, "glab": {"-R": true, "--repo": true}, "cargo": {"--manifest-path": true, "-p": true},
	"rustup": nil, "pip": nil, "pip3": nil, "poetry": nil, "uv": {"--directory": true, "-p": true}, "brew": nil, "apt": nil, "apt-get": nil,
	"dnf": nil, "yum": nil, "pacman": nil, "snap": nil, "systemctl": {"-H": true, "--host": true}, "journalctl": nil, "terraform": {"-chdir": true}, "tofu": nil,
	"aws": {"--profile": true, "--region": true}, "gcloud": {"--project": true}, "az": nil, "argocd": nil, "flux": nil, "kustomize": nil,
	"claude": nil, "ansible-playbook": nil, "ufw": nil, "ip": nil, "bundle": nil, "gem": nil, "rake": nil, "composer": nil, "dotnet": nil, "mvn": nil, "gradle": nil,
	"ssh-keygen": nil, "git-lfs": nil, "tmux": nil, "sqlite3": nil, "psql": nil,
}

// wrappers run what follows them; the head is that program. A value is how
// many leading arguments (not flags) they take before it. time is one, not a
// control word, so its options (bash's time -p, /usr/bin/time -v -o FILE) are
// read past too.
var wrapperArgs = map[string]int{"time": 0, "sudo": 0, "doas": 0, "env": 0, "nice": 0, "ionice": 0, "timeout": 1, "stdbuf": 0, "chrt": 1, "unbuffer": 0, "caffeinate": 0,
	"nohup": 0, "setsid": 0, "exec": 0, "command": 0}

// wrapperValueFlags take a value in the next word: sudo -u root cmd. Every
// such option of a wrapper is listed in each spelling it has, short and long:
// one left out has its value read as the program (audits 4697.1, 4759.1).
var wrapperValueFlags = map[string]map[string]bool{
	"sudo": {"-u": true, "--user": true, "-g": true, "--group": true, "-h": true, "--host": true, "-p": true, "--prompt": true,
		"-C": true, "--close-from": true, "-r": true, "--role": true, "-t": true, "--type": true, "-T": true, "--command-timeout": true,
		"-U": true, "--other-user": true, "-D": true, "--chdir": true, "-R": true, "--chroot": true},
	"doas": {"-u": true, "-C": true},
	"nice": {"-n": true, "--adjustment": true},
	"ionice": {"-c": true, "--class": true, "-n": true, "--classdata": true, "-p": true, "--pid": true,
		"-P": true, "--pgid": true, "-u": true, "--uid": true},
	"time":    {"-o": true, "--output": true, "-f": true, "--format": true},
	"timeout": {"-s": true, "--signal": true, "-k": true, "--kill-after": true},
	"env": {"-u": true, "--unset": true, "-C": true, "--chdir": true, "-S": true, "--split-string": true,
		"-a": true, "--argv0": true},
	"stdbuf": {"-i": true, "--input": true, "-o": true, "--output": true, "-e": true, "--error": true},
	"chrt": {"-T": true, "--sched-runtime": true, "-P": true, "--sched-period": true,
		"-D": true, "--sched-deadline": true},
	"caffeinate": {"-t": true, "-w": true},
	"exec":       {"-a": true},
}

// wrapperTakesNext says the value of a wrapper's option is the next word: an
// option of wrapperValueFlags, or short ones run together that end in one
// (sudo -nu root). One with its value in the same word (-n5, --signal=KILL)
// takes none, and nor does a word that is no option (env LC_ALL=C).
func wrapperTakesNext(wrapper, flag string) bool {
	if !strings.HasPrefix(flag, "-") {
		return false
	}
	valued := wrapperValueFlags[wrapper]
	if valued[flag] || strings.HasPrefix(flag, "--") {
		return valued[flag]
	}
	for i := 1; i < len(flag); i++ {
		if valued["-"+flag[i:i+1]] {
			return i == len(flag)-1
		}
	}
	return false
}

var Shells = map[string]bool{"bash": true, "sh": true, "zsh": true, "dash": true, "ash": true, "ksh": true}

// ShellDashC finds the script of `bash -c SCRIPT` (also -lc, -ic, -ce…): the
// first word after the shell's options when one of them is -c. Options that
// take a value (-o pipefail, -eo pipefail, +O extglob, --rcfile FILE) are read
// past, so `bash -euo pipefail -c SCRIPT` is read as the guard reads it.
func ShellDashC(args []string) (string, bool) {
	dashC := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			if dashC && i+1 < len(args) {
				return args[i+1], true
			}
			return "", false
		case a == "--rcfile" || a == "--init-file":
			i++
		case strings.HasPrefix(a, "--"):
		case len(a) > 1 && (a[0] == '-' || a[0] == '+'):
			for j := 1; j < len(a); j++ {
				switch a[j] {
				case 'c':
					dashC = dashC || a[0] == '-'
				case 'o', 'O':
					if j == len(a)-1 {
						i++ // its value is the next word
					}
				}
			}
		default:
			if dashC {
				return a, true
			}
			return "", false
		}
	}
	return "", false
}

// StripWords drops the redirections of a segment that still holds them among
// its words, then reads it as StripParsed does.
func StripWords(seg []string) []string {
	var words []string
	for i := 0; i < len(seg); i++ {
		w := seg[i]
		if redirectRE.MatchString(w) && w != "" {
			if m := redirectRE.FindStringSubmatch(w); m[3] == "" && i+1 < len(seg) {
				i++
			}
			continue
		}
		words = append(words, w)
	}
	return StripParsed(words)
}

// StripParsed drops assignments, control words and wrappers from the front of
// a command's words, leaving the program and its arguments. It is for the
// words ParseShell read: that keeps redirections apart, so a word that looks
// like one ('<dest>') is a quoted argument and stays.
func StripParsed(words []string) []string {
	for len(words) > 0 {
		w := words[0]
		switch {
		case AssignRE.MatchString(w), skipWords[w]:
			words = words[1:]
		case dropWords[w]:
			return nil
		default:
			base := path.Base(w)
			n, isWrapper := wrapperArgs[base]
			if !isWrapper {
				return words
			}
			words = words[1:]
			for len(words) > 0 && (strings.HasPrefix(words[0], "-") || AssignRE.MatchString(words[0])) {
				flag := words[0]
				if base == "command" && strings.HasPrefix(flag, "-") && strings.ContainsAny(flag, "vV") {
					return words // command -v PROG looks PROG up, and runs nothing
				}
				words = words[1:]
				if flag == "--" {
					break
				}
				if wrapperTakesNext(base, flag) && len(words) > 0 {
					words = words[1:]
				}
			}
			for ; n > 0 && len(words) > 0; n-- {
				words = words[1:]
			}
		}
	}
	return nil
}

// makeJobs says a is make's -j or --jobs with its count in the next word:
// make takes that word as the count only when it is a number (make -j 4
// test), and as a target otherwise (make -j test).
func makeJobs(name, a string, next []string) bool {
	if name != "make" && name != "gmake" || a != "-j" && a != "--jobs" || len(next) == 0 || next[0] == "" {
		return false
	}
	return strings.Trim(next[0], "0123456789") == ""
}

// HeadOf names a command: its program, plus the subcommand for tools that have them.
func HeadOf(words []string) string {
	prog := words[0]
	switch {
	case (strings.HasPrefix(prog, "$") || strings.HasPrefix(prog, "`")) && !strings.Contains(prog, "/"):
		return "(variable)"
	case strings.ContainsAny(prog, "=*?[") && !strings.Contains(prog, "/"):
		return ""
	}
	name := path.Base(prog)
	if name == "." || name == "/" || name == "" {
		return ""
	}
	if len(name) > 60 {
		name = name[:60]
	}
	flags, ok := SubcommandTools[strings.TrimSuffix(name, ".exe")]
	if !ok {
		if strings.HasPrefix(name, "python") {
			// The options as python reads them (interpreterOpt): -m pytest,
			// -mpytest, -Im pytest, -W ignore -m pytest. A command, stdin or a
			// script runs no module.
			for i := 1; i < len(words); {
				kind, mod, next := interpreterOpt(words, i)
				switch kind {
				case optModule:
					if subcmdRE.MatchString(mod) {
						return "python -m " + mod
					}
					return "python"
				case optOther:
					i = next
					continue
				}
				return "python"
			}
			return "python"
		}
		return name
	}
	rest := words[1:]
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case a == "--":
			return name
		case strings.HasPrefix(a, "-"):
			if flags[a] || makeJobs(name, a, rest[i+1:]) {
				i++
			}
		case subcmdRE.MatchString(a):
			sub := a
			if name == "docker" && sub == "compose" || name == "kubectl" && sub == "rollout" {
				subFlags := map[string]bool{
					"-f": true, "--file": true, "-p": true, "--project-name": true,
					"--env-file": true, "--profile": true, "--project-directory": true,
					"--ansi": true, "--progress": true,
				}
				if name == "kubectl" {
					subFlags = map[string]bool{
						"-n": true, "--namespace": true, "-f": true, "--filename": true,
						"--context": true, "--kubeconfig": true, "-l": true, "--selector": true,
						"-s": true, "--server": true, "--cluster": true, "--user": true, "--token": true, "--as": true,
						"--request-timeout": true, "--certificate-authority": true,
					}
				}
				tail := rest[i+1:]
				for j := 0; j < len(tail); j++ {
					b := tail[j]
					if b == "--" {
						break
					}
					if strings.HasPrefix(b, "-") {
						if subFlags[b] {
							j++
						}
						continue
					}
					if subcmdRE.MatchString(b) {
						sub += " " + b
					}
					break
				}
			}
			return name + " " + sub
		default:
			return name
		}
	}
	return name
}
