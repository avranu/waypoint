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
	relayMarkRE = lazyre.New(`<!-- ([A-Za-z0-9][A-Za-z0-9_.-]*):(?:comment|review|line) (github|forgejo) \d+ -->\s*$`)
	relayHeadRE = lazyre.New(`^\*\*([^*\n]+)\*\*(.*) on (GitHub|Forgejo)( was dismissed:|[:.])$`)
	// relayPlaceRE is a copied line comment's place: `path`, `path` line N,
	// `path` line N (before the change).
	relayPlaceRE = lazyre.New("^`([^`\n]+)`(?: line (\\d+)( \\(before the change\\))?)?$")
	relayLineRE  = lazyre.New("(?m)^On (`[^`\n]+`(?: line \\d+(?: \\(before the change\\))?)?):[ \t]*$")
	// relayFindingRE names the GitHub line comment a copy holds.
	relayFindingRE = lazyre.New(`<!-- [A-Za-z0-9][A-Za-z0-9_.-]*:finding github (\d+) -->[ \t]*\n?`)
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
	path                 string
	line                 int
	text                 string
	finding              string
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
		if p == nil {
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
	markForge := strings.ToLower(body[mark[4]:mark[5]])
	body = strings.TrimSpace(body[:mark[0]])
	head, text, _ := strings.Cut(body, "\n")
	r, ok := parseRelayHeader(head)
	if !ok || r.forge != markForge {
		return relayed{}, false
	}
	r.text = strings.TrimSpace(text)
	if r.verb == "commented" && r.path != "" || r.verb == "replied" {
		r.finding, r.text = cutFinding(r.text)
	}
	return r, true
}

// cutFinding takes the GitHub id a mirror put in a line comment's copy
// out of its text ("" when it has none: an older copy, or one from Forgejo).
func cutFinding(text string) (id, rest string) {
	m := relayFindingRE.FindStringSubmatchIndex(text)
	if m == nil {
		return "", text
	}
	return text[m[2]:m[3]], strings.TrimSpace(text[:m[0]] + text[m[1]:])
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
		one[0].path, one[0].line, one[0].relayID = r.path, r.line, r.finding
		return one
	}
	head, lines := splitRelayLines(r.text)
	var out []notePart
	if !statusOnly(head, len(lines)) {
		out = append(out, notePart{kind: n.Kind, extID: n.ID, body: r.header + "\n\n" + head, bot: bot, relayAuthor: r.author, relayedFrom: r.forge})
	}
	places, seen := map[string]int{}, map[string]int{}
	for _, l := range lines {
		places[l.place]++
	}
	for i := range lines {
		lines[i].finding, lines[i].text = cutFinding(lines[i].text)
	}
	for _, l := range lines {
		id := relayedID(n.ID, l.place)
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

// cutInPacket says whether the work packet shows only the start of a
// comment with this body.
func cutInPacket(body string) bool {
	return utf8.RuneCountInString(strings.Join(strings.Fields(stripMarkers(body)), " ")) > packetCommentChars
}

type relayLine struct {
	place, path, text string
	line              int
	finding           string
}

// splitRelayLines parts a copied review's text into its own text and the
// inline comments a mirror put beneath it.
func splitRelayLines(text string) (string, []relayLine) {
	locs := relayLineRE.FindAllStringSubmatchIndex(text, -1)
	if locs == nil {
		return text, nil
	}
	head := strings.TrimSpace(text[:locs[0][0]])
	out := make([]relayLine, 0, len(locs))
	for i, loc := range locs {
		end := len(text)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		l := relayLine{place: text[loc[2]:loc[3]], text: strings.TrimSpace(text[loc[1]:end])}
		if p := relayPlaceRE.FindStringSubmatch(l.place); p != nil {
			l.path = p[1]
			if p[3] == "" {
				l.line, _ = strconv.Atoi(p[2])
			}
		}
		out = append(out, l)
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
