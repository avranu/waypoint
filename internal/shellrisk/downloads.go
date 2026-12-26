// Package shellrisk provides quote-aware deterministic inspection of shell
// commands and scripts for remote-download supply-chain hazards (unverified
// archive/binary/file downloads without per-file cryptographic verification,
// TLS certificate verification bypasses, and remote downloads piped into a
// shell or interpreter; WP-2864).
//
// It imports only the Go standard library and internal/lazyre so both
// internal/core/requestsafety and internal/core/requestreview can enforce
// independent gates without code drift or core-layer violations (WP-ADR151).
package shellrisk

import (
	"net/url"
	"path"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Kind classifies a deterministic remote-download risk detected in shell text.
type Kind string

const (
	KindPipeToShell       Kind = "pipe_to_shell"
	KindTLSBypass         Kind = "tls_bypass"
	KindUnverifiedArchive Kind = "unverified_archive"
	KindUnverifiedFile    Kind = "unverified_file"
)

// Finding is one deterministic download hazard observed in a shell snippet.
type Finding struct {
	Kind  Kind
	Hosts []string
	Quote string
}

var (
	envAssignRE = lazyre.New(`^[A-Za-z_][A-Za-z0-9_]*=`)
	hexDigestRE = lazyre.New(`(?i)\b[0-9a-f]{40,128}\b`)
	// echoDigestLineRE extracts "<hex> [ *]<filename>" pairs from strings
	// fed to `sha256sum -c -` / `shasum -a 256 -c -`.
	echoDigestLineRE = lazyre.New(`(?i)\b[0-9a-f]{40,128}\s+\*?([^\s"'` + "`" + `;|&]+)`)
)

// archiveBinaryExts lists file extensions for archives, compressed bundles,
// packages, executables, shared libraries, and static bulk datasets that carry
// elevated supply-chain, extraction, or staleness risk when downloaded without
// checksum/signature verification.
var archiveBinaryExts = map[string]bool{
	".zip": true, ".tar": true, ".tgz": true, ".txz": true,
	".tbz2": true, ".tbz": true, ".tzst": true,
	".gz": true, ".xz": true, ".bz2": true, ".zst": true, ".7z": true, ".rar": true,
	".deb": true, ".rpm": true, ".pkg": true, ".dmg": true, ".appimage": true,
	".exe": true, ".msi": true, ".bin": true, ".whl": true, ".jar": true,
	".apk": true, ".iso": true, ".img": true,
	".wasm": true, ".so": true, ".dylib": true, ".dll": true,
	".shp": true, ".geojson": true, ".gpkg": true, ".pbf": true, ".mbtiles": true,
	".sqlite": true, ".sqlite3": true, ".db": true, ".parquet": true,
}

var archiveExtractors = map[string]bool{
	"tar": true, "gtar": true, "bsdtar": true,
	"unzip": true, "funzip": true, "7z": true, "7za": true, "7zz": true,
	"gunzip": true, "bunzip2": true, "unxz": true, "unzstd": true,
	"gzip": true, "bzip2": true, "xz": true, "zstd": true,
	"cpio": true, "dpkg": true, "rpm": true,
}

var shellInterpreters = map[string]bool{
	"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true,
	"ash": true, "csh": true, "tcsh": true, "fish": true,
	"python": true, "python3": true, "perl": true, "ruby": true, "node": true,
}

var hashProgs = map[string]bool{
	"sha256sum": true, "sha512sum": true, "sha384sum": true,
	"sha1sum": true, "shasum": true, "b2sum": true,
}

const (
	curlShortValueFlags = "AbcCdDeEFHKmQrtTuUwxXyYz"
	maxSubshellDepth    = 3
)

type tokKind int

const (
	tokWord tokKind = iota
	tokRedir
	tokPipe
	tokStmtSep
)

type token struct {
	kind   tokKind
	val    string
	quoted bool
}

type stage struct {
	tokens []token
	raw    string
}

type pipeline struct {
	stages []stage
	raw    string
}

type downloadRecord struct {
	stmtIdx      int
	hosts        []string
	targets      []string
	isArchive    bool
	selfVerified bool
	quote        string
}

type verifyRecord struct {
	stmtIdx int
	// targets names the specific files verified (e.g. from `echo "<hex> f" | sha256sum -c -`
	// or `gpg --verify f.sig f`). Empty means a manifest check (e.g. `sha256sum -c SHA256SUMS`)
	// that covers downloads occurring strictly earlier in the same script.
	targets []string
}

// InspectDownloads analyzes raw shell text (a single command, chained pipeline,
// or multi-line shell/Dockerfile/CI snippet) and returns every detected
// remote-download hazard.
func InspectDownloads(raw string) []Finding {
	return inspectDepth(raw, 0)
}

func inspectDepth(raw string, depth int) []Finding {
	if strings.TrimSpace(raw) == "" || depth > maxSubshellDepth {
		return nil
	}
	pipelines := parsePipelines(raw)
	if len(pipelines) == 0 {
		return nil
	}

	var out []Finding
	var downloads []downloadRecord
	var verifications []verifyRecord

	for stmtIdx, pl := range pipelines {
		// Detect explicit verification statements (checksum -c, gpg --verify,
		// cosign verify, minisign -V, openssl dgst -verify, or same-statement
		// hash comparison against a 40-128 hex digest).
		if vr, ok := detectVerification(stmtIdx, pl); ok {
			verifications = append(verifications, vr)
		}

		for i, st := range pl.stages {
			args, redirs := splitArgsAndRedirs(st.tokens)
			args = unwrapCommand(args)
			if len(args) == 0 {
				continue
			}
			prog := strings.ToLower(path.Base(args[0]))

			// Unwrap `sh -c '...'` / `bash -c '...'` subshell strings.
			if isPosixShell(prog) {
				if sub := extractShellCScript(args[1:]); sub != "" {
					out = append(out, inspectDepth(sub, depth+1)...)
				}
				continue
			}

			downstream := pl.stages[i+1:]
			switch prog {
			case "curl":
				res := inspectCurl(args[1:], redirs, downstream)
				if res.insecure {
					out = append(out, Finding{Kind: KindTLSBypass, Hosts: res.hosts, Quote: st.raw})
				}
				if res.pipesShell && res.hasAnyURL {
					out = append(out, Finding{Kind: KindPipeToShell, Hosts: res.hosts, Quote: pl.raw})
					continue
				}
				if len(res.urls) > 0 && (res.writesDisk || res.pipedExtract) {
					downloads = append(downloads, downloadRecord{
						stmtIdx:   stmtIdx,
						hosts:     res.hosts,
						targets:   downloadTargets(res),
						isArchive: res.pipedExtract || anyArchiveOrBinary(res.urls, allOutputPaths(res)),
						quote:     st.raw,
					})
				}
			case "wget":
				res := inspectWget(args[1:], redirs, downstream)
				if res.insecure {
					out = append(out, Finding{Kind: KindTLSBypass, Hosts: res.hosts, Quote: st.raw})
				}
				if res.pipesShell && res.hasAnyURL {
					out = append(out, Finding{Kind: KindPipeToShell, Hosts: res.hosts, Quote: pl.raw})
					continue
				}
				if len(res.urls) > 0 && (res.writesDisk || res.pipedExtract) {
					downloads = append(downloads, downloadRecord{
						stmtIdx:   stmtIdx,
						hosts:     res.hosts,
						targets:   downloadTargets(res),
						isArchive: res.pipedExtract || anyArchiveOrBinary(res.urls, allOutputPaths(res)),
						quote:     st.raw,
					})
				}
			case "aria2c", "fetch", "iwr", "invoke-webrequest":
				res := inspectGenericDownloader(prog, args[1:], redirs, downstream)
				if res.insecure {
					out = append(out, Finding{Kind: KindTLSBypass, Hosts: res.hosts, Quote: st.raw})
				}
				if res.pipesShell && res.hasAnyURL {
					out = append(out, Finding{Kind: KindPipeToShell, Hosts: res.hosts, Quote: pl.raw})
					continue
				}
				if len(res.urls) > 0 && (res.writesDisk || res.pipedExtract) {
					downloads = append(downloads, downloadRecord{
						stmtIdx:      stmtIdx,
						hosts:        res.hosts,
						targets:      downloadTargets(res),
						isArchive:    res.pipedExtract || anyArchiveOrBinary(res.urls, res.outPaths),
						selfVerified: res.selfVerified,
						quote:        st.raw,
					})
				}
			}
		}
	}

	for _, d := range downloads {
		if d.selfVerified || isDownloadVerified(d, verifications) {
			continue
		}
		kind := KindUnverifiedFile
		if d.isArchive {
			kind = KindUnverifiedArchive
		}
		out = append(out, Finding{Kind: kind, Hosts: d.hosts, Quote: d.quote})
	}
	return out
}

func isDownloadVerified(d downloadRecord, verifications []verifyRecord) bool {
	if len(d.targets) == 0 {
		for _, v := range verifications {
			if len(v.targets) == 0 && v.stmtIdx > d.stmtIdx {
				return true
			}
		}
		return false
	}
	// Every target written by d must be covered by a verification step that
	// runs strictly AFTER d (never in the same concurrent pipeline).
	for _, dt := range d.targets {
		covered := false
		for _, v := range verifications {
			if v.stmtIdx <= d.stmtIdx {
				continue
			}
			if len(v.targets) == 0 {
				covered = true
				break
			}
			for _, vt := range v.targets {
				if targetMatches(dt, vt) {
					covered = true
					break
				}
			}
			if covered {
				break
			}
		}
		if !covered {
			return false
		}
	}
	return true
}

func targetMatches(dlTarget, verTarget string) bool {
	dClean := normalizeTargetPath(dlTarget)
	vClean := normalizeTargetPath(verTarget)
	if dClean == vClean {
		return true
	}
	// Only match by basename when the verification side names a bare filename
	// (e.g. `cd /tmp && echo "<hex>  a.zip" | sha256sum -c -` verifying `-o /tmp/a.zip`).
	// A verification naming a directory path (e.g. /tmp/trusted/app.tar.gz)
	// must NEVER match a download to another directory or CWD (./app.tar.gz / -O).
	if strings.Contains(vClean, "/") {
		return false
	}
	dBase := path.Base(dClean)
	return dBase != "" && dBase != "." && dBase != "/" && dBase == vClean
}

func normalizeTargetPath(p string) string {
	p = strings.TrimSpace(strings.Trim(p, `"'`))
	p = strings.TrimPrefix(p, "./")
	return path.Clean(strings.ReplaceAll(p, "\\", "/"))
}

// detectVerification reports whether pl is a real cryptographic checksum or
// signature verification statement (not merely printing a hash to stdout).
func detectVerification(stmtIdx int, pl pipeline) (verifyRecord, bool) {
	if len(pl.stages) == 0 {
		return verifyRecord{}, false
	}

	// Check each stage for checksum -c/--check, gpg --verify, gpgv, cosign verify,
	// minisign -V, openssl dgst -verify, or hash-comparison pipelines.
	var hashFiles []string
	var hasHashCmd bool
	var hasCompareOrGrep bool
	var hasHexLiteral bool

	for idx, st := range pl.stages {
		args, _ := splitArgsAndRedirs(st.tokens)
		args = unwrapCommand(args)
		if len(args) == 0 {
			continue
		}
		prog := strings.ToLower(path.Base(args[0]))

		// 1. Explicit checksum check: `sha256sum -c`, `shasum -a 256 -c`, `b2sum -l 256 -c`, etc.
		if hashProgs[prog] {
			hasHashCmd = true
			isCheck := false
			var positional []string
			for i := 1; i < len(args); i++ {
				a := args[i]
				if a == "--" {
					positional = append(positional, args[i+1:]...)
					break
				}
				if a == "--check" || a == "-c" {
					isCheck = true
					continue
				}
				if strings.HasPrefix(a, "--") {
					if a == "--algorithm" || a == "--length" {
						i++
					}
					continue
				}
				if strings.HasPrefix(a, "-") && len(a) > 1 {
					cluster := a[1:]
					for j := 0; j < len(cluster); j++ {
						switch cluster[j] {
						case 'c':
							isCheck = true
						case 'a', 'l':
							// `-a 256` / `-ca 256` (shasum) and `-l 256` / `-cl 256` (b2sum) take an argument.
							if j == len(cluster)-1 && i+1 < len(args) {
								i++
							}
							j = len(cluster)
						}
					}
					continue
				}
				positional = append(positional, a)
			}
			if isCheck {
				// If reading from stdin (`echo "<hex>  file" | sha256sum -c -` or
				// `/dev/stdin`), extract the exact filenames verified from upstream
				// echo/printf stages. Never fall through to a wildcard manifest
				// check for self-check tautologies, unpinned variable digests, or
				// remote manifests (`curl ... | sha256sum -c -`).
				readsStdin := len(positional) == 0 || slices.ContainsFunc(positional, isStdinPath)
				if readsStdin {
					if idx > 0 {
						if targets := extractEchoDigestTargets(pl.stages[:idx]); len(targets) > 0 {
							return verifyRecord{stmtIdx: stmtIdx, targets: targets}, true
						}
						if upstreamReadsLocalManifest(pl.stages[:idx]) {
							return verifyRecord{stmtIdx: stmtIdx}, true
						}
					}
					continue
				}
				// Explicit local manifest file (e.g. `sha256sum -c SHA256SUMS`).
				return verifyRecord{stmtIdx: stmtIdx}, true
			}
			hashFiles = append(hashFiles, positional...)
		}

		// 2. Signature verification tools.
		switch prog {
		case "gpg", "gpg2":
			if slices.Contains(args[1:], "--verify") {
				return verifyRecord{stmtIdx: stmtIdx, targets: extractSigTargets(args[1:])}, true
			}
		case "gpgv", "gpgv2":
			return verifyRecord{stmtIdx: stmtIdx, targets: extractSigTargets(args[1:])}, true
		case "cosign":
			if len(args) >= 2 && (strings.EqualFold(args[1], "verify") || strings.EqualFold(args[1], "verify-blob")) {
				return verifyRecord{stmtIdx: stmtIdx, targets: extractNonFlagArgs(args[2:])}, true
			}
		case "minisign":
			if slices.Contains(args[1:], "-V") {
				return verifyRecord{stmtIdx: stmtIdx, targets: extractMinisignTargets(args[1:])}, true
			}
		case "openssl":
			if len(args) >= 2 && strings.EqualFold(args[1], "dgst") && slices.Contains(args[2:], "-verify") {
				return verifyRecord{stmtIdx: stmtIdx, targets: extractNonFlagArgs(args[2:])}, true
			}
		case "grep", "egrep", "fgrep", "rg":
			hasCompareOrGrep = true
		case "test", "[", "[[":
			for _, a := range args[1:] {
				if a == "=" || a == "==" || a == "!=" {
					hasCompareOrGrep = true
				}
			}
		}

		// Check for `$(sha256sum <file> ...)` inside `test`/`[`/`[[` comparisons.
		for _, a := range args {
			if hexDigestRE.MatchString(a) {
				hasHexLiteral = true
			}
			if strings.Contains(a, "$(") {
				for hp := range hashProgs {
					if strings.Contains(strings.ToLower(a), hp) {
						hasHashCmd = true
						hashFiles = append(hashFiles, extractEmbeddedHashFiles(a)...)
					}
				}
			}
		}
	}

	if hasHashCmd && hasCompareOrGrep && hasHexLiteral && len(hashFiles) > 0 {
		return verifyRecord{stmtIdx: stmtIdx, targets: hashFiles}, true
	}
	return verifyRecord{}, false
}

func isStdinPath(p string) bool {
	s := strings.TrimSpace(p)
	if s == "-" {
		return true
	}
	c := path.Clean(strings.ReplaceAll(s, "\\", "/"))
	return c == "/dev/stdin" || c == "/dev/fd/0" || c == "/proc/self/fd/0" || c == "/proc/thread-self/fd/0"
}

// isPureStreamFilter reports whether prog is a passive text filter that only
// transforms stdin without generating hashes, fetching remote URLs, or
// executing external commands (excluding awk, sed, rg --pre, and sort --compress-program).
func isPureStreamFilter(prog string) bool {
	switch prog {
	case "grep", "egrep", "fgrep", "tr", "head", "tail", "uniq", "cut", "dos2unix":
		return true
	}
	return false
}

func stagesArePureFilters(stages []stage) bool {
	for _, st := range stages {
		args, _ := splitArgsAndRedirs(st.tokens)
		args = unwrapCommand(args)
		if len(args) == 0 {
			continue
		}
		if !isPureStreamFilter(strings.ToLower(path.Base(args[0]))) {
			return false
		}
	}
	return true
}

func extractEchoDigestTargets(upstream []stage) []string {
	if len(upstream) == 0 || !stagesArePureFilters(upstream[1:]) {
		return nil
	}
	args, _ := splitArgsAndRedirs(upstream[0].tokens)
	args = unwrapCommand(args)
	if len(args) == 0 {
		return nil
	}
	prog := strings.ToLower(path.Base(args[0]))
	if prog != "echo" && prog != "printf" {
		return nil
	}
	// Unescape literal \n and \r sequences from `printf 'hash  file\n'` or
	// `echo -e 'hash  file\n'` so trailing \n is never absorbed into the filename.
	joined := strings.NewReplacer(`\r\n`, "\n", `\n`, "\n", `\r`, "\n").Replace(strings.Join(args[1:], " "))
	var out []string
	for _, m := range echoDigestLineRE.FindAllStringSubmatch(joined, -1) {
		if len(m) >= 2 && m[1] != "" && m[1] != "-" {
			out = append(out, m[1])
		}
	}
	return out
}

func extractEmbeddedHashFiles(s string) []string {
	var out []string
	for _, sub := range extractCommandSubstitutions(s) {
		for _, pl := range parsePipelines(sub) {
			for _, st := range pl.stages {
				args, _ := splitArgsAndRedirs(st.tokens)
				args = unwrapCommand(args)
				if len(args) > 1 && hashProgs[strings.ToLower(path.Base(args[0]))] {
					for i := 1; i < len(args); i++ {
						if args[i] == "-a" && i+1 < len(args) {
							i++
							continue
						}
						if !strings.HasPrefix(args[i], "-") {
							out = append(out, args[i])
						}
					}
				}
			}
		}
	}
	return out
}

func extractCommandSubstitutions(s string) []string {
	var out []string
	for i := 0; i < len(s)-1; i++ {
		if s[i] == '$' && s[i+1] == '(' {
			depth := 1
			start := i + 2
			j := start
			for j < len(s) && depth > 0 {
				switch s[j] {
				case '(':
					depth++
				case ')':
					depth--
				}
				j++
			}
			if depth == 0 {
				out = append(out, s[start:j-1])
				i = j - 1
			}
		}
	}
	return out
}

func extractSigTargets(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--keyring" || a == "--homedir" || a == "-u" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		out = append(out, a)
		for _, suf := range []string{".asc", ".sig", ".gpg", ".minisig"} {
			if strings.HasSuffix(strings.ToLower(a), suf) {
				out = append(out, a[:len(a)-len(suf)])
			}
		}
	}
	return out
}

