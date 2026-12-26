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
	"net/netip"
	"net/url"
	"path"
	"slices"
	"strconv"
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
	// fed to `sha256sum -c -` / `shasum -a 256 -c -` / `<<< "..."`.
	echoDigestLineRE = lazyre.New(`(?i)\b[0-9a-f]{40,128}\s+\*?([^\s"'` + "`" + `;|&]+)`)
	// aria2cChecksumRE matches a pinned cryptographic digest accepted by aria2c
	// (`--checksum=sha-1=<40-hex>`, `sha-256=<64-hex>`, `sha-384=<96-hex>`,
	// `sha-512=<128-hex>`). Rejects variables (`$HASH`), weak hashes, and bogus
	// placeholder values.
	aria2cChecksumRE = lazyre.New(`(?i)^(?:sha-1=[0-9a-f]{40}|sha-256=[0-9a-f]{64}|sha-384=[0-9a-f]{96}|sha-512=[0-9a-f]{128})$`)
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

var hashProgs = map[string]bool{
	"sha256sum": true, "sha512sum": true, "sha384sum": true,
	"sha1sum": true, "shasum": true, "b2sum": true,
}

const (
	curlShortValueFlags = "AbcCdDeEFHKmPQrtTuUwxXyYz"
	maxSubshellDepth    = 3
)

type tokKind int

const (
	tokWord tokKind = iota
	tokRedir
	tokPipe
	tokStmtSep
	tokSubshell
)

type token struct {
	kind   tokKind
	val    string
	quoted bool
	// substs holds inner shell commands extracted from unquoted or
	// double-quoted $(...), <(...), >(...), and `...` substitutions inside
	// this token (never from single-quoted strings).
	substs []string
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
	// targets names the specific files verified (e.g. from `echo "<hex> f" | sha256sum -c -`,
	// `sha256sum -c <<< "<hex> f"`, `gpg --verify f.sig f`, `minisign -V -m f`).
	// Empty targets NEVER acts as a wildcard; manifest checks must set manifestPath.
	targets []string
	// manifestPaths is non-empty ONLY for an explicit local manifest check
	// (`sha256sum -c FILE...`, `sha256sum -c < FILE`, `cat FILE... | sha256sum -c -`).
	// A manifest check is rejected if ANY path in manifestPaths is invalid,
	// downloaded unverified, or written by a non-pinned command earlier in the
	// script, and it can never verify any of manifestPaths themselves.
	manifestPaths []string
	// keyFiles records public-key / keyring paths passed to a signature verifier
	// so a verifier using an unverified key downloaded in the same script cannot
	// self-verify.
	keyFiles []string
}

type writtenFile struct {
	stmtIdx       int
	path          string
	appendWrite   bool
	pinnedTargets []string
}

type scriptResult struct {
	findings      []Finding
	downloads     []downloadRecord
	verifications []verifyRecord
	written       []writtenFile
}

// InspectDownloads analyzes raw shell text (a single command, chained pipeline,
// or multi-line shell/Dockerfile/CI snippet) and returns every detected
// remote-download hazard.
func InspectDownloads(raw string) []Finding {
	res := inspectScript(raw, 0, nil, nil)
	out := res.findings
	for _, d := range res.downloads {
		kind := KindUnverifiedFile
		if d.isArchive {
			kind = KindUnverifiedArchive
		}
		out = append(out, Finding{Kind: kind, Hosts: d.hosts, Quote: d.quote})
	}
	return out
}

func inspectScript(raw string, depth int, outerRedirs []redir, outerDownstream []stage) scriptResult {
	if strings.TrimSpace(raw) == "" || depth > maxSubshellDepth {
		return scriptResult{}
	}
	pipelines := parsePipelines(raw)
	if len(pipelines) == 0 {
		return scriptResult{}
	}

	var out []Finding
	var downloads []downloadRecord
	var verifications []verifyRecord
	var written []writtenFile

	for stmtIdx, pl := range pipelines {
		// Record any files written by redirections, tee, or dd in this pipeline
		// so self-generated manifests (`sha256sum evil.zip > sums && sha256sum -c sums`)
		// cannot clear unverified downloads.
		written = append(written, collectWrittenFiles(stmtIdx, pl)...)

		// Detect explicit verification statements (checksum -c, gpg --verify,
		// gpgv, cosign verify, minisign -V, openssl dgst -verify, or
		// same-statement hash comparisons against a 40-128 hex digest).
		verifications = append(verifications, detectVerifications(stmtIdx, pl)...)

		for i, st := range pl.stages {
			// Inspect any command/process substitutions (`$(...)`, `<(...)`,
			// `>(...)`, `` `...` ``) in every token BEFORE unwrapCommand strips
			// variable assignments like `X=$(curl ...)`.
			for _, tok := range st.tokens {
				for _, sub := range tok.substs {
					subRes := inspectScript(sub, depth+1, nil, nil)
					out = append(out, subRes.findings...)
					for _, d := range subRes.downloads {
						d.stmtIdx = stmtIdx
						downloads = append(downloads, d)
					}
					for _, w := range subRes.written {
						w.stmtIdx = stmtIdx
						written = append(written, w)
					}
				}
			}

			args, redirs := splitArgsAndRedirs(st.tokens)
			subBody := extractSubshellToken(st.tokens)

			// Compute effective redirections and downstream stages, propagating
			// outer redirs/downstream from an enclosing `sh -c`, `(...)`, or `{ ...; }`.
			effRedirs, effDownstream := effectiveOuterIO(pl.stages, i, redirs, outerRedirs, outerDownstream)

			// Unwrap `(...)` or `{ ...; }` subshell/group blocks.
			if subBody != "" {
				subRes := inspectScript(subBody, depth+1, effRedirs, effDownstream)
				out = append(out, subRes.findings...)
				for _, d := range subRes.downloads {
					d.stmtIdx = stmtIdx
					downloads = append(downloads, d)
				}
				for _, w := range subRes.written {
					w.stmtIdx = stmtIdx
					written = append(written, w)
				}
				if len(pl.stages) == 1 {
					for _, v := range subRes.verifications {
						v.stmtIdx = stmtIdx
						verifications = append(verifications, v)
					}
				}
				continue
			}

			args = unwrapCommand(args)
			if len(args) == 0 {
				continue
			}
			prog := strings.ToLower(path.Base(args[0]))

			// Unwrap `sh -c '...'` / `bash -c '...'` subshell strings, preserving
			// outer redirections and downstream pipe stages.
			if isPosixShell(prog) {
				if sub := extractShellCScript(args[1:]); sub != "" {
					subRes := inspectScript(sub, depth+1, effRedirs, effDownstream)
					out = append(out, subRes.findings...)
					for _, d := range subRes.downloads {
						d.stmtIdx = stmtIdx
						downloads = append(downloads, d)
					}
					for _, w := range subRes.written {
						w.stmtIdx = stmtIdx
						written = append(written, w)
					}
					if len(pl.stages) == 1 {
						for _, v := range subRes.verifications {
							v.stmtIdx = stmtIdx
							verifications = append(verifications, v)
						}
					}
				}
				continue
			}

			switch prog {
			case "curl":
				res := inspectCurl(args[1:], effRedirs, effDownstream)
				if hosts, ok := curlInsecureHosts(res); ok {
					out = append(out, Finding{Kind: KindTLSBypass, Hosts: hosts, Quote: st.raw})
				}
				if res.pipesShell && len(res.urls) > 0 {
					out = append(out, Finding{Kind: KindPipeToShell, Hosts: res.hosts, Quote: pl.raw})
					continue
				}
				if res.pipedExtract && len(res.urls) > 0 {
					// Piped archive extraction executes immediately on unverified
					// remote bytes and cannot be retroactively cleared by a later
					// checksum statement.
					out = append(out, Finding{Kind: KindUnverifiedArchive, Hosts: res.hosts, Quote: pl.raw})
					continue
				}
				if targets, hosts, isArch, ok := curlDiskDownload(res); ok {
					downloads = append(downloads, downloadRecord{
						stmtIdx:   stmtIdx,
						hosts:     hosts,
						targets:   targets,
						isArchive: isArch,
						quote:     st.raw,
					})
				}
			case "wget":
				res := inspectWget(args[1:], effRedirs, effDownstream)
				if res.insecure && len(res.urls) > 0 {
					out = append(out, Finding{Kind: KindTLSBypass, Hosts: res.hosts, Quote: st.raw})
				}
				if res.pipesShell && len(res.urls) > 0 {
					out = append(out, Finding{Kind: KindPipeToShell, Hosts: res.hosts, Quote: pl.raw})
					continue
				}
				if res.pipedExtract && len(res.urls) > 0 {
					out = append(out, Finding{Kind: KindUnverifiedArchive, Hosts: res.hosts, Quote: pl.raw})
					continue
				}
				if len(res.urls) > 0 && res.writesDisk {
					downloads = append(downloads, downloadRecord{
						stmtIdx:   stmtIdx,
						hosts:     res.hosts,
						targets:   downloadTargets(res),
						isArchive: anyArchiveOrBinary(res.urls, res.outPaths),
						quote:     st.raw,
					})
				}
			case "aria2c", "fetch", "iwr", "invoke-webrequest":
				res := inspectGenericDownloader(prog, args[1:], effRedirs, effDownstream)
				if res.insecure && len(res.urls) > 0 {
					out = append(out, Finding{Kind: KindTLSBypass, Hosts: res.hosts, Quote: st.raw})
				}
				if res.pipesShell && len(res.urls) > 0 {
					out = append(out, Finding{Kind: KindPipeToShell, Hosts: res.hosts, Quote: pl.raw})
					continue
				}
				if res.pipedExtract && len(res.urls) > 0 {
					out = append(out, Finding{Kind: KindUnverifiedArchive, Hosts: res.hosts, Quote: pl.raw})
					continue
				}
				if len(res.urls) > 0 && res.writesDisk {
					downloads = append(downloads, downloadRecord{
						stmtIdx:      stmtIdx,
						hosts:        res.hosts,
						targets:      downloadTargets(res),
						isArchive:    anyArchiveOrBinary(res.urls, res.outPaths),
						selfVerified: res.selfVerified,
						quote:        st.raw,
					})
				}
			}
		}
	}

	remaining := resolveUnverifiedDownloads(downloads, verifications, written)
	return scriptResult{
		findings:      out,
		downloads:     remaining,
		verifications: verifications,
		written:       written,
	}
}

