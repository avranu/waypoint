package core

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

var (
	// relayMarkRE ends a relay. The account it names is the mirror's, by
	// its word only: what makes a relay is its poster (noteParts).
	relayMarkRE = lazyre.New(`<!-- ([A-Za-z0-9][A-Za-z0-9_.-]*):(comment|review|line) (github|forgejo) (\d+) -->\s*$`)
	relayHeadRE = lazyre.New(`^\*\*([^*\n]+)\*\*(.*) on (GitHub|Forgejo)( was dismissed:|[:.])$`)
	// relayPlaceRE is a copied line comment's place: `path`, `path` line N,
	// `path` line N (before the change).
	relayPlaceRE = lazyre.New("^`([^`\n]+)`(?: line (\\d+)( \\(before the change\\))?)?$")
	relayLineRE  = lazyre.New("(?m)^On (`[^`\n]+`(?: line \\d+(?: \\(before the change\\))?)?):[ \t]*$")
	// relayFindingRE names the GitHub line comment a copy holds.
	relayFindingRE = lazyre.New(`<!-- ([A-Za-z0-9][A-Za-z0-9_.-]*):finding github (\d+) -->[ \t]*\n?`)
	// coderabbitStatusRE marks CodeRabbit's walkthrough summary and its
	// status comments (review skipped, in progress, rate limited…).
	coderabbitStatusRE = lazyre.New(`<!-- This is an auto-generated comment: [^>]*by coderabbit\.ai -->`)
	coderabbitRE       = lazyre.New(`<!-- coderabbit-ai-generated|auto-generated comment by CodeRabbit|Actionable comments posted: \d+`)
	actionableRE       = lazyre.New(`Actionable comments posted: (\d+)`)
	// coderabbitOwnRE: findings a CodeRabbit review body holds itself, not
	// posted inline ("Nitpick comments (1)", lately "Nitpick comments: 1").
	coderabbitOwnRE = lazyre.New(`(?i)(outside diff range|nitpick|duplicate) comments(?: \(\d+\)|:\s*\d+)`)
	// coderabbitRateLimitMarkerRE matches CodeRabbit's explicit rate-limit
	// status marker at the start of a status comment (anchored so quoting the
	// literal marker inside a walkthrough or review comment does not trip
	// rate-limit detection).
	coderabbitRateLimitMarkerRE = lazyre.New(`(?i)^\s*<!-- This is an auto-generated comment: rate limited by coderabbit\.ai -->`)
	// coderabbitLeadingStatusRE matches any CodeRabbit auto-generated status
	// comment header at the start of a comment (excluding review/inline bodies
	// that quote rate-limit headings from a diff).
	coderabbitLeadingStatusRE = lazyre.New(`(?i)^\s*(?:<!-- This is an auto-generated comment: [^>]*by coderabbit\.ai -->|<!-- coderabbit-ai-generated\b)`)
	// coderabbitSummaryMarkerRE matches CodeRabbit's ordinary walkthrough
	// comment so a PR that changes rate-limiting code doesn't trip detection.
	coderabbitSummaryMarkerRE = lazyre.New(`(?i)<!-- This is an auto-generated comment: summarize by coderabbit\.ai -->`)
	// coderabbitRateLimitHeadingRE matches CodeRabbit's explicit rate-limit
	// section headings inside status comments.
	coderabbitRateLimitHeadingRE = lazyre.New(`(?im)^>?\s*#{1,3}\s*(?:rate limit exceeded|review limit reached|review rate limited)\b`)
	coderabbitRateLimitWaitRE    = lazyre.New(`(?i)\b(?:wait|in|after)\s+\*{0,2}(?:(\d+)\s+hours?(?:\s*(?:,|and)?\s*(\d+)\s+minutes?)?(?:\s*(?:,|and)?\s*(\d+)\s+seconds?)?|(\d+)\s+minutes?(?:\s*(?:,|and)?\s*(\d+)\s+seconds?)?|(\d+)\s+seconds?)\*{0,2}`)
)

