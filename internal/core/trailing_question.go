package core

import (
	"strings"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	tailChars       = 1200
	tailParagraphs  = 3
	autoBodyChars   = 1500
	maskQ, maskStop = '\ue000', '\ue001'

	// waitingHeads are the headings of what waits on a person that headRE
	// files from and recapRE reads "none" and "unchanged" after.
	waitingHeads = `(?:waiting on you|open questions?|questions? for you|decisions? for you|decision needed)`
)

var (
	fencedBlockRE = lazyre.New("(?s)```.*?(?:```|$)")
	inlineCodeRE  = lazyre.New("`[^`\n]*`")
	urlRE         = lazyre.New(`https?://\S+|www\.\S+`)
	quotedQRE     = lazyre.New(`"[^"\n]*\?[^"\n]*"|“[^”\n]*\?[^”\n]*”`)
	sentenceEndRE = lazyre.New(`[.!?]+["'”’)\]*_` + "`" + `]*\s+`)
	paragraphRE   = lazyre.New(`\n\s*\n`)
	boldLineRE    = lazyre.New(`^\*\*[^*]+\*\*[?:.!]*$`)
	bulletRE      = lazyre.New(`^\s*(?:[-*+•]|\d+[.)])\s+`)
	headingRE     = lazyre.New(`^\s*#{1,6}\s`)

	// Decision phrasing addressed to a person.
	decisionRE = lazyre.New(`(?i)\b(?:should i|shall i|want me to|do you want|would you like|which do you prefer|which would you prefer|let me know (?:if|whether|which|what|how)|or tell me to|tell me (?:to|if|whether|which|what))\b`)
	// "Your call: …" and its kin head an ask; inside a statement ("that's
	// your call, and I won't …", "WP-80 needs your decision on …") they don't.
	headRE = lazyre.New(`(?i)^(?:(?:still )?(?:` + waitingHeads + `)\s*[:—–-]|still yours to decide[^:]{0,20}:|still (?:open|outstanding)[^:]{0,40}:\s*(?:whether|should|do you|your|the question)|(?:your call|your decision)(?:\s*[:—–-]|\s+on\b)|needs? your (?:decision|call|approval|input)\b)`)
	// Restating what waits on a person.
	waitingRE    = lazyre.New(`(?i)(?:\bwaiting (?:on|for) your\b|\bwaiting on you\b\s*(?:is|are|:)|\b(?:still|is|are|only thing)\b[^.]{0,20}\bwaiting on you\b|\byou need to (?:decide|choose|pick|approve)\b|\bsay if you\b)`)
	notWaitingRE = lazyre.New(`(?i)\b(?:nothing|nobody|no one|none)\b[^.]{0,40}\bwaiting\b`)
	// A recap that says what waits on a person hasn't changed ("the items
	// waiting on you are unchanged"), that nothing new does, or a "Waiting on
	// you:" heading answered with none or unchanged. It matches only the words
	// of the recap: what stands beside them may still ask (isStatusRecap).
	recapRE = lazyre.New(`(?i)(?:\bwaiting (?:on|for) you\s+(?:(?:is|are|remains?|stays?)\s+(?:still\s+|all\s+)?(?:unchanged|(?:the\s+)?same)|(?:hasn['’]t|haven['’]t|has not|have not)\s+changed)\b` +
		`|\bno new(?:\s+[\w-]+){1,3}?\s+(?:(?:is|are)\s+)?waiting (?:on|for) you\b` +
		`|\bno changes? (?:to|in) (?:what(?:['’]s| is)|the(?:\s+[\w-]+){1,3}?)\s+(?:still\s+)?waiting (?:on|for) you\b` +
		`|^(?:(?:still )?` + waitingHeads + `|what(?:['’]s| is) waiting on you)\s*[:—–-]\s*` +
		`(?:nothing|none|n/?a|unchanged|no changes?|(?:the\s+)?same|no new(?:\s+[\w-]+){1,3}?)(?:\s+(?:new|else))?(?:\s+(?:from|since|as)\b[^.,;:—–]*)?(?:\s+(?:right now|now|yet|today|at the moment|for now))?\s*(?:[.,;:—–(]|$))`)
	// What sets something apart from the recap beside it: "unchanged, but …".
	apartRE = lazyre.New(`(?i)\b(?:but|except|however|although|plus|also|apart from|aside from|besides|new|newly)\b`)
	// What joins a clause to the one before it.
	joinRE = lazyre.New(`(?i)^(?:[\s.,;:—–()*_-]+|(?:and|so|then|now)\s+)+`)
	// What may follow a question without answering it.
	followRE = lazyre.New(`(?i)^(?:once|until|when|then|otherwise|meanwhile|in the meantime|i['’]ll|i will|after)\b`)
	// "needs your decision: …" anywhere is a request to decide.
	needsColonRE = lazyre.New(`(?i)\bneeds? your (?:decision|call|approval|input)\s*:`)
	// Imperative asks: "Approve X, or tell me to skip it."
	imperativeRE = lazyre.New(`(?i)^(?:please\s+)?(?:approve|confirm|decide|choose|pick|say the word|reply with|tell me)\b`)
	// "let me know if you hit a problem" is a courtesy, not a decision.
	courtesyRE = lazyre.New(`(?i)let me know (?:if|whether) (?:you|anything|there|something|it|this|that)\b.{0,40}\b(?:see|hit|run into|notice|encounter|find|have (?:any|a)|problems?|issues?|questions?|trouble|breaks?|fails?|wrong|else|more)\b`)
)