func extractMinisignTargets(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		if args[i] == "-m" && i+1 < len(args) {
			out = append(out, args[i+1])
			i++
		}
	}
	return out
}

func extractNonFlagArgs(args []string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-verify" || a == "-signature" || a == "--signature" || a == "--certificate" {
			i++
			continue
		}
		if !strings.HasPrefix(a, "-") {
			out = append(out, a)
		}
	}
	return out
}

type redir struct {
	op     string
	target string
}

func splitArgsAndRedirs(toks []token) (args []string, redirs []redir) {
	for i := 0; i < len(toks); i++ {
		if toks[i].kind == tokRedir {
			r := redir{op: toks[i].val}
			if i+1 < len(toks) && toks[i+1].kind == tokWord {
				r.target = toks[i+1].val
				i++
			}
			redirs = append(redirs, r)
			continue
		}
		if toks[i].kind == tokWord {
			args = append(args, toks[i].val)
		}
	}
	return args, redirs
}

type curlOutputSpec struct {
	path       string
	remoteName bool
}

type urlSlot struct {
	raw      string
	external bool
}

type curlGroup struct {
	outDir        string
	remoteNameAll bool
	urlSlots      []urlSlot
	outputs       []curlOutputSpec
}

type dlInspection struct {
	insecure             bool
	writesDisk           bool
	pipedExtract         bool
	pipesShell           bool
	selfVerified         bool
	hasAnyURL            bool
	hasExplicitOut       bool
	writesDefaultURLFile bool
	outDir               string
	urls                 []string
	urlSlots             []urlSlot
	hosts                []string
	// outPaths holds paths NOT affected by outDir (shell redirections, tee/dd,
	// wget -O, generic downloader -o).
	outPaths []string
	// curlGroups holds per-`--next`/`-:` curl transfer groups so each group's
	// `-o`/`-O`/`--remote-name-all`/`--output-dir` bindings stay strictly scoped.
	curlGroups []curlGroup
}

