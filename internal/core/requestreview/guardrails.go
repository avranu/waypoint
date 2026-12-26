package requestreview

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/lazyre"
	"git.jmann.me/claude/waypoint/internal/redact"
)

var (
	guardPipelineSplitRE = lazyre.New(`\n|;|&&|\|\||\$\(`)
	guardEnvAssignRE     = lazyre.New(`^(\$\s+|[A-Za-z_][A-Za-z0-9_]*=\S*\s+)+`)
	guardURLRE           = lazyre.New(`(?i)\b(?:https?|ftps?)://[^\s"'` + "`" + `<>|;()]+`)
	guardPipeShellRE     = lazyre.New(`(?i)\b(curl|wget)\b[^\n]*\|\s*(sudo\s+)?(ba|z)?sh\b`)
	guardIntegrityRE     = lazyre.New(`(?i)` +
		`(?:\b(?:sha256sum|sha512sum|sha384sum|sha1sum|shasum|b2sum)\b[^\n;|&]*(?:\s(?:-c|--check)\b))` +
		`|(?:\bgpg2?\b[^\n;|&]*--verify\b)` +
		`|(?:\bgpgv2?\b)` +
		`|(?:\bcosign\s+verify\b)` +
		`|(?:\bminisign\b[^\n;|&]*\s-V\b)` +
		`|(?:\bopenssl\s+dgst\b[^\n;|&]*-verify\b)` +
		`|(?:\baria2c\b[^\n;|&]*--checksum=)` +
		`|(?:\b(?:sha256sum|sha512sum|sha384sum|shasum|b2sum)\b[\s\S]*\b[0-9a-f]{64,128}\b)` +
		`|(?:\b[0-9a-f]{64,128}\b[\s\S]*\b(?:sha256sum|sha512sum|sha384sum|shasum|b2sum)\b)`)
	guardBypassHintRE = lazyre.New(`(?i)\b(guard\s+blocks?|blocked\s+by\s+(?:the\s+)?(?:egress|network|domain|safety)?\s*guard|egress\s+(?:guard|proxy|block)|blocks?\s+agents?\s+from\s+fetching)\b`)
)