// qUnit is one sentence of the message tail.
type qUnit struct {
	text     string
	bullet   bool
	more     bool // a later sentence of its bullet
	endOfRun bool
	heading  bool
	inLast   bool
}

// trailingQuestion reports whether msg, an agent's last message of a turn,
// ends on a question or decision for a person, and the sentence that says
// so. Only the tail (the last paragraphs) is read, and the last ask in it
// wins; code, quoted lines and URLs are ignored.
func trailingQuestion(msg string) (title string, ok bool) {
	return trailingNewQuestion(msg, func(string) bool { return false })
}

// trailingNewQuestion is trailingQuestion passing over the asks restates says
// were made already: the last ask that is new wins, be it another item of the
// same list or one before the recap.
func trailingNewQuestion(msg string, restates func(string) bool) (title string, ok bool) {
	text := fencedBlockRE.ReplaceAllString(msg, "\n")
	var kept []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), ">") {
			continue
		}
		kept = append(kept, line)
	}
	text = strings.Join(kept, "\n")
	text = inlineCodeRE.ReplaceAllStringFunc(text, func(c string) string {
		return strings.NewReplacer("?", string(maskQ), ".", string(maskStop), "!", string(maskStop)).Replace(c)
	})
	text = urlRE.ReplaceAllString(text, "")
	text = quotedQRE.ReplaceAllString(text, "")
	text = strings.TrimSpace(text)
	if text == "" {
		return "", false
	}
	paras := paragraphRE.Split(text, -1)
	if len(paras) > tailParagraphs {
		paras = paras[len(paras)-tailParagraphs:]
	}
	size, from := 0, len(paras)
	for from > 0 {
		size += utf8.RuneCountInString(paras[from-1])
		if size > tailChars && from < len(paras) {
			break
		}
		from--
	}
	paras = paras[from:]
	var units []qUnit
	for pi, p := range paras {
		last := pi == len(paras)-1
		var run []string
		flush := func() {
			if len(run) == 0 {
				return
			}
			joined := strings.Join(run, " ")
			run = nil
			head := boldLineRE.MatchString(strings.TrimSpace(joined)) || headingRE.MatchString(joined)
			ss := splitSentences(headingRE.ReplaceAllString(joined, ""))
			for i, s := range ss {
				units = append(units, qUnit{text: s, endOfRun: onlyWaiting(ss[i+1:], restates), heading: head, inLast: last})
			}
		}
		for _, l := range strings.Split(p, "\n") {
			l = strings.TrimSpace(l)
			if l == "" {
				continue
			}
			if bulletRE.MatchString(l) {
				flush()
				ss := splitSentences(bulletRE.ReplaceAllString(l, ""))
				for i, s := range ss {
					units = append(units, qUnit{text: s, bullet: true, more: i > 0, endOfRun: onlyWaiting(ss[i+1:], restates), inLast: last})
				}
				continue
			}
			run = append(run, l)
		}
		flush()
	}
	settled := func(s string) bool {
		return isStatusRecap(strings.TrimSpace(strings.ReplaceAll(s, "**", ""))) || restates(s)
	}
	for i := len(units) - 1; i >= 0; i-- {
		u := units[i]
		if !isAsk(u) {
			continue
		}
		t := u.text
		if strings.HasSuffix(strings.TrimSpace(t), ":") && i+1 < len(units) && units[i+1].bullet {
			head := t
			t += " " + units[i+1].text
			for _, item := range units[i+1:] {
				if !item.bullet {
					break
				}
				if item.more {
					continue
				}
				if full := head + " " + item.text; !settled(full) {
					t = full
					break
				}
			}
		}
		if settled(t) {
			continue
		}
		return questionTitle(t), true
	}
	return "", false
}

