package main

import (
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"git.jmann.me/claude/waypoint/internal/core/toolaccess"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// SSH in unattended sessions (WP-2808, WP-ADR180). The guard refuses every way
// to another machine there. The person's policy may lift that for ssh, scp and
// rsync, and only for a command that can be seen to do nothing else: ssh can
// also run programs on this machine (ProxyCommand and the like), where no
// guard would read them. So autopilot uses one strict, deny-by-default option
// parser (`parseStrictFlags`) backed by per-command allowlists: any unknown
// flag, unexpected syntax, or shell expansion is rejected immediately.

// remoteOK: the policy decides about this command, and allows it.
func (g *guard) remoteOK(c *guardCmd, name string, args []string) bool {
	if g.unattended == nil || !g.typed[c] || !plainPrefix(c.Words, name, args) {
		return false
	}
	t := g.unattended.policy.Tool(toolaccess.SSH)
	if t == nil || !t.Autopilot || !t.Decide(g.unattended.caller()).Allowed {
		return false
	}
	open := g.open
	if len(open) != len(args) {
		return len(args) == 0
	}
	switch name {
	case "ssh":
		return g.plainSSH(args, open)
	case "scp":
		return g.plainSCP(args, open)
	case "rsync":
		return g.plainRsync(args, open)
	}
	return false
}

// typedCommands are the commands standing in the line itself or in a
// substitution there, not in a script some other command is given. None when
// the line could set what ssh and rsync read from their environment.
func typedCommands(cmds []*guardCmd) map[*guardCmd]bool {
	typed := map[*guardCmd]bool{}
	var walk func(cmds []*guardCmd) bool
	walk = func(cmds []*guardCmd) bool {
		for _, c := range cmds {
			if c.Cut || setsClientEnv(c.Words, c.Open) {
				return false
			}
			typed[c] = true
			for _, sub := range c.Subs {
				if !walk(sub) {
					return false
				}
			}
		}
		return true
	}
	if !walk(cmds) {
		return nil
	}
	return typed
}

// reClientEnv is a variable ssh, rsync, git, or the dynamic linker/shell takes
// a program, library, or settings from.
var reClientEnv = lazyre.New(`^(?:RSYNC_|SSH_|GIT_SSH|DISPLAY\b|PATH\b|HOME\b|LD_|DYLD_)`)

var reClientEnvDefault = lazyre.New(`\$\{(?:RSYNC_|SSH_|GIT_SSH|DISPLAY\b|PATH\b|HOME\b|LD_|DYLD_)\w*:?=`)

func setsClientEnv(words []string, open []bool) bool {
	leading := true
	for i, w := range words {
		if reClientEnvDefault.MatchString(w) {
			return true
		}
		if leading && reShellAssign.MatchString(w) {
			if reClientEnv.MatchString(w) {
				return true
			}
			continue
		}
		if !leading {
			continue
		}
		if w == "time" || w == "!" || strings.HasPrefix(w, "-") {
			continue // time export X=y sets it here
		}
		leading = false
		if !literal(w, openAt(open, i)) || strings.ContainsAny(w, "*?[") {
			return true // an indirect command name could be export, declare, eval, …
		}
		switch w {
		case "eval", "source", ".", "alias", "enable", "env", "exec", "builtin", "trap":
			return true // what they run or set isn't read here
		case "command":
			if i+1 >= len(words) || !strings.HasPrefix(words[i+1], "-v") {
				return true
			}
		case "export", "declare", "typeset", "local", "readonly", "read", "mapfile", "readarray", "getopts":
			if slices.ContainsFunc(words[i+1:], func(a string) bool {
				a, _, _ = strings.Cut(a, "=")
				return reClientEnv.MatchString(a) || !literal(a, false)
			}) {
				return true
			}
		case "printf":
			if i+1 < len(words) && strings.HasPrefix(words[i+1], "-v") {
				return true
			}
		case "for", "select":
			if i+1 < len(words) && reClientEnv.MatchString(words[i+1]) {
				return true
			}
		}
	}
	return false
}

var rePlainPrefix = lazyre.New(`^(?:timeout|time|nohup|-[\w=.-]+|\d+(?:\.\d+)?[smhd]?)$`)

// plainPrefix: words is the command itself, run by its own name, with at most
// a time limit before it. Not one xargs adds words to.
func plainPrefix(words []string, name string, args []string) bool {
	n := len(words) - len(args) - 1
	if n < 0 || words[n] != name && words[n] != "/usr/bin/"+name {
		return false
	}
	return !slices.ContainsFunc(words[:n], func(w string) bool { return !rePlainPrefix.MatchString(w) })
}

// flagSpec defines the exact allowlisted option grammar for one remote command
// in autopilot. Any short or long option absent from the spec is rejected
// immediately (deny-by-default), so no separate unknown-option table can drift.
type flagSpec struct {
	short              map[byte]bool   // flag letter -> takesValue
	long               map[string]bool // "--name" -> takesValue (nil rejects all --*)
	allowGlobVal       map[string]bool // option names whose value may contain glob chars (*?[)
	stopAtFirstPos     bool            // OpenSSH BSD getopt: stop parsing options at first operand
	rejectDashAfterPos bool            // reject dash-prefixed tokens after first operand (GNU vs BSD getopt ambiguity)
	allowDashDash      bool            // whether "--" terminates option parsing
}

type strictFlags struct {
	vals    map[string][]string
	pos     []string
	posOpen []bool
}

// literal: the shell hands w on as it is written. A brace or a $ may be a
// quoted one, but which can't be told here.
func literal(w string, open bool) bool {
	return !open && !strings.ContainsAny(w, "$`{}")
}

// parseStrictFlags parses args in a single pass against spec's allowlist.
// Every option token must be shell-literal and explicitly listed in spec;
// any unknown flag, missing argument, unexpected "=", or expansion fails closed.
func parseStrictFlags(args []string, open []bool, spec flagSpec) (strictFlags, bool) {
	out := strictFlags{vals: map[string][]string{}}
	checkVal := func(opt, val string, isOpen bool) bool {
		if !literal(val, isOpen) {
			return false
		}
		if !spec.allowGlobVal[opt] && strings.ContainsAny(val, "*?[") {
			return false
		}
		return true
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if !spec.allowDashDash || openAt(open, i) {
				return out, false
			}
			for k := i + 1; k < len(args); k++ {
				out.pos = append(out.pos, args[k])
				out.posOpen = append(out.posOpen, openAt(open, k))
			}
			return out, true
		}
		if a == "-" || !strings.HasPrefix(a, "-") {
			if spec.stopAtFirstPos {
				for k := i; k < len(args); k++ {
					if spec.rejectDashAfterPos && strings.HasPrefix(args[k], "-") {
						return out, false
					}
					out.pos = append(out.pos, args[k])
					out.posOpen = append(out.posOpen, openAt(open, k))
				}
				return out, true
			}
			out.pos = append(out.pos, a)
			out.posOpen = append(out.posOpen, openAt(open, i))
			continue
		}
		if strings.HasPrefix(a, "--") {
			if spec.long == nil {
				return out, false
			}
			opt, val, hasEq := strings.Cut(a, "=")
			if openAt(open, i) || !literal(opt, false) || strings.ContainsAny(opt, "*?[") {
				return out, false
			}
			takesVal, ok := spec.long[opt]
			if !ok {
				return out, false
			}
			if !takesVal {
				if hasEq {
					return out, false
				}
				continue
			}
			if !hasEq {
				i++
				if i >= len(args) {
					return out, false
				}
				val = args[i]
				if !checkVal(opt, val, openAt(open, i)) {
					return out, false
				}
			} else if !checkVal(opt, val, openAt(open, i)) {
				return out, false
			}
			out.vals[opt] = append(out.vals[opt], val)
			continue
		}
		// Short option or cluster (-p 22, -p22, -az, -oBatchMode=yes).
		if openAt(open, i) || !literal(a, false) {
			return out, false
		}
		for j := 1; j < len(a); j++ {
			takesVal, ok := spec.short[a[j]]
			if !ok {
				return out, false
			}
			if !takesVal {
				continue
			}
			opt := "-" + a[j:j+1]
			val := a[j+1:]
			if val == "" {
				i++
				if i >= len(args) {
					return out, false
				}
				val = args[i]
				if !checkVal(opt, val, openAt(open, i)) {
					return out, false
				}
			} else if !checkVal(opt, val, openAt(open, i)) {
				return out, false
			}
			out.vals[opt] = append(out.vals[opt], val)
			break
		}
	}
	return out, true
}

