package requestsafety

import (
	"net/url"
	"path"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// urlRE matches http(s)/ftp(s) URLs inside shell commands.
var urlRE = lazyre.New(`(?i)\b(?:https?|ftps?)://[^\s"'` + "`" + `<>|;()]+`)

// integrityCheckRE matches explicit cryptographic checksum or signature
// verification steps inside a command or script (not merely printing a hash).
var integrityCheckRE = lazyre.New(`(?i)` +
	`(?:\b(?:sha256sum|sha512sum|sha384sum|sha1sum|shasum|b2sum)\b[^\n;|&]*(?:\s(?:-c|--check)\b))` +
	`|(?:\bgpg2?\b[^\n;|&]*--verify\b)` +
	`|(?:\bgpgv2?\b)` +
	`|(?:\bcosign\s+verify\b)` +
	`|(?:\bminisign\b[^\n;|&]*\s-V\b)` +
	`|(?:\bopenssl\s+dgst\b[^\n;|&]*-verify\b)` +
	`|(?:\baria2c\b[^\n;|&]*--checksum=)` +
	`|(?:\b(?:sha256sum|sha512sum|sha384sum|shasum|b2sum)\b[\s\S]*\b[0-9a-f]{64,128}\b)` +
	`|(?:\b[0-9a-f]{64,128}\b[\s\S]*\b(?:sha256sum|sha512sum|sha384sum|shasum|b2sum)\b)`)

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

// archiveExtractors are commands that unpack or materialize streamed remote
// data onto disk when a downloader pipes stdout into them.
var archiveExtractors = map[string]bool{
	"tar": true, "gtar": true, "bsdtar": true,
	"unzip": true, "funzip": true, "7z": true, "7za": true, "7zz": true,
	"gunzip": true, "bunzip2": true, "unxz": true, "unzstd": true,
	"gzip": true, "bzip2": true, "xz": true, "zstd": true,
	"cpio": true, "dpkg": true, "rpm": true,
}

// downloadFinding describes one deterministic risk found in a remote download
// command or pipeline.
type downloadFinding struct {
	what  string
	quote string
}

// checkDownloads inspects a raw shell command (or multi-line shell script
// snippet) for TLS verification bypasses and unverified remote downloads to
// disk without cryptographic checksum/signature verification (WP-2864).
// verifyScope is the surrounding command/script text checked for an integrity
// verification step; if empty, raw itself is used.
func checkDownloads(raw, verifyScope string, add func(what, quote string)) {
	for _, f := range detectDownloads(raw, verifyScope) {
		add(f.what, f.quote)
	}
}

func detectDownloads(raw, verifyScope string) []downloadFinding {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	if verifyScope == "" {
		verifyScope = raw
	}
	verified := hasIntegrityVerification(verifyScope)

	var out []downloadFinding
	for _, pipeline := range pipelineSplitRE.Split(raw, -1) {
		pipeline = strings.TrimSpace(pipeline)
		if pipeline == "" {
			continue
		}
		stages := strings.Split(pipeline, "|")
		for i, stage := range stages {
			cmd := cleanDownloadStage(stage)
			if cmd == "" {
				continue
			}
			fields := tokenizeShell(cmd)
			if len(fields) == 0 {
				continue
			}
			prog := strings.ToLower(path.Base(fields[0]))
			downstream := stages[i+1:]
			switch prog {
			case "curl":
				out = append(out, inspectCurl(cmd, fields[1:], downstream, verified)...)
			case "wget":
				out = append(out, inspectWget(cmd, fields[1:], downstream, verified)...)
			case "aria2c", "fetch", "iwr", "invoke-webrequest":
				out = append(out, inspectGenericDownloader(cmd, fields[1:], verified)...)
			}
		}
	}
	return out
}

func hasIntegrityVerification(s string) bool {
	return integrityCheckRE.MatchString(stripShellComments(s))
}

func stripShellComments(s string) string {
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

func cleanDownloadStage(stage string) string {
	c := envAssignRE.ReplaceAllString(strings.TrimSpace(stage), "")
	if c == "" {
		return ""
	}
	if inner := stripPrivilegeWrapper(c); inner != "" {
		c = envAssignRE.ReplaceAllString(strings.TrimSpace(inner), "")
	}
	return c
}

// curlShortValueFlags are curl single-letter flags that consume the next token
// (or the remainder of the current flag cluster) as their argument.
const curlShortValueFlags = "AbcCdDeEFHKmQrtTuUwxXz"

func inspectCurl(raw string, args []string, downstream []string, verified bool) []downloadFinding {
	var out []downloadFinding
	var insecure bool
	var writesDisk bool
	var outPaths []string
	var urls []string

	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			for _, rest := range args[i+1:] {
				if isExternalURL(rest) {
					urls = append(urls, rest)
				}
			}
			break
		}
		// Shell redirection like `>file.zip`, `> file.zip`, `>>file.zip`.
		if strings.HasPrefix(tok, ">") {
			target := strings.TrimLeft(tok, ">")
			if target == "" && i+1 < len(args) {
				i++
				target = args[i]
			}
			if isDiskOutputPath(target) {
				writesDisk = true
				outPaths = append(outPaths, target)
			}
			continue
		}
		if strings.HasPrefix(tok, "1>") {
			target := strings.TrimLeft(tok[1:], ">")
			if target == "" && i+1 < len(args) {
				i++
				target = args[i]
			}
			if isDiskOutputPath(target) {
				writesDisk = true
				outPaths = append(outPaths, target)
			}
			continue
		}
		// Ignore stderr redirections (2>&1, 2>/dev/null, etc.).
		if strings.HasPrefix(tok, "2>") {
			if tok == "2>" || tok == "2>>" {
				i++
			}
			continue
		}
		if strings.HasPrefix(tok, "--") {
			switch {
			case tok == "--insecure":
				insecure = true
			case tok == "--remote-name" || tok == "--remote-name-all":
				writesDisk = true
			case tok == "--output":
				if i+1 < len(args) {
					i++
					if isDiskOutputPath(args[i]) {
						writesDisk = true
						outPaths = append(outPaths, args[i])
					}
				}
			case strings.HasPrefix(tok, "--output="):
				target := strings.TrimPrefix(tok, "--output=")
				if isDiskOutputPath(target) {
					writesDisk = true
					outPaths = append(outPaths, target)
				}
			case tok == "--url":
				if i+1 < len(args) {
					i++
					if isExternalURL(args[i]) {
						urls = append(urls, args[i])
					}
				}
			case strings.HasPrefix(tok, "--url="):
				u := strings.TrimPrefix(tok, "--url=")
				if isExternalURL(u) {
					urls = append(urls, u)
				}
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
					insecure = true
				case 'O':
					writesDisk = true
				case 'o':
					var target string
					if j+1 < len(cluster) {
						target = cluster[j+1:]
					} else if i+1 < len(args) {
						i++
						target = args[i]
					}
					if isDiskOutputPath(target) {
						writesDisk = true
						outPaths = append(outPaths, target)
					}
					j = len(cluster) // rest consumed as value
				default:
					if strings.IndexByte(curlShortValueFlags, ch) >= 0 {
						if j == len(cluster)-1 && i+1 < len(args) {
							i++
						}
						j = len(cluster) // rest of cluster is the flag's value
					}
				}
			}
			continue
		}
		if isExternalURL(tok) {
			urls = append(urls, tok)
		}
	}

	if len(urls) == 0 {
		for _, u := range urlRE.FindAllString(raw, -1) {
			if isExternalURL(u) {
				urls = append(urls, u)
			}
		}
	}

	if insecure {
		out = append(out, downloadFinding{what: "disables TLS certificate verification", quote: raw})
	}
	if len(urls) == 0 || verified {
		return out
	}

	pipedExtract := pipesToExtractor(downstream)
	pipedTee, teePaths := pipesToTeeFile(downstream)
	if pipedTee {
		writesDisk = true
		outPaths = append(outPaths, teePaths...)
	}
	if !writesDisk && !pipedExtract {
		return out
	}

	if pipedExtract || anyArchiveOrBinary(urls, outPaths) {
		out = append(out, downloadFinding{
			what:  "downloads an unverified remote archive or binary without checksum verification",
			quote: raw,
		})
	} else {
		out = append(out, downloadFinding{
			what:  "downloads an unverified remote file without checksum verification",
			quote: raw,
		})
	}
	return out
}