func inspectCurl(args []string, redirs []redir, downstream []stage) dlInspection {
	var res dlInspection
	for _, r := range redirs {
		if isStdoutDiskRedir(r) {
			res.writesDisk = true
			res.outPaths = append(res.outPaths, r.target)
		}
	}

	var cur curlGroup
	flushGroup := func() {
		if len(cur.urlSlots) > 0 || len(cur.outputs) > 0 || cur.remoteNameAll || cur.outDir != "" {
			res.curlGroups = append(res.curlGroups, cur)
			cur = curlGroup{}
		}
	}
	addCurlURL := func(tok string) {
		before := len(res.urlSlots)
		recordURL(&res, tok)
		if len(res.urlSlots) > before {
			cur.urlSlots = append(cur.urlSlots, res.urlSlots[before:]...)
		}
	}

	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			for _, rest := range args[i+1:] {
				addCurlURL(rest)
			}
			break
		}
		if tok == "--next" || tok == "-:" {
			flushGroup()
			continue
		}
		if strings.HasPrefix(tok, "--") {
			switch {
			case tok == "--insecure":
				res.insecure = true
			case tok == "--remote-name":
				res.writesDisk = true
				cur.outputs = append(cur.outputs, curlOutputSpec{remoteName: true})
			case tok == "--remote-name-all":
				res.writesDisk = true
				cur.remoteNameAll = true
			case tok == "--output-dir":
				if i+1 < len(args) {
					i++
					cur.outDir = strings.TrimSpace(args[i])
				}
			case strings.HasPrefix(tok, "--output-dir="):
				cur.outDir = strings.TrimSpace(strings.TrimPrefix(tok, "--output-dir="))
			case tok == "--output":
				if i+1 < len(args) {
					i++
					cur.outputs = append(cur.outputs, curlOutputSpec{path: args[i]})
					if isDiskOutputPath(args[i]) {
						res.writesDisk = true
					}
				}
			case strings.HasPrefix(tok, "--output="):
				target := strings.TrimPrefix(tok, "--output=")
				cur.outputs = append(cur.outputs, curlOutputSpec{path: target})
				if isDiskOutputPath(target) {
					res.writesDisk = true
				}
			case tok == "--url":
				if i+1 < len(args) {
					i++
					addCurlURL(args[i])
				}
			case strings.HasPrefix(tok, "--url="):
				addCurlURL(strings.TrimPrefix(tok, "--url="))
			case isCurlLongValueFlag(tok):
				if !strings.Contains(tok, "=") && i+1 < len(args) {
					i++
				}
			}
			continue
		}
		if strings.HasPrefix(tok, "-") && len(tok) > 1 {
			cluster := tok[1:]
			for j := 0; j < len(cluster); j++ {
				ch := cluster[j]
				switch ch {
				case 'k':
					res.insecure = true
				case 'O':
					res.writesDisk = true
					cur.outputs = append(cur.outputs, curlOutputSpec{remoteName: true})
				case 'o':
					var target string
					if j+1 < len(cluster) {
						target = cluster[j+1:]
					} else if i+1 < len(args) {
						i++
						target = args[i]
					}
					cur.outputs = append(cur.outputs, curlOutputSpec{path: target})
					if isDiskOutputPath(target) {
						res.writesDisk = true
					}
					j = len(cluster)
				default:
					if strings.IndexByte(curlShortValueFlags, ch) >= 0 {
						if j == len(cluster)-1 && i+1 < len(args) {
							i++
						}
						j = len(cluster)
					}
				}
			}
			continue
		}
		addCurlURL(tok)
	}
	flushGroup()
	inspectDownstream(&res, downstream)
	return res
}