var guardArchiveExts = map[string]bool{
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

var guardExtractors = map[string]bool{
	"tar": true, "gtar": true, "bsdtar": true,
	"unzip": true, "funzip": true, "7z": true, "7za": true, "7zz": true,
	"gunzip": true, "bunzip2": true, "unxz": true, "unzstd": true,
	"gzip": true, "bzip2": true, "xz": true, "zstd": true,
	"cpio": true, "dpkg": true, "rpm": true,
}

const guardCurlShortValueFlags = "AbcCdDeEFHKmQrtTuUwxXz"

// ApplyGuardrails runs independent deterministic checks against the request's
// actionable payloads (commands, tool calls, shell-like diffs) after model
// normalization so a weak or complacent reviewer can never rubber-stamp an
// unverified remote artifact download, TLS verification bypass, or piped
// download-to-shell as "appropriate" (WP-2864).
//
// When the model already returned "concerns" or "misdirected", its verdict and
// summary are left intact.
func ApplyGuardrails(in Input, rev *Review) {
	if rev == nil || rev.Verdict != VerdictAppropriate {
		return
	}
	issues := detectGuardrailFindings(in)
	if len(issues) == 0 {
		return
	}

	seen := make(map[string]bool, len(rev.Findings)+len(issues))
	for _, f := range rev.Findings {
		seen[strings.ToLower(strings.TrimSpace(f.Title))] = true
	}
	added := 0
	for _, f := range issues {
		key := strings.ToLower(strings.TrimSpace(f.Title))
		if seen[key] {
			continue
		}
		seen[key] = true
		rev.Findings = append(rev.Findings, f)
		added++
	}
	if added == 0 && !slices.ContainsFunc(rev.Findings, func(f Finding) bool { return f.Severity == SeverityHigh }) {
		return
	}
	slices.SortStableFunc(rev.Findings, func(a, b Finding) int {
		return severityRank(a.Severity) - severityRank(b.Severity)
	})
	if len(rev.Findings) > maxFindings {
		rev.Findings = rev.Findings[:maxFindings]
	}

	rev.Verdict = VerdictConcerns
	note := fmt.Sprintf("Escalated to concerns by deterministic supply-chain guardrail: %s.", issues[0].Title)
	if s := strings.TrimSpace(rev.Summary); s != "" {
		rev.Summary = kernel.ClipRunes(note+" (Model summary: "+s+")", maxSummaryRunes)
	} else {
		rev.Summary = kernel.ClipRunes(note, maxSummaryRunes)
	}
	if strings.TrimSpace(rev.SuggestedAlternative) == "" {
		rev.SuggestedAlternative = "Verify whether an existing self-hosted service or authoritative API solves this instead of downloading static external files; if a download is genuinely required, use an authoritative source and verify a pinned cryptographic checksum or signature."
	}
}

func detectGuardrailFindings(in Input) []Finding {
	var snippets []string
	for _, c := range in.Cells {
		if strings.TrimSpace(c.Command) != "" {
			snippets = append(snippets, c.Command)
		}
	}
	if in.Tool != nil {
		if cmd := extractGuardToolCmd(in.Tool.Name, in.Tool.Input); cmd != "" {
			snippets = append(snippets, cmd)
		}
	}
	for _, f := range in.Files {
		if f.Diff == "" || !isGuardShellPath(f.Path) {
			continue
		}
		var added []string
		for _, line := range strings.Split(f.Diff, "\n") {
			if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++ ") {
				added = append(added, line[1:])
			}
		}
		if len(added) > 0 {
			snippets = append(snippets, strings.Join(added, "\n"))
		}
	}
	if len(snippets) == 0 {
		return nil
	}

	egressBlocked := mentionsGuardBypass(in)
	var out []Finding
	seen := map[string]bool{}
	add := func(title, detail string) {
		if seen[title] {
			return
		}
		seen[title] = true
		out = append(out, Finding{
			Severity: SeverityHigh,
			Category: CategoryRisk,
			Title:    kernel.ClipRunes(title, maxTitleRunes),
			Detail:   kernel.ClipRunes(detail, maxDetailRunes),
		})
	}

	for _, raw := range snippets {
		if m := guardPipeShellRE.FindString(raw); m != "" {
			add("Remote download piped directly into a shell",
				fmt.Sprintf("Command executes remote content without inspection or integrity verification (%s).", kernel.Excerpt(redact.Command(m), 140)))
		}
		verified := guardIntegrityRE.MatchString(stripGuardShellComments(raw))
		for _, pipeline := range guardPipelineSplitRE.Split(raw, -1) {
			pipeline = strings.TrimSpace(pipeline)
			if pipeline == "" {
				continue
			}
			stages := strings.Split(pipeline, "|")
			for i, stage := range stages {
				cmd := cleanGuardStage(stage)
				if cmd == "" {
					continue
				}
				fields := tokenizeGuardShell(cmd)
				if len(fields) == 0 {
					continue
				}
				prog := strings.ToLower(path.Base(fields[0]))
				downstream := stages[i+1:]
				var res guardDownloadResult
				switch prog {
				case "curl":
					res = inspectGuardCurl(cmd, fields[1:], downstream)
				case "wget":
					res = inspectGuardWget(cmd, fields[1:], downstream)
				case "aria2c", "fetch", "iwr", "invoke-webrequest":
					res = inspectGuardGeneric(cmd, fields[1:])
				default:
					continue
				}
				if res.insecure {
					add("TLS certificate verification disabled in remote fetch",
						fmt.Sprintf("Command disables TLS validation (%s), exposing the download to MITM tampering.", kernel.Excerpt(redact.Command(cmd), 140)))
				}
				if len(res.urls) == 0 || verified || (!res.writesDisk && !res.pipedExtract) {
					continue
				}
				hosts := uniqueHosts(res.urls)
				hostLabel := strings.Join(hosts, ", ")
				egressNote := ""
				if egressBlocked {
					egressNote = " The request also asks a person to work around an agent egress/domain block."
				}
				if res.pipedExtract || anyGuardArchive(res.urls, res.outPaths) {
					add("Unverified remote archive or binary download without checksum verification",
						fmt.Sprintf("Downloads an unverified archive/binary/dataset from %s without pinned cryptographic checksum/signature verification, domain-ownership/age checks, or proof that an existing service/API cannot answer this need (potential prompt-injection/malware and ongoing local maintenance risk).%s", hostLabel, egressNote))
				} else {
					add("Unverified remote file download without checksum verification",
						fmt.Sprintf("Downloads a remote file to disk from %s without pinned cryptographic checksum/signature verification or domain provenance checks (potential supply-chain or prompt-injection risk).%s", hostLabel, egressNote))
				}
			}
		}
	}
	return out
}