func extractSubshellToken(toks []token) string {
	for _, t := range toks {
		if t.kind == tokSubshell {
			return t.val
		}
	}
	return ""
}

func effectiveOuterIO(stages []stage, idx int, redirs []redir, outerRedirs []redir, outerDownstream []stage) ([]redir, []stage) {
	downstream := stages[idx+1:]
	if len(outerRedirs) == 0 && len(outerDownstream) == 0 {
		return redirs, downstream
	}
	// Check whether the pipeline's final stage already redirects stdout away.
	_, lastRedirs := splitArgsAndRedirs(stages[len(stages)-1].tokens)
	if hasAnyStdoutRedir(lastRedirs) {
		return redirs, downstream
	}
	if idx == len(stages)-1 {
		effR := append(slices.Clone(redirs), outerRedirs...)
		return effR, outerDownstream
	}
	// Attach outerRedirs to a synthetic copy of the final inner stage so
	// `sh -c 'curl ... | cat' > /tmp/a.zip` propagates `> /tmp/a.zip` into
	// inspectDownstream.
	effDown := make([]stage, 0, len(downstream)+len(outerDownstream))
	effDown = append(effDown, downstream...)
	if len(outerRedirs) > 0 && len(effDown) > 0 {
		lastIdx := len(effDown) - 1
		toks := slices.Clone(effDown[lastIdx].tokens)
		for _, r := range outerRedirs {
			toks = append(toks, token{kind: tokRedir, val: r.op})
			if r.target != "" {
				toks = append(toks, token{kind: tokWord, val: r.target})
			}
		}
		effDown[lastIdx].tokens = toks
	}
	effDown = append(effDown, outerDownstream...)
	return redirs, effDown
}

func hasAnyStdoutRedir(redirs []redir) bool {
	for _, r := range redirs {
		switch r.op {
		case ">", ">>", ">|", ">&", "1>", "1>>", "1>|", "1>&", "&>", "&>>":
			return true
		}
	}
	return false
}

// resolveUnverifiedDownloads evaluates verifications in statement order and
// returns only the downloads that remain unverified.
//
// Invariants (fail-closed):
//   - Empty targets with empty manifestPath NEVER clears any download.
//   - A manifest check (`manifestPath != ""`) is rejected if manifestPath was
//     downloaded unverified or written by a non-pinned command earlier in the
//     script, and NEVER clears manifestPath itself.
//   - A signature verifier using a public key / keyring downloaded unverified
//     earlier in the script is rejected.
func resolveUnverifiedDownloads(downloads []downloadRecord, verifications []verifyRecord, written []writtenFile) []downloadRecord {
	if len(downloads) == 0 {
		return nil
	}
	verified := make([]bool, len(downloads))
	targetCovered := make([][]bool, len(downloads))
	for i, d := range downloads {
		if d.selfVerified {
			verified[i] = true
		}
		if len(d.targets) > 0 {
			targetCovered[i] = make([]bool, len(d.targets))
		}
	}

	sortedVerifs := slices.Clone(verifications)
	slices.SortStableFunc(sortedVerifs, func(a, b verifyRecord) int {
		return a.stmtIdx - b.stmtIdx
	})

	for _, v := range sortedVerifs {
		// Reject signature verifiers whose public key / keyring was itself
		// downloaded unverified earlier in the script.
		if usesUnverifiedKey(v, downloads, verified) {
			continue
		}

		// Manifest check (`sha256sum -c FILE...`, `sha256sum -c < FILE`, `cat FILE... | sha256sum -c -`).
		if len(v.manifestPaths) > 0 {
			valid := true
			var allPinned []string
			anyPinned := false
			anyUntouched := false
			for _, mp := range v.manifestPaths {
				if isNonManifestPath(mp) {
					valid = false
					break
				}
				// Reject if ANY manifest file was downloaded in the script and
				// has not already been verified by an earlier step (e.g. gpg --verify).
				if matchesUnverifiedDownload(mp, v.stmtIdx, downloads, verified) {
					valid = false
					break
				}
				pinned, tainted := classifyWrittenManifest(mp, v.stmtIdx, written)
				if tainted {
					valid = false
					break
				}
				if len(pinned) > 0 {
					anyPinned = true
					allPinned = append(allPinned, pinned...)
				} else {
					anyUntouched = true
				}
			}
			if !valid {
				continue
			}
			if anyPinned && !anyUntouched {
				// All manifest files were written solely from literal pinned
				// hex digests: verify ONLY those specific targets, never wildcard.
				applyTargetVerification(v.stmtIdx, allPinned, downloads, targetCovered, verified)
				continue
			}
			// Trusted pre-existing local manifest(s) (or previously verified
			// manifest): covers strictly earlier downloads EXCEPT any target
			// matching a manifest path itself.
			for i, d := range downloads {
				if verified[i] || v.stmtIdx <= d.stmtIdx {
					continue
				}
				if len(d.targets) == 0 {
					verified[i] = true
					continue
				}
				allCovered := true
				for ti, dt := range d.targets {
					if targetCovered[i][ti] {
						continue
					}
					if slices.ContainsFunc(v.manifestPaths, func(mp string) bool { return pathsOverlap(dt, mp) }) {
						allCovered = false
						continue
					}
					targetCovered[i][ti] = true
				}
				if allCovered {
					verified[i] = true
				}
			}
			continue
		}

		// Target-specific verification: empty targets verifies NOTHING.
		if len(v.targets) == 0 {
			continue
		}
		applyTargetVerification(v.stmtIdx, v.targets, downloads, targetCovered, verified)
	}

	var remaining []downloadRecord
	for i, d := range downloads {
		if !verified[i] {
			remaining = append(remaining, d)
		}
	}
	return remaining
}

func applyTargetVerification(verStmtIdx int, targets []string, downloads []downloadRecord, targetCovered [][]bool, verified []bool) {
	for i, d := range downloads {
		if verified[i] || verStmtIdx <= d.stmtIdx || len(d.targets) == 0 {
			continue
		}
		allCovered := true
		for ti, dt := range d.targets {
			if targetCovered[i][ti] {
				continue
			}
			for _, vt := range targets {
				if targetMatches(dt, vt) {
					targetCovered[i][ti] = true
					break
				}
			}
			if !targetCovered[i][ti] {
				allCovered = false
			}
		}
		if allCovered {
			verified[i] = true
		}
	}
}

func usesUnverifiedKey(v verifyRecord, downloads []downloadRecord, verified []bool) bool {
	for _, kf := range v.keyFiles {
		if matchesUnverifiedDownload(kf, v.stmtIdx, downloads, verified) {
			return true
		}
	}
	return false
}

func matchesUnverifiedDownload(filePath string, upToStmt int, downloads []downloadRecord, verified []bool) bool {
	for i, d := range downloads {
		if verified[i] || d.stmtIdx > upToStmt {
			continue
		}
		for _, dt := range d.targets {
			if pathsOverlap(dt, filePath) {
				return true
			}
		}
	}
	return false
}

// classifyWrittenManifest checks whether filePath was written by an earlier or
// same-statement command in the script. If written by any non-pinned command
// (e.g. `sha256sum evil.zip > sums`), it returns tainted=true. If written
// solely by literal pinned `echo`/`printf` digest lines, it returns those
// specific pinnedTargets and tainted=false.
func classifyWrittenManifest(filePath string, upToStmt int, written []writtenFile) (pinned []string, tainted bool) {
	for _, w := range written {
		if w.stmtIdx > upToStmt {
			continue
		}
		if !pathsOverlap(w.path, filePath) {
			continue
		}
		if len(w.pinnedTargets) == 0 {
			return nil, true
		}
		if !w.appendWrite {
			pinned = nil
		}
		pinned = append(pinned, w.pinnedTargets...)
	}
	return pinned, false
}

func pathsOverlap(a, b string) bool {
	return targetMatches(a, b) || targetMatches(b, a)
}

func targetMatches(dlTarget, verTarget string) bool {
	dClean := normalizeTargetPath(dlTarget)
	vClean := normalizeTargetPath(verTarget)
	if dClean == "" || vClean == "" {
		return false
	}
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
	if p == "" {
		return ""
	}
	p = strings.TrimPrefix(p, "./")
	return path.Clean(strings.ReplaceAll(p, "\\", "/"))
}