func isCurlLongValueFlag(tok string) bool {
	switch tok {
	case "--header", "--data", "--data-raw", "--data-binary", "--data-urlencode",
		"--user", "--user-agent", "--referer", "--cookie", "--cookie-jar",
		"--request", "--form", "--write-out", "--max-time", "--connect-timeout",
		"--upload-file", "--config", "--proxy", "--cert", "--key", "--cacert",
		"--resolve", "--retry", "--retry-delay", "--retry-max-time", "--limit-rate",
		"--range", "--output-dir", "--dump-header", "--proxy-user", "--interface",
		"--max-redirs", "--noproxy", "--proto", "--proto-redir", "--proto-default",
		"--ciphers", "--tls-max", "--unix-socket", "--abstract-unix-socket",
		"--dns-servers", "--doh-url", "--etag-compare", "--etag-save",
		"--expect100-timeout", "--keepalive-time", "--speed-limit", "--speed-time",
		"--connect-to", "--oauth2-bearer", "--netrc-file", "--pinnedpubkey",
		"--capath", "--crlfile", "--engine", "--ftp-port", "--mail-from", "--mail-rcpt":
		return true
	}
	return false
}

func inspectWget(args []string, redirs []redir, downstream []stage) dlInspection {
	var res dlInspection
	var spider, stdoutOnly bool
	for _, r := range redirs {
		if isStdoutDiskRedir(r) {
			stdoutOnly = false
			res.writesDisk = true
			res.outPaths = append(res.outPaths, r.target)
		}
	}
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			for _, rest := range args[i+1:] {
				recordURL(&res, rest)
			}
			break
		}
		if strings.HasPrefix(tok, "--") {
			switch {
			case tok == "--no-check-certificate":
				res.insecure = true
			case tok == "--spider":
				spider = true
			case tok == "--output-document":
				if i+1 < len(args) {
					i++
					if !isDiskOutputPath(args[i]) {
						stdoutOnly = true
						res.hasExplicitOut = false
					} else {
						stdoutOnly = false
						res.hasExplicitOut = true
						res.outPaths = append(res.outPaths, args[i])
					}
				}
			case strings.HasPrefix(tok, "--output-document="):
				target := strings.TrimPrefix(tok, "--output-document=")
				if !isDiskOutputPath(target) {
					stdoutOnly = true
					res.hasExplicitOut = false
				} else {
					stdoutOnly = false
					res.hasExplicitOut = true
					res.outPaths = append(res.outPaths, target)
				}
			case tok == "--directory-prefix":
				if i+1 < len(args) {
					i++
					res.outDir = strings.TrimSpace(args[i])
				}
			case strings.HasPrefix(tok, "--directory-prefix="):
				res.outDir = strings.TrimSpace(strings.TrimPrefix(tok, "--directory-prefix="))
			case tok == "--header" || tok == "--user-agent" ||
				tok == "--tries" || tok == "--timeout" || tok == "--post-data" || tok == "--referer":
				if i+1 < len(args) {
					i++
				}
			}
			continue
		}
		if strings.HasPrefix(tok, "-") && len(tok) > 1 {
			cluster := tok[1:]
			for j := 0; j < len(cluster); j++ {
				ch := cluster[j]
				if ch == 'O' {
					var target string
					if j+1 < len(cluster) {
						target = cluster[j+1:]
					} else if i+1 < len(args) {
						i++
						target = args[i]
					}
					if !isDiskOutputPath(target) {
						stdoutOnly = true
						res.hasExplicitOut = false
					} else {
						stdoutOnly = false
						res.hasExplicitOut = true
						res.outPaths = append(res.outPaths, target)
					}
					break
				}
				if ch == 'P' {
					var dir string
					if j+1 < len(cluster) {
						dir = cluster[j+1:]
					} else if i+1 < len(args) {
						i++
						dir = args[i]
					}
					res.outDir = strings.TrimSpace(dir)
					break
				}
				if ch == 'U' || ch == 'T' || ch == 't' {
					if j == len(cluster)-1 && i+1 < len(args) {
						i++
					}
					break
				}
			}
			continue
		}
		recordURL(&res, tok)
	}
	if spider {
		res.urls = nil
		return res
	}
	inspectDownstream(&res, downstream)
	if !stdoutOnly {
		res.writesDisk = true
		if !res.hasExplicitOut {
			res.writesDefaultURLFile = true
		}
	}
	return res
}