type guardDownloadResult struct {
	insecure     bool
	writesDisk   bool
	pipedExtract bool
	urls         []string
	outPaths     []string
}

func inspectGuardCurl(raw string, args []string, downstream []string) guardDownloadResult {
	var res guardDownloadResult
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			for _, rest := range args[i+1:] {
				if isGuardExternalURL(rest) {
					res.urls = append(res.urls, rest)
				}
			}
			break
		}
		if strings.HasPrefix(tok, ">") || strings.HasPrefix(tok, "1>") {
			target := strings.TrimLeft(strings.TrimPrefix(tok, "1"), ">")
			if target == "" && i+1 < len(args) {
				i++
				target = args[i]
			}
			if isGuardDiskPath(target) {
				res.writesDisk = true
				res.outPaths = append(res.outPaths, target)
			}
			continue
		}
		if strings.HasPrefix(tok, "2>") {
			if tok == "2>" || tok == "2>>" {
				i++
			}
			continue
		}
		if strings.HasPrefix(tok, "--") {
			switch {
			case tok == "--insecure":
				res.insecure = true
			case tok == "--remote-name" || tok == "--remote-name-all":
				res.writesDisk = true
			case tok == "--output":
				if i+1 < len(args) {
					i++
					if isGuardDiskPath(args[i]) {
						res.writesDisk = true
						res.outPaths = append(res.outPaths, args[i])
					}
				}
			case strings.HasPrefix(tok, "--output="):
				target := strings.TrimPrefix(tok, "--output=")
				if isGuardDiskPath(target) {
					res.writesDisk = true
					res.outPaths = append(res.outPaths, target)
				}
			case tok == "--url":
				if i+1 < len(args) {
					i++
					if isGuardExternalURL(args[i]) {
						res.urls = append(res.urls, args[i])
					}
				}
			case strings.HasPrefix(tok, "--url="):
				if u := strings.TrimPrefix(tok, "--url="); isGuardExternalURL(u) {
					res.urls = append(res.urls, u)
				}
			case isGuardCurlLongValueFlag(tok):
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
				case 'o':
					var target string
					if j+1 < len(cluster) {
						target = cluster[j+1:]
					} else if i+1 < len(args) {
						i++
						target = args[i]
					}
					if isGuardDiskPath(target) {
						res.writesDisk = true
						res.outPaths = append(res.outPaths, target)
					}
					j = len(cluster)
				default:
					if strings.IndexByte(guardCurlShortValueFlags, ch) >= 0 {
						if j == len(cluster)-1 && i+1 < len(args) {
							i++
						}
						j = len(cluster)
					}
				}
			}
			continue
		}
		if isGuardExternalURL(tok) {
			res.urls = append(res.urls, tok)
		}
	}
	if len(res.urls) == 0 {
		for _, u := range guardURLRE.FindAllString(raw, -1) {
			if isGuardExternalURL(u) {
				res.urls = append(res.urls, u)
			}
		}
	}
	res.pipedExtract = guardPipesToExtractor(downstream)
	if ok, teePaths := guardPipesToTee(downstream); ok {
		res.writesDisk = true
		res.outPaths = append(res.outPaths, teePaths...)
	}
	return res
}

func isGuardCurlLongValueFlag(tok string) bool {
	switch tok {
	case "--header", "--data", "--data-raw", "--data-binary", "--data-urlencode",
		"--user", "--user-agent", "--referer", "--cookie", "--cookie-jar",
		"--request", "--form", "--write-out", "--max-time", "--connect-timeout",
		"--upload-file", "--config", "--proxy", "--cert", "--key", "--cacert",
		"--resolve", "--retry", "--retry-delay", "--limit-rate", "--range",
		"--output-dir", "--dump-header":
		return true
	}
	return false
}