const (
	// sshValShort and scpValShort are OpenSSH's short options that take a value,
	// used only on the deny-side (reachesOut / connectsWith) to skip option values.
	sshValShort = "BbcDEeFIiJLlmOoPpQRSWw"
	scpValShort = "cDFiJloPSX"
)

var (
	// sshPlainOptions are the -o settings that only say how to connect.
	sshPlainOptions = []string{"batchmode", "connecttimeout", "connectionattempts", "serveraliveinterval", "serveralivecountmax", "stricthostkeychecking",
		"loglevel", "user", "port", "compression", "requesttty", "identitiesonly", "preferredauthentications", "passwordauthentication", "addressfamily",
		"numberofpasswordprompts", "tcpkeepalive", "clearallforwardings", "hostkeyalias", "kbdinteractiveauthentication", "pubkeyauthentication"}

	// sshPlainSpec allows only connection/display options for ssh in autopilot.
	// Forwarding (-A/-L/-R/-D/-W/-X/-Y), local execution/config (-F/-I/-S/-E/-O/-w),
	// and local queries (-V/-Q/-G) are omitted and therefore rejected.
	sshPlainSpec = flagSpec{
		short: map[byte]bool{
			'4': false, '6': false, 'C': false, 'N': false, 'T': false,
			'a': false, 'k': false, 'n': false, 'q': false, 's': false,
			't': false, 'v': false, 'x': false, 'y': false,
			'B': true, 'J': true, 'b': true, 'c': true, 'e': true,
			'i': true, 'l': true, 'm': true, 'o': true, 'p': true,
		},
		stopAtFirstPos: true,
		allowDashDash:  false,
	}

	// scpPlainSpec allows only plain copy options for scp in autopilot.
	// Local program/config options (-F/-S/-D/-X) and all long options are rejected.
	scpPlainSpec = flagSpec{
		short: map[byte]bool{
			'3': false, '4': false, '6': false, 'B': false, 'C': false,
			'O': false, 'T': false, 'p': false, 'q': false, 'r': false,
			's': false, 'v': false,
			'J': true, 'P': true, 'c': true, 'i': true, 'l': true, 'o': true,
		},
		stopAtFirstPos:     true,
		rejectDashAfterPos: true,
		allowDashDash:      true,
	}

	// rsyncPlainSpec allows only plain sync options for rsync in autopilot.
	// Local file-write/exec/filter options (--log-file, --temp-dir, -T, -f,
	// --filter, --rsync-path, --write-batch, --password-file, etc.) are omitted.
	rsyncPlainSpec = flagSpec{
		short: map[byte]bool{
			'0': false, '4': false, '6': false, '8': false, 'C': false,
			'D': false, 'E': false, 'H': false, 'I': false, 'J': false,
			'K': false, 'L': false, 'N': false, 'O': false, 'P': false,
			'R': false, 'S': false, 'U': false, 'W': false, 'X': false,
			'a': false, 'b': false, 'c': false, 'd': false, 'g': false,
			'h': false, 'i': false, 'k': false, 'l': false, 'm': false,
			'n': false, 'o': false, 'p': false, 'q': false, 'r': false,
			's': false, 't': false, 'u': false, 'v': false, 'x': false,
			'y': false, 'z': false,
			'B': true, 'e': true, '@': true,
		},
		long: map[string]bool{
			"--rsh": true, "--exclude": true, "--include": true, "--port": true,
			"--bwlimit": true, "--timeout": true, "--contimeout": true,
			"--chmod": true, "--chown": true, "--max-size": true, "--min-size": true,
			"--info": true, "--out-format": true, "--max-delete": true,
			"--compress-level": true, "--modify-window": true,
			"--archive": false, "--verbose": false, "--compress": false,
			"--recursive": false, "--dry-run": false, "--delete": false,
			"--delete-after": false, "--delete-before": false, "--delete-during": false,
			"--delete-excluded": false, "--checksum": false, "--update": false,
			"--progress": false, "--stats": false, "--human-readable": false,
			"--times": false, "--perms": false, "--links": false,
			"--itemize-changes": false, "--ignore-existing": false, "--existing": false,
			"--size-only": false, "--partial": false, "--quiet": false,
			"--list-only": false, "--one-file-system": false, "--no-owner": false,
			"--no-group": false, "--no-perms": false, "--omit-dir-times": false,
			"--mkpath": false,
		},
		allowGlobVal: map[string]bool{
			"--exclude": true, "--include": true, "--out-format": true,
		},
		stopAtFirstPos: false,
		allowDashDash:  false,
	}

	// rsyncColonValShort and rsyncColonValLong are value-taking rsync flags
	// whose values may legitimately contain ":" (e.g. --chown a:b, -f ':- .gitignore',
	// --out-format '%n: x', --suffix :bak), used only by remoteHit so local rsync
	// calls are not mistaken for remote HOST:PATH operands.
	rsyncColonValShort = "efBMT@"
	rsyncColonValLong  = []string{
		"--rsh", "--exclude", "--include", "--filter", "--port", "--bwlimit", "--timeout",
		"--contimeout", "--chmod", "--chown", "--max-size", "--min-size", "--info", "--debug",
		"--log-file", "--log-file-format", "--log-format", "--out-format", "--suffix",
		"--backup-dir", "--partial-dir", "--temp-dir", "--compare-dest", "--copy-dest",
		"--link-dest", "--exclude-from", "--include-from", "--files-from", "--password-file",
		"--rsync-path", "--modify-window", "--block-size", "--compress-level",
		"--compress-choice", "--zc", "--zl", "--checksum-choice", "--cc", "--checksum-seed",
		"--skip-compress", "--max-delete", "--max-alloc", "--stop-after", "--stop-at",
		"--usermap", "--groupmap", "--iconv", "--address", "--sockopts", "--remote-option",
		"--early-input", "--protocol", "--write-batch", "--only-write-batch", "--read-batch",
		"--copy-as", "--outbuf",
	}
)