// defaultTrustedRelayedReviewBots is the default explicit allowlist of bot
// accounts whose mirror-relayed PR review notes and threads are admitted
// without human outside-text approval (WP-2705). Exact GitHub/Forgejo "[bot]"
// logins only: never bare names without "[bot]" and never wildcard suffixes
// like "*-bot".
var defaultTrustedRelayedReviewBots = []string{
	"coderabbitai[bot]",
}

// defaultTrustedRelayedBot reports whether login is on the default allowlist
// (exact case-insensitive match). Used by pure helpers without DB access.
func defaultTrustedRelayedBot(login string) bool {
	l := strings.TrimSpace(login)
	for _, a := range defaultTrustedRelayedReviewBots {
		if strings.EqualFold(l, a) {
			return true
		}
	}
	return false
}

// isCodeRabbitBotLogin reports whether login is CodeRabbit's exact GitHub App
// bot account ("coderabbitai[bot]"). Bare "coderabbitai" without "[bot]" is
// rejected so a regular user account cannot impersonate CodeRabbit (WP-2705).
// This is intentionally separate from trusted_relayed_review_bots: adding
// another review bot to the PR relay allowlist must not treat its comments as
// CodeRabbit rate-limit notices.
func isCodeRabbitBotLogin(login string) bool {
	return strings.EqualFold(strings.TrimSpace(login), "coderabbitai[bot]")
}

// codeRabbitCommentText returns the unwrapped CodeRabbit comment text when a
// comment authored by author on f genuinely came from CodeRabbit (directly or
// relayed by f.MirrorAccount as a top-level comment).
func codeRabbitCommentText(f *Forge, author, body string) (string, bool) {
	if isCodeRabbitBotLogin(author) {
		return body, true
	}
	if isMirrorAccount(f, author) {
		r, ok := parseRelay(body)
		if ok && isCodeRabbitBotLogin(r.author) && r.path == "" {
			return r.text, true
		}
	}
	return "", false
}

// codeRabbitRateLimitWait reports whether text is a CodeRabbit rate-limit
// status comment and, if so, how long CodeRabbit asked to wait (defaulting to
// 60 minutes when no explicit duration is stated; explicit reports whether a
// duration was parsed from the text).
func codeRabbitRateLimitWait(text string) (wait time.Duration, limited, explicit bool) {
	if coderabbitSummaryMarkerRE.MatchString(text) {
		return 0, false, false
	}
	isLimit := coderabbitRateLimitMarkerRE.MatchString(text) ||
		(coderabbitLeadingStatusRE.MatchString(text) && coderabbitRateLimitHeadingRE.MatchString(text))
	if !isLimit {
		return 0, false, false
	}
	const defaultWait = time.Hour
	const maxWait = 6 * time.Hour
	if m := coderabbitRateLimitWaitRE.FindStringSubmatch(text); m != nil {
		var h, min, sec int
		switch {
		case m[1] != "":
			h, _ = strconv.Atoi(m[1])
			min, _ = strconv.Atoi(m[2])
			sec, _ = strconv.Atoi(m[3])
		case m[4] != "":
			min, _ = strconv.Atoi(m[4])
			sec, _ = strconv.Atoi(m[5])
		case m[6] != "":
			sec, _ = strconv.Atoi(m[6])
		}
		d := time.Duration(h)*time.Hour + time.Duration(min)*time.Minute + time.Duration(sec)*time.Second
		if d > 0 {
			if d > maxWait {
				return maxWait, true, true
			}
			return d, true, true
		}
	}
	return defaultWait, true, false
}

// relayed is a mirror's copy of a comment made on the other forge.
type relayed struct {
	header, author, verb string
	forge                string // lowercased source forge kind ("github" or "forgejo")
	markMirror           string // mirror tool prefix from trailing relayMarkRE
	markKind             string // "comment", "review", or "line"
	markID               string // trailing GitHub/Forgejo id from relayMarkRE
	path                 string
	line                 int
	text                 string
	finding              string
}