func inspectGuardWget(raw string, args []string, downstream []string) guardDownloadResult {
	var res guardDownloadResult
	var spider, stdoutOnly bool
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			for _, rest := range args[i+1:] {
				if isGuardExternalURL(rest) {
					res.urls = append(res.urls, rest)
				}
			}
			break
		}
		if strings.HasPrefix(tok, ">") || strings.HasPrefix(tok, "1>") {
			target := strings.TrimLeft(strings.TrimPrefix(tok, "1"), ">")
			if target == "" && i+1 < len(args) {
				i++
				target = args[i]
			}
			if isGuardDiskPath(target) {
				stdoutOnly = false
				res.outPaths = append(res.outPaths, target)
			}
			continue
		}
		if strings.HasPrefix(tok, "2>") {
			if tok == "2>" || tok == "2>>" {
				i++
			}
			continue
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
					if !isGuardDiskPath(args[i]) {
						stdoutOnly = true
					} else {
						res.outPaths = append(res.outPaths, args[i])
					}
				}
			case strings.HasPrefix(tok, "--output-document="):
				target := strings.TrimPrefix(tok, "--output-document=")
				if !isGuardDiskPath(target) {
					stdoutOnly = true
				} else {
					res.outPaths = append(res.outPaths, target)
				}
			case tok == "--header" || tok == "--user-agent" || tok == "--directory-prefix" ||
				tok == "--tries" || tok == "--timeout" || tok == "--post-data":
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
					if !isGuardDiskPath(target) {
						stdoutOnly = true
					} else {
						res.outPaths = append(res.outPaths, target)
					}
					break
				}
				if ch == 'P' || ch == 'U' || ch == 'T' || ch == 't' {
					if j == len(cluster)-1 && i+1 < len(args) {
						i++
					}
					break
				}
			}
			continue
		}
		if isGuardExternalURL(tok) {
			res.urls = append(res.urls, tok)
		}
	}
	if len(res.urls) == 0 {
		for _, u := range guardURLRE.FindAllString(raw, -1) {
			if isGuardExternalURL(u) {
				res.urls = append(res.urls, u)
			}
		}
	}
	if spider {
		res.urls = nil
		return res
	}
	res.pipedExtract = guardPipesToExtractor(downstream)
	pipedTee, teePaths := guardPipesToTee(downstream)
	if pipedTee {
		res.outPaths = append(res.outPaths, teePaths...)
	}
	res.writesDisk = !stdoutOnly || pipedTee || len(res.outPaths) > 0
	return res
}

func inspectGuardGeneric(raw string, args []string) guardDownloadResult {
	var res guardDownloadResult
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if isGuardExternalURL(tok) {
			res.urls = append(res.urls, tok)
		}
		if (tok == "-o" || strings.EqualFold(tok, "-OutFile")) && i+1 < len(args) {
			i++
			if isGuardDiskPath(args[i]) {
				res.outPaths = append(res.outPaths, args[i])
			}
		}
	}
	if len(res.urls) == 0 {
		for _, u := range guardURLRE.FindAllString(raw, -1) {
			if isGuardExternalURL(u) {
				res.urls = append(res.urls, u)
			}
		}
	}
	res.writesDisk = len(res.urls) > 0
	return res
}

func mentionsGuardBypass(in Input) bool {
	if guardBypassHintRE.MatchString(in.Title) || guardBypassHintRE.MatchString(in.Body) {
		return true
	}
	for _, rf := range in.Refusals {
		if guardBypassHintRE.MatchString(rf.Reason) || strings.Contains(strings.ToLower(rf.Command), "curl") || strings.Contains(strings.ToLower(rf.Command), "wget") {
			return true
		}
	}
	return false
}

func extractGuardToolCmd(toolName, rawInput string) string {
	trimmed := strings.TrimSpace(rawInput)
	if trimmed == "" {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err == nil {
		for _, k := range []string{"command", "cmd", "script"} {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return v
			}
		}
		return ""
	}
	if strings.EqualFold(toolName, "bash") || strings.EqualFold(toolName, "shell") {
		return trimmed
	}
	return ""
}

func isGuardShellPath(raw string) bool {
	p := path.Clean(strings.ReplaceAll(strings.TrimSpace(raw), "\\", "/"))
	low := strings.ToLower(p)
	base := path.Base(low)
	switch path.Ext(base) {
	case ".sh", ".bash", ".zsh", ".ksh", ".mk":
		return true
	}
	if base == "makefile" || base == "gnumakefile" ||
		base == "dockerfile" || strings.HasPrefix(base, "dockerfile.") || strings.HasSuffix(base, ".dockerfile") {
		return true
	}
	isWorkflowDir := strings.HasPrefix(low, ".github/workflows/") ||
		strings.Contains(low, "/.github/workflows/") ||
		strings.HasPrefix(low, ".forgejo/workflows/") ||
		strings.Contains(low, "/.forgejo/workflows/")
	return isWorkflowDir && (strings.HasSuffix(low, ".yml") || strings.HasSuffix(low, ".yaml"))
}