func (g *guard) plainSSHOptionVals(vals map[string][]string) bool {
	for _, o := range vals["-o"] {
		if i := strings.IndexAny(o, "= \t"); i < 0 || !slices.Contains(sshPlainOptions, strings.ToLower(o[:i])) {
			return false
		}
	}
	for _, v := range vals["-J"] {
		for _, h := range strings.Split(v, ",") {
			if !g.otherMachine(h) {
				return false
			}
		}
	}
	return true
}

func (g *guard) plainSSH(args []string, open []bool) bool {
	pf, ok := parseStrictFlags(args, open, sshPlainSpec)
	if !ok || len(pf.pos) == 0 || pf.posOpen[0] || !g.otherMachine(pf.pos[0]) {
		return false
	}
	// Reject a first remote-command word that starts with an option or shell
	// expansion, so wrappers or platforms that permute options can't smuggle one.
	if len(pf.pos) > 1 && (pf.pos[1] == "" || strings.ContainsAny(pf.pos[1][:1], "$`{*?[-@!+")) {
		return false
	}
	return g.plainSSHOptionVals(pf.vals)
}

func (g *guard) plainSCP(args []string, open []bool) bool {
	pf, ok := parseStrictFlags(args, open, scpPlainSpec)
	if !ok || !g.plainSSHOptionVals(pf.vals) {
		return false
	}
	return g.plainCopy(pf.pos, pf.posOpen)
}

