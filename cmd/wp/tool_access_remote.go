package main

import (
	"net"
	"os"
	"path"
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
// guard would read them. So this is a list of what is known to be plain, and
// everything else stays the guard's to refuse.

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
			if c.Cut || setsClientEnv(c.Words) {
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

// reClientEnv is a variable ssh, rsync, or git takes a program or settings from.
var reClientEnv = lazyre.New(`^(?:RSYNC_|SSH_|GIT_SSH|DISPLAY\b)`)

var reClientEnvDefault = lazyre.New(`\$\{(?:RSYNC_|SSH_|GIT_SSH|DISPLAY\b)\w*:?=`)

func setsClientEnv(words []string) bool {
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

const (
	// sshValShort and scpValShort are the options of ssh and scp that take a value.
	sshValShort = "BbcDEeFIiJLlmOoPpQRSWw"
	scpValShort = "cDFiJloPSX"
	// The options that only say how to connect or what to print. Not those that
	// forward to the other machine (-A, -L, -R, -D, -W, -X), run or load
	// something here (-I, -S, -F, scp's -D) or write a file here (-E).
	sshPlainShort   = "46BCJPTabcefiklmnopqstvxy"
	scpPlainShort   = "346BCJOPTcilopqrsv"
	rsyncValShort   = "efBMT@"
	rsyncPlainShort = "0468BCDEHIJKLNOPRSUWXabcdeghiklmnopqrstuvxyz"
)

var (
	// sshPlainOptions are the -o settings that only say how to connect.
	sshPlainOptions = []string{"batchmode", "connecttimeout", "connectionattempts", "serveraliveinterval", "serveralivecountmax", "stricthostkeychecking",
		"loglevel", "user", "port", "compression", "requesttty", "identitiesonly", "preferredauthentications", "passwordauthentication", "addressfamily",
		"numberofpasswordprompts", "tcpkeepalive", "clearallforwardings", "hostkeyalias", "kbdinteractiveauthentication", "pubkeyauthentication"}
	// rsyncValLong are rsync's options that take a value.
	rsyncValLong = []string{"--rsh", "--exclude", "--include", "--filter", "--port", "--bwlimit", "--timeout", "--contimeout", "--chmod", "--chown", "--max-size",
		"--min-size", "--info", "--debug", "--log-file", "--log-file-format", "--log-format", "--out-format", "--suffix", "--backup-dir", "--partial-dir", "--temp-dir",
		"--compare-dest", "--copy-dest", "--link-dest", "--exclude-from", "--include-from", "--files-from", "--password-file", "--rsync-path", "--modify-window",
		"--block-size", "--compress-level", "--compress-choice", "--zc", "--zl", "--checksum-choice", "--cc", "--checksum-seed", "--skip-compress", "--max-delete",
		"--max-alloc", "--stop-after", "--stop-at", "--usermap", "--groupmap", "--iconv", "--address", "--sockopts", "--remote-option", "--early-input", "--protocol",
		"--write-batch", "--only-write-batch", "--read-batch", "--copy-as", "--outbuf"}
	rsyncPlainLong = []string{"--rsh", "--exclude", "--include", "--port", "--bwlimit", "--timeout", "--contimeout", "--chmod", "--chown", "--max-size", "--min-size",
		"--info", "--out-format", "--max-delete", "--compress-level", "--modify-window",
		"--archive", "--verbose", "--compress", "--recursive", "--dry-run", "--delete", "--delete-after", "--delete-before", "--delete-during", "--delete-excluded",
		"--checksum", "--update", "--progress", "--stats", "--human-readable", "--times", "--perms", "--links", "--itemize-changes", "--ignore-existing", "--existing",
		"--size-only", "--partial", "--quiet", "--list-only", "--one-file-system", "--no-owner", "--no-group", "--no-perms", "--omit-dir-times", "--mkpath"}
)

// literal: the shell hands w on as it is written. A brace or a $ may be a
// quoted one, but which can't be told here.
func literal(w string, open bool) bool {
	return !open && !strings.ContainsAny(w, "$`{}")
}

// plainOptions: opts are only options of plain, each written out.
func plainOptions(opts []string, open []bool, valShort, plain string) (argScan, bool) {
	sc := scanArgs(opts, valShort)
	for i, o := range opts {
		if !literal(o, open[i]) || strings.ContainsAny(o, "*?[") {
			return sc, false
		}
	}
	for f := range sc.flags {
		if strings.HasPrefix(f, "--") || !strings.Contains(plain, f[1:]) {
			return sc, false
		}
	}
	for _, o := range sc.val["-o"] {
		if i := strings.IndexAny(o, "= \t"); i < 0 || !slices.Contains(sshPlainOptions, strings.ToLower(o[:i])) {
			return sc, false
		}
	}
	return sc, true
}

func (g *guard) plainSSH(args []string, open []bool) bool {
	at, opts, rest := sshDestination(args)
	ended := rest > 0 && args[rest-1] == "--" && !slices.Contains(opts, rest-1)
	if at < 0 || open[at] || !g.otherMachine(args[at]) {
		return false
	}
	// The first word after the machine could still turn out to be an option.
	if rest < len(args) && !ended && (args[rest] == "" || strings.ContainsAny(args[rest][:1], "$`{*?[-@!+")) {
		return false
	}
	var words []string
	var wordsOpen []bool
	for _, i := range opts {
		words, wordsOpen = append(words, args[i]), append(wordsOpen, open[i])
	}
	sc, ok := plainOptions(words, wordsOpen, sshValShort, sshPlainShort)
	return ok && g.plainJump(sc)
}

// plainJump: the machines -J goes through are other ones.
func (g *guard) plainJump(sc argScan) bool {
	for _, v := range sc.val["-J"] {
		for _, h := range strings.Split(v, ",") {
			if !g.otherMachine(h) {
				return false
			}
		}
	}
	return true
}

func (g *guard) plainSCP(args []string, open []bool) bool {
	// scp takes no option after the first file.
	n := 0
	for n < len(args) && strings.HasPrefix(args[n], "-") {
		if j := strings.IndexAny(args[n][1:], scpValShort); j >= 0 && j == len(args[n])-2 {
			n++
		}
		n++
	}
	if n > len(args) {
		return false
	}
	sc, ok := plainOptions(args[:n], open[:n], scpValShort, scpPlainShort)
	return ok && g.plainJump(sc) && g.plainCopy(args[n:], open[n:])
}

func (g *guard) plainRsync(args []string, open []bool) bool {
	var places []string
	var placesOpen []bool
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return false
		}
		if !strings.HasPrefix(a, "-") {
			places, placesOpen = append(places, a), append(placesOpen, open[i])
			continue
		}
		// After its =, what a brace or a glob makes is still this option.
		opt, val, has := strings.Cut(a, "=")
		if open[i] || !literal(opt, false) || strings.ContainsAny(opt, "*?[") || strings.ContainsAny(val, "$`") {
			return false
		}
		if strings.HasPrefix(a, "--") {
			if !slices.Contains(rsyncPlainLong, opt) {
				return false
			}
			if !has && slices.Contains(rsyncValLong, opt) {
				if i++; i >= len(args) || !literal(args[i], open[i]) {
					return false
				}
				val = args[i]
			}
			if opt == "--rsh" && !g.plainShellOption(val) {
				return false
			}
			continue
		}
		for j := 1; j < len(a); j++ {
			if !strings.Contains(rsyncPlainShort, a[j:j+1]) {
				return false
			}
			if !strings.Contains(rsyncValShort, a[j:j+1]) {
				continue
			}
			val = a[j+1:]
			if val == "" {
				if i++; i >= len(args) || !literal(args[i], open[i]) {
					return false
				}
				val = args[i]
			}
			if a[j] == 'e' && !g.plainShellOption(strings.TrimPrefix(val, "=")) {
				return false
			}
			break
		}
	}
	return g.plainCopy(places, placesOpen)
}

// plainShellOption: rsync's -e is ssh and options of it.
func (g *guard) plainShellOption(v string) bool {
	words := strings.Fields(v)
	if len(words) == 0 || words[0] != "ssh" || strings.ContainsAny(v, `'"\`) {
		return false
	}
	if at, _, _ := sshDestination(words[1:]); at >= 0 {
		return false
	}
	sc, ok := plainOptions(words[1:], make([]bool, len(words)-1), sshValShort, sshPlainShort)
	return ok && g.plainJump(sc)
}

// plainCopy: each place is on another machine, or here among the files the
// session works with: its repository and the scratch directories.
func (g *guard) plainCopy(places []string, open []bool) bool {
	remote := false
	for i, p := range places {
		if host, ok := remotePlace(p); ok {
			if !g.otherMachine(host) || open[i] {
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
		if !literal(p, open[i]) || strings.HasPrefix(p, "~") && !strings.HasPrefix(p, "~/") || g.lost || g.pathHit(dir) != nil {
			return false
		}
	}
	return remote && len(places) > 1
}

// sshDestination finds the machine in ssh's arguments (-1 when there is none),
// the options, which ssh also takes after the machine, and where what it runs
// there starts.
func sshDestination(args []string) (at int, opts []int, rest int) {
	at = -1
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			if at >= 0 {
				return at, opts, i + 1
			}
		case !strings.HasPrefix(a, "-") || a == "-":
			if at >= 0 {
				return at, opts, i
			}
			at = i
		default:
			opts = append(opts, i)
			if j := strings.IndexAny(a[1:], sshValShort); j >= 0 && j == len(a)-2 && i+1 < len(args) {
				i++
				opts = append(opts, i)
			}
		}
	}
	return at, opts, len(args)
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

// reachesOut: name with args is one of the many ways to SSH or a console on
// another machine.
func (g *guard) reachesOut(name string, args []string) bool {
	if len(args) == 0 && !g.fed {
		return false // no machine named: ssh) in a case, or a list of names
	}
	if len(args) == 1 && (args[0] == "--version" || args[0] == "--help" || args[0] == "-h") {
		return false
	}
	switch name {
	case "ssh":
		// Asking about this machine's client reaches nothing.
		at, opts, _ := sshDestination(args)
		if at >= 0 && !strings.HasPrefix(args[at], "ssh://") && strings.Contains(args[at], "/") && !strings.ContainsAny(args[at], "$`{") {
			return false // a path, so ssh is a word here and not a command
		}
		for i, o := range opts {
			if (i == 0 || opts[i-1] != o-1 || strings.HasPrefix(args[o], "-")) && slices.Contains([]string{"-V", "-Q", "-G"}, args[o]) {
				return false
			}
		}
		return true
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
		pos := " " + firstWords(scanArgs(args, "").pos, 4) + " "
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