// collectWrittenFiles records file paths created/overwritten/appended by
// redirections, `tee`, or `dd of=` in pl.
func collectWrittenFiles(stmtIdx int, pl pipeline) []writtenFile {
	var out []writtenFile
	for idx, st := range pl.stages {
		args, redirs := splitArgsAndRedirs(st.tokens)
		unwrapped := unwrapCommand(args)
		var prog string
		if len(unwrapped) > 0 {
			prog = strings.ToLower(path.Base(unwrapped[0]))
		}
		// Detect whether this pipeline stage emits solely literal pinned hex
		// digest lines (e.g. `echo "<64-hex>  a.zip" > sums`).
		var pinned []string
		if idx == 0 && (prog == "echo" || prog == "printf") {
			pinned = extractEchoDigestTargets(pl.stages[:1])
		} else if idx > 0 && isPureStreamFilter(prog) {
			pinned = extractEchoDigestTargets(pl.stages[:idx+1])
		}

		for _, r := range redirs {
			if isStdoutDiskRedir(r) {
				out = append(out, writtenFile{
					stmtIdx:       stmtIdx,
					path:          r.target,
					appendWrite:   strings.HasSuffix(r.op, ">>"),
					pinnedTargets: pinned,
				})
			}
		}
		if prog == "tee" {
			appendMode := false
			var teeFiles []string
			for _, a := range unwrapped[1:] {
				if a == "-a" || a == "--append" {
					appendMode = true
					continue
				}
				if !strings.HasPrefix(a, "-") && isDiskOutputPath(a) {
					teeFiles = append(teeFiles, a)
				}
			}
			var teePinned []string
			if idx > 0 {
				teePinned = extractEchoDigestTargets(pl.stages[:idx])
			}
			for _, tf := range teeFiles {
				out = append(out, writtenFile{
					stmtIdx:       stmtIdx,
					path:          tf,
					appendWrite:   appendMode,
					pinnedTargets: teePinned,
				})
			}
		}
		if prog == "dd" {
			for _, a := range unwrapped[1:] {
				if strings.HasPrefix(a, "of=") {
					target := strings.TrimPrefix(a, "of=")
					if isDiskOutputPath(target) {
						out = append(out, writtenFile{
							stmtIdx: stmtIdx,
							path:    target,
						})
					}
				}
			}
		}
	}
	return out
}

// detectVerifications returns all real cryptographic checksum or signature
// verification records found in pl (not merely printing a hash to stdout).
func detectVerifications(stmtIdx int, pl pipeline) []verifyRecord {
	if len(pl.stages) == 0 {
		return nil
	}

	var out []verifyRecord
	var hashFiles []string
	var hasHashCmd bool
	var hasCompareOrGrep bool
	var hasHexLiteral bool

	for idx, st := range pl.stages {
		args, redirs := splitArgsAndRedirs(st.tokens)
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
				readsStdin := len(positional) == 0 || slices.ContainsFunc(positional, isStdinPath)
				if readsStdin {
					// Check here-string `<<< "<hex>  file"` or input redir `< FILE`.
					if vr, ok := extractStdinRedirVerification(stmtIdx, redirs); ok {
						out = append(out, vr)
					} else if idx > 0 {
						if targets := extractEchoDigestTargets(pl.stages[:idx]); len(targets) > 0 {
							out = append(out, verifyRecord{stmtIdx: stmtIdx, targets: targets})
						} else if mfs := extractUpstreamManifestFiles(pl.stages[:idx]); len(mfs) > 0 {
							out = append(out, verifyRecord{stmtIdx: stmtIdx, manifestPaths: mfs})
						}
					}
				}
				// Explicit positional local manifest file(s), e.g. `sha256sum -c SHA256SUMS`.
				var manifestFiles []string
				hasInvalidManifest := false
				for _, p := range positional {
					if isStdinPath(p) {
						continue
					}
					if isNonManifestPath(p) {
						hasInvalidManifest = true
						continue
					}
					manifestFiles = append(manifestFiles, p)
				}
				if len(manifestFiles) > 0 && !hasInvalidManifest {
					out = append(out, verifyRecord{stmtIdx: stmtIdx, manifestPaths: manifestFiles})
				}
				continue
			}
			hashFiles = append(hashFiles, positional...)
		}

		// 2. Signature verification tools: EVERY branch fails closed if no
		// concrete target file is extracted (never emitting a wildcard).
		switch prog {
		case "gpg", "gpg2":
			if slices.Contains(args[1:], "--verify") {
				targets, keys := extractSigTargets(args[1:], pl.stages[:idx], redirs)
				if len(targets) > 0 {
					out = append(out, verifyRecord{stmtIdx: stmtIdx, targets: targets, keyFiles: keys})
				}
			}
		case "gpgv", "gpgv2":
			targets, keys := extractSigTargets(args[1:], pl.stages[:idx], redirs)
			if len(targets) > 0 {
				out = append(out, verifyRecord{stmtIdx: stmtIdx, targets: targets, keyFiles: keys})
			}
		case "cosign":
			if len(args) >= 2 && (strings.EqualFold(args[1], "verify") || strings.EqualFold(args[1], "verify-blob")) {
				targets, keys := extractCosignTargets(args[2:])
				if len(targets) > 0 {
					out = append(out, verifyRecord{stmtIdx: stmtIdx, targets: targets, keyFiles: keys})
				}
			}
		case "minisign":
			if hasMinisignVerifyFlag(args[1:]) {
				targets, keys := extractMinisignTargets(args[1:])
				if len(targets) > 0 {
					out = append(out, verifyRecord{stmtIdx: stmtIdx, targets: targets, keyFiles: keys})
				}
			}
		case "openssl":
			if len(args) >= 2 && strings.EqualFold(args[1], "dgst") && slices.Contains(args[2:], "-verify") {
				targets, keys := extractOpensslDgstTargets(args[2:], pl.stages[:idx], redirs)
				if len(targets) > 0 {
					out = append(out, verifyRecord{stmtIdx: stmtIdx, targets: targets, keyFiles: keys})
				}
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
		out = append(out, verifyRecord{stmtIdx: stmtIdx, targets: hashFiles})
	}
	return out
}

func extractStdinRedirVerification(stmtIdx int, redirs []redir) (verifyRecord, bool) {
	for _, r := range redirs {
		switch r.op {
		case "<<<", "0<<<":
			if targets := extractDigestTargetsFromText(r.target); len(targets) > 0 {
				return verifyRecord{stmtIdx: stmtIdx, targets: targets}, true
			}
			return verifyRecord{}, false
		case "<", "0<", "<>", "0<>":
			if !isNonManifestPath(r.target) {
				return verifyRecord{stmtIdx: stmtIdx, manifestPaths: []string{r.target}}, true
			}
			return verifyRecord{}, false
		}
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

// isNonManifestPath reports whether p cannot be a real local manifest file
// (stdin aliases, /dev/null and other device/fd special files, process
// substitutions `<(...)`/`>(...)`, or empty paths).
func isNonManifestPath(p string) bool {
	s := strings.TrimSpace(strings.Trim(p, `"'`))
	if s == "" || isStdinPath(s) {
		return true
	}
	if strings.HasPrefix(s, "<(") || strings.HasPrefix(s, ">(") {
		return true
	}
	c := path.Clean(strings.ReplaceAll(s, "\\", "/"))
	switch c {
	case "/dev/null", "/dev/zero", "/dev/full", "/dev/tty", "/dev/random", "/dev/urandom",
		"/dev/stdout", "/dev/stderr":
		return true
	}
	if strings.HasPrefix(c, "/dev/fd/") || strings.HasPrefix(c, "/proc/self/fd/") || strings.HasPrefix(c, "/proc/thread-self/fd/") {
		return true
	}
	if strings.HasPrefix(c, "/proc/") && strings.Contains(c, "/fd/") {
		return true
	}
	return false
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
	return extractDigestTargetsFromText(strings.Join(args[1:], " "))
}

func extractDigestTargetsFromText(text string) []string {
	// Unescape literal \n and \r sequences from `printf 'hash  file\n'` or
	// `echo -e 'hash  file\n'` so trailing \n is never absorbed into the filename.
	joined := strings.NewReplacer(`\r\n`, "\n", `\n`, "\n", `\r`, "\n").Replace(text)
	var out []string
	for _, m := range echoDigestLineRE.FindAllStringSubmatch(joined, -1) {
		if len(m) >= 2 && m[1] != "" && m[1] != "-" {
			out = append(out, m[1])
		}
	}
	return out
}

// extractUpstreamManifestFiles returns all local files read by an upstream
// `cat <file...>` (optionally followed by pure passive stream filters). If any
// operand to `cat` is a non-manifest path (stdin, /dev/null, process
// substitution), it fails closed and returns nil.
func extractUpstreamManifestFiles(upstream []stage) []string {
	if len(upstream) == 0 || !stagesArePureFilters(upstream[1:]) {
		return nil
	}
	return extractCatFiles(upstream[0])
}

func extractCatFiles(st stage) []string {
	args, redirs := splitArgsAndRedirs(st.tokens)
	args = unwrapCommand(args)
	if len(args) == 0 || strings.ToLower(path.Base(args[0])) != "cat" {
		return nil
	}
	var out []string
	afterDoubleDash := false
	for _, a := range args[1:] {
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") && a != "-" {
			continue
		}
		if isNonManifestPath(a) {
			return nil
		}
		out = append(out, a)
	}
	if len(out) > 0 {
		return out
	}
	// Support `cat < SHA256SUMS | sha256sum -c -`.
	for _, r := range redirs {
		if (r.op == "<" || r.op == "0<") && !isNonManifestPath(r.target) {
			return []string{r.target}
		}
	}
	return nil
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
						a := args[i]
						if a == "--" {
							for _, rest := range args[i+1:] {
								if !isNonManifestPath(rest) {
									out = append(out, rest)
								}
							}
							break
						}
						if a == "-a" || a == "-l" || a == "--algorithm" || a == "--length" {
							i++
							continue
						}
						if strings.HasPrefix(a, "-") {
							continue
						}
						if !isNonManifestPath(a) {
							out = append(out, a)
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
			inner, endIdx, ok := scanBalancedParen(s, i+2)
			if ok {
				out = append(out, inner)
				i = endIdx
			}
		}
	}
	return out
}