func (g *guard) plainRsync(args []string, open []bool) bool {
	pf, ok := parseStrictFlags(args, open, rsyncPlainSpec)
	if !ok {
		return false
	}
	for _, v := range pf.vals["-e"] {
		if !g.plainShellOption(strings.TrimPrefix(v, "=")) {
			return false
		}
	}
	for _, v := range pf.vals["--rsh"] {
		if !g.plainShellOption(v) {
			return false
		}
	}
	return g.plainCopy(pf.pos, pf.posOpen)
}

// plainSSHTransport reports whether words is a benign SSH transport command
// with no destination and only plain options (or "true"/"false").
func (g *guard) plainSSHTransport(words []string, open []bool) bool {
	if len(words) == 0 {
		return false
	}
	w0 := words[0]
	if !literal(w0, openAt(open, 0)) || strings.ContainsAny(w0, "*?[") {
		return false
	}
	switch w0 {
	case "true", "false", "/bin/true", "/usr/bin/true", "/bin/false", "/usr/bin/false":
		return len(words) == 1
	case "ssh", "/usr/bin/ssh":
	default:
		return false
	}
	args := words[1:]
	argsOpen := sliceOpen(open, 1)
	if len(argsOpen) != len(args) {
		argsOpen = make([]bool, len(args))
	}
	pf, ok := parseStrictFlags(args, argsOpen, sshPlainSpec)
	return ok && len(pf.pos) == 0 && g.plainSSHOptionVals(pf.vals)
}

// isPlainTransportScript reports whether script is empty or a single plain SSH
// transport command with no redirections, substitutions, heredocs, or detached
// execution (used by GIT_SSH, GIT_SSH_COMMAND, RSYNC_RSH, and core.sshCommand).
func (g *guard) isPlainTransportScript(script string) bool {
	if strings.TrimSpace(script) == "" {
		return true
	}
	cmds := parseShell(script)
	if len(cmds) != 1 {
		return false
	}
	c := cmds[0]
	if len(c.Subs) > 0 || len(c.Redirs) > 0 || len(c.Appends) > 0 || len(c.NotOut) > 0 || len(c.Ins) > 0 || c.RedirIn || c.Heredoc != "" || c.Cut || c.Detached {
		return false
	}
	return g.plainSSHTransport(c.Words, c.Open)
}

