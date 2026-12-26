package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core/precedent"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// Server-verified objective mootness predicates (WP-2856, WP-2858).
const (
	MootCommandSucceeded      = "command_succeeded"
	MootAuditFindingsDecided  = "audit_findings_decided"
	MootIssueClosed           = "issue_closed"
	MootIssueSuperseded       = "issue_superseded"
	MootPRClosedOrMerged      = "pr_closed_or_merged"
	MootEphemeralWorktreeGone = "ephemeral_worktree_gone"
	MootExactDuplicate        = "exact_duplicate"
)

// mootProof is a server-verified objective reason an open request is moot.
type mootProof struct {
	Predicate string
	Proof     string
}

type auditFindingRef struct {
	auditID int64
	ordinal int
}

func (f auditFindingRef) String() string {
	return fmt.Sprintf("%d.%d", f.auditID, f.ordinal)
}

var (
	requestIssueKeyRE     = lazyre.New(`\b([A-Z][A-Z0-9]{1,9}-\d+)\b`)
	auditContextRE        = lazyre.New(`(?i)\b(?:audit|finding|findings)\b`)
	auditReopenRE         = lazyre.New(`(?i)\breopen\b`)
	auditTitleActionRE    = lazyre.New(`(?i)(?:\b(?:reject|dismiss|mark|resolve|fix|settle|close)\b(?:\s+\w+){0,3}\s+\b(?:audit|finding|findings)\b|\b(?:audit|finding|findings)\b[^,;:.]{0,40}\b(?:as\s+)?(?:rejected|fixed|dismissed|resolved)\b)`)
	auditPostHocVetoRE    = lazyre.New(`(?i)\b(?:after|following|caused\s+by|because\s+of|triggered\s+by|since)\b.*\b(?:audit|finding|findings)\b`)
	auditCompoundTitleRE  = lazyre.New(`(?i)\band\s+(?:rotate|restart|deploy|migrate|run|update|delete|apply|rebuild|upgrade|provision)\b`)
	auditRejectIntentRE   = lazyre.New(`(?i)\b(?:reject|dismiss|rejected)\b`)
	auditFixIntentRE      = lazyre.New(`(?i)\b(?:fix|fixed|resolve)\b`)
	auditMarkCmdRE        = lazyre.New(`(?i)^\s*wp\s+audit\s+mark\b`)
	auditTitleMarkCmdRE   = lazyre.New(`(?i)\bwp\s+audit\s+mark\b`)
	auditTitleOpenConfirm = lazyre.New(`(?i)(?:\b(?:mark|set|keep|leave)\b[^,;:]{0,40}\b(?:audit|finding|findings)\b[^,;:]{0,40}\b(?:as\s+)?(?:open|confirmed)\b|\b(?:mark|set)\b[^,;:]{0,30}\b(?:as\s+)?(?:open|confirmed)\b|\bconfirm\s+(?:audit\s+)?finding\b)`)
	auditFindingRangeRE   = lazyre.New(`([1-9]\d*)\.([1-9]\d*)\s*[-–—]\s*(?:([1-9]\d*)\.)?([1-9]\d*)`)
	auditFindingDigitsRE  = lazyre.New(`([1-9]\d*)\.([1-9]\d*)`)
	explicitRepoPRRE      = lazyre.New(`\b([\w.-]+/[\w.-]+)#([1-9]\d*)\b`)
	explicitTitlePRRE     = lazyre.New(`(?i)\b(?:PR|pull\s+request)\s+#?([1-9]\d*)\b`)
	prematurePrereqRE     = lazyre.New(`(?i)\b(?:once|after|when)\s+([A-Z][A-Z0-9]{1,9}-\d+)\s+is\s+(?:done|released|merged|shipped|complete|completed)\b`)
	postMergeTitleRE      = lazyre.New(`(?i)\b(?:after\b.*\b(?:merg\w*|deploy\w*|ship\w*|releas\w*|land\w*|finish\w*|complet\w*|(?:is|gets)\s+(?:done|complete|live)|goes\s+live)|(?:once|when)\b.*\b(?:merges|merged|deploys|deployed|ships|shipped|releases|released|lands|landed|finishes|finished|completes|completed|(?:is|gets)\s+(?:done|complete|live)|goes\s+live)|(?:once|when)\s+(?:done|complete|live)\b|roll\s*out\b.*\b(?:merged|pr\b|#\d+)|deploy\b.*\b(?:after|merged|pr\s*#?\d+)|backport|revert|cherry[- ]?pick|post[- ]?(?:merge|deploy)|follow[- ]?up)\b`)
	preMergeFilingTitleRE = lazyre.New(`(?i)\b(?:close\s+(?:this\s+|the\s+)?pr\b|merge\s+(?:this\s+|the\s+)?pr\b|failed\s+codeql|codeql\s+(?:report|image|scan|check)|fix\s+ci\s+(?:on|for)\s+pr\b|rebase\s+pr\b)`)
	codeqlTitleRE         = lazyre.New(`(?i)\b(?:failed\s+codeql|codeql\s+(?:report|image|scan|check))\b`)
	preShipVetoRE         = lazyre.New(`(?i)\b(?:investigate|why\b|debug|diagnose|do\s+not|don't|never)\b`)
	preShipTitleRE        = lazyre.New(`(?i)(?:\bwp\s+(?:ship|safety\s+release|stage\s+(?:settle|abort)|audit\s+mark)\b|\b(?:safety\s+screen|plan\s+stage|codeql\s+(?:report|image|scan|check)|open\s+(?:the\s+)?pr\s+for|close\s+(?:this\s+|the\s+)?pr\b|reject\s+audit\s+finding|dismiss\s+audit\s+finding))`)
	preShipCellCmdRE      = lazyre.New(`(?i)^\s*wp\s+(?:ship|safety\s+release|stage\s+(?:settle|abort)|audit\s+mark)\b`)
	readOnlyPRDiagCmdRE   = lazyre.New(`(?i)^\s*(?:curl|wget|cat|wp\s+codeql|gh\s+pr\s+view)\b`)
	commandPathTokenRE    = lazyre.New(`/[^\s'"` + "`" + `;&|<>(),\[\]{}$]+`)
)

// isPostCompletionOrPrereqTitle reports whether title describes work gated on
// a prerequisite finishing or a post-merge/post-deploy follow-up, which becomes
// actionable (not moot) when that prerequisite or PR finishes.
func isPostCompletionOrPrereqTitle(title string) bool {
	return postMergeTitleRE.MatchString(title) || prematurePrereqRE.MatchString(title)
}