func extractSigTargets(args []string, upstream []stage, redirs []redir) (targets, keyFiles []string) {
	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if a == "--keyring" || a == "--primary-keyring" || a == "--secret-keyring" {
			if i+1 < len(args) {
				i++
				keyFiles = append(keyFiles, args[i])
			}
			continue
		}
		if strings.HasPrefix(a, "--keyring=") {
			keyFiles = append(keyFiles, strings.TrimPrefix(a, "--keyring="))
			continue
		}
		if a == "--homedir" || a == "-u" || a == "--local-user" || a == "--status-fd" ||
			a == "--logger-fd" || a == "--output" || a == "-o" || a == "--keyserver" ||
			a == "--options" || a == "--trustdb-name" {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			continue
		}
		positional = append(positional, a)
	}

	// If payload is read from stdin (`gpg --verify sig.asc -`), extract the
	// specific file from `< file` or `cat file | ...` (never wildcard).
	readsStdinPayload := len(positional) >= 2 && isStdinPath(positional[len(positional)-1])
	var files []string
	for _, p := range positional {
		if !isNonManifestPath(p) {
			files = append(files, p)
		}
	}
	if readsStdinPayload {
		var stdinFiles []string
		for _, r := range redirs {
			if (r.op == "<" || r.op == "0<") && !isNonManifestPath(r.target) {
				stdinFiles = append(stdinFiles, r.target)
				break
			}
		}
		if len(stdinFiles) == 0 && len(upstream) == 1 {
			stdinFiles = extractCatFiles(upstream[0])
		}
		if len(stdinFiles) == 0 {
			return nil, keyFiles
		}
		targets = append(targets, stdinFiles...)
		targets = append(targets, files...)
		return targets, keyFiles
	}
	if len(files) == 0 {
		return nil, keyFiles
	}
	targets = append(targets, files...)
	// Single-arg `gpg --verify foo.zip.asc` implicitly verifies `foo.zip`.
	if len(positional) == 1 {
		f := files[0]
		for _, suf := range []string{".asc", ".sig", ".gpg", ".minisig"} {
			if strings.HasSuffix(strings.ToLower(f), suf) && len(f) > len(suf) {
				targets = append(targets, f[:len(f)-len(suf)])
				break
			}
		}
	}
	return targets, keyFiles
}

func hasMinisignVerifyFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "-V" {
			return true
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
			for j := 1; j < len(a); j++ {
				if a[j] == 'V' {
					return true
				}
				if a[j] == 'm' || a[j] == 'p' || a[j] == 'P' || a[j] == 'x' || a[j] == 'c' || a[j] == 't' {
					break
				}
			}
		}
	}
	return false
}

func extractMinisignTargets(args []string) (targets, keyFiles []string) {
	var sigFile string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") || strings.HasPrefix(a, "--") || len(a) < 2 {
			continue
		}
		cluster := a[1:]
		for j := 0; j < len(cluster); j++ {
			ch := cluster[j]
			switch ch {
			case 'm':
				var target string
				if j+1 < len(cluster) {
					target = cluster[j+1:]
				} else if i+1 < len(args) {
					i++
					target = args[i]
				}
				if !isNonManifestPath(target) {
					targets = append(targets, target)
				}
				j = len(cluster)
			case 'p':
				var kf string
				if j+1 < len(cluster) {
					kf = cluster[j+1:]
				} else if i+1 < len(args) {
					i++
					kf = args[i]
				}
				if kf != "" {
					keyFiles = append(keyFiles, kf)
				}
				j = len(cluster)
			case 'x':
				var sig string
				if j+1 < len(cluster) {
					sig = cluster[j+1:]
				} else if i+1 < len(args) {
					i++
					sig = args[i]
				}
				if !isNonManifestPath(sig) {
					sigFile = sig
				}
				j = len(cluster)
			case 'P', 'c', 't':
				if j == len(cluster)-1 && i+1 < len(args) {
					i++
				}
				j = len(cluster)
			}
		}
	}
	if len(targets) > 0 && sigFile != "" {
		targets = append(targets, sigFile)
	}
	return targets, keyFiles
}

func extractCosignTargets(args []string) (targets, keyFiles []string) {
	valueFlags := map[string]bool{
		"--signature": true, "--certificate": true, "--cert": true, "--bundle": true,
		"--key": true, "--cert-identity": true, "--cert-identity-regexp": true,
		"--cert-oidc-issuer": true, "--cert-oidc-issuer-regexp": true,
		"--certificate-identity": true, "--certificate-identity-regexp": true,
		"--certificate-oidc-issuer": true, "--certificate-oidc-issuer-regexp": true,
		"--certificate-chain": true, "--rekor-url": true, "--sct": true,
		"--sk": true, "--slot": true, "--ts-server-url": true,
		"--rfc3161-timestamp": true, "--output-certificate": true,
		"--new-bundle-format": true, "--ca-roots": true, "--ca-intermediates": true,
	}
	var sigFile string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			for _, rest := range args[i+1:] {
				if !isNonManifestPath(rest) {
					targets = append(targets, rest)
				}
			}
			break
		}
		if a == "--key" && i+1 < len(args) {
			i++
			keyFiles = append(keyFiles, args[i])
			continue
		}
		if strings.HasPrefix(a, "--key=") {
			keyFiles = append(keyFiles, strings.TrimPrefix(a, "--key="))
			continue
		}
		if a == "--signature" && i+1 < len(args) {
			i++
			if !isNonManifestPath(args[i]) {
				sigFile = args[i]
			}
			continue
		}
		if strings.HasPrefix(a, "--signature=") {
			sig := strings.TrimPrefix(a, "--signature=")
			if !isNonManifestPath(sig) {
				sigFile = sig
			}
			continue
		}
		if valueFlags[a] {
			if i+1 < len(args) {
				i++
			}
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		if !isNonManifestPath(a) {
			targets = append(targets, a)
		}
	}
	if len(targets) > 0 && sigFile != "" {
		targets = append(targets, sigFile)
	}
	return targets, keyFiles
}

func extractOpensslDgstTargets(args []string, upstream []stage, redirs []redir) (targets, keyFiles []string) {
	valueFlags := map[string]bool{
		"-verify": true, "-prverify": true, "-signature": true, "-sigopt": true,
		"-keyform": true, "-engine": true, "-hmac": true, "-mac": true,
		"-macopt": true, "-out": true, "-passin": true, "-provider": true,
		"-provider-path": true, "-propq": true,
	}
	var sigFile string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			for _, rest := range args[i+1:] {
				if !isNonManifestPath(rest) {
					targets = append(targets, rest)
				}
			}
			break
		}
		if (a == "-verify" || a == "-prverify") && i+1 < len(args) {
			i++
			keyFiles = append(keyFiles, args[i])
			continue
		}
		if a == "-signature" && i+1 < len(args) {
			i++
			if !isNonManifestPath(args[i]) {
				sigFile = args[i]
			}
			continue
		}
		if valueFlags[a] {
			if i+1 < len(args) {
				i++
			}
			continue
		}
		if strings.HasPrefix(a, "-") {
			continue
		}
		if !isNonManifestPath(a) {
			targets = append(targets, a)
		}
	}
	// When openssl reads payload bytes from stdin (`cat /tmp/ok.zip | openssl dgst -verify ...`
	// or `openssl dgst -verify ... < /tmp/ok.zip`), verify ONLY that specific
	// upstream/redirected file (never wildcard).
	if len(targets) == 0 {
		for _, r := range redirs {
			if (r.op == "<" || r.op == "0<") && !isNonManifestPath(r.target) {
				targets = append(targets, r.target)
				break
			}
		}
	}
	if len(targets) == 0 && len(upstream) == 1 {
		targets = append(targets, extractCatFiles(upstream[0])...)
	}
	if len(targets) > 0 && sigFile != "" {
		targets = append(targets, sigFile)
	}
	return targets, keyFiles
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

type parsedURL struct {
	raw        string
	host       string
	urlPath    string
	isLoopback bool
}

type curlOutputSpec struct {
	path       string
	remoteName bool
}

type curlGroup struct {
	outDir             string
	remoteNameAll      bool
	insecure           bool
	hasUnknownFlag     bool
	hasUnparsedOperand bool
	allURLs            []parsedURL
	varOperands        []string
	outputs            []curlOutputSpec
}

type dlInspection struct {
	insecure             bool
	writesDisk           bool
	stdoutWritesDisk     bool
	pipedExtract         bool
	pipesShell           bool
	selfVerified         bool
	hasExplicitOut       bool
	writesDefaultURLFile bool
	outDir               string
	urls                 []parsedURL
	hosts                []string
	// outPaths holds paths NOT affected by outDir (shell redirections, tee/dd,
	// wget -O, generic downloader -o).
	outPaths []string
	// curlGroups holds per-`--next`/`-:` curl transfer groups so each group's
	// `-o`/`-O`/`--remote-name-all`/`--output-dir`/`-k` bindings stay strictly scoped.
	curlGroups []curlGroup
}