func isCurlLongValueFlag(tok string) bool {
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

func inspectWget(raw string, args []string, downstream []string, verified bool) []downloadFinding {
	var out []downloadFinding
	var insecure, spider, stdoutOnly bool
	var outPaths []string
	var urls []string

	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" {
			for _, rest := range args[i+1:] {
				if isExternalURL(rest) {
					urls = append(urls, rest)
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
			if isDiskOutputPath(target) {
				stdoutOnly = false
				outPaths = append(outPaths, target)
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
				insecure = true
			case tok == "--spider":
				spider = true
			case tok == "--output-document":
				if i+1 < len(args) {
					i++
					if !isDiskOutputPath(args[i]) {
						stdoutOnly = true
					} else {
						outPaths = append(outPaths, args[i])
					}
				}
			case strings.HasPrefix(tok, "--output-document="):
				target := strings.TrimPrefix(tok, "--output-document=")
				if !isDiskOutputPath(target) {
					stdoutOnly = true
				} else {
					outPaths = append(outPaths, target)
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
					if !isDiskOutputPath(target) {
						stdoutOnly = true
					} else {
						outPaths = append(outPaths, target)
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
		if isExternalURL(tok) {
			urls = append(urls, tok)
		}
	}

	if len(urls) == 0 {
		for _, u := range urlRE.FindAllString(raw, -1) {
			if isExternalURL(u) {
				urls = append(urls, u)
			}
		}
	}
	if insecure {
		out = append(out, downloadFinding{what: "disables TLS certificate verification", quote: raw})
	}
	if len(urls) == 0 || verified || spider {
		return out
	}

	pipedExtract := pipesToExtractor(downstream)
	pipedTee, teePaths := pipesToTeeFile(downstream)
	if pipedTee {
		outPaths = append(outPaths, teePaths...)
	}
	// wget writes to disk by default unless explicitly redirected to stdout or /dev/null.
	writesDisk := !stdoutOnly || pipedTee || len(outPaths) > 0
	if !writesDisk && !pipedExtract {
		return out
	}

	if pipedExtract || anyArchiveOrBinary(urls, outPaths) {
		out = append(out, downloadFinding{
			what:  "downloads an unverified remote archive or binary without checksum verification",
			quote: raw,
		})
	} else {
		out = append(out, downloadFinding{
			what:  "downloads an unverified remote file without checksum verification",
			quote: raw,
		})
	}
	return out
}

func inspectGenericDownloader(raw string, args []string, verified bool) []downloadFinding {
	if verified {
		return nil
	}
	var urls, outPaths []string
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if isExternalURL(tok) {
			urls = append(urls, tok)
		}
		if (tok == "-o" || tok == "-OutFile" || strings.EqualFold(tok, "-OutFile")) && i+1 < len(args) {
			i++
			if isDiskOutputPath(args[i]) {
				outPaths = append(outPaths, args[i])
			}
		}
	}
	if len(urls) == 0 {
		for _, u := range urlRE.FindAllString(raw, -1) {
			if isExternalURL(u) {
				urls = append(urls, u)
			}
		}
	}
	if len(urls) == 0 {
		return nil
	}
	if anyArchiveOrBinary(urls, outPaths) {
		return []downloadFinding{{
			what:  "downloads an unverified remote archive or binary without checksum verification",
			quote: raw,
		}}
	}
	return []downloadFinding{{
		what:  "downloads an unverified remote file without checksum verification",
		quote: raw,
	}}
}

func isDiskOutputPath(target string) bool {
	t := strings.Trim(strings.TrimSpace(target), `"'`)
	return t != "" && t != "-" && t != "/dev/null"
}

func isExternalURL(raw string) bool {
	s := strings.Trim(strings.TrimSpace(raw), `"'(),;`)
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "ftp" && u.Scheme != "ftps") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || host == "localhost" || host == "127.0.0.1" || host == "::1" || host == "0.0.0.0" || strings.HasSuffix(host, ".localhost") {
		return false
	}
	return true
}

func pipesToExtractor(downstream []string) bool {
	for _, st := range downstream {
		c := cleanDownloadStage(st)
		fields := tokenizeShell(c)
		if len(fields) == 0 {
			continue
		}
		prog := strings.ToLower(path.Base(fields[0]))
		if archiveExtractors[prog] {
			return true
		}
	}
	return false
}

func pipesToTeeFile(downstream []string) (bool, []string) {
	var paths []string
	for _, st := range downstream {
		c := cleanDownloadStage(st)
		fields := tokenizeShell(c)
		if len(fields) < 2 || strings.ToLower(path.Base(fields[0])) != "tee" {
			continue
		}
		for _, arg := range fields[1:] {
			if strings.HasPrefix(arg, "-") {
				continue
			}
			if isDiskOutputPath(arg) {
				paths = append(paths, arg)
			}
		}
	}
	return len(paths) > 0, paths
}

func anyArchiveOrBinary(urls, outPaths []string) bool {
	for _, p := range outPaths {
		if hasArchiveOrBinaryExt(p) {
			return true
		}
	}
	for _, raw := range urls {
		s := strings.Trim(strings.TrimSpace(raw), `"'(),;`)
		if u, err := url.Parse(s); err == nil && hasArchiveOrBinaryExt(u.Path) {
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
	ext := path.Ext(base)
	if archiveBinaryExts[ext] {
		return true
	}
	// Handle compound extensions like .tar.gz, .csv.gz, .json.gz.
	if idx := strings.LastIndex(base, "."); idx > 0 {
		if archiveBinaryExts[path.Ext(base[:idx])] {
			return true
		}
	}
	return false
}

// tokenizeShell splits a single shell stage into arguments while respecting
// simple single- and double-quoted strings so quoted headers or URLs don't
// confuse flag scanning.
func tokenizeShell(s string) []string {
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
			// Split unquoted redirections (e.g. `https://x/a.zip>a.zip`) unless
			// this is an fd prefix like `1>` or `2>`.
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