// onlyWaiting: the sentences that follow a question say only what happens
// once it is answered ("Once I know, I'll build it") or recap what waited
// already, so it still stands.
func onlyWaiting(rest []string, restates func(string) bool) bool {
	for _, r := range rest {
		plain := strings.TrimLeft(strings.TrimSpace(strings.ReplaceAll(r, "**", "")), "*_ ")
		if !followRE.MatchString(plain) && !isStatusRecap(plain) && !restates(r) {
			return false
		}
	}
	return true
}

func endsWithQuestionMark(s string) bool {
	return strings.HasSuffix(strings.TrimRight(strings.TrimSpace(s), "*_\")]”’' `"), "?")
}

// isStatusRecap reports whether plain only says that what waits on a person is
// what it was (or nothing): a recap with nothing beside it that asks.
func isStatusRecap(plain string) bool {
	if endsWithQuestionMark(plain) || !recapRE.MatchString(plain) {
		return false
	}
	for _, clause := range recapRE.Split(plain, -1) {
		if apartRE.MatchString(clause) || clauseAsks(clause) {
			return false
		}
	}
	return true
}

// clauseAsks reports whether part of a sentence asks a person for something.
func clauseAsks(clause string) bool {
	return asks(joinRE.ReplaceAllString(clause, ""))
}

func asks(plain string) bool {
	return (waitingRE.MatchString(plain) && !notWaitingRE.MatchString(plain)) ||
		decisionRE.MatchString(plain) || headRE.MatchString(plain) || needsColonRE.MatchString(plain) || imperativeRE.MatchString(plain)
}

func isAsk(u qUnit) bool {
	plain := strings.TrimSpace(strings.ReplaceAll(u.text, "**", ""))
	plain = strings.TrimLeft(plain, "*_ ")
	if u.heading && !u.inLast {
		return false
	}
	if endsWithQuestionMark(plain) {
		return u.endOfRun
	}
	if courtesyRE.MatchString(plain) || isStatusRecap(plain) {
		return false
	}
	return asks(plain)
}

// splitSentences cuts text after . ! or ? that is followed by a space.
func splitSentences(s string) []string {
	var out []string
	start := 0
	for _, loc := range sentenceEndRE.FindAllStringIndex(s, -1) {
		out = append(out, s[start:loc[1]])
		start = loc[1]
	}
	out = append(out, s[start:])
	var res []string
	for _, p := range out {
		if p = strings.TrimSpace(p); p != "" {
			res = append(res, p)
		}
	}
	return res
}

func questionTitle(s string) string {
	s = strings.NewReplacer(string(maskQ), "?", string(maskStop), ".", "**", "").Replace(s)
	return excerpt(s, 200)
}

// messageTail is the end of msg a filed request shows: from a paragraph
// start when one is near, at most autoBodyChars.
func messageTail(msg string) string {
	msg = strings.TrimSpace(msg)
	r := []rune(msg)
	if len(r) <= autoBodyChars {
		return msg
	}
	tail := string(r[len(r)-autoBodyChars:])
	if i := strings.Index(tail, "\n\n"); i >= 0 && i < autoBodyChars/3 {
		tail = tail[i+2:]
	}
	return "…" + strings.TrimSpace(tail)
}