func inspectCurl(args []string, redirs []redir, downstream []stage) dlInspection {
	var res dlInspection
	for _, r := range redirs {
		if isStdoutDiskRedir(r) {
			res.writesDisk = true
			res.stdoutWritesDisk = true
			res.outPaths = append(res.outPaths, r.target)
		}
	}

	var cur curlGroup
	flushGroup := func() {
		if len(cur.allURLs) == 0 && len(cur.varOperands) > 0 {
			for _, vo := range cur.varOperands {
				u := parsedURL{raw: vo, urlPath: varURLPath(vo)}
				cur.allURLs = append(cur.allURLs, u)
				res.urls = append(res.urls, u)
			}
		}
		if len(cur.allURLs) > 0 || len(cur.outputs) > 0 || cur.remoteNameAll || cur.outDir != "" || cur.insecure {
			res.curlGroups = append(res.curlGroups, cur)
			cur = curlGroup{}
		}
	}
	addCurlOperand := func(tok string, afterUnknownFlag bool) {
		if u, ok := parseDownloadURL(tok); ok {
			cur.allURLs = append(cur.allURLs, u)
			if !u.isLoopback {
				res.urls = append(res.urls, u)
				if u.host != "" && !slices.Contains(res.hosts, u.host) {
					res.hosts = append(res.hosts, u.host)
				}
			}
			return
		}
		cur.hasUnparsedOperand = true
		if !afterUnknownFlag && looksLikeVarURLOperand(tok) {
			cur.varOperands = append(cur.varOperands, tok)
		}
	}

	prevUnknownFlag := false
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			for _, rest := range args[i+1:] {
				addCurlOperand(rest, false)
			}
			break
		}
		if tok == "--next" || tok == "-:" {
			flushGroup()
			prevUnknownFlag = false
			continue
		}
		if strings.HasPrefix(tok, "--") {
			prevUnknownFlag = false
			switch {
			case tok == "--insecure":
				cur.insecure = true
				res.insecure = true
			case tok == "--remote-name":
				cur.outputs = append(cur.outputs, curlOutputSpec{remoteName: true})
			case tok == "--remote-name-all":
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
				}
			case strings.HasPrefix(tok, "--output="):
				target := strings.TrimPrefix(tok, "--output=")
				cur.outputs = append(cur.outputs, curlOutputSpec{path: target})
			case tok == "--url":
				if i+1 < len(args) {
					i++
					addCurlOperand(args[i], false)
				}
			case strings.HasPrefix(tok, "--url="):
				addCurlOperand(strings.TrimPrefix(tok, "--url="), false)
			case isCurlLongValueFlag(tok):
				if !strings.Contains(tok, "=") && i+1 < len(args) {
					i++
				}
			case strings.Contains(tok, "=") || isCurlLongBoolFlag(tok):
				// Self-contained `--flag=val` or known boolean flag.
			default:
				cur.hasUnknownFlag = true
				prevUnknownFlag = true
			}
			continue
		}
		if strings.HasPrefix(tok, "-") && len(tok) > 1 {
			prevUnknownFlag = false
			cluster := tok[1:]
			for j := 0; j < len(cluster); j++ {
				ch := cluster[j]
				switch ch {
				case 'k':
					cur.insecure = true
					res.insecure = true
				case 'O':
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
		addCurlOperand(tok, prevUnknownFlag)
		prevUnknownFlag = false
	}
	flushGroup()
	inspectDownstream(&res, downstream, 0)
	return res
}

func curlInsecureHosts(res dlInspection) ([]string, bool) {
	var hosts []string
	found := false
	for _, grp := range res.curlGroups {
		if !grp.insecure {
			continue
		}
		hasExt := false
		for _, u := range grp.allURLs {
			if !u.isLoopback {
				hasExt = true
				if u.host != "" && !slices.Contains(hosts, u.host) {
					hosts = append(hosts, u.host)
				}
			}
		}
		if hasExt {
			found = true
		}
	}
	return hosts, found
}

// curlDiskDownload computes the external disk download targets, hosts, and
// archive classification across all curl `--next` groups. Loopback-only groups
// never leak writesDisk or targets onto external read-only groups.
func curlDiskDownload(res dlInspection) (targets []string, hosts []string, isArchive bool, writesExternalDisk bool) {
	joinDirWith := func(dir, p string) string {
		if dir != "" && !strings.HasPrefix(p, "/") {
			return path.Join(dir, p)
		}
		return p
	}
	addTarget := func(p string) {
		if p != "" && !slices.Contains(targets, p) {
			targets = append(targets, p)
		}
	}
	addHost := func(h string) {
		if h != "" && !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}

	var diskURLs []parsedURL
	var diskOutPaths []string
	stdoutExt := false

	for _, grp := range res.curlGroups {
		var extURLs []parsedURL
		for _, u := range grp.allURLs {
			if !u.isLoopback {
				extURLs = append(extURLs, u)
			}
		}
		if len(extURLs) == 0 {
			continue
		}

		if !grp.hasUnknownFlag && !grp.hasUnparsedOperand {
			// Clean 1-to-1 curl slot pairing within this `--next` group:
			// prevents phantom targets on mixed `-o /tmp/a.zip url1 -O url2`.
			for k, u := range grp.allURLs {
				if u.isLoopback {
					continue
				}
				if k < len(grp.outputs) {
					spec := grp.outputs[k]
					if spec.remoteName {
						writesExternalDisk = true
						addHost(u.host)
						diskURLs = append(diskURLs, u)
						if base := urlBaseName(u); base != "" {
							t := joinDirWith(grp.outDir, base)
							addTarget(t)
							diskOutPaths = append(diskOutPaths, t)
						}
					} else if isDiskOutputPath(spec.path) {
						writesExternalDisk = true
						addHost(u.host)
						diskURLs = append(diskURLs, u)
						t := joinDirWith(grp.outDir, spec.path)
						addTarget(t)
						diskOutPaths = append(diskOutPaths, t)
					} else if strings.TrimSpace(spec.path) == "-" && res.stdoutWritesDisk {
						stdoutExt = true
						addHost(u.host)
						diskURLs = append(diskURLs, u)
					}
				} else if grp.remoteNameAll {
					writesExternalDisk = true
					addHost(u.host)
					diskURLs = append(diskURLs, u)
					if base := urlBaseName(u); base != "" {
						t := joinDirWith(grp.outDir, base)
						addTarget(t)
						diskOutPaths = append(diskOutPaths, t)
					}
				} else if res.stdoutWritesDisk {
					stdoutExt = true
					addHost(u.host)
					diskURLs = append(diskURLs, u)
				}
			}
			continue
		}

		// Fail-closed fallback when an unrecognized flag or unparsed operand
		// could have shifted slot indices within this group.
		hasRemoteName := grp.remoteNameAll
		grpWritesDisk := false
		for _, spec := range grp.outputs {
			if spec.remoteName {
				hasRemoteName = true
				grpWritesDisk = true
			} else if isDiskOutputPath(spec.path) {
				grpWritesDisk = true
				t := joinDirWith(grp.outDir, spec.path)
				addTarget(t)
				diskOutPaths = append(diskOutPaths, t)
			}
		}
		if hasRemoteName {
			grpWritesDisk = true
			for _, u := range extURLs {
				if base := urlBaseName(u); base != "" {
					t := joinDirWith(grp.outDir, base)
					addTarget(t)
					diskOutPaths = append(diskOutPaths, t)
				}
			}
		}
		if grpWritesDisk {
			writesExternalDisk = true
			for _, u := range extURLs {
				addHost(u.host)
				diskURLs = append(diskURLs, u)
			}
		}
		if res.stdoutWritesDisk {
			stdoutExt = true
			for _, u := range extURLs {
				addHost(u.host)
				diskURLs = append(diskURLs, u)
			}
		}
	}

	if stdoutExt {
		writesExternalDisk = true
		for _, p := range res.outPaths {
			addTarget(p)
			diskOutPaths = append(diskOutPaths, p)
		}
	}
	if !writesExternalDisk {
		return nil, nil, false, false
	}
	return targets, hosts, anyArchiveOrBinary(diskURLs, diskOutPaths), true
}

func isCurlLongBoolFlag(tok string) bool {
	switch tok {
	case "--silent", "--show-error", "--location", "--location-trusted",
		"--fail", "--fail-with-body", "--fail-early", "--compressed",
		"--globoff", "--ipv4", "--ipv6", "--http1.0", "--http1.1", "--http2",
		"--http2-prior-knowledge", "--http3", "--tlsv1", "--tlsv1.0", "--tlsv1.1",
		"--tlsv1.2", "--tlsv1.3", "--no-buffer", "--progress-bar",
		"--no-progress-meter", "--verbose", "--head", "--include",
		"--remote-time", "--create-dirs", "--retry-all-errors",
		"--retry-connrefused", "--netrc", "--netrc-optional", "--anyauth",
		"--basic", "--digest", "--ntlm", "--negotiate", "--ssl", "--ssl-reqd",
		"--tcp-nodelay", "--tr-encoding", "--raw", "--parallel",
		"--parallel-immediate", "--styled-output", "--remove-on-error",
		"--skip-existing", "--clobber", "--no-clobber", "--get", "--append",
		"--disable", "--no-keepalive", "--no-sessionid", "--path-as-is",
		"--proxytunnel", "--use-ascii", "--crlf", "--disable-epsv",
		"--disable-eprt", "--ftp-create-dirs", "--ftp-pasv", "--ssl-no-revoke",
		"--ssl-revoke-best-effort", "--doh-insecure", "--proxy-insecure":
		return true
	}
	return false
}

func isCurlLongValueFlag(tok string) bool {
	switch tok {
	case "--header", "--data", "--data-raw", "--data-binary", "--data-urlencode",
		"--json", "--form", "--form-string", "--url-query",
		"--user", "--user-agent", "--referer", "--cookie", "--cookie-jar",
		"--request", "--write-out", "--max-time", "--connect-timeout",
		"--upload-file", "--config", "--proxy", "--preproxy", "--proxy-header",
		"--proxy-user", "--noproxy", "--ipfs-gateway", "--cert", "--key", "--cacert",
		"--resolve", "--retry", "--retry-delay", "--retry-max-time", "--limit-rate",
		"--range", "--output-dir", "--dump-header", "--interface",
		"--trace", "--trace-ascii", "--stderr",
		"--max-redirs", "--proto", "--proto-redir", "--proto-default",
		"--ciphers", "--tls-max", "--unix-socket", "--abstract-unix-socket",
		"--dns-servers", "--doh-url", "--etag-compare", "--etag-save",
		"--expect100-timeout", "--keepalive-time", "--speed-limit", "--speed-time",
		"--connect-to", "--oauth2-bearer", "--netrc-file", "--pinnedpubkey",
		"--capath", "--crlfile", "--engine", "--ftp-port", "--mail-from", "--mail-rcpt",
		"--aws-sigv4", "--cert-type", "--key-type", "--pass", "--proxy-cacert",
		"--proxy-capath", "--proxy-cert", "--proxy-key", "--time-cond", "--rate",
		"--parallel-max", "--max-filesize", "--continue-at", "--variable", "--expand-url":
		return true
	}
	return false
}

func inspectWget(args []string, redirs []redir, downstream []stage) dlInspection {
	var res dlInspection
	var spider, stdoutOnly bool
	var allURLs []parsedURL
	var varOperands []string
	for _, r := range redirs {
		if isStdoutDiskRedir(r) {
			stdoutOnly = false
			res.writesDisk = true
			res.stdoutWritesDisk = true
			res.outPaths = append(res.outPaths, r.target)
		}
	}
	addWgetOperand := func(tok string) {
		if u, ok := parseDownloadURL(tok); ok {
			allURLs = append(allURLs, u)
			if !u.isLoopback {
				res.urls = append(res.urls, u)
				if u.host != "" && !slices.Contains(res.hosts, u.host) {
					res.hosts = append(res.hosts, u.host)
				}
			}
			return
		}
		if looksLikeVarURLOperand(tok) {
			varOperands = append(varOperands, tok)
		}
	}
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			for _, rest := range args[i+1:] {
				addWgetOperand(rest)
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
				tok == "--tries" || tok == "--timeout" || tok == "--post-data" || tok == "--referer" ||
				tok == "--ca-certificate" || tok == "--certificate" || tok == "--private-key" ||
				tok == "--wait" || tok == "--limit-rate" || tok == "--output-file" || tok == "--append-output":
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
				if ch == 'U' || ch == 'T' || ch == 't' || ch == 'o' || ch == 'a' || ch == 'w' {
					if j == len(cluster)-1 && i+1 < len(args) {
						i++
					}
					break
				}
			}
			continue
		}
		addWgetOperand(tok)
	}
	if len(allURLs) == 0 && len(varOperands) > 0 {
		for _, vo := range varOperands {
			res.urls = append(res.urls, parsedURL{raw: vo, urlPath: varURLPath(vo)})
		}
	}
	if spider {
		res.urls = nil
		return res
	}
	inspectDownstream(&res, downstream, 0)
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
	var stdoutOnly, forceSeq bool
	var allURLs []parsedURL
	var varOperands []string
	for _, r := range redirs {
		if isStdoutDiskRedir(r) {
			stdoutOnly = false
			res.writesDisk = true
			res.stdoutWritesDisk = true
			res.outPaths = append(res.outPaths, r.target)
		}
	}
	addOperand := func(tok string) {
		if u, ok := parseDownloadURL(tok); ok {
			allURLs = append(allURLs, u)
			if !u.isLoopback {
				res.urls = append(res.urls, u)
				if u.host != "" && !slices.Contains(res.hosts, u.host) {
					res.hosts = append(res.hosts, u.host)
				}
			}
			return
		}
		if looksLikeVarURLOperand(tok) {
			varOperands = append(varOperands, tok)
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
		case prog == "aria2c" && (tok == "-Z" || low == "--force-sequential" || low == "--force-sequential=true"):
			forceSeq = true
		case prog == "aria2c" && strings.HasPrefix(low, "--checksum="):
			val := strings.TrimSpace(strings.Trim(tok[len("--checksum="):], `"'`))
			if aria2cChecksumRE.MatchString(val) {
				res.selfVerified = true
			}
		case prog == "aria2c" && low == "--checksum" && i+1 < len(args):
			i++
			val := strings.TrimSpace(strings.Trim(args[i], `"'`))
			if aria2cChecksumRE.MatchString(val) {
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
			addOperand(tok)
		}
	}
	if len(allURLs) == 0 && len(varOperands) > 0 {
		for _, vo := range varOperands {
			res.urls = append(res.urls, parsedURL{raw: vo, urlPath: varURLPath(vo)})
		}
	}
	if forceSeq && len(res.urls) > 1 {
		// In aria2c --force-sequential mode with multiple distinct URLs, a
		// single --checksum cannot verify every distinct file.
		res.selfVerified = false
	}
	inspectDownstream(&res, downstream, 0)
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

func inspectDownstream(res *dlInspection, downstream []stage, depth int) {
	if depth > maxSubshellDepth {
		return
	}
	for _, st := range downstream {
		args, redirs := splitArgsAndRedirs(st.tokens)
		if subBody := extractSubshellToken(st.tokens); subBody != "" {
			for _, pl := range parsePipelines(subBody) {
				inspectDownstream(res, pl.stages, depth+1)
			}
		}
		args = unwrapCommand(args)
		if len(args) > 0 {
			prog := strings.ToLower(path.Base(args[0]))
			if isPosixShell(prog) {
				if sub := extractShellCScript(args[1:]); sub != "" {
					for _, pl := range parsePipelines(sub) {
						inspectDownstream(res, pl.stages, depth+1)
					}
				} else if interpreterExecutesStdin(prog, args[1:]) {
					res.pipesShell = true
				}
			} else if interpreterExecutesStdin(prog, args[1:]) {
				res.pipesShell = true
			}
			if archiveExtractors[prog] {
				res.pipedExtract = true
			}
			if prog == "tee" {
				for _, a := range args[1:] {
					if strings.HasPrefix(a, ">(") && strings.HasSuffix(a, ")") {
						for _, pl := range parsePipelines(a[2 : len(a)-1]) {
							inspectDownstream(res, pl.stages, depth+1)
						}
						continue
					}
					if !strings.HasPrefix(a, "-") && isDiskOutputPath(a) {
						res.writesDisk = true
						res.stdoutWritesDisk = true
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
							res.stdoutWritesDisk = true
							res.outPaths = append(res.outPaths, target)
						}
					}
				}
			}
		}
		for _, r := range redirs {
			if strings.HasPrefix(r.target, ">(") && strings.HasSuffix(r.target, ")") {
				for _, pl := range parsePipelines(r.target[2 : len(r.target)-1]) {
					inspectDownstream(res, pl.stages, depth+1)
				}
				continue
			}
			if isStdoutDiskRedir(r) {
				res.writesDisk = true
				res.stdoutWritesDisk = true
				res.outPaths = append(res.outPaths, r.target)
			}
		}
	}
}