// validRelayPath reports whether p is a safe repo-relative path for a relayed
// review finding: non-empty, bounded, no control characters, backticks, angle
// brackets (blocking <untrusted>/<\/untrusted> injection), leading slash,
// backslash, or ".." traversal segments (WP-2707).
func validRelayPath(p string) bool {
	if p == "" || len(p) > 500 || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\`<>") {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < 0x20 || p[i] == 0x7f {
			return false
		}
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == ".." {
			return false
		}
	}
	return true
}

// parseRelayHeader parses the first line of a mirror-relayed comment or review
// ("**author** verb on GitHub:"). Shared by parseRelay and stored timeline
// header screening.
func parseRelayHeader(head string) (relayed, bool) {
	head = strings.TrimSpace(head)
	m := relayHeadRE.FindStringSubmatch(head)
	if m == nil {
		return relayed{}, false
	}
	author := strings.TrimSpace(m[1])
	headForge := strings.ToLower(m[3])
	if author == "" {
		return relayed{}, false
	}
	r := relayed{header: head, author: author, forge: headForge}
	mid := strings.TrimSpace(m[2])
	switch {
	case m[4] == " was dismissed:":
		r.verb = "dismissed"
	case strings.HasPrefix(mid, "commented on "), strings.HasPrefix(mid, "replied in the thread on "):
		r.verb = "commented"
		place := strings.TrimPrefix(mid, "commented on ")
		if p, ok := strings.CutPrefix(mid, "replied in the thread on "); ok {
			r.verb, place = "replied", p
		}
		p := relayPlaceRE.FindStringSubmatch(place)
		if p == nil || !validRelayPath(p[1]) {
			return relayed{}, false
		}
		r.path = p[1]
		if p[3] == "" {
			r.line, _ = strconv.Atoi(p[2])
		}
	case mid == "replied":
		r.verb = mid
	case mid == "commented", mid == "reviewed", mid == "requested changes", mid == "approved":
		r.verb = mid
	default:
		return relayed{}, false
	}
	return r, true
}

// parseRelay reads a mirror's copy; false for anything else.
func parseRelay(body string) (relayed, bool) {
	body = strings.TrimSpace(strings.ReplaceAll(body, "\r\n", "\n"))
	mark := relayMarkRE.FindStringSubmatchIndex(body)
	if mark == nil {
		return relayed{}, false
	}
	markMirror := body[mark[2]:mark[3]]
	markKind := strings.ToLower(body[mark[4]:mark[5]])
	markForge := strings.ToLower(body[mark[6]:mark[7]])
	markID := body[mark[8]:mark[9]]
	body = strings.TrimSpace(body[:mark[0]])
	head, text, _ := strings.Cut(body, "\n")
	r, ok := parseRelayHeader(head)
	if !ok || r.forge != markForge {
		return relayed{}, false
	}
	r.markMirror = markMirror
	r.markKind = markKind
	r.markID = markID
	r.text = strings.TrimSpace(text)
	if (r.verb == "commented" && r.path != "" || r.verb == "replied") && r.markKind == "line" {
		// Only accept a leading finding marker whose mirror prefix and GitHub
		// ID match the mirror's own trailing line marker so a commenter cannot
		// forge another comment's relayID (WP-2707, audit 5754.2).
		r.finding, r.text = cutFindingAtStart(r.text, r.markMirror, r.markID)
	}
	return r, true
}

// cutFindingAtStart takes the GitHub id a mirror put at the very start of a
// line comment's copy ("" when absent or when mirrorPrefix / expectedID does
// not match, preventing commenters from forging arbitrary finding markers;
// WP-2707, audit 5754.2).
func cutFindingAtStart(text, mirrorPrefix, expectedID string) (id, rest string) {
	trimmed := strings.TrimLeft(text, " \t\r\n")
	m := relayFindingRE.FindStringSubmatchIndex(trimmed)
	if m == nil || m[0] != 0 {
		return "", text
	}
	prefix := trimmed[m[2]:m[3]]
	fid := trimmed[m[4]:m[5]]
	if mirrorPrefix != "" && !strings.EqualFold(prefix, mirrorPrefix) {
		return "", text
	}
	if expectedID != "" && fid != expectedID {
		return "", text
	}
	return fid, strings.TrimSpace(trimmed[m[1]:])
}

// cutFindingImmediate takes the GitHub id a mirror placed on the immediate
// first line of a split review section (no blank lines skipped before it) and
// requires the mirror prefix to match mirrorPrefix (WP-2707, audit 5780.3).
func cutFindingImmediate(raw, mirrorPrefix string) (id, rest string) {
	raw = strings.TrimPrefix(raw, "\r")
	raw = strings.TrimPrefix(raw, "\n")
	m := relayFindingRE.FindStringSubmatchIndex(raw)
	if m == nil || m[0] != 0 {
		return "", strings.TrimSpace(raw)
	}
	prefix := raw[m[2]:m[3]]
	fid := raw[m[4]:m[5]]
	if mirrorPrefix != "" && !strings.EqualFold(prefix, mirrorPrefix) {
		return "", strings.TrimSpace(raw)
	}
	return fid, strings.TrimSpace(raw[m[1]:])
}

// notePart is a review comment a forge note holds.
type notePart struct {
	kind, extID, path, body string
	line                    int
	bot                     bool
	relayID, relayAuthor    string
	// relayedFrom is the source forge kind of a relayed note.
	relayedFrom string
}

// noteParts are the review comments in a review body or conversation
// comment: none for a status or summary, the note itself, or for a review
// a mirror copied, each of its inline comments and its own text where it
// says more than how many it posted. whole keeps the note as one (it was
// dealt with as one before WP-413), unless the work packet cut it short:
// then the verdict answered only its start (one pull request's review of 8
// findings was rejected over the nitpick that opened it), so it splits and
// its findings start new. Only a note the forge's mirror account (mirror)
// posted is read as a relay: anyone can type one (WP-459); and a bot's
// marker counts only from an account Waypoint posts as (ours, WP-934).
func noteParts(n PRNote, whole bool, mirror string, ours posters) []notePart {
	return notePartsFor(n, whole, mirror, ours, defaultTrustedRelayedBot)
}

// notePartsFor splits a PR note like noteParts, classifying relayed bot
// identity via trustedBot (never from a bot-like mirror transport login or
// untrusted *-bot logins).
func notePartsFor(n PRNote, whole bool, mirror string, ours posters, trustedBot func(string) bool) []notePart {
	fromMirror := mirror != "" && strings.EqualFold(strings.TrimSpace(n.Author), strings.TrimSpace(mirror))
	oneBot := !fromMirror && (isBotLogin(n.Author) || ours.botText(n.Author, n.Body))
	one := []notePart{{kind: n.Kind, extID: n.ID, body: n.Body, bot: oneBot}}
	r, ok := parseRelay(n.Body)
	relay := ok && fromMirror
	// Who wrote it is read before a note is kept whole: the upsert stores
	// bot, so a dealt-with bot note must not come back as a person's.
	bot := relay && trustedBot != nil && trustedBot(r.author)
	if relay {
		one[0].bot, one[0].relayAuthor, one[0].relayedFrom = bot, r.author, r.forge
	}
	if whole && !cutInPacket(n.Body) {
		return one
	}
	if !relay {
		if statusOnly(n.Body, -1) {
			return nil
		}
		return one
	}
	switch {
	case r.verb == "approved" || r.verb == "dismissed":
		return nil
	case r.verb == "replied" && bot:
		return nil
	case r.path != "" || r.verb == "replied":
		one[0].path, one[0].line = r.path, r.line
		// A bot's lone line comment or a verified person thread reply whose
		// leading finding marker matches the mirror's own trailing line ID
		// keeps relayID; non-bot inline comments never extract relayID
		// (WP-2707, audit 5754.2).
		if bot || r.verb == "replied" {
			one[0].relayID = r.finding
		}
		return one
	case !bot || r.markKind != "review" || (r.verb != "reviewed" && r.verb != "requested changes"):
		// Only verified review bots (e.g. coderabbitai[bot]) posting mirrored
		// reviews (markKind=="review") have their bodies split into per-line
		// relayed findings with finding IDs; non-bot reviews and non-review
		// comments stay a single comment without body-parsed relayIDs or paths
		// (WP-2707, audit 5780.3).
		if statusOnly(r.text, -1) {
			return nil
		}
		return one
	}
	return splitRelayedReviewParts(n.ID, n.Kind, r, bot)
}

// splitRelayedReviewParts splits a parsed mirrored review into its optional
// head note and per-line relayed children. Shared by notePartsFor and
// splitApprovedRelayParts so approval checks match the exact deterministic
// extID and body that notePartsFor emits (WP-2710, audit 5796.5).
func splitRelayedReviewParts(noteID, noteKind string, r relayed, bot bool) []notePart {
	head, lines := splitRelayLines(r.text)
	var out []notePart
	if !statusOnly(head, len(lines)) {
		out = append(out, notePart{kind: noteKind, extID: noteID, body: r.header + "\n\n" + head, bot: bot, relayAuthor: r.author, relayedFrom: r.forge})
	}
	places, seen, seenFinding := map[string]int{}, map[string]int{}, map[string]bool{}
	for _, l := range lines {
		places[l.place]++
	}
	for i := range lines {
		fid, rest := cutFindingImmediate(lines[i].rawText, r.markMirror)
		if fid != "" && !seenFinding[fid] {
			seenFinding[fid] = true
			lines[i].finding = fid
		}
		lines[i].text = rest
	}
	for _, l := range lines {
		id := relayedID(noteID, l.place)
		if places[l.place] > 1 {
			sum := sha256.Sum256([]byte(l.text))
			id += "-" + hex.EncodeToString(sum[:4])
			if seen[id]++; seen[id] > 1 {
				id += "-" + strconv.Itoa(seen[id])
			}
		}
		out = append(out, notePart{kind: "relayed", extID: id, path: l.path, line: l.line, bot: bot, relayID: l.finding, relayAuthor: r.author, relayedFrom: r.forge,
			body: "**" + r.author + "** " + r.verb + " on " + l.place + ":\n\n" + l.text})
	}
	return out
}

// splitApprovedRelayParts returns the exact noteParts produced by splitting an
// approved mirrored review stored in outside_pr_text, or nil when approvedBody
// is not a splittable mirrored review (WP-2710, audit 5796.5).
func splitApprovedRelayParts(noteID, noteKind, approvedBody string) []notePart {
	r, ok := parseRelay(approvedBody)
	if !ok || r.markKind != "review" || (r.verb != "reviewed" && r.verb != "requested changes") {
		return nil
	}
	return splitRelayedReviewParts(noteID, noteKind, r, true)
}

// cutInPacket says whether the work packet shows only the start of a
// comment with this body.
func cutInPacket(body string) bool {
	return utf8.RuneCountInString(strings.Join(strings.Fields(stripMarkers(body)), " ")) > packetCommentChars
}

type relayLine struct {
	place, path, text, rawText string
	line                       int
	finding                    string
}

// protectedRelaySpans returns byte ranges in text that must never be split as
// top-level relayed review sections: CommonMark fenced code blocks (shared
// with splitFences) and collapsible <details>...</details> blocks (ignoring
// inline code spans, HTML comments, backslash escapes, and stray unclosed
// prose mentions without <summary>; WP-2707, audit 5780.3, 5799.2).
func protectedRelaySpans(text string) [][2]int {
	var spans [][2]int
	var events []detailsTag
	offset := 0
	for _, sg := range splitFences(text) {
		end := offset + len(sg.text)
		if sg.code {
			spans = append(spans, [2]int{offset, end})
		} else {
			for _, tag := range findDetailsTags(sg.text) {
				tag.start += offset
				tag.end += offset
				events = append(events, tag)
			}
		}
		offset = end
	}
	pairs := matchDetailsTags(events)
	for i, ev := range events {
		if !ev.open {
			continue
		}
		if closeIdx := pairs[i]; closeIdx >= 0 {
			spans = append(spans, [2]int{ev.start, events[closeIdx].end})
		} else if ev.hasSummary {
			spans = append(spans, [2]int{ev.start, len(text)})
		}
	}
	return spans
}

// splitRelayLines parts a copied review's text into its own text and the
// inline comments a mirror put beneath it. Only top-level Markdown headers
// (outside fenced code blocks and <details> blocks, at start of text or after
// a blank line) whose path passes validRelayPath are split (WP-2707, audit
// 5780.3, 5799.2).
func splitRelayLines(text string) (string, []relayLine) {
	type validLoc struct {
		start, end int
		place      string
		path       string
		line       int
	}
	protected := protectedRelaySpans(text)
	inProtected := func(pos int) bool {
		for _, sp := range protected {
			if sp[0] <= pos && pos < sp[1] {
				return true
			}
		}
		return false
	}

	var locs []validLoc
	prevBlank := true
	pos := 0
	for pos < len(text) {
		nl := strings.IndexByte(text[pos:], '\n')
		var lineEnd, nextPos int
		if nl < 0 {
			lineEnd = len(text)
			nextPos = len(text)
		} else {
			lineEnd = pos + nl
			nextPos = lineEnd + 1
		}
		line := strings.TrimSuffix(text[pos:lineEnd], "\r")

		if !inProtected(pos) && prevBlank {
			if m := relayLineRE.FindStringSubmatchIndex(line); m != nil && m[0] == 0 && m[1] == len(line) {
				place := line[m[2]:m[3]]
				if p := relayPlaceRE.FindStringSubmatch(place); p != nil && validRelayPath(p[1]) {
					ln := 0
					if p[3] == "" {
						ln, _ = strconv.Atoi(p[2])
					}
					locs = append(locs, validLoc{start: pos, end: lineEnd, place: place, path: p[1], line: ln})
				}
			}
		}
		prevBlank = strings.TrimSpace(line) == ""
		pos = nextPos
	}
	if len(locs) == 0 {
		return text, nil
	}
	head := strings.TrimSpace(text[:locs[0].start])
	out := make([]relayLine, 0, len(locs))
	for i, vl := range locs {
		end := len(text)
		if i+1 < len(locs) {
			end = locs[i+1].start
		}
		raw := text[vl.end:end]
		out = append(out, relayLine{
			place:   vl.place,
			path:    vl.path,
			line:    vl.line,
			rawText: raw,
			text:    strings.TrimSpace(raw),
		})
	}
	return head, out
}

// statusOnly says whether a note's text asks for nothing: empty, one of
// CodeRabbit's summaries or status comments, or a CodeRabbit review body
// that only counts the comments it posted inline (lines: how many were
// split out of it; -1 when they are on the forge as threads of their own).
func statusOnly(text string, lines int) bool {
	t := strings.TrimSpace(stripMarkers(text))
	switch {
	case t == "":
		return true
	case coderabbitStatusRE.MatchString(text):
		return true
	case !coderabbitRE.MatchString(text):
		return false
	case coderabbitOwnRE.MatchString(text):
		return false
	}
	if m := actionableRE.FindStringSubmatch(text); m != nil && lines == 0 {
		n, _ := strconv.Atoi(m[1])
		return n == 0
	}
	return true
}

// relayedID is the ext_id of the inline comment at place in note noteID.
func relayedID(noteID, place string) string {
	sum := sha256.Sum256([]byte(place))
	return noteID + "." + hex.EncodeToString(sum[:4])
}