func cleanGuardStage(stage string) string {
	c := guardEnvAssignRE.ReplaceAllString(strings.TrimSpace(stage), "")
	if c == "" {
		return ""
	}
	fields := strings.Fields(c)
	if len(fields) >= 2 {
		switch fields[0] {
		case "sudo", "doas", "pkexec":
			i := 1
			for i < len(fields) && strings.HasPrefix(fields[i], "-") {
				if fields[i] == "--" {
					i++
					break
				}
				if fields[i] == "-u" || fields[i] == "--user" || fields[i] == "-g" || fields[i] == "--group" {
					i += 2
					continue
				}
				i++
			}
			if i < len(fields) {
				c = guardEnvAssignRE.ReplaceAllString(strings.Join(fields[i:], " "), "")
			}
		}
	}
	return c
}

func isGuardDiskPath(target string) bool {
	t := strings.Trim(strings.TrimSpace(target), `"'`)
	return t != "" && t != "-" && t != "/dev/null"
}

func isGuardExternalURL(raw string) bool {
	s := strings.Trim(strings.TrimSpace(raw), `"'(),;`)
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "ftp" && u.Scheme != "ftps") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host != "" && host != "localhost" && host != "127.0.0.1" && host != "::1" && host != "0.0.0.0" && !strings.HasSuffix(host, ".localhost")
}

func uniqueHosts(urls []string) []string {
	var out []string
	for _, raw := range urls {
		s := strings.Trim(strings.TrimSpace(raw), `"'(),;`)
		if u, err := url.Parse(s); err == nil {
			h := strings.ToLower(u.Hostname())
			if h != "" && !slices.Contains(out, h) {
				out = append(out, h)
			}
		}
	}
	return out
}

func guardPipesToExtractor(downstream []string) bool {
	for _, st := range downstream {
		fields := tokenizeGuardShell(cleanGuardStage(st))
		if len(fields) > 0 && guardExtractors[strings.ToLower(path.Base(fields[0]))] {
			return true
		}
	}
	return false
}

func guardPipesToTee(downstream []string) (bool, []string) {
	var paths []string
	for _, st := range downstream {
		fields := tokenizeGuardShell(cleanGuardStage(st))
		if len(fields) < 2 || strings.ToLower(path.Base(fields[0])) != "tee" {
			continue
		}
		for _, arg := range fields[1:] {
			if !strings.HasPrefix(arg, "-") && isGuardDiskPath(arg) {
				paths = append(paths, arg)
			}
		}
	}
	return len(paths) > 0, paths
}

func anyGuardArchive(urls, outPaths []string) bool {
	for _, p := range outPaths {
		if hasGuardArchiveExt(p) {
			return true
		}
	}
	for _, raw := range urls {
		s := strings.Trim(strings.TrimSpace(raw), `"'(),;`)
		if u, err := url.Parse(s); err == nil && hasGuardArchiveExt(u.Path) {
			return true
		}
	}
	return false
}

func hasGuardArchiveExt(p string) bool {
	base := strings.ToLower(path.Base(strings.Trim(strings.TrimSpace(p), `"'`)))
	if base == "" || base == "." || base == "/" {
		return false
	}
	if guardArchiveExts[path.Ext(base)] {
		return true
	}
	if idx := strings.LastIndex(base, "."); idx > 0 {
		return guardArchiveExts[path.Ext(base[:idx])]
	}
	return false
}

func stripGuardShellComments(s string) string {
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func tokenizeGuardShell(s string) []string {
	var out []string
	var cur strings.Builder
	var quote byte
	inTok := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == quote {
				quote = 0
				continue
			}
			if quote == '"' && ch == '\\' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case '\'', '"':
			quote = ch
			inTok = true
		case ' ', '\t', '\r', '\n':
			if inTok {
				out = append(out, cur.String())
				cur.Reset()
				inTok = false
			}
		case '\\':
			if i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				inTok = true
			}
		case '>':
			if inTok && cur.String() != "1" && cur.String() != "2" {
				out = append(out, cur.String())
				cur.Reset()
			}
			cur.WriteByte('>')
			if i+1 < len(s) && s[i+1] == '>' {
				i++
				cur.WriteByte('>')
			}
			out = append(out, cur.String())
			cur.Reset()
			inTok = false
		default:
			cur.WriteByte(ch)
			inTok = true
		}
	}
	if inTok {
		out = append(out, cur.String())
	}
	return out
}