// interpreterExecutesStdin reports whether invoking prog with args executes
// stdin as code (e.g. `bash`, `sh -s`, `python3`, `python3 -`, `node`, `perl`,
// `ruby`), rather than running a local module (`python3 -m json.tool`), an
// inline script (`python3 -c '...'`, `node -e '...'`, `perl -pe '...'`), or a
// local script file (`python3 parse.py`).
func interpreterExecutesStdin(prog string, args []string) bool {
	switch {
	case isPosixShell(prog) || prog == "csh" || prog == "tcsh" || prog == "fish":
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				if i+1 >= len(args) {
					return true
				}
				return isStdinPath(args[i+1])
			}
			if a == "-" {
				return true
			}
			if !strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "+") {
				return isStdinPath(a)
			}
			if strings.HasPrefix(a, "--") {
				if a == "--rcfile" || a == "--init-file" {
					i++
				}
				continue
			}
			flags := a[1:]
			optArgs := 0
			for _, ch := range flags {
				if ch == 'o' || ch == 'O' {
					optArgs++
				} else if ch == 's' && strings.HasPrefix(a, "-") {
					return true
				} else if ch == 'c' && strings.HasPrefix(a, "-") {
					return false
				}
			}
			i += optArgs
		}
		return true

	case isPythonProg(prog):
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				if i+1 >= len(args) {
					return true
				}
				return isStdinPath(args[i+1])
			}
			if a == "-" {
				return true
			}
			if strings.HasPrefix(a, "--") {
				if a == "--check-hash-based-pycs" {
					i++
				}
				continue
			}
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				cluster := a[1:]
				for j := 0; j < len(cluster); j++ {
					switch cluster[j] {
					case 'c', 'm':
						return false
					case 'W', 'X':
						if j == len(cluster)-1 && i+1 < len(args) {
							i++
						}
						j = len(cluster)
					}
				}
				continue
			}
			return isStdinPath(a)
		}
		return true

	case prog == "node" || prog == "nodejs":
		valueFlags := map[string]bool{
			"-r": true, "--require": true, "--import": true, "--loader": true,
			"--experimental-loader": true, "--env-file": true, "--conditions": true,
			"-C": true, "--input-type": true, "--title": true,
			"--redirect-warnings": true, "--heapsnapshot-signal": true,
			"--diagnostic-dir": true, "--cpu-prof-dir": true, "--heap-prof-dir": true,
		}
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				if i+1 >= len(args) {
					return true
				}
				return isStdinPath(args[i+1])
			}
			if a == "-" {
				return true
			}
			if a == "--eval" || a == "--print" || strings.HasPrefix(a, "--eval=") || strings.HasPrefix(a, "--print=") {
				return false
			}
			if valueFlags[a] {
				i++
				continue
			}
			if strings.HasPrefix(a, "--") {
				continue
			}
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				for j := 1; j < len(a); j++ {
					if a[j] == 'e' || a[j] == 'p' {
						return false
					}
					if a[j] == 'r' || a[j] == 'C' {
						if j == len(a)-1 && i+1 < len(args) {
							i++
						}
						break
					}
				}
				continue
			}
			return isStdinPath(a)
		}
		return true

	case prog == "perl":
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				if i+1 >= len(args) {
					return true
				}
				return isStdinPath(args[i+1])
			}
			if a == "-" {
				return true
			}
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				for j := 1; j < len(a); j++ {
					if a[j] == 'e' || a[j] == 'E' {
						return false
					}
					if a[j] == 'I' || a[j] == 'M' || a[j] == 'm' || a[j] == 'x' || a[j] == 'C' {
						if j == len(a)-1 && i+1 < len(args) {
							i++
						}
						break
					}
				}
				continue
			}
			return isStdinPath(a)
		}
		return true

	case prog == "ruby":
		for i := 0; i < len(args); i++ {
			a := args[i]
			if a == "--" {
				if i+1 >= len(args) {
					return true
				}
				return isStdinPath(args[i+1])
			}
			if a == "-" {
				return true
			}
			if strings.HasPrefix(a, "--") {
				if a == "--encoding" || a == "--external-encoding" || a == "--internal-encoding" {
					i++
				}
				continue
			}
			if strings.HasPrefix(a, "-") && len(a) > 1 {
				for j := 1; j < len(a); j++ {
					if a[j] == 'e' {
						return false
					}
					if a[j] == 'I' || a[j] == 'r' || a[j] == 'C' || a[j] == 'F' || a[j] == 'K' || a[j] == 'E' || a[j] == 'W' {
						if j == len(a)-1 && i+1 < len(args) {
							i++
						}
						break
					}
				}
				continue
			}
			return isStdinPath(a)
		}
		return true
	}
	return false
}