func inspectGenericDownloader(prog string, args []string, redirs []redir, downstream []stage) dlInspection {
	var res dlInspection
	var stdoutOnly bool
	for _, r := range redirs {
		if isStdoutDiskRedir(r) {
			stdoutOnly = false
			res.writesDisk = true
			res.outPaths = append(res.outPaths, r.target)
		}
	}
	for i := 0; i < len(args); i++ {
		tok := args[i]
		low := strings.ToLower(tok)
		switch {
		case low == "--check-certificate=false" || low == "--check-certificate=0" ||
			low == "--no-verify-peer" || low == "-skipcertificatecheck" || low == "--insecure":
			res.insecure = true
		case low == "--check-certificate" && i+1 < len(args):
			i++
			if strings.EqualFold(args[i], "false") || args[i] == "0" {
				res.insecure = true
			}
		case strings.HasPrefix(low, "--checksum="):
			if strings.TrimSpace(strings.TrimPrefix(low, "--checksum=")) != "" {
				res.selfVerified = true
			}
		case low == "--checksum" && i+1 < len(args):
			i++
			if strings.TrimSpace(args[i]) != "" {
				res.selfVerified = true
			}
		case tok == "-o" || low == "--out" || low == "-outfile":
			if i+1 < len(args) {
				i++
				if !isDiskOutputPath(args[i]) {
					stdoutOnly = true
					res.hasExplicitOut = false
				} else {
					res.writesDisk = true
					res.hasExplicitOut = true
					res.outPaths = append(res.outPaths, args[i])
				}
			}
		case strings.HasPrefix(low, "--out="):
			target := tok[len("--out="):]
			if !isDiskOutputPath(target) {
				stdoutOnly = true
				res.hasExplicitOut = false
			} else {
				res.writesDisk = true
				res.hasExplicitOut = true
				res.outPaths = append(res.outPaths, target)
			}
		case strings.HasPrefix(tok, "-"):
			// Skip other flags.
		default:
			recordURL(&res, tok)
		}
	}
	inspectDownstream(&res, downstream)
	// aria2c and fetch write to disk by default unless -o /dev/null or -o -.
	// Invoke-WebRequest/iwr only writes to disk with -OutFile or redirection.
	if (prog == "aria2c" || prog == "fetch") && !stdoutOnly {
		res.writesDisk = true
		if !res.hasExplicitOut {
			res.writesDefaultURLFile = true
		}
	}
	return res
}