// extractTitleIssueKeys returns distinct uppercase issue-key candidates from title.
func extractTitleIssueKeys(title string) []string {
	matches := requestIssueKeyRE.FindAllStringSubmatch(title, -1)
	if len(matches) == 0 {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, m := range matches {
		k := m[1]
		if strings.HasPrefix(k, "R-") || strings.HasPrefix(k, "B-") {
			continue
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}

// resolveSingleTitleIssueTx resolves an unambiguous single issue key named in
// title inside q (db or tx). When projectID is valid and mustMatchProject is
// true, the issue must belong to that project. Always requires a non-nil actor
// with a user and enforces RoleViewer + draft visibility via getIssueFor so
// callers and background sweeps cannot probe hidden projects or draft issues.
func (s *Service) resolveSingleTitleIssueTx(ctx context.Context, q queryer, actor *Actor, projectID sql.NullInt64, mustMatchProject bool, title string) (*Issue, error) {
	if actor == nil || actor.User == nil {
		return nil, nil
	}
	keys := extractTitleIssueKeys(title)
	if len(keys) == 0 {
		return nil, nil
	}
	var found *Issue
	for _, key := range keys {
		i, _, err := s.getIssueFor(ctx, q, actor, key, RoleViewer, false)
		if err != nil {
			if errors.Is(err, ErrNotFound) || errors.Is(err, ErrForbidden) {
				continue
			}
			return nil, err
		}
		if mustMatchProject && projectID.Valid && i.ProjectID != projectID.Int64 {
			continue
		}
		if found != nil && found.ID != i.ID {
			// Multiple distinct real issues named in the title: ambiguous.
			return nil, nil
		}
		found = i
	}
	return found, nil
}

// lookupIssueSupersededOrDupTx checks whether targetIssueID is superseded by a
// visible non-draft Done issue (or, when checkDuplicates is true, marked a
// duplicate of a visible non-draft Done/Canceled issue). When projectID is valid,
// the superseding/duplicate issue must also belong to that project so shared
// project requests never persist private-project issue keys into notes,
// MootProof, or audit_log readable by other project editors/owners. When
// minTimeMS > 0, requires the relation or target resolution to be at/after
// minTimeMS. Always requires a non-nil actor with a user (fail closed).
func (s *Service) lookupIssueSupersededOrDupTx(ctx context.Context, q queryer, actor *Actor, projectID sql.NullInt64, targetIssueID int64, minTimeMS int64, checkDuplicates bool) (kind, key, status string, found bool, err error) {
	if actor == nil || actor.User == nil || targetIssueID <= 0 {
		return "", "", "", false, nil
	}
	vis, vargs := visibleSQL("s.project_id", actor)
	supConds := []string{
		"ir.kind = 'supersedes'",
		"ir.target_id = ?",
		"st.category = 'done'",
		"s.draft = 0",
		vis,
	}
	supArgs := append([]any{targetIssueID}, vargs...)
	if projectID.Valid {
		supConds = append(supConds, "s.project_id = ?")
		supArgs = append(supArgs, projectID.Int64)
	}
	if minTimeMS > 0 {
		supConds = append(supConds, "max(ir.created_at, coalesce(s.resolved_at, 0)) >= ?")
		supArgs = append(supArgs, minTimeMS)
	}
	// #nosec G202 -- fixed predicates with bound args
	err = q.QueryRowContext(ctx, `SELECT p.key || '-' || s.number, st.name
		FROM issue_relations ir
		JOIN issues s ON s.id = ir.source_id
		JOIN projects p ON p.id = s.project_id
		JOIN statuses st ON st.id = s.status_id
		WHERE `+strings.Join(supConds, " AND ")+`
		ORDER BY s.id DESC LIMIT 1`, supArgs...).Scan(&key, &status)
	if err == nil {
		return "supersedes", key, status, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", "", false, err
	}
	if !checkDuplicates {
		return "", "", "", false, nil
	}
	dvis, dvargs := visibleSQL("t2.project_id", actor)
	dupConds := []string{
		"ir.kind = 'duplicates'",
		"ir.source_id = ?",
		"st.category IN ('done', 'canceled')",
		"t2.draft = 0",
		dvis,
	}
	dupArgs := append([]any{targetIssueID}, dvargs...)
	if projectID.Valid {
		dupConds = append(dupConds, "t2.project_id = ?")
		dupArgs = append(dupArgs, projectID.Int64)
	}
	if minTimeMS > 0 {
		dupConds = append(dupConds, "max(ir.created_at, coalesce(t2.resolved_at, 0)) >= ?")
		dupArgs = append(dupArgs, minTimeMS)
	}
	// #nosec G202 -- fixed predicates with bound args
	err = q.QueryRowContext(ctx, `SELECT p.key || '-' || t2.number, st.name
		FROM issue_relations ir
		JOIN issues t2 ON t2.id = ir.target_id
		JOIN projects p ON p.id = t2.project_id
		JOIN statuses st ON st.id = t2.status_id
		WHERE `+strings.Join(dupConds, " AND ")+`
		ORDER BY t2.id DESC LIMIT 1`, dupArgs...).Scan(&key, &status)
	if err == nil {
		return "duplicates", key, status, true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", false, nil
	}
	return "", "", "", false, err
}

func isAuditIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

// isBoundedAuditSpan verifies that text[start:end] is not embedded in a
// version string (v1.2, 1.2.3), IP address (10.2.0.246), or identifier.
// Unlike a separator-consuming regex, checking boundary bytes directly allows
// adjacent comma/semicolon lists (193.1,193.2) and sentence-ending periods
// (193.1.) without dropping trailing refs.
func isBoundedAuditSpan(text string, start, end int) bool {
	if start > 0 {
		prev := text[start-1]
		if isAuditIdentByte(prev) || prev == '.' {
			return false
		}
	}
	if end < len(text) {
		next := text[end]
		if isAuditIdentByte(next) {
			return false
		}
		// Reject dotted version/IP continuations like 1.2.3, while allowing
		// sentence-ending periods like "193.1." or "193.1. ".
		if next == '.' && end+1 < len(text) && text[end+1] >= '0' && text[end+1] <= '9' {
			return false
		}
	}
	return true
}

// splitSimpleShellTokens splits a single non-compound shell command into
// tokens while respecting single and double quotes so quoted flag messages
// (e.g. `-m "still open"`) do not masquerade as positional tokens. Returns
// ok=false if an unclosed quote or bash ANSI-C $'...' quote is encountered
// (fail closed, since POSIX sh and bash disagree on \' inside $'...').
func splitSimpleShellTokens(s string) ([]string, bool) {
	var toks []string
	var cur strings.Builder
	inToken := false
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == '\\' && quote == '"' && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
				continue
			}
			if ch == quote {
				quote = 0
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		if ch == '\\' && i+1 < len(s) {
			i++
			cur.WriteByte(s[i])
			inToken = true
			continue
		}
		if ch == '$' && i+1 < len(s) && s[i+1] == '\'' {
			return nil, false
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			inToken = true
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			if inToken {
				toks = append(toks, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}
		cur.WriteByte(ch)
		inToken = true
	}
	if quote != 0 {
		return nil, false
	}
	if inToken {
		toks = append(toks, cur.String())
	}
	return toks, true
}

// hasShellCompoundOrRedirect reports whether cmd contains shell compound
// operators (&&, ||, &, ;, |, newlines), redirections (>, >>, <), command
// substitutions ($(...) or backticks, including inside double quotes where
// POSIX sh/bash evaluates them), bash ANSI-C $'...' quoting (where \' escapes
// rather than closes a quote), or unclosed quotes (fail closed).
func hasShellCompoundOrRedirect(cmd string) bool {
	var quote byte
	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if quote == '\'' {
			if ch == '\'' {
				quote = 0
			}
			continue
		}
		if quote == '"' {
			if ch == '\\' && i+1 < len(cmd) {
				i++
				continue
			}
			if ch == '"' {
				quote = 0
				continue
			}
			if ch == '`' || (ch == '$' && i+1 < len(cmd) && cmd[i+1] == '(') {
				return true
			}
			continue
		}
		if ch == '\\' && i+1 < len(cmd) {
			i++
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		switch ch {
		case '&', ';', '|', '\n', '\r', '>', '<', '`':
			return true
		case '$':
			if i+1 < len(cmd) && (cmd[i+1] == '(' || cmd[i+1] == '\'') {
				return true
			}
		}
	}
	return quote != 0
}

// hasMutatingHTTPFlags reports whether a curl/wget diagnostic command passes
// any HTTP mutation flag (non-GET/HEAD method, request body, --json, form/file
// upload), file-writing/config flag (-o/--output, -O/--remote-name, -a,
// --save-cookies, -P/--directory-prefix, -K/--config, -e/--execute, etc.),
// writes to disk by default (plain wget without -O - / --output-document=- /
// --spider), or passes an unrecognized flag. Curl and wget use separate
// allowlists so wget boolean flags (-b, -r, -m, -E, -H, -x) can never swallow
// subsequent file-writing flags. Fails closed on unclosed/$' quotes or missing
// flag values.
func hasMutatingHTTPFlags(cmd string) bool {
	toks, ok := splitSimpleShellTokens(cmd)
	if !ok || len(toks) == 0 {
		return true
	}
	bin := strings.ToLower(toks[0])
	if bin != "curl" && bin != "wget" {
		return false
	}
	isReadOnlyMethod := func(m string) bool {
		m = strings.ToUpper(strings.TrimSpace(m))
		return m == "GET" || m == "HEAD"
	}

	if bin == "curl" {
		for i := 1; i < len(toks); i++ {
			tok := toks[i]
			if tok == "--" {
				break
			}
			if !strings.HasPrefix(tok, "-") || tok == "-" {
				continue
			}
			if strings.HasPrefix(tok, "--") {
				name, val, hasEq := strings.Cut(strings.ToLower(tok), "=")
				switch name {
				case "--request", "--method":
					if !hasEq {
						if i+1 >= len(toks) {
							return true
						}
						i++
						val = toks[i]
					}
					if !isReadOnlyMethod(val) {
						return true
					}
				case "--silent", "--show-error", "--location", "--fail", "--fail-with-body",
					"--include", "--head", "--verbose", "--insecure", "--compressed",
					"--globoff", "--no-buffer", "--ipv4", "--ipv6", "--http1.1", "--http2",
					"--get", "--netrc", "--disable", "--no-progress-meter", "--raw",
					"--tlsv1.2", "--tlsv1.3", "--retry-all-errors", "--tcp-nodelay",
					"--no-keepalive", "--path-as-is":
					if hasEq {
						return true
					}
				case "--header", "--user-agent", "--referer", "--user",
					"--max-time", "--connect-timeout", "--retry", "--retry-delay", "--retry-max-time",
					"--write-out", "--cookie", "--cert", "--cacert", "--capath", "--key",
					"--range", "--proxy", "--proxy-user", "--noproxy", "--resolve", "--connect-to",
					"--interface", "--limit-rate", "--max-redirs", "--oauth2-bearer", "--url":
					if !hasEq {
						if i+1 >= len(toks) {
							return true
						}
						i++
					}
				default:
					return true
				}
				continue
			}
			// Short-flag cluster (single '-') for curl.
			flags := tok[1:]
			for j := 0; j < len(flags); j++ {
				ch := flags[j]
				switch ch {
				case 's', 'S', 'L', 'f', 'i', 'I', 'v', 'k', '4', '6', 'g', 'N', 'q', 'G', 'n', '0', '1', '2', '3':
					// Safe read-only boolean curl flags.
				case 'X':
					method := flags[j+1:]
					if method == "" {
						if i+1 >= len(toks) {
							return true
						}
						i++
						method = toks[i]
					}
					if !isReadOnlyMethod(method) {
						return true
					}
					j = len(flags)
				case 'H', 'A', 'e', 'u', 'm', 'w', 'b', 'E', 'r', 'x', 'U', 'z', 'Y', 'y':
					// Safe read-only value-taking curl short flags.
					if j+1 == len(flags) {
						if i+1 >= len(toks) {
							return true
						}
						i++
					}
					j = len(flags)
				default:
					return true
				}
			}
		}
		return false
	}

	// wget writes the downloaded resource to disk by default unless stdout-only
	// (-O - / --output-document=-) or --spider is explicitly requested.
	stdoutOnly := false
	for i := 1; i < len(toks); i++ {
		tok := toks[i]
		if tok == "--" {
			break
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			continue
		}
		if strings.HasPrefix(tok, "--") {
			name, val, hasEq := strings.Cut(strings.ToLower(tok), "=")
			switch name {
			case "--method":
				if !hasEq {
					if i+1 >= len(toks) {
						return true
					}
					i++
					val = toks[i]
				}
				if !isReadOnlyMethod(val) {
					return true
				}
			case "--output-document":
				if !hasEq {
					if i+1 >= len(toks) {
						return true
					}
					i++
					val = toks[i]
				}
				if val != "-" {
					return true
				}
				stdoutOnly = true
			case "--spider":
				if hasEq {
					return true
				}
				stdoutOnly = true
			case "--quiet", "--no-verbose", "--verbose", "--debug", "--server-response",
				"--no-check-certificate", "--auth-no-challenge", "--content-on-error",
				"--inet4-only", "--inet6-only", "--no-cache", "--no-cookies", "--no-proxy",
				"--no-hsts", "--https-only", "--retry-connrefused", "--show-progress":
				if hasEq {
					return true
				}
			case "--header", "--user-agent", "--referer",
				"--timeout", "--dns-timeout", "--connect-timeout", "--read-timeout",
				"--tries", "--wait", "--waitretry",
				"--ca-certificate", "--ca-directory", "--certificate", "--private-key",
				"--http-user", "--http-password", "--user", "--password",
				"--max-redirect", "--prefer-family", "--load-cookies",
				"--compression", "--secure-protocol", "--progress":
				if !hasEq {
					if i+1 >= len(toks) {
						return true
					}
					i++
				}
			default:
				return true
			}
			continue
		}
		// Short-flag cluster (single '-') for wget.
		flags := tok[1:]
		for j := 0; j < len(flags); j++ {
			ch := flags[j]
			switch ch {
			case 'q', 'v', 'd', 'S', '4', '6':
				// Safe read-only boolean wget flags.
			case 'n':
				// Only -nv (--no-verbose) is safe; -nc/-nd/-nH/-np are file-download flags.
				if j+1 >= len(flags) || flags[j+1] != 'v' {
					return true
				}
				j++
			case 'O':
				val := flags[j+1:]
				if val == "" {
					if i+1 >= len(toks) {
						return true
					}
					i++
					val = toks[i]
				}
				if val != "-" {
					return true
				}
				stdoutOnly = true
				j = len(flags)
			case 't', 'T', 'w', 'U':
				// Safe read-only value-taking wget short flags.
				if j+1 == len(flags) {
					if i+1 >= len(toks) {
						return true
					}
					i++
				}
				j = len(flags)
			default:
				return true
			}
		}
	}
	return !stdoutOnly
}

// auditMarkPositionals extracts only the positional arguments of a
// `wp audit mark ...` command, skipping value-taking flags in both single-dash
// and double-dash forms (-m, -message, --message, -note, --note, -issue,
// --issue, -evidence, --evidence, -p, -project, --project, -reason, --reason,
// etc., matching Go's flag.FlagSet) so words or decimals inside quoted flag
// values never masquerade as verdicts or finding IDs.
func auditMarkPositionals(cmd string) ([]string, bool) {
	toks, ok := splitSimpleShellTokens(cmd)
	if !ok || len(toks) < 4 || !strings.EqualFold(toks[0], "wp") || !strings.EqualFold(toks[1], "audit") || !strings.EqualFold(toks[2], "mark") {
		return nil, false
	}
	var pos []string
	skipNext := false
	afterEndOfFlags := false
	for _, raw := range toks[3:] {
		if skipNext {
			skipNext = false
			continue
		}
		if !afterEndOfFlags {
			if raw == "--" {
				afterEndOfFlags = true
				continue
			}
			if strings.HasPrefix(raw, "-") && raw != "-" {
				low := strings.ToLower(raw)
				name := strings.TrimPrefix(low, "-")
				name = strings.TrimPrefix(name, "-")
				if !strings.Contains(name, "=") {
					switch name {
					case "m", "message", "note", "issue", "evidence", "p", "project", "reason", "server", "token", "agent", "format":
						skipNext = true
					}
				}
				continue
			}
		}
		pos = append(pos, raw)
	}
	return pos, true
}

// auditMarkVerdict extracts the verdict positional argument ("open",
// "confirmed", "fixed", or "rejected") from a `wp audit mark ...` command
// slice, skipping value-taking flags (-m, --message, --note, --issue,
// --evidence, -p, --project, --reason). Returns "open"/"confirmed" immediately
// if present so callers fail closed; returns "" when no verdict is found.
func auditMarkVerdict(cmd string) string {
	pos, ok := auditMarkPositionals(cmd)
	if !ok {
		return ""
	}
	settled := ""
	for _, raw := range pos {
		switch strings.ToLower(strings.TrimRight(raw, ".,;:!?\"')")) {
		case "open":
			return "open"
		case "confirmed":
			return "confirmed"
		case "rejected":
			settled = "rejected"
		case "fixed":
			settled = "fixed"
		}
	}
	return settled
}

// auditTitleRequestsOpenOrConfirm reports whether a request title explicitly
// asks to mark/set an audit finding to a non-settled state (open or confirmed)
// or names `wp audit mark` without a settled verdict.
func auditTitleRequestsOpenOrConfirm(title string) bool {
	if loc := auditTitleMarkCmdRE.FindStringIndex(title); loc != nil {
		v := auditMarkVerdict(title[loc[0]:])
		if v != "rejected" && v != "fixed" {
			return true
		}
	}
	return auditTitleOpenConfirm.MatchString(title)
}

// isPreShipCellCmd reports whether cmd is a single, non-compound pre-ship
// workflow command (wp ship, wp safety release, wp stage settle|abort, or
// wp audit mark with a settled verdict rejected|fixed).
func isPreShipCellCmd(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || hasShellCompoundOrRedirect(cmd) || auditReopenRE.MatchString(cmd) {
		return false
	}
	if auditMarkCmdRE.MatchString(cmd) {
		v := auditMarkVerdict(cmd)
		return v == "rejected" || v == "fixed"
	}
	return preShipCellCmdRE.MatchString(cmd)
}

// isReadOnlyPRDiagnosticCellCmd reports whether cmd is a single, non-compound
// read-only diagnostic fetch (e.g. curl/wget of a CodeQL report, wp codeql, or
// gh pr view) without HTTP mutation, file-writing, or redirection constructs.
func isReadOnlyPRDiagnosticCellCmd(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || hasShellCompoundOrRedirect(cmd) || auditReopenRE.MatchString(cmd) || auditMarkCmdRE.MatchString(cmd) {
		return false
	}
	return readOnlyPRDiagCmdRE.MatchString(cmd) && !hasMutatingHTTPFlags(cmd)
}

// extractAuditFindingRefs extracts explicit (auditID, ordinal) references from
// title and command cells when clearly in an audit-finding context. Fails
// closed (returns nil, false) on reopen/open/confirmed/vetoed asks or
// unparseable/oversized ranges so a partial subset is never treated as "all
// referenced findings".
func extractAuditFindingRefs(title string, cells []CellInput) (refs []auditFindingRef, actionIntent bool) {
	if auditReopenRE.MatchString(title) || preShipVetoRE.MatchString(title) || auditTitleRequestsOpenOrConfirm(title) {
		return nil, false
	}
	seen := map[auditFindingRef]bool{}
	add := func(aid int64, ord int) bool {
		if aid <= 0 || ord <= 0 || ord > 200 {
			return false
		}
		ref := auditFindingRef{auditID: aid, ordinal: ord}
		if !seen[ref] {
			seen[ref] = true
			refs = append(refs, ref)
		}
		return true
	}
	// parseText parses ranges and individual N.M tokens. Returns ok=false if
	// an invalid/oversized range is encountered so callers fail closed.
	parseText := func(text string) bool {
		rangeIdxs := auditFindingRangeRE.FindAllStringSubmatchIndex(text, -1)
		for _, idx := range rangeIdxs {
			start, end := idx[0], idx[1]
			if !isBoundedAuditSpan(text, start, end) {
				continue
			}
			a1, err1 := strconv.ParseInt(text[idx[2]:idx[3]], 10, 64)
			o1, err2 := strconv.Atoi(text[idx[4]:idx[5]])
			o2, err3 := strconv.Atoi(text[idx[8]:idx[9]])
			if err1 != nil || err2 != nil || err3 != nil || o2 < o1 || o2-o1 > 20 {
				return false
			}
			if idx[6] >= 0 && idx[7] >= 0 {
				a2, err := strconv.ParseInt(text[idx[6]:idx[7]], 10, 64)
				if err != nil || a2 != a1 {
					return false
				}
			}
			for o := o1; o <= o2; o++ {
				if !add(a1, o) {
					return false
				}
			}
		}
		for _, idx := range auditFindingDigitsRE.FindAllStringSubmatchIndex(text, -1) {
			start, end := idx[0], idx[1]
			if !isBoundedAuditSpan(text, start, end) {
				continue
			}
			a, err1 := strconv.ParseInt(text[idx[2]:idx[3]], 10, 64)
			o, err2 := strconv.Atoi(text[idx[4]:idx[5]])
			if err1 != nil || err2 != nil {
				return false
			}
			if !add(a, o) {
				return false
			}
		}
		return true
	}

	hasAnyCell := false
	hasNonAuditCell := false
	parsedAuditCell := false
	for _, c := range cells {
		cmd := strings.TrimSpace(c.Command)
		if cmd == "" {
			continue
		}
		hasAnyCell = true
		if auditReopenRE.MatchString(cmd) {
			return nil, false
		}
		if hasShellCompoundOrRedirect(cmd) || !auditMarkCmdRE.MatchString(cmd) {
			hasNonAuditCell = true
			continue
		}
		pos, ok := auditMarkPositionals(cmd)
		if !ok {
			hasNonAuditCell = true
			continue
		}
		v := auditMarkVerdict(cmd)
		if v == "open" || v == "confirmed" {
			return nil, false
		}
		if v != "rejected" && v != "fixed" {
			hasNonAuditCell = true
			continue
		}
		before := len(refs)
		if !parseText(strings.Join(pos, " ")) {
			return nil, false
		}
		if len(refs) > before {
			parsedAuditCell = true
		} else {
			hasNonAuditCell = true
		}
	}
	if auditContextRE.MatchString(title) {
		titleForRefs := title
		if loc := auditTitleMarkCmdRE.FindStringIndex(title); loc != nil {
			if pos, ok := auditMarkPositionals(title[loc[0]:]); ok {
				titleForRefs = title[:loc[0]] + " " + strings.Join(pos, " ")
			}
		}
		if !parseText(titleForRefs) {
			return nil, false
		}
		// Title-based audit intent applies only when no executable command
		// cells are present (prose RequestAction); requests with command cells
		// must have every non-empty cell be a pure settled wp audit mark.
		if !hasAnyCell && len(refs) > 0 && auditTitleActionRE.MatchString(title) && !auditPostHocVetoRE.MatchString(title) && !auditCompoundTitleRE.MatchString(title) {
			actionIntent = true
		}
	}
	if parsedAuditCell && !hasNonAuditCell && !auditPostHocVetoRE.MatchString(title) && !auditCompoundTitleRE.MatchString(title) {
		actionIntent = true
	}
	slices.SortFunc(refs, func(a, b auditFindingRef) int {
		if a.auditID != b.auditID {
			if a.auditID < b.auditID {
				return -1
			}
			return 1
		}
		return a.ordinal - b.ordinal
	})
	return refs, actionIntent
}

// extractSingleTitlePRRef returns (repo, number, true) when title names
// exactly one pull request (owner/repo#N, or "PR N" / "pull request #N" with
// defaultRepo) and is not a post-merge/backport/revert request.
func extractSingleTitlePRRef(title, defaultRepo string) (string, int, bool) {
	if isPostCompletionOrPrereqTitle(title) {
		return "", 0, false
	}
	type prKey struct {
		repo string
		num  int
	}
	seen := map[string]prKey{}
	for _, m := range explicitRepoPRRE.FindAllStringSubmatch(title, -1) {
		n, err := strconv.Atoi(m[2])
		if err != nil || n <= 0 {
			continue
		}
		k := strings.ToLower(m[1]) + "#" + m[2]
		seen[k] = prKey{repo: m[1], num: n}
	}
	for _, m := range explicitTitlePRRE.FindAllStringSubmatch(title, -1) {
		n, err := strconv.Atoi(m[1])
		if err != nil || n <= 0 {
			continue
		}
		// Unqualified PR mention with no unambiguous defaultRepo: fail closed
		// instead of dropping it and misbinding a multi-PR title to another PR.
		if defaultRepo == "" {
			return "", 0, false
		}
		k := strings.ToLower(defaultRepo) + "#" + m[1]
		if _, ok := seen[k]; !ok {
			seen[k] = prKey{repo: defaultRepo, num: n}
		}
	}
	if len(seen) != 1 {
		return "", 0, false
	}
	for _, v := range seen {
		return v.repo, v.num, true
	}
	return "", 0, false
}

// isPreShipWorkflowRequest reports whether an action/command request is a
// pre-ship or pre-merge workflow gate (e.g. wp ship, safety screen release,
// Plan stage settle/abort, CodeQL report fetch, audit finding rejection) that
// becomes meaningless once the issue is Done or the PR merges.
//
// When any non-empty command cell is present, EVERY non-empty cell must be a
// pure non-compound pre-ship command; non-pre-ship cells (such as ops commands
// or `wp audit mark ... open|confirmed`) never fall back to title matching.
func isPreShipWorkflowRequest(kind, title string, cells []CellInput) bool {
	if kind != RequestAction && kind != RequestCommand {
		return false
	}
	if isPostCompletionOrPrereqTitle(title) || preShipVetoRE.MatchString(title) || auditCompoundTitleRE.MatchString(title) || auditReopenRE.MatchString(title) || auditTitleRequestsOpenOrConfirm(title) {
		return false
	}
	hasAnyCell := false
	for _, c := range cells {
		cmd := strings.TrimSpace(c.Command)
		if cmd == "" {
			continue
		}
		hasAnyCell = true
		if !isPreShipCellCmd(cmd) {
			return false
		}
	}
	if hasAnyCell {
		return true
	}
	return preShipTitleRE.MatchString(title)
}

// isPreMergePRRequest reports whether a request is a pre-merge PR action or
// diagnostic (close/merge/rebase PR, fix CI on PR, CodeQL report fetch) whose
// executable cells—when present—are strictly pre-ship commands or a single
// read-only CodeQL diagnostic command, never compound or arbitrary ops cells.
func isPreMergePRRequest(kind, title string, cells []CellInput) bool {
	if isPostCompletionOrPrereqTitle(title) || preShipVetoRE.MatchString(title) || auditCompoundTitleRE.MatchString(title) || auditReopenRE.MatchString(title) || auditTitleRequestsOpenOrConfirm(title) {
		return false
	}
	if !preMergeFilingTitleRE.MatchString(title) {
		return false
	}
	if kind == RequestQuestion || kind == RequestPermission || kind == RequestChange {
		return true
	}
	if kind != RequestAction && kind != RequestCommand {
		return false
	}
	var nonEmpty []string
	for _, c := range cells {
		if cmd := strings.TrimSpace(c.Command); cmd != "" {
			nonEmpty = append(nonEmpty, cmd)
		}
	}
	if len(nonEmpty) == 0 {
		return true
	}
	allPreShip := true
	for _, cmd := range nonEmpty {
		if !isPreShipCellCmd(cmd) {
			allPreShip = false
			break
		}
	}
	if allPreShip {
		return true
	}
	return len(nonEmpty) == 1 && codeqlTitleRE.MatchString(title) && isReadOnlyPRDiagnosticCellCmd(nonEmpty[0])
}

// findEmbeddedJobWorktree returns the first ephemeral runner job worktree path
// hardcoded directly inside a command string (which commandDirOn cannot remap).
func findEmbeddedJobWorktree(command string, workDirs ...string) string {
	for _, tok := range commandPathTokenRE.FindAllString(command, -1) {
		tok = strings.TrimRight(tok, ".,:")
		c, ok := cleanDir(tok)
		if !ok {
			continue
		}
		if _, isJob := jobWorktreeSubdir(c, workDirs...); isJob {
			return c
		}
	}
	return ""
}

// defaultRepoForRequestTx resolves the best default repo for a request from its
// session or its project's sole attached repo.
func (s *Service) defaultRepoForRequestTx(ctx context.Context, q queryer, projectID, sessionID sql.NullInt64) string {
	if sessionID.Valid {
		var repo string
		if err := q.QueryRowContext(ctx, `SELECT repo FROM agent_sessions WHERE id = ?`, sessionID.Int64).Scan(&repo); err == nil && repo != "" {
			return repo
		}
	}
	if projectID.Valid {
		rows, err := q.QueryContext(ctx, `SELECT repo FROM project_repos WHERE project_id = ? LIMIT 2`, projectID.Int64)
		if err == nil {
			defer rows.Close()
			var repos []string
			for rows.Next() {
				var r string
				if rows.Scan(&r) == nil && r != "" {
					repos = append(repos, r)
				}
			}
			if len(repos) == 1 {
				return repos[0]
			}
		}
	}
	return ""
}

// allCommandCellsSucceededTx reports whether requestID is a command request
// with >= 1 cell where every cell's latest run finished with state='done',
// exit_code=0, and ran the cell's exact trimmed command (not an edited dry-run).
func (s *Service) allCommandCellsSucceededTx(ctx context.Context, q queryer, requestID int64) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT c.id, c.command FROM request_cells c WHERE c.request_id = ? ORDER BY c.n`, requestID)
	if err != nil {
		return false, err
	}
	type cell struct {
		id  int64
		cmd string
	}
	var cells []cell
	for rows.Next() {
		var c cell
		if err := rows.Scan(&c.id, &c.cmd); err != nil {
			rows.Close()
			return false, err
		}
		cells = append(cells, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(cells) == 0 {
		return false, nil
	}
	for _, c := range cells {
		var state, runCmd string
		var exitCode sql.NullInt64
		err := q.QueryRowContext(ctx, `SELECT state, exit_code, command FROM request_cell_runs WHERE cell_id = ? ORDER BY id DESC LIMIT 1`, c.id).
			Scan(&state, &exitCode, &runCmd)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if state != "done" || !exitCode.Valid || exitCode.Int64 != 0 {
			return false, nil
		}
		if strings.TrimSpace(runCmd) != strings.TrimSpace(c.cmd) {
			return false, nil
		}
	}
	return true, nil
}

// auditFindingsDecidedTx verifies that every ref in refs exists in projectID's
// code_audit_findings and is in a terminal settled state ('fixed' or 'rejected').
// 'confirmed' findings are still open work to fix and are intentionally NOT
// treated as settled (see code_audits.go findingToDoSQL).
func (s *Service) auditFindingsDecidedTx(ctx context.Context, q queryer, projectID int64, refs []auditFindingRef) (bool, int64, string, error) {
	if projectID == 0 || len(refs) == 0 {
		return false, 0, "", nil
	}
	var maxDecided int64
	states := map[string]bool{}
	var labels []string
	for _, ref := range refs {
		var state string
		var decidedAt sql.NullInt64
		err := q.QueryRowContext(ctx, `SELECT f.state, f.decided_at
			FROM code_audit_findings f
			JOIN code_audits a ON a.id = f.audit_id
			WHERE a.project_id = ? AND f.audit_id = ? AND f.ordinal = ?`,
			projectID, ref.auditID, ref.ordinal).Scan(&state, &decidedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return false, 0, "", nil
		}
		if err != nil {
			return false, 0, "", err
		}
		if state != "fixed" && state != "rejected" {
			return false, 0, "", nil
		}
		states[state] = true
		if decidedAt.Valid && decidedAt.Int64 > maxDecided {
			maxDecided = decidedAt.Int64
		}
		labels = append(labels, ref.String())
	}
	stateList := make([]string, 0, len(states))
	for st := range states {
		stateList = append(stateList, st)
	}
	slices.Sort(stateList)
	return true, maxDecided, fmt.Sprintf("audit finding(s) %s already decided (%s)", strings.Join(labels, ", "), strings.Join(stateList, "/")), nil
}

func auditIntentClass(title string, cells []CellInput) string {
	text := title
	for _, c := range cells {
		text += " " + c.Command
	}
	rej := auditRejectIntentRE.MatchString(text)
	fix := auditFixIntentRE.MatchString(text)
	switch {
	case rej && !fix:
		return "reject"
	case fix && !rej:
		return "fix"
	default:
		return ""
	}
}

func normalizeReqDir(dir string) string {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return ""
	}
	return filepath.Clean(dir)
}

func normalizeCellsKeyWithCwd(cells []CellInput, sessionCwd string) string {
	if len(cells) == 0 {
		return ""
	}
	parts := make([]string, 0, len(cells))
	cwd := normalizeReqDir(sessionCwd)
	for _, c := range cells {
		dir := normalizeReqDir(c.Dir)
		if dir == "" {
			dir = cwd
		}
		parts = append(parts, strings.TrimSpace(c.Command)+"\x1f"+dir)
	}
	return strings.Join(parts, "\x1e")
}

// isCodeScopedOrPreShip reports whether a request is tied to code/PR delivery
// (question, permission, change, or explicit pre-ship workflow/PR diagnostic)
// rather than an external post-deploy/ops action or command.
func isCodeScopedOrPreShip(kind, title string, cells []CellInput) bool {
	if isPostCompletionOrPrereqTitle(title) {
		return false
	}
	if kind == RequestQuestion || kind == RequestPermission || kind == RequestChange {
		return true
	}
	return isPreShipWorkflowRequest(kind, title, cells) || isPreMergePRRequest(kind, title, cells)
}

func changeFilesFingerprint(files []storedFile, message string) string {
	if len(files) == 0 {
		return ""
	}
	parts := make([]string, 0, len(files)+1)
	for _, f := range files {
		sum := sha256.Sum256([]byte(f.Content))
		parts = append(parts, fmt.Sprintf("%s\x1f%t\x1f%t\x1f%s\x1f%s",
			f.Path, f.Outside, f.Delete, strings.ToLower(f.BaseSHA), hex.EncodeToString(sum[:8])))
	}
	slices.Sort(parts)
	parts = append(parts, "msg:"+strings.TrimSpace(message))
	return strings.Join(parts, "\x1e")
}

func loadRequestCellsTx(ctx context.Context, q queryer, requestID int64) ([]CellInput, string, error) {
	rows, err := q.QueryContext(ctx, `SELECT command, dir, machine FROM request_cells WHERE request_id = ? ORDER BY n`, requestID)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []CellInput
	var machine string
	for rows.Next() {
		var c CellInput
		var m string
		if err := rows.Scan(&c.Command, &c.Dir, &m); err != nil {
			return nil, "", err
		}
		if machine == "" && m != "" {
			machine = m
		}
		out = append(out, c)
	}
	return out, machine, rows.Err()
}

// findOpenDuplicateNonQuestionTx checks whether an identical visible open
// command, action, or change request already exists for userID in the same
// project, issue, repo, machine, and worktree cwd scope (excluding snoozed
// requests, matching question dedup). excludeID (>0) skips a specific row
// (used by WP-2858). strictBody requires normalized body equality (used by
// WP-2858 exact_duplicate so distinct details/context are never silently lost).
func (s *Service) findOpenDuplicateNonQuestionTx(ctx context.Context, q queryer, userID int64, projectID, issueID sql.NullInt64, kind, title, body, message, machine, sessionRepo, sessionCwd string, cells []CellInput, files []storedFile, excludeID int64, strictBody bool, now int64) (int64, string, error) {
	if kind != RequestCommand && kind != RequestAction && kind != RequestChange {
		return 0, "", nil
	}
	where := []string{
		"r.state = 'open'",
		"(r.snoozed_until IS NULL OR r.snoozed_until <= ?)",
		"r.user_id = ?",
		"r.kind = ?",
		"r.tool_use_id = ''",
		"r.source != 'auto'",
	}
	args := []any{now, userID, kind}
	if excludeID > 0 {
		where = append(where, "r.id != ?")
		args = append(args, excludeID)
	}
	if projectID.Valid {
		where = append(where, "r.project_id = ?")
		args = append(args, projectID.Int64)
	} else {
		where = append(where, "r.project_id IS NULL")
	}
	if issueID.Valid {
		where = append(where, "r.issue_id = ?")
		args = append(args, issueID.Int64)
	} else {
		where = append(where, "r.issue_id IS NULL")
	}
	type cand struct {
		id             int64
		ref            string
		title          string
		body           string
		payload        string
		issueID        sql.NullInt64
		sessionRepo    string
		sessionMachine string
		sessionCwd     string
	}

	wantBody := precedent.Normalize(body)
	bodiesCompatible := func(candBody string) bool {
		cBody := precedent.Normalize(candBody)
		if strictBody {
			return wantBody == cBody
		}
		// At filing time, differing non-empty bodies mean distinct details/context
		// and must not be silently dropped.
		return wantBody == cBody || wantBody == ""
	}
	wantTitle := precedent.Normalize(title)
	wantCells := normalizeCellsKeyWithCwd(cells, sessionCwd)
	wantFindings, wantFindingAction := extractAuditFindingRefs(title, cells)
	wantFP := changeFilesFingerprint(files, message)
	if kind == RequestChange && wantFP == "" {
		return 0, "", nil
	}
	wantCwd := normalizeReqDir(sessionCwd)

	const batchSize = 200
	var cursor int64
	cond := strings.Join(where, " AND ")
	for {
		batchArgs := append(slices.Clone(args), cursor, batchSize)
		// #nosec G202 -- fixed predicates with bound args
		rows, err := q.QueryContext(ctx, `SELECT r.id, r.number, coalesce(p.key, ''), r.title, r.body, r.payload, r.issue_id, coalesce(x.repo, ''), coalesce(x.machine, ''), coalesce(x.cwd, '')
			FROM requests r
			LEFT JOIN projects p ON p.id = r.project_id
			LEFT JOIN agent_sessions x ON x.id = r.session_id
			WHERE `+cond+` AND r.id > ? ORDER BY r.id ASC LIMIT ?`, batchArgs...)
		if err != nil {
			return 0, "", err
		}
		var cands []cand
		for rows.Next() {
			var c cand
			var num int
			var pkey string
			if err := rows.Scan(&c.id, &num, &pkey, &c.title, &c.body, &c.payload, &c.issueID, &c.sessionRepo, &c.sessionMachine, &c.sessionCwd); err != nil {
				rows.Close()
				return 0, "", err
			}
			c.ref = requestRef(pkey, num)
			cands = append(cands, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return 0, "", err
		}
		if len(cands) == 0 {
			return 0, "", nil
		}
		cursor = cands[len(cands)-1].id

		switch kind {
		case RequestCommand:
			for _, c := range cands {
				cCells, cMachine, err := loadRequestCellsTx(ctx, q, c.id)
				if err != nil {
					return 0, "", err
				}
				if !strings.EqualFold(cmp(cMachine, c.sessionMachine), machine) {
					continue
				}
				if !strings.EqualFold(c.sessionRepo, sessionRepo) {
					continue
				}
				if normalizeCellsKeyWithCwd(cCells, c.sessionCwd) != wantCells {
					continue
				}
				if !bodiesCompatible(c.body) {
					continue
				}
				// On the same issue, identical command cells+body are a duplicate.
				// Without an issue, also require matching normalized title so two
				// intentionally distinct standalone runs of the same command (e.g.
				// before/after steps with different titles) stay separate.
				if issueID.Valid || precedent.Normalize(c.title) == wantTitle {
					return c.id, c.ref, nil
				}
			}
		case RequestAction:
			for _, c := range cands {
				if issueID.Valid != c.issueID.Valid || (issueID.Valid && issueID.Int64 != c.issueID.Int64) {
					continue
				}
				cCells, cMachine, err := loadRequestCellsTx(ctx, q, c.id)
				if err != nil {
					return 0, "", err
				}
				if !strings.EqualFold(cmp(cMachine, c.sessionMachine), machine) {
					continue
				}
				if !strings.EqualFold(c.sessionRepo, sessionRepo) {
					continue
				}
				if normalizeCellsKeyWithCwd(cCells, c.sessionCwd) != wantCells {
					continue
				}
				if !bodiesCompatible(c.body) {
					continue
				}
				// Coalesce actions targeting the exact same audit finding set AND same
				// intent class (reject vs fix) in the same project/issue/body/cells so
				// opposite-intent requests or distinct details never overwrite each other.
				if !strictBody && wantFindingAction && len(wantFindings) > 0 && projectID.Valid {
					cFindings, cFindingAction := extractAuditFindingRefs(c.title, cCells)
					if cFindingAction && slices.Equal(wantFindings, cFindings) {
						wi, ci := auditIntentClass(title, cells), auditIntentClass(c.title, cCells)
						if wi != "" && wi == ci {
							return c.id, c.ref, nil
						}
					}
				}
				if wantTitle == "" || precedent.Normalize(c.title) != wantTitle {
					continue
				}
				return c.id, c.ref, nil
			}
		case RequestChange:
			for _, c := range cands {
				if !strings.EqualFold(c.sessionRepo, sessionRepo) || !strings.EqualFold(c.sessionMachine, machine) {
					continue
				}
				if normalizeReqDir(c.sessionCwd) != wantCwd {
					continue
				}
				var p requestPayload
				if err := json.Unmarshal([]byte(c.payload), &p); err != nil {
					continue
				}
				if changeFilesFingerprint(p.Files, p.Message) == wantFP && bodiesCompatible(c.body) {
					return c.id, c.ref, nil
				}
			}
		}
		if len(cands) < batchSize {
			return 0, "", nil
		}
	}
}

// lookupSinglePRStateTx looks up the terminal state ('merged' or 'closed') and
// timestamp of repo#number. When projectID is valid, the PR must be attached
// to that project (in addition to being visible to actor) so shared-project
// requests never leak private-project PRs into notes, MootProof, or audit logs
// readable by other project editors/owners. When projectID is invalid (personal
// me:R-N request), requires visibility to actor and single-forge unambiguity.
// Always requires a non-nil actor with a user (fail closed).
func (s *Service) lookupSinglePRStateTx(ctx context.Context, q queryer, actor *Actor, projectID sql.NullInt64, repo string, number int) (state string, doneAt int64, ok bool, err error) {
	if repo == "" || number <= 0 || actor == nil || actor.User == nil {
		return "", 0, false, nil
	}
	where := []string{
		"pr.repo = ? COLLATE NOCASE",
		"pr.number = ?",
		"pr.state IN ('merged', 'closed')",
		"pr.outside = 0",
	}
	args := []any{repo, number}
	if projectID.Valid {
		vis, vargs := visibleSQL("rr.project_id", actor)
		where = append(where, `EXISTS (SELECT 1 FROM project_repos rr WHERE rr.project_id = ? AND rr.forge_id = pr.forge_id AND rr.repo = pr.repo COLLATE NOCASE AND `+vis+`)`)
		args = append(args, projectID.Int64)
		args = append(args, vargs...)
	} else {
		vis, vargs := visibleSQL("vr.project_id", actor)
		where = append(where,
			`EXISTS (SELECT 1 FROM project_repos vr WHERE vr.forge_id = pr.forge_id AND vr.repo = pr.repo COLLATE NOCASE AND `+vis+`)`,
			`NOT EXISTS (SELECT 1 FROM pull_requests ofp WHERE ofp.repo = pr.repo COLLATE NOCASE AND ofp.forge_id != pr.forge_id)`,
		)
		args = append(args, vargs...)
	}
	var done sql.NullInt64
	// #nosec G202 -- fixed predicates with bound args
	err = q.QueryRowContext(ctx, `SELECT pr.state, COALESCE(pr.merged_at, pr.closed_at)
		FROM pull_requests pr
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY (pr.state = 'merged') DESC, pr.id DESC LIMIT 1`, args...).Scan(&state, &done)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	return state, done.Int64, true, nil
}

// lookupIssueTerminalPRTx finds a merged or closed PR linked to issueID (after
// createdAt), enforcing actor visibility and (when projectID is valid) scoping
// strictly to PRs attached to projectID so private-project PRs linked via
// external_links never leak to non-admin owners or shared-project editors.
// For closed PRs, requires no other open PR linked to the same issue.
func (s *Service) lookupIssueTerminalPRTx(ctx context.Context, q queryer, actor *Actor, projectID sql.NullInt64, issueID, createdAt int64) (repo string, num int, state string, ok bool, err error) {
	if actor == nil || actor.User == nil || issueID <= 0 {
		return "", 0, "", false, nil
	}
	where := []string{
		"l.issue_id = ?",
		"l.kind = 'pull'",
		"pr.state IN ('merged', 'closed')",
		"pr.outside = 0",
		"COALESCE(pr.merged_at, pr.closed_at) >= ?",
		`(pr.state = 'merged' OR NOT EXISTS (
			SELECT 1 FROM external_links ol
			JOIN pull_requests opr ON opr.repo = ol.repo COLLATE NOCASE AND opr.number = ol.number AND opr.forge_id = pr.forge_id
			WHERE ol.issue_id = l.issue_id AND ol.kind = 'pull' AND opr.state IN ('open', 'draft')
		))`,
	}
	args := []any{issueID, createdAt}
	if projectID.Valid {
		vis, vargs := visibleSQL("rr.project_id", actor)
		where = append(where, `EXISTS (SELECT 1 FROM project_repos rr WHERE rr.project_id = ? AND rr.forge_id = pr.forge_id AND rr.repo = pr.repo COLLATE NOCASE AND `+vis+`)`)
		args = append(args, projectID.Int64)
		args = append(args, vargs...)
	} else {
		vis, vargs := visibleSQL("vr.project_id", actor)
		where = append(where,
			`EXISTS (SELECT 1 FROM project_repos vr WHERE vr.forge_id = pr.forge_id AND vr.repo = pr.repo COLLATE NOCASE AND `+vis+`)`,
			`NOT EXISTS (SELECT 1 FROM pull_requests ofp WHERE ofp.repo = pr.repo COLLATE NOCASE AND ofp.forge_id != pr.forge_id)`,
		)
		args = append(args, vargs...)
	}
	// #nosec G202 -- fixed predicates with bound args
	err = q.QueryRowContext(ctx, `SELECT pr.repo, pr.number, pr.state
		FROM external_links l
		JOIN pull_requests pr ON pr.repo = l.repo COLLATE NOCASE AND pr.number = l.number
		WHERE `+strings.Join(where, " AND ")+`
		ORDER BY (pr.state = 'merged') DESC, pr.id DESC LIMIT 1`, args...).Scan(&repo, &num, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, "", false, nil
	}
	if err != nil {
		return "", 0, "", false, err
	}
	return repo, num, state, true, nil
}

// checkFilingMootTx rejects requests that are already objectively moot or
// unrunnable at the moment they are filed (WP-2856, WP-504). Only called for
// manual requests when !in.Force && in.Source != requestAuto && in.ToolUseID == ""
// && in.envRead == nil.
func (s *Service) checkFilingMootTx(ctx context.Context, t *tx, actor *Actor, projectID, issueID sql.NullInt64, sess *AgentSession, in RequestInput, cells []CellInput) error {
	// 1. Hardcoded ephemeral runner job worktree paths inside command strings
	// can never be remapped by commandDirOn and break the instant the job ends.
	if in.Kind == RequestCommand || in.Kind == RequestAction {
		var workDirs []string
		if sess != nil && sess.Machine != "" {
			if rn := s.runnerOnMachine(ctx, actor.ID(), sess.Machine); rn != nil && rn.WorkDir != "" {
				workDirs = append(workDirs, rn.WorkDir)
			}
		}
		for _, c := range cells {
			if bad := findEmbeddedJobWorktree(c.Command, workDirs...); bad != "" {
				return invalid("command references temporary runner job worktree %s, which is removed when the job ends; use a persistent checkout or relative path instead", bad)
			}
		}
	}

	// 2. Linked issue is already Cancelled (Won't Do), superseded by a Done issue,
	// or Done for a pre-ship workflow action/command.
	if issueID.Valid {
		var key, stName, stCat string
		if err := t.QueryRowContext(ctx, `SELECT p.key || '-' || i.number, st.name, st.category
			FROM issues i JOIN projects p ON p.id = i.project_id JOIN statuses st ON st.id = i.status_id
			WHERE i.id = ?`, issueID.Int64).Scan(&key, &stName, &stCat); err == nil {
			if stCat == "canceled" {
				return invalid("cannot file request for %s: it is already %s (pass --new to file anyway)", key, stName)
			}
			if stCat == "done" && isPreShipWorkflowRequest(in.Kind, in.Title, cells) {
				return invalid("cannot file pre-ship request for %s: it is already %s (pass --new to file anyway)", key, stName)
			}
			if _, supKey, supStatus, found, err := s.lookupIssueSupersededOrDupTx(ctx, t, actor, projectID, issueID.Int64, 0, false); err != nil {
				return err
			} else if found {
				return invalid("cannot file request for %s: it was superseded by %s (%s) (pass --new to file anyway)", key, supKey, supStatus)
			}
		}
	}

	// 3. Audit findings explicitly targeted by an audit-marking action/command
	// are already settled. Prose questions, file changes, and permission
	// requests are not audit-marking actions and are excluded.
	if projectID.Valid && (in.Kind == RequestAction || in.Kind == RequestCommand) {
		if refs, actionIntent := extractAuditFindingRefs(in.Title, cells); actionIntent && len(refs) > 0 {
			if decided, _, summary, err := s.auditFindingsDecidedTx(ctx, t, projectID.Int64, refs); err != nil {
				return err
			} else if decided {
				return invalid("cannot file request: %s; no human request is needed (pass --new to file anyway)", summary)
			}
		}
	}

	// 4. Title explicitly names a single PR for a pre-merge action/diagnostic
	// (CodeQL report, close PR, merge, fix CI) and that PR is already merged or closed.
	if isPreMergePRRequest(in.Kind, in.Title, cells) {
		var sessID sql.NullInt64
		if sess != nil {
			sessID = sql.NullInt64{Int64: sess.ID, Valid: true}
		}
		defRepo := s.defaultRepoForRequestTx(ctx, t, projectID, sessID)
		if repo, num, ok := extractSingleTitlePRRef(in.Title, defRepo); ok {
			if prState, _, found, err := s.lookupSinglePRStateTx(ctx, t, actor, projectID, repo, num); err != nil {
				return err
			} else if found {
				return invalid("cannot file request for %s#%d: pull request is already %s (pass --new to file anyway)", repo, num, prState)
			}
		}
	}

	// 5. Premature request explicitly gated on an unstarted prerequisite issue
	// (e.g. "Start experiment once WP-1400 is released" while WP-1400 is still
	// Backlog or To Do — WP-2856 gap #4).
	if m := prematurePrereqRE.FindStringSubmatch(in.Title); len(m) == 2 {
		prereqKey := m[1]
		if iss, _, err := s.getIssueFor(ctx, t, actor, prereqKey, RoleViewer, false); err == nil && iss != nil {
			if !projectID.Valid || iss.ProjectID == projectID.Int64 {
				var stName, stCat string
				if err := t.QueryRowContext(ctx, `SELECT st.name, st.category FROM issues i JOIN statuses st ON st.id = i.status_id WHERE i.id = ?`, iss.ID).Scan(&stName, &stCat); err == nil {
					if stCat == "todo" || stCat == "backlog" {
						return invalid("cannot file request gated on %s: it is still %s (pass --new to file anyway)", iss.Key, stName)
					}
				}
			}
		}
	}

	return nil
}

// askingSessionEndedTx reports whether r's asking session has ended (or gone
// quiet past sessionEndedAfter). Fails closed when session_id is NULL or missing.
func (s *Service) askingSessionEndedTx(ctx context.Context, q queryer, r *Request, now int64) (bool, *AgentSession, error) {
	if !r.sessionID.Valid {
		return false, nil, nil
	}
	sess, err := scanSession(q.QueryRowContext(ctx, `SELECT `+sessionCols+` FROM agent_sessions s WHERE s.id = ?`, r.sessionID.Int64), now)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	ended := sess.EndedAt != nil || sess.State == SessionEnded
	return ended, sess, nil
}

// evaluateObjectiveMootnessTx verifies, purely from authoritative server state,
// whether an open agent-filed request (of any kind) is objectively moot and
// therefore eligible for guardrailed cross-agent withdrawal (WP-2858).
// Person-filed requests (r.Agent == "") are never withdrawn by agents.
// Returns (nil, nil) if no objective mootness predicate holds (fail closed).
func (s *Service) evaluateObjectiveMootnessTx(ctx context.Context, q queryer, actor *Actor, r *Request, now int64) (*mootProof, error) {
	if r == nil || r.Agent == "" {
		return nil, nil
	}
	cells, machine, err := loadRequestCellsTx(ctx, q, r.ID)
	if err != nil {
		return nil, err
	}
	sessEnded, sess, err := s.askingSessionEndedTx(ctx, q, r, now)
	if err != nil {
		return nil, err
	}
	createdMS := r.CreatedAt.UnixMilli()

	// 1. Command request where every cell already ran with state='done' and exit 0.
	if r.Kind == RequestCommand {
		if ok, err := s.allCommandCellsSucceededTx(ctx, q, r.ID); err != nil {
			return nil, err
		} else if ok {
			return &mootProof{
				Predicate: MootCommandSucceeded,
				Proof:     "every requested command already ran and exited 0",
			}, nil
		}
	}

	// 2. Audit findings explicitly targeted by an audit-marking/fixing
	// action or command are all settled (fixed/rejected) at or after the
	// request was created so forced --new follow-ups stay protected.
	if r.projectID.Valid && (r.Kind == RequestAction || r.Kind == RequestCommand) {
		if refs, actionIntent := extractAuditFindingRefs(r.Title, cells); actionIntent && len(refs) > 0 {
			if decided, maxDecided, summary, err := s.auditFindingsDecidedTx(ctx, q, r.projectID.Int64, refs); err != nil {
				return nil, err
			} else if decided && maxDecided >= createdMS {
				return &mootProof{
					Predicate: MootAuditFindingsDecided,
					Proof:     summary,
				}, nil
			}
		}
	}

	// 3. Linked issue (explicit issue_id, or unambiguous single title key within
	// the request's project visible to actor) is cancelled, done, or superseded.
	targetIssueID := r.issueID
	if !targetIssueID.Valid && r.projectID.Valid {
		if iss, err := s.resolveSingleTitleIssueTx(ctx, q, actor, r.projectID, true, r.Title); err != nil {
			return nil, err
		} else if iss != nil {
			targetIssueID = sql.NullInt64{Int64: iss.ID, Valid: true}
		}
	}
	if targetIssueID.Valid {
		var key, stName, stCat string
		var resolvedAt sql.NullInt64
		err := q.QueryRowContext(ctx, `SELECT p.key || '-' || i.number, st.name, st.category, i.resolved_at
			FROM issues i JOIN projects p ON p.id = i.project_id JOIN statuses st ON st.id = i.status_id
			WHERE i.id = ? AND i.draft = 0`, targetIssueID.Int64).Scan(&key, &stName, &stCat, &resolvedAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			resolvedAfterAsk := resolvedAt.Valid && resolvedAt.Int64 >= createdMS
			if stCat == "canceled" && resolvedAfterAsk {
				return &mootProof{
					Predicate: MootIssueClosed,
					Proof:     fmt.Sprintf("%s is %s", key, stName),
				}, nil
			}
			// Superseded by a visible non-draft Done issue, or marked duplicate
			// of a visible non-draft resolved issue (since the request was filed).
			if relKind, relKey, relStatus, found, err := s.lookupIssueSupersededOrDupTx(ctx, q, actor, r.projectID, targetIssueID.Int64, createdMS, true); err != nil {
				return nil, err
			} else if found {
				proof := fmt.Sprintf("%s is superseded by %s (%s)", key, relKey, relStatus)
				if relKind == "duplicates" {
					proof = fmt.Sprintf("%s duplicates %s (%s)", key, relKey, relStatus)
				}
				return &mootProof{
					Predicate: MootIssueSuperseded,
					Proof:     proof,
				}, nil
			}
			if stCat == "done" && resolvedAfterAsk && isCodeScopedOrPreShip(r.Kind, r.Title, cells) {
				return &mootProof{
					Predicate: MootIssueClosed,
					Proof:     fmt.Sprintf("%s is %s", key, stName),
				}, nil
			}
		}
	}

	// 4. Referenced PR (explicit title PR, linked issue's PR, or ended session's
	// branch PR on matching forge) merged or closed AFTER the request was filed
	// for code-scoped or pre-ship requests (post-deploy actions/commands stay
	// open and require competence + cross-family assessment to withdraw).
	defRepo := s.defaultRepoForRequestTx(ctx, q, r.projectID, r.sessionID)
	if isCodeScopedOrPreShip(r.Kind, r.Title, cells) {
		if prRepo, prNum, ok := extractSingleTitlePRRef(r.Title, defRepo); ok {
			if prState, doneAt, found, err := s.lookupSinglePRStateTx(ctx, q, actor, r.projectID, prRepo, prNum); err != nil {
				return nil, err
			} else if found && doneAt >= createdMS {
				return &mootProof{
					Predicate: MootPRClosedOrMerged,
					Proof:     fmt.Sprintf("pull request %s#%d is %s", prRepo, prNum, prState),
				}, nil
			}
		}
		if targetIssueID.Valid {
			if prRepo, prNum, prState, found, err := s.lookupIssueTerminalPRTx(ctx, q, actor, r.projectID, targetIssueID.Int64, createdMS); err != nil {
				return nil, err
			} else if found {
				return &mootProof{
					Predicate: MootPRClosedOrMerged,
					Proof:     fmt.Sprintf("linked pull request %s#%d is %s", prRepo, prNum, prState),
				}, nil
			}
		}
		if sessEnded && sess != nil && sess.Repo != "" && sess.Branch != "" {
			var prRepo, prState string
			var prNum int
			err := q.QueryRowContext(ctx, `SELECT pr.repo, pr.number, pr.state
				FROM requests r
				JOIN agent_sessions x ON x.id = r.session_id
				JOIN pull_requests pr ON pr.repo = x.repo COLLATE NOCASE AND pr.head_ref = x.branch
				WHERE r.id = ?
				  AND pr.state IN ('merged', 'closed')
				  AND COALESCE(pr.merged_at, pr.closed_at) >= r.created_at
				  AND x.branch != pr.base_ref
				  AND (pr.head_repo = '' OR pr.head_repo = pr.repo COLLATE NOCASE)
				  AND pr.outside = 0
				  AND `+sessionBranchForgeMatchSQL+`
				  AND (pr.state = 'merged' OR NOT EXISTS (
				    SELECT 1 FROM pull_requests op
				    WHERE op.forge_id = pr.forge_id AND op.repo = pr.repo COLLATE NOCASE AND op.head_ref = pr.head_ref AND op.state IN ('open', 'draft')
				      AND (op.head_repo = '' OR op.head_repo = op.repo COLLATE NOCASE) AND op.outside = 0
				  ))
				ORDER BY (pr.state = 'merged') DESC, pr.id DESC LIMIT 1`, r.ID).Scan(&prRepo, &prNum, &prState)
			if err == nil {
				return &mootProof{
					Predicate: MootPRClosedOrMerged,
					Proof:     fmt.Sprintf("session branch pull request %s#%d is %s", prRepo, prNum, prState),
				}, nil
			}
		}
	}

	// 5. Ephemeral runner job worktree command whose asking session ended and
	// whose target directory/command is gone and cannot run in an allowed checkout.
	if r.Kind == RequestCommand && sessEnded && sess != nil {
		rn := s.runnerOnMachine(ctx, r.userID, cmp(machine, sess.Machine))
		var workDirs []string
		if rn != nil && rn.WorkDir != "" {
			workDirs = append(workDirs, rn.WorkDir)
		}
		for _, c := range cells {
			if bad := findEmbeddedJobWorktree(c.Command, workDirs...); bad != "" {
				return &mootProof{
					Predicate: MootEphemeralWorktreeGone,
					Proof:     fmt.Sprintf("command references deleted runner job worktree %s (asking session ended)", bad),
				}, nil
			}
			dir := cmp(c.Dir, sess.Cwd)
			if clean, isJob := isJobWorktree(dir, rn); isJob {
				if _, derr := s.commandDirOn(ctx, r.userID, rn, dir, sess.Repo); derr != nil {
					return &mootProof{
						Predicate: MootEphemeralWorktreeGone,
						Proof:     fmt.Sprintf("filed in deleted runner job worktree %s with no runnable checkout", clean),
					}, nil
				}
			}
		}
	}

	// 6. Exact duplicate (matching body, commit message, repo, machine, and cwd)
	// of another still-open request in the same scope (withdrawing r always
	// leaves at least one open copy for the human).
	sessRepo, sessCwd := "", ""
	if sess != nil {
		sessRepo, sessCwd = sess.Repo, sess.Cwd
		if machine == "" {
			machine = sess.Machine
		}
	}
	dupID, dupRef, err := s.findOpenDuplicateNonQuestionTx(ctx, q, r.userID, r.projectID, r.issueID, r.Kind, r.Title, r.Body, r.Message, machine, sessRepo, sessCwd, cells, r.files, r.ID, true, now)
	if err != nil {
		return nil, err
	}
	if dupID != 0 {
		return &mootProof{
			Predicate: MootExactDuplicate,
			Proof:     fmt.Sprintf("exact duplicate of still-open request %s", dupRef),
		}, nil
	}

	return nil, nil
}