func isPythonProg(prog string) bool {
	if prog == "python" || prog == "python2" || prog == "python3" {
		return true
	}
	if strings.HasPrefix(prog, "python3.") || strings.HasPrefix(prog, "python2.") {
		rest := prog[len("python3."):]
		if rest == "" {
			return false
		}
		for i := 0; i < len(rest); i++ {
			if rest[i] < '0' || rest[i] > '9' {
				return false
			}
		}
		return true
	}
	return false
}

// parseDownloadURL parses explicit-scheme URLs (including braced variable hosts
// like `https://${HOST}/a.zip` and curl globs) as well as schemeless curl/wget
// URLs (`naciscdn.org/a.zip`, `evil.example/install.sh`, `localhost:8080/ok.zip`).
func parseDownloadURL(raw string) (parsedURL, bool) {
	s := strings.Trim(strings.TrimSpace(raw), `"'(),;`)
	if s == "" || strings.HasPrefix(s, "-") {
		return parsedURL{}, false
	}

	// 1. Explicit scheme (`scheme://...`).
	if idx := strings.Index(s, "://"); idx > 0 {
		scheme := strings.ToLower(s[:idx])
		if scheme != "http" && scheme != "https" && scheme != "ftp" && scheme != "ftps" {
			return parsedURL{}, false
		}
		if u, err := url.Parse(s); err == nil && u.Hostname() != "" {
			host := strings.ToLower(u.Hostname())
			return parsedURL{
				raw:        u.String(),
				host:       host,
				urlPath:    u.Path,
				isLoopback: isLoopbackHost(host),
			}, true
		}
		// Fallback for URLs rejected by net/url (e.g. `https://${HOST}/a.zip`
		// or curl globs `https://cdn.example.org/{a,b}.zip`).
		rest := s[idx+3:]
		authority, urlPath := splitAuthorityAndPath(rest)
		host := extractHostFromAuthority(authority)
		if host == "" {
			return parsedURL{}, false
		}
		lowHost := strings.ToLower(host)
		if strings.ContainsAny(lowHost, "${}") {
			// Dynamic/variable host: treat as external (non-loopback), omit
			// raw variable syntax from displayed host list.
			return parsedURL{
				raw:        s,
				host:       "",
				urlPath:    urlPath,
				isLoopback: false,
			}, true
		}
		return parsedURL{
			raw:        s,
			host:       lowHost,
			urlPath:    urlPath,
			isLoopback: isLoopbackHost(lowHost),
		}, true
	}

	// 2. Schemeless URL (`naciscdn.org/a.zip`, `localhost:8080/ok.zip`, `1.2.3.4/file`).
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, ".") || strings.HasPrefix(s, "~") ||
		strings.HasPrefix(s, "$") || strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") {
		return parsedURL{}, false
	}
	authority, urlPath := splitAuthorityAndPath(s)
	if authority == "" {
		return parsedURL{}, false
	}
	hostPart, hasPort := splitSchemelessHostPort(authority)
	if hostPart == "" {
		return parsedURL{}, false
	}
	lowHost := strings.ToLower(hostPart)
	hasSlash := strings.HasPrefix(urlPath, "/")
	if isLoopbackHost(lowHost) {
		if !hasPort && !hasSlash {
			return parsedURL{}, false
		}
		return parsedURL{
			raw:        s,
			host:       lowHost,
			urlPath:    urlPath,
			isLoopback: true,
		}, true
	}
	if !hasPort && !hasSlash {
		return parsedURL{}, false
	}
	if !looksLikeDomainOrIP(lowHost) {
		return parsedURL{}, false
	}
	return parsedURL{
		raw:        s,
		host:       lowHost,
		urlPath:    urlPath,
		isLoopback: false,
	}, true
}

func splitAuthorityAndPath(rest string) (authority, urlPath string) {
	endAuth := len(rest)
	for i := 0; i < len(rest); i++ {
		if rest[i] == '/' || rest[i] == '?' || rest[i] == '#' {
			endAuth = i
			break
		}
	}
	authority = rest[:endAuth]
	tail := rest[endAuth:]
	if strings.HasPrefix(tail, "/") {
		endPath := len(tail)
		for i := 0; i < len(tail); i++ {
			if tail[i] == '?' || tail[i] == '#' {
				endPath = i
				break
			}
		}
		urlPath = tail[:endPath]
	}
	return authority, urlPath
}

func extractHostFromAuthority(authority string) string {
	if at := strings.LastIndex(authority, "@"); at >= 0 {
		authority = authority[at+1:]
	}
	if authority == "" {
		return ""
	}
	if strings.HasPrefix(authority, "[") {
		if closeIdx := strings.Index(authority, "]"); closeIdx > 1 {
			return authority[1:closeIdx]
		}
		return ""
	}
	// Strip `:port` only outside `${...}` parameter expansions.
	braceDepth := 0
	colonIdx := -1
	for i := 0; i < len(authority); i++ {
		switch authority[i] {
		case '{':
			braceDepth++
		case '}':
			if braceDepth > 0 {
				braceDepth--
			}
		case ':':
			if braceDepth == 0 {
				colonIdx = i
			}
		}
	}
	if colonIdx > 0 {
		return authority[:colonIdx]
	}
	return authority
}

func splitSchemelessHostPort(authority string) (host string, hasPort bool) {
	if at := strings.LastIndex(authority, "@"); at >= 0 {
		authority = authority[at+1:]
	}
	if idx := strings.LastIndex(authority, ":"); idx > 0 {
		portStr := authority[idx+1:]
		if port, err := strconv.Atoi(portStr); err == nil && port > 0 && port <= 65535 {
			return authority[:idx], true
		}
		return "", false
	}
	return authority, false
}