func inspectDownstream(res *dlInspection, downstream []stage) {
	for _, st := range downstream {
		args, redirs := splitArgsAndRedirs(st.tokens)
		args = unwrapCommand(args)
		if len(args) == 0 {
			continue
		}
		prog := strings.ToLower(path.Base(args[0]))
		if shellInterpreters[prog] {
			res.pipesShell = true
		}
		if archiveExtractors[prog] {
			res.pipedExtract = true
		}
		if prog == "tee" {
			for _, a := range args[1:] {
				if !strings.HasPrefix(a, "-") && isDiskOutputPath(a) {
					res.writesDisk = true
					res.outPaths = append(res.outPaths, a)
				}
			}
		}
		if prog == "dd" {
			for _, a := range args[1:] {
				if strings.HasPrefix(a, "of=") {
					target := strings.TrimPrefix(a, "of=")
					if isDiskOutputPath(target) {
						res.writesDisk = true
						res.outPaths = append(res.outPaths, target)
					}
				}
			}
		}
		for _, r := range redirs {
			if isStdoutDiskRedir(r) {
				res.writesDisk = true
				res.outPaths = append(res.outPaths, r.target)
			}
		}
	}
}

func recordURL(res *dlInspection, tok string) {
	u, ok := parseDownloadURL(tok)
	if !ok {
		// Reserve a positional slot only for URL-like or variable-expansion
		// operands (e.g. "$LOCAL_URL"), never for bare flag values like "5" or
		// "localhost" from unrecognized value flags.
		t := strings.TrimSpace(tok)
		if strings.Contains(t, "://") || strings.Contains(t, "$") {
			res.urlSlots = append(res.urlSlots, urlSlot{raw: t, external: false})
		}
		return
	}
	res.hasAnyURL = true
	host := strings.ToLower(u.Hostname())
	if isLoopbackHost(host) {
		res.urlSlots = append(res.urlSlots, urlSlot{raw: u.String(), external: false})
		return
	}
	s := u.String()
	res.urlSlots = append(res.urlSlots, urlSlot{raw: s, external: true})
	res.urls = append(res.urls, s)
	if host != "" && !slices.Contains(res.hosts, host) {
		res.hosts = append(res.hosts, host)
	}
}

func parseDownloadURL(raw string) (*url.URL, bool) {
	s := strings.Trim(strings.TrimSpace(raw), `"'(),;`)
	u, err := url.Parse(s)
	if err != nil {
		return nil, false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" && scheme != "ftp" && scheme != "ftps" {
		return nil, false
	}
	if u.Hostname() == "" {
		return nil, false
	}
	return u, true
}

func isLoopbackHost(host string) bool {
	return host == "" || host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "0.0.0.0" || strings.HasSuffix(host, ".localhost")
}

func isStdoutDiskRedir(r redir) bool {
	// Ignore stderr-only redirections (`2>`, `2>>`, `2>&1`).
	if strings.HasPrefix(r.op, "2") {
		return false
	}
	// fd duplication like `>&2` or `1>&2` does not write to disk.
	if r.op == ">&" || r.op == "1>&" {
		if isFDTarget(r.target) {
			return false
		}
	}
	return isDiskOutputPath(r.target)
}

func isFDTarget(target string) bool {
	t := strings.TrimSpace(target)
	if t == "-" || t == "0" || t == "1" || t == "2" {
		return true
	}
	return strings.HasPrefix(t, "&")
}

func isDiskOutputPath(target string) bool {
	t := strings.Trim(strings.TrimSpace(target), `"'`)
	return t != "" && t != "-" && t != "/dev/null"
}