// plainShellOption: rsync's -e / --rsh is ssh and plain options of it.
func (g *guard) plainShellOption(v string) bool {
	words := strings.Fields(v)
	if len(words) == 0 || words[0] != "ssh" || strings.ContainsAny(v, `'"\`) {
		return false
	}
	return g.plainSSHTransport(words, nil)
}

// plainCopy: each place is on another machine, or here among the files the
// session works with: its repository and the scratch directories.
func (g *guard) plainCopy(places []string, open []bool) bool {
	remote := false
	for i, p := range places {
		if p == "" || p == "-" {
			return false
		}
		if host, ok := remotePlace(p); ok {
			if !g.otherMachine(host) || openAt(open, i) {
				return false
			}
			remote = true
			continue
		}
		// A glob after a directory names files in it, so it may be a source.
		dir := p
		if j := strings.IndexAny(p, "*?["); j >= 0 {
			dir = p[:strings.LastIndex(p[:j], "/")+1]
			if dir == "" || i == len(places)-1 || strings.HasPrefix(p[len(dir):], ".") || strings.Contains(p[j:], "/") {
				return false
			}
		}
		if !literal(p, openAt(open, i)) || strings.HasPrefix(p, "~") && !strings.HasPrefix(p, "~/") || g.lost || ((g.leftConfined || g.dirUncertain) && !filepath.IsAbs(dir)) || g.pathHit(dir) != nil {
			return false
		}
	}
	return remote && len(places) > 1
}

// sshLocalQuery reports whether ssh args are a purely local client query
// (-V, -Q, -G before the destination). OpenSSH uses BSD getopt semantics and
// stops parsing options at "--" or the first non-option operand (destination),
// so flags after the host (such as `ssh web1 -V`) are remote command
// arguments and never match here.
func sshLocalQuery(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || !strings.HasPrefix(a, "-") || a == "-" {
			return false
		}
		for j := 1; j < len(a); j++ {
			switch a[j] {
			case 'V', 'Q', 'G':
				return true
			}
			if strings.IndexByte(sshValShort, a[j]) >= 0 {
				if j == len(a)-1 {
					i++ // skip option value so "-i -V" never matches -V
				}
				break
			}
		}
	}
	return false
}

// remotePlace is the machine in scp's or rsync's HOST:PATH.
func remotePlace(p string) (string, bool) {
	for _, scheme := range []string{"scp://", "rsync://"} {
		if rest, ok := strings.CutPrefix(p, scheme); ok {
			host, _, _ := strings.Cut(rest, "/")
			return host, true
		}
	}
	if i := strings.Index(p, "["); i == 0 || i > 0 && p[i-1] == '@' {
		if j := strings.Index(p, "]:"); j > 0 && !strings.Contains(p[:j], "/") {
			return p[:j+1], true
		}
	}
	host, _, ok := strings.Cut(p, ":")
	return host, ok && host != "" && !strings.Contains(host, "/")
}

var (
	reMachine     = lazyre.New(`^(?:ssh://)?(?:[\w.+-]+@)?(?:\[([\w:.%]+)\]|(\w[\w.-]*))(?::\d+)?/?$`)
	reNumericName = lazyre.New(`^(?:\d+|0[xX][0-9a-fA-F]*)$`)
)

// otherMachine: dest is written out and isn't this machine, where what ssh
// runs would escape the guard. A name only DNS or the person's own ssh
// settings lead back here isn't seen.
func (g *guard) otherMachine(dest string) bool {
	m := reMachine.FindStringSubmatch(dest)
	if m == nil {
		return false
	}
	host := strings.ToLower(strings.TrimRight(m[1]+m[2], "."))
	ip, _, _ := strings.Cut(host, "%")
	if addr := net.ParseIP(ip); addr != nil {
		return !ownAddress(addr)
	}
	if m[1] != "" || host == "" || reNumericName.MatchString(host[strings.LastIndex(host, ".")+1:]) {
		return false // 2130706433, 0x7f.1 and 127.1 are addresses too
	}
	self := strings.ToLower(machineName())
	short, _, _ := strings.Cut(self, ".")
	return !localHost(host) && host != self && host != short && !strings.HasPrefix(host, short+".") &&
		!strings.HasSuffix(host, ".localhost") && !strings.HasPrefix(host, "localhost.") && !slices.Contains(ownNames(), host)
}

func ownAddress(ip net.IP) bool {
	if ip.IsLoopback() || ip.IsUnspecified() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	return err != nil || slices.ContainsFunc(addrs, func(a net.Addr) bool {
		n, ok := a.(*net.IPNet)
		return ok && n.IP.Equal(ip)
	})
}

// ownNames are the names the hosts file gives this machine.
var ownNames = sync.OnceValue(func() []string {
	names := []string{"ip6-localhost", "ip6-loopback"}
	b, _ := os.ReadFile("/etc/hosts")
	for line := range strings.Lines(string(b)) {
		line, _, _ = strings.Cut(line, "#")
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		if ip := net.ParseIP(f[0]); ip != nil && ownAddress(ip) {
			names = append(names, strings.Fields(strings.ToLower(line))[1:]...)
		}
	}
	return names
})

// interactiveRemotePrograms take targets or remote commands from stdin even
// when invoked with no arguments.
var interactiveRemotePrograms = map[string]bool{
	"telnet": true, "sftp": true, "ansible-console": true, "virsh": true, "lftp": true,
}

// reachesOut: name with args is one of the many ways to SSH or a console on
// another machine.
func (g *guard) reachesOut(name string, args []string, stdin bool) bool {
	if len(args) == 0 && !g.fed {
		if name == "ansible-console" || (stdin && interactiveRemotePrograms[name]) {
			return true
		}
		return false // no machine named: ssh) in a case, or a list of names
	}
	if len(args) == 1 && (args[0] == "--version" || args[0] == "--help" || args[0] == "-h") {
		return false
	}
	switch name {
	case "ssh":
		return !sshLocalQuery(args)
	case "scp":
		// Between two places here it is cp.
		sc := scanArgs(args, scpValShort)
		return len(sc.pos) < 2 || slices.ContainsFunc(sc.pos, func(p string) bool {
			_, remote := remotePlace(p)
			return remote || strings.ContainsAny(p, "$`{")
		})
	case "rsync":
		// A place in a variable set on the same line: rsync -a ./ "$DEST".
		all := slices.Clone(args)
		for i, a := range args {
			if strings.Contains(a, "$") {
				if exps := g.expandPaths(a, false); len(exps) > 0 {
					all[i] = exps[0]
					all = append(all, exps[1:]...)
				}
			}
		}
		return remoteHit(name, args) != nil || remoteHit(name, all) != nil
	case "telnet":
		pos := scanArgs(args, "abEeln").pos
		return len(pos) == 0 || !localHost(pos[0])
	case "nc", "ncat", "netcat", "nmap", "socat":
		return remoteHit(name, args) != nil
	case "curl", "wget", "aria2c", "lftp":
		return slices.ContainsFunc(args, func(a string) bool {
			a = strings.ToLower(a)
			return strings.HasPrefix(a, "sftp://") || strings.HasPrefix(a, "scp://")
		})
	}
	if sub, ok := sshSubcommands[name]; ok {
		pos := " " + strings.Join(scanArgs(args, "").pos, " ") + " "
		return slices.ContainsFunc(sub, func(s string) bool { return strings.Contains(pos, " "+s+" ") })
	}
	return sshPrograms[path.Base(name)]
}

// sshSubcommands open a shell on another machine with a tool that also does
// other things.
var sshSubcommands = map[string][]string{"tailscale": {"ssh"}, "tsh": {"ssh", "scp"}, "vagrant": {"ssh"}, "fly": {"ssh"}, "flyctl": {"ssh"}, "az": {"ssh"},
	"gcloud": {"compute ssh", "compute scp"}, "gh": {"codespace ssh", "cs ssh", "codespace cp", "cs cp"}, "doctl": {"compute ssh"}, "hcloud": {"server ssh"},
	"aws": {"ssm start-session"}}

var sshPrograms = map[string]bool{"sftp": true, "mosh": true, "mosh-client": true, "telnet": true, "ssh-copy-id": true, "ssh-keyscan": true, "sshpass": true, "autossh": true,
	"sshfs": true, "pssh": true, "parallel-ssh": true, "pscp": true, "pdsh": true, "slogin": true, "rsh": true, "rlogin": true, "ansible": true,
	"ansible-playbook": true, "ansible-console": true, "virsh": true, "ipmitool": true, "clush": true, "fab": true}