func looksLikeDomainOrIP(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil && addr.Is4() {
		return true
	}
	if !strings.Contains(host, ".") {
		return false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return false
	}
	for _, lbl := range labels {
		if lbl == "" || lbl[0] == '-' || lbl[len(lbl)-1] == '-' {
			return false
		}
		for i := 0; i < len(lbl); i++ {
			c := lbl[i]
			if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	tld := labels[len(labels)-1]
	if len(tld) < 2 {
		return false
	}
	for i := 0; i < len(tld); i++ {
		if tld[i] < 'a' || tld[i] > 'z' {
			return false
		}
	}
	return true
}

func looksLikeVarURLOperand(tok string) bool {
	s := strings.Trim(strings.TrimSpace(tok), `"'`)
	return strings.HasPrefix(s, "$") && len(s) >= 2 && !strings.HasPrefix(s, "$(")
}

func varURLPath(tok string) string {
	s := strings.Trim(strings.TrimSpace(tok), `"'`)
	if idx := strings.Index(s, "/"); idx >= 0 {
		return s[idx:]
	}
	return ""
}

func urlBaseName(u parsedURL) string {
	if u.urlPath == "" {
		return ""
	}
	base := path.Base(u.urlPath)
	if base == "" || base == "." || base == "/" {
		return ""
	}
	return base
}

func isLoopbackHost(host string) bool {
	return host == "" || host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "0.0.0.0" || strings.HasSuffix(host, ".localhost")
}

func isStdoutDiskRedir(r redir) bool {
	switch r.op {
	case ">", ">>", ">|", "1>", "1>>", "1>|", "&>", "&>>":
		return isDiskOutputPath(r.target)
	case ">&", "1>&":
		if isFDTarget(r.target) {
			return false
		}
		return isDiskOutputPath(r.target)
	default:
		return false
	}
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
	if t == "" || t == "-" || t == "/dev/null" {
		return false
	}
	if strings.HasPrefix(t, ">(") || strings.HasPrefix(t, "<(") {
		return false
	}
	return true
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
	// Default URL-derived targets (e.g. wget/aria2c/fetch without -O, even if
	// stdout was redirected via `> file`, honoring -P / --directory-prefix).
	if len(out) == 0 || res.writesDefaultURLFile {
		for _, u := range res.urls {
			if base := urlBaseName(u); base != "" {
				add(joinDirWith(res.outDir, base))
			}
		}
	}
	return out
}

func anyArchiveOrBinary(urls []parsedURL, outPaths []string) bool {
	for _, p := range outPaths {
		if hasArchiveOrBinaryExt(p) {
			return true
		}
	}
	for _, u := range urls {
		if hasArchiveOrBinaryExt(u.urlPath) {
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

// unwrapCommand strips leading shell prompts, shell control keywords
// (`if`/`then`/`elif`/`else`/`do`/`while`/`until`/`!`/`{`), Makefile recipe
// prefixes (`@`, `+`, `-`), Dockerfile `RUN [--mount=...]`, CI workflow `run:`,
// `VAR=value` assignments, and wrapper commands (`env`, `sudo`, `doas`,
// `pkexec`, `command`, `exec`, `nohup`, `time`).
func unwrapCommand(args []string) []string {
	for len(args) > 0 {
		head := args[0]

		// Strip Makefile recipe prefixes (`@curl`, `@-curl`, `+@curl`, `-curl`).
		if stripped, ok := stripMakefilePrefix(head); ok {
			if stripped == "" {
				args = args[1:]
				continue
			}
			args = append([]string{stripped}, args[1:]...)
			head = stripped
		}

		switch {
		case head == "$" || head == "-" || head == "!" || head == "{" || head == "}":
			args = args[1:]
			continue
		case head == "if" || head == "then" || head == "elif" || head == "else" ||
			head == "do" || head == "while" || head == "until":
			args = args[1:]
			continue
		case strings.EqualFold(head, "RUN"):
			args = args[1:]
			// Strip BuildKit Dockerfile flags (`RUN --mount=... --network=...`).
			for len(args) > 0 && strings.HasPrefix(args[0], "--") {
				if args[0] == "--" {
					args = args[1:]
					break
				}
				args = args[1:]
			}
			continue
		case strings.EqualFold(head, "run:"):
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
		case "command":
			args = stripCommandBuiltinArgs(args[1:])
			continue
		case "exec":
			args = stripExecArgs(args[1:])
			continue
		case "time":
			args = stripTimeArgs(args[1:])
			continue
		case "nohup":
			args = stripDoubleDash(args[1:])
			continue
		}
		break
	}
	return args
}

func stripMakefilePrefix(head string) (string, bool) {
	if head == "" {
		return head, false
	}
	// `@` and `+` are never valid normal command prefixes outside Makefile recipes.
	if head[0] == '@' || head[0] == '+' {
		return strings.TrimLeft(head, "@+-"), true
	}
	// A leading `-` attached to a known command/wrapper/keyword (e.g. `-curl`,
	// `-@curl`, `-sh`) is a Makefile ignore-error recipe prefix.
	if head[0] == '-' && len(head) > 1 && head[1] != '-' {
		rest := strings.TrimLeft(head, "@+-")
		if rest != "" {
			base := strings.ToLower(path.Base(rest))
			if head[1] == '@' || head[1] == '+' || isKnownCommandOrWrapper(base) {
				return rest, true
			}
		}
	}
	return head, false
}

func isKnownCommandOrWrapper(prog string) bool {
	switch prog {
	case "curl", "wget", "aria2c", "fetch", "iwr", "invoke-webrequest",
		"sh", "bash", "zsh", "dash", "ksh", "ash",
		"env", "sudo", "doas", "pkexec", "command", "exec", "nohup", "time",
		"if", "then", "elif", "else", "do", "while", "until",
		"gpg", "gpg2", "gpgv", "gpgv2", "cosign", "minisign", "openssl":
		return true
	}
	return hashProgs[prog]
}

func stripCommandBuiltinArgs(args []string) []string {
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
		// `command -v` / `command -V` only queries the path, never executes.
		if strings.ContainsAny(tok[1:], "vV") {
			return nil
		}
		i++
	}
	if i >= len(args) {
		return nil
	}
	return args[i:]
}

func stripExecArgs(args []string) []string {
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
		if tok == "-a" && i+1 < len(args) {
			i += 2
			continue
		}
		i++
	}
	if i >= len(args) {
		return nil
	}
	return args[i:]
}

func stripTimeArgs(args []string) []string {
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
		if (tok == "-f" || tok == "--format" || tok == "-o" || tok == "--output") && i+1 < len(args) {
			i += 2
			continue
		}
		i++
	}
	if i >= len(args) {
		return nil
	}
	return args[i:]
}

func stripDoubleDash(args []string) []string {
	if len(args) > 0 && args[0] == "--" {
		return args[1:]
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
		if tok == "-u" || tok == "--unset" || tok == "-C" || tok == "--chdir" || tok == "-S" || tok == "--split-string" {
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

// scanBalancedParen scans from start (immediately after an opening `(`) until
// the matching closing `)`, respecting single/double quotes and backslash
// escapes. Returns the inner substring, the index of the closing `)`, and ok.
func scanBalancedParen(s string, start int) (inner string, endIdx int, ok bool) {
	depth := 1
	var quote byte
	for j := start; j < len(s); j++ {
		ch := s[j]
		if quote == '\'' {
			if ch == '\'' {
				quote = 0
			}
			continue
		}
		if quote == '"' {
			if ch == '\\' && j+1 < len(s) {
				j++
				continue
			}
			if ch == '"' {
				quote = 0
			}
			continue
		}
		if ch == '\\' && j+1 < len(s) {
			j++
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		switch ch {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[start:j], j, true
			}
		}
	}
	return "", start, false
}

// scanBalancedBrace scans from start (immediately after `{` followed by
// whitespace) until a matching closing `}` outside quotes, respecting nested
// brace groups.
func scanBalancedBrace(s string, start int) (inner string, endIdx int, ok bool) {
	depth := 1
	var quote byte
	for j := start; j < len(s); j++ {
		ch := s[j]
		if quote == '\'' {
			if ch == '\'' {
				quote = 0
			}
			continue
		}
		if quote == '"' {
			if ch == '\\' && j+1 < len(s) {
				j++
				continue
			}
			if ch == '"' {
				quote = 0
			}
			continue
		}
		if ch == '\\' && j+1 < len(s) {
			j++
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		switch ch {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[start:j], j, true
			}
		}
	}
	return "", start, false
}

// scanBacktick scans from start (immediately after an opening `` ` ``) until
// the closing unescaped backtick.
func scanBacktick(s string, start int, inDoubleQuote bool) (inner string, endIdx int, ok bool) {
	var b strings.Builder
	for j := start; j < len(s); j++ {
		ch := s[j]
		if ch == '\\' && j+1 < len(s) {
			next := s[j+1]
			if next == '`' || next == '$' || next == '\\' || (inDoubleQuote && next == '"') {
				b.WriteByte(next)
				j++
				continue
			}
		}
		if ch == '`' {
			return b.String(), j, true
		}
		b.WriteByte(ch)
	}
	return "", start, false
}

// parsePipelines performs quote-aware, continuation-aware, comment-stripping
// shell tokenization into statements (pipelines) and pipe stages.
func parsePipelines(s string) []pipeline {
	var pipelines []pipeline
	var curStages []stage
	var curToks []token
	var cur strings.Builder
	var curSubsts []string

	var quote byte
	inTok := false
	tokQuoted := false

	stageStart := 0
	pipeStart := 0

	flushWord := func() {
		if inTok {
			curToks = append(curToks, token{
				kind:   tokWord,
				val:    cur.String(),
				quoted: tokQuoted,
				substs: curSubsts,
			})
			cur.Reset()
			curSubsts = nil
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

		// Inside double quotes: handle escapes, line continuations, command
		// substitutions `$(...)` and `` `...` ``, and closing quote.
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
			if ch == '$' && i+1 < len(s) && s[i+1] == '(' {
				if inner, endIdx, ok := scanBalancedParen(s, i+2); ok {
					cur.WriteString("$(")
					cur.WriteString(inner)
					cur.WriteByte(')')
					curSubsts = append(curSubsts, inner)
					i = endIdx
					continue
				}
			}
			if ch == '`' {
				if inner, endIdx, ok := scanBacktick(s, i+1, true); ok {
					cur.WriteByte('`')
					cur.WriteString(inner)
					cur.WriteByte('`')
					curSubsts = append(curSubsts, inner)
					i = endIdx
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

		// Outside quotes:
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

		// Command substitution `$(...)`.
		if ch == '$' && i+1 < len(s) && s[i+1] == '(' {
			if inner, endIdx, ok := scanBalancedParen(s, i+2); ok {
				cur.WriteString("$(")
				cur.WriteString(inner)
				cur.WriteByte(')')
				curSubsts = append(curSubsts, inner)
				inTok = true
				i = endIdx
				continue
			}
		}

		// Backtick command substitution `` `...` ``.
		if ch == '`' {
			if inner, endIdx, ok := scanBacktick(s, i+1, false); ok {
				cur.WriteByte('`')
				cur.WriteString(inner)
				cur.WriteByte('`')
				curSubsts = append(curSubsts, inner)
				inTok = true
				i = endIdx
				continue
			}
		}

		// Process substitution `<(...)` and `>(...)`.
		if (ch == '<' || ch == '>') && i+1 < len(s) && s[i+1] == '(' {
			if inner, endIdx, ok := scanBalancedParen(s, i+2); ok {
				flushWord()
				curToks = append(curToks, token{
					kind:   tokWord,
					val:    string(ch) + "(" + inner + ")",
					substs: []string{inner},
				})
				i = endIdx
				continue
			}
		}

		// Standalone subshell `(...)` at the start of a word.
		if ch == '(' && !inTok {
			if inner, endIdx, ok := scanBalancedParen(s, i+1); ok {
				curToks = append(curToks, token{kind: tokSubshell, val: inner})
				i = endIdx
				continue
			}
			continue
		}

		// Standalone brace group `{ ...; }` at the start of a stage.
		if ch == '{' && !inTok && len(curToks) == 0 && i+1 < len(s) &&
			(s[i+1] == ' ' || s[i+1] == '\t' || s[i+1] == '\n' || s[i+1] == '\r') {
			if inner, endIdx, ok := scanBalancedBrace(s, i+1); ok {
				curToks = append(curToks, token{kind: tokSubshell, val: inner})
				i = endIdx
				continue
			}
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
		case '<':
			fdPrefix := ""
			if inTok && !tokQuoted && cur.String() == "0" {
				fdPrefix = "0"
				cur.Reset()
				inTok = false
			} else {
				flushWord()
			}
			op := fdPrefix + "<"
			if i+1 < len(s) {
				switch s[i+1] {
				case '<':
					op += "<"
					i++
					if i+1 < len(s) && (s[i+1] == '<' || s[i+1] == '-') {
						op += string(s[i+1])
						i++
					}
				case '&', '>':
					op += string(s[i+1])
					i++
				}
			}
			curToks = append(curToks, token{kind: tokRedir, val: op})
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