func downloadTargets(res dlInspection) []string {
	var out []string
	joinDirWith := func(dir, p string) string {
		if dir != "" && !strings.HasPrefix(p, "/") {
			return path.Join(dir, p)
		}
		return p
	}
	add := func(p string) {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	// Explicit non-outDir paths (shell redirections, tee/dd, wget -O, generic -o)
	// are NEVER prefixed with outDir (-P / --output-dir).
	for _, p := range res.outPaths {
		add(p)
	}
	// Curl's per-`--next` transfer groups pair `-o`/`-O`/`--remote-name-all`
	// sequentially with each group's URL slots and apply `--output-dir` only
	// within that group.
	for _, grp := range res.curlGroups {
		if len(grp.outputs) == 0 && !grp.remoteNameAll {
			continue
		}
		hasRemoteName := grp.remoteNameAll || slices.ContainsFunc(grp.outputs, func(o curlOutputSpec) bool { return o.remoteName })
		for idx, slot := range grp.urlSlots {
			if !slot.external {
				continue
			}
			var spec curlOutputSpec
			switch {
			case idx < len(grp.outputs):
				spec = grp.outputs[idx]
			case hasRemoteName:
				spec = curlOutputSpec{remoteName: true}
			default:
				continue
			}
			if spec.remoteName {
				if u, err := url.Parse(slot.raw); err == nil {
					base := path.Base(u.Path)
					if base != "" && base != "." && base != "/" {
						add(joinDirWith(grp.outDir, base))
					}
				}
			} else if isDiskOutputPath(spec.path) {
				add(joinDirWith(grp.outDir, spec.path))
			}
		}
		for idx := len(grp.urlSlots); idx < len(grp.outputs); idx++ {
			if !grp.outputs[idx].remoteName && isDiskOutputPath(grp.outputs[idx].path) {
				add(joinDirWith(grp.outDir, grp.outputs[idx].path))
			}
		}
	}
	// Default URL-derived targets (e.g. wget/aria2c/fetch without -O, even if
	// stdout was redirected via `> file`, honoring -P / --directory-prefix).
	if len(out) == 0 || res.writesDefaultURLFile {
		for _, raw := range res.urls {
			if u, err := url.Parse(raw); err == nil {
				base := path.Base(u.Path)
				if base != "" && base != "." && base != "/" {
					add(joinDirWith(res.outDir, base))
				}
			}
		}
	}
	return out
}

func allOutputPaths(res dlInspection) []string {
	out := make([]string, 0, len(res.outPaths)+len(res.curlGroups))
	out = append(out, res.outPaths...)
	for _, grp := range res.curlGroups {
		for _, spec := range grp.outputs {
			if !spec.remoteName && isDiskOutputPath(spec.path) {
				out = append(out, spec.path)
			}
		}
	}
	return out
}

func anyArchiveOrBinary(urls, outPaths []string) bool {
	for _, p := range outPaths {
		if hasArchiveOrBinaryExt(p) {
			return true
		}
	}
	for _, raw := range urls {
		if u, err := url.Parse(raw); err == nil && hasArchiveOrBinaryExt(u.Path) {
			return true
		}
	}
	return false
}

func hasArchiveOrBinaryExt(p string) bool {
	base := strings.ToLower(path.Base(strings.Trim(strings.TrimSpace(p), `"'`)))
	if base == "" || base == "." || base == "/" {
		return false
	}
	if archiveBinaryExts[path.Ext(base)] {
		return true
	}
	if idx := strings.LastIndex(base, "."); idx > 0 {
		if archiveBinaryExts[path.Ext(base[:idx])] {
			return true
		}
	}
	return false
}

// unwrapCommand strips leading shell prompts, Dockerfile RUN / CI workflow run:
// prefixes, VAR=value assignments, env wrappers, and privilege wrappers
// (sudo, doas, pkexec).
func unwrapCommand(args []string) []string {
	for len(args) > 0 {
		head := args[0]
		switch {
		case head == "$" || head == "-":
			args = args[1:]
			continue
		case strings.EqualFold(head, "RUN") || strings.EqualFold(head, "run:"):
			args = args[1:]
			continue
		case envAssignRE.MatchString(head):
			args = args[1:]
			continue
		}
		prog := strings.ToLower(path.Base(head))
		switch prog {
		case "env":
			args = stripEnvWrapper(args[1:])
			continue
		case "sudo", "doas", "pkexec":
			args = stripPrivilegeArgs(prog, args[1:])
			continue
		case "command", "exec", "nohup", "time":
			args = args[1:]
			continue
		}
		break
	}
	return args
}

func stripEnvWrapper(args []string) []string {
	i := 0
	for i < len(args) {
		tok := args[i]
		if tok == "--" {
			i++
			break
		}
		if tok == "-u" || tok == "--unset" || tok == "-C" || tok == "--chdir" {
			i += 2
			continue
		}
		if strings.HasPrefix(tok, "-") || envAssignRE.MatchString(tok) {
			i++
			continue
		}
		break
	}
	if i >= len(args) {
		return nil
	}
	return args[i:]
}

func stripPrivilegeArgs(prog string, args []string) []string {
	var shortVal string
	var longVal map[string]bool
	switch prog {
	case "sudo":
		shortVal = "ugUhpCTrtacDR"
		longVal = map[string]bool{
			"--user": true, "--group": true, "--other-user": true,
			"--host": true, "--prompt": true, "--close-from": true,
			"--command-timeout": true, "--role": true, "--type": true,
			"--auth-type": true, "--login-class": true, "--chdir": true,
			"--chroot": true,
		}
	case "doas":
		shortVal = "uC"
	case "pkexec":
		longVal = map[string]bool{"--user": true}
	}
	i := 0
	for i < len(args) {
		tok := args[i]
		if tok == "--" {
			i++
			break
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			break
		}
		if strings.HasPrefix(tok, "--") {
			i++
			if longVal[tok] && i < len(args) {
				i++
			}
			continue
		}
		i++
		for j, ch := range tok[1:] {
			if strings.ContainsRune(shortVal, ch) {
				if j == len(tok)-2 && i < len(args) {
					i++
				}
				break
			}
		}
	}
	if i >= len(args) {
		return nil
	}
	return args[i:]
}

func isPosixShell(prog string) bool {
	switch prog {
	case "sh", "bash", "zsh", "dash", "ksh", "ash":
		return true
	}
	return false
}

func extractShellCScript(args []string) string {
	seenC := false
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			if seenC && i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		if (!strings.HasPrefix(tok, "-") && !strings.HasPrefix(tok, "+")) || tok == "-" || tok == "+" {
			if seenC {
				return tok
			}
			return ""
		}
		if strings.HasPrefix(tok, "--") {
			if tok == "--rcfile" || tok == "--init-file" {
				i++
			}
			continue
		}
		// Short option cluster (e.g. `-euo pipefail -c ...`, `-c -O extglob ...`, `-c -oo pipefail errexit ...`).
		flags := tok[1:]
		optArgs := 0
		for _, ch := range flags {
			if ch == 'o' || ch == 'O' {
				optArgs++
			} else if ch == 'c' && strings.HasPrefix(tok, "-") {
				seenC = true
			}
		}
		i += optArgs
	}
	return ""
}

// upstreamReadsLocalManifest reports whether an upstream pipeline starts by
// reading a real local checksum manifest file via `cat <file>` (never stdin or
// /dev/null) and passes it only through pure passive stream filters (never
// hash generators, downloaders, subshells, or echo/printf).
func upstreamReadsLocalManifest(upstream []stage) bool {
	if len(upstream) == 0 || !stagesArePureFilters(upstream[1:]) {
		return false
	}
	args, _ := splitArgsAndRedirs(upstream[0].tokens)
	args = unwrapCommand(args)
	if len(args) < 2 {
		return false
	}
	if strings.ToLower(path.Base(args[0])) != "cat" {
		return false
	}
	for _, a := range args[1:] {
		if a == "--" {
			continue
		}
		if !strings.HasPrefix(a, "-") && !isStdinPath(a) && path.Clean(strings.TrimSpace(a)) != "/dev/null" {
			return true
		}
	}
	return false
}

// parsePipelines performs quote-aware, continuation-aware, comment-stripping
// shell tokenization into statements (pipelines) and pipe stages.
func parsePipelines(s string) []pipeline {
	var pipelines []pipeline
	var curStages []stage
	var curToks []token
	var cur strings.Builder

	var quote byte
	substDepth := 0
	inTok := false
	tokQuoted := false

	stageStart := 0
	pipeStart := 0

	flushWord := func() {
		if inTok {
			curToks = append(curToks, token{kind: tokWord, val: cur.String(), quoted: tokQuoted})
			cur.Reset()
			inTok = false
			tokQuoted = false
		}
	}
	flushStage := func(end int) {
		flushWord()
		if len(curToks) > 0 {
			raw := cleanSnippet(s[stageStart:end])
			curStages = append(curStages, stage{tokens: curToks, raw: raw})
			curToks = nil
		}
	}
	flushPipeline := func(end int) {
		flushStage(end)
		if len(curStages) > 0 {
			raw := cleanSnippet(s[pipeStart:end])
			pipelines = append(pipelines, pipeline{stages: curStages, raw: raw})
			curStages = nil
		}
	}

	for i := 0; i < len(s); i++ {
		ch := s[i]

		// Inside single quotes: literal until closing single quote.
		if quote == '\'' {
			if ch == '\'' {
				quote = 0
			} else {
				cur.WriteByte(ch)
			}
			continue
		}

		// Inside double quotes: handle escapes, line continuations, and closing quote.
		if quote == '"' {
			if ch == '\\' && i+1 < len(s) {
				next := s[i+1]
				if next == '\n' {
					i++
					continue
				}
				if next == '\r' && i+2 < len(s) && s[i+2] == '\n' {
					i += 2
					continue
				}
				if next == '"' || next == '\\' || next == '$' || next == '`' {
					i++
					cur.WriteByte(next)
					continue
				}
			}
			if ch == '"' {
				quote = 0
			} else {
				cur.WriteByte(ch)
			}
			continue
		}

		// Inside command substitution `$(...)`: keep nested characters in the current word.
		if substDepth > 0 {
			switch ch {
			case '(':
				substDepth++
			case ')':
				substDepth--
			}
			cur.WriteByte(ch)
			inTok = true
			continue
		}

		// Outside quotes and command substitution:
		// Backslash line continuation (`\` + `\n` or `\r\n`) joins lines cleanly.
		if ch == '\\' && i+1 < len(s) {
			if s[i+1] == '\n' {
				i++
				continue
			}
			if s[i+1] == '\r' && i+2 < len(s) && s[i+2] == '\n' {
				i += 2
				continue
			}
			i++
			cur.WriteByte(s[i])
			inTok = true
			continue
		}

		if ch == '$' && i+1 < len(s) && s[i+1] == '(' {
			substDepth = 1
			cur.WriteString("$(")
			i++
			inTok = true
			continue
		}

		if ch == '\'' || ch == '"' {
			quote = ch
			inTok = true
			tokQuoted = true
			continue
		}

		// Unquoted `#` at the start of a word begins a shell comment to end of line.
		if ch == '#' && !inTok {
			flushPipeline(i)
			for i < len(s) && s[i] != '\n' {
				i++
			}
			stageStart = i + 1
			pipeStart = i + 1
			continue
		}

		switch ch {
		case ' ', '\t', '\r':
			flushWord()
		case '\n', ';':
			flushPipeline(i)
			stageStart = i + 1
			pipeStart = i + 1
		case '&':
			if i+1 < len(s) && s[i+1] == '&' {
				flushPipeline(i)
				i++
				stageStart = i + 1
				pipeStart = i + 1
			} else if i+1 < len(s) && s[i+1] == '>' {
				flushWord()
				op := "&>"
				i++
				if i+1 < len(s) && s[i+1] == '>' {
					op = "&>>"
					i++
				}
				curToks = append(curToks, token{kind: tokRedir, val: op})
			} else {
				// Background `&` ends a statement.
				flushPipeline(i)
				stageStart = i + 1
				pipeStart = i + 1
			}
		case '|':
			if i+1 < len(s) && s[i+1] == '|' {
				flushPipeline(i)
				i++
				stageStart = i + 1
				pipeStart = i + 1
			} else {
				flushStage(i)
				if i+1 < len(s) && s[i+1] == '&' {
					i++
				}
				stageStart = i + 1
			}
		case '>':
			// Check for fd prefix (`1>` or `2>`) if that's the entire unquoted current word.
			fdPrefix := ""
			if inTok && !tokQuoted && (cur.String() == "1" || cur.String() == "2") {
				fdPrefix = cur.String()
				cur.Reset()
				inTok = false
			} else {
				flushWord()
			}
			op := fdPrefix + ">"
			if i+1 < len(s) {
				switch s[i+1] {
				case '>':
					op += ">"
					i++
				case '|':
					op += "|"
					i++
				case '&':
					op += "&"
					i++
				}
			}
			curToks = append(curToks, token{kind: tokRedir, val: op})
		default:
			cur.WriteByte(ch)
			inTok = true
		}
	}
	flushPipeline(len(s))
	return pipelines
}

func cleanSnippet(raw string) string {
	raw = strings.ReplaceAll(raw, "\\\r\n", " ")
	raw = strings.ReplaceAll(raw, "\\\n", " ")
	return strings.Join(strings.Fields(raw), " ")
}
