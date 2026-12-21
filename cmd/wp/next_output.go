package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// Importance ratings (0-100) for every piece and fidelity level of wp next /
// wp take / wp batch output. The composer walks candidates strictly from
// highest to lowest importance, upgrading slots from compact forms (e.g.
// bounded prose floors, codes, or titles) to fuller forms (full prose,
// descriptions, or summaries) whenever their incremental cost fits within the
// calling tool's stdout budget.
const (
	// Phase 1 — core identity, bounded prose floors, and small operational
	// essentials (100..86). Variable-length prose (head_meta, desc, stage)
	// places a bounded L1 floor first so operational essentials (worktree cd,
	// blocking STOP notes, closing, checkout core, linked goal) are always
	// committed before prose expands. On ultra-tight budgets where even
	// essentials do not all fit, strict importance order wins (task title
	// first, never inverted).
	impTaskTitle       = 100 // key, title, provenance, safety, risk
	impTaskHeadMeta    = 99  // metadata, objective, resume, attachments (L1 floor)
	impTaskDescFloor   = 98  // task description (L1 floor)
	impWorktree        = 95  // worktree creation/reuse (cd path)
	impPreTaskCritical = 93  // blocking pre-task warnings & stack-base notes
	impClosing         = 91  // ship / hold / ask / release instructions
	impCheckoutCore    = 89  // checkout path, branch, dirty files, task branches
	impGoal            = 87  // linked goal(s) with goal title
	impStageFloor      = 86  // workflow step / stage prompt (L1 floor)

	// Phase 2 — expand elastic essential prose into remaining room (85..83).
	// Every small operational essential is already committed in doc, so L2
	// upgrades cannot starve worktree, STOP notes, closing, checkout, or goal.
	impTaskDescFull = 85 // full task description (clipped cleanly if > remaining)
	impStageFull    = 84 // full workflow step / stage prompt (clipped if > remaining)
	impTaskHeadFull = 83 // full header metadata / objective / resume (if > L1 floor)

	// Phase 3 — supporting context and brief orientation (82..5).
	impCommentsNewest   = 82 // newest task comment(s), capped
	impBatch            = 80 // also-claimed batch tasks
	impWarnings         = 78 // answered requests & task-session warnings
	impSubtasksKeys     = 74 // sub-task keys only
	impPagesDesign      = 72 // linked pages & design summary lines
	impRelatedKeys      = 70 // related task keys only
	impParentPointer    = 68 // parent key + title + wp show pointer
	impDelegation       = 66 // delegation policy/trial guidance
	impGoverningTitles  = 64 // governing ADR/decision/page codes + titles
	impCommentsAll      = 62 // full comment thread (upgrades L1 when room allows)
	impNearbyKeys       = 60 // nearby in-progress task keys only
	impCodeFiles        = 58 // top ranked code files + test command
	impSubtasksFull     = 54 // sub-tasks with titles & statuses
	impRelatedFull      = 48 // related tasks with titles & statuses
	impGoverningSummary = 44 // governing ADR/decision/page body summaries
	impParentDesc       = 42 // parent issue description
	impCodeFull         = 40 // full compact code brief (watch-out, docs, symbols)
	impNearbyFull       = 38 // nearby in-progress tasks with titles & graph routes
	impPreTaskBaseline  = 34 // non-blocking pre-task baseline notes
	impCheckoutExtras   = 32 // latest commits on base & worktree count
	impTaskPrepTop      = 24 // task prep top symbol/file/test pointers
	impTaskPrepFull     = 18 // full compact task prep (earlier tasks, questions)
	impGlossary         = 12 // glossary term definitions (very low)
	impNitpicks         = 5  // open bot nitpicks (lowest of all)
)

const (
	headMetaL1MaxBytes = 320
	headMetaL1MaxLines = 8
	descL1MaxBytes     = 320
	descL1MaxLines     = 8
	stageL1MaxBytes    = 1000
	stageL1MaxLines    = 20
	commentsL1MaxCount = 2
	commentsL1MaxBytes = 1200
	commentsL1MaxLines = 25

	omissionReserveBytes = 180
	omissionReserveLines = 2
)

// preTaskHeading is the shared heading of the pre-task notes block. Its room
// is already charged to rem (by the critical notes, or by containerOverhead),
// so fit checks on baseline notes alone must not count it again.
const preTaskHeading = "Pre-task notes:\n"

// taskSection mirrors internal/api.TaskSection: one logical section of an agent
// task response emitted directly by the server via X-Waypoint-Sections: 1.
type taskSection struct {
	Kind    string `json:"kind"`
	Raw     string `json:"raw"`
	Compact string `json:"compact,omitempty"`
	Key     string `json:"key,omitempty"`
}

// taskSectionsPayload mirrors internal/api.taskSectionsPayload.
type taskSectionsPayload struct {
	Key      string        `json:"key"`
	Keys     []string      `json:"keys,omitempty"`
	Closing  string        `json:"closing,omitempty"`
	Sections []taskSection `json:"sections"`
}

func decodeTaskSectionsPayload(raw []byte) (taskSectionsPayload, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return taskSectionsPayload{}, false
	}
	var p taskSectionsPayload
	if err := json.Unmarshal(trimmed, &p); err != nil || len(p.Sections) == 0 {
		return taskSectionsPayload{}, false
	}
	return p, true
}

// decodeTaskSections unpacks the sections a server sends for
// X-Waypoint-Sections: 1. An older server ignores the header and answers in
// plain text, whose sections can't be told apart without guessing at prose
// (which line ends the header, where the stage prompt, the batch and the
// warnings start). structured is false then, and the body comes back whole as
// one "plain" section: the caller prints it as wp did before there were
// sections, and never clips it as though it were all description (5337.1).
func decodeTaskSections(raw []byte, rewrite func(string) string) (sections []taskSection, closing, key string, structured bool) {
	if p, ok := decodeTaskSectionsPayload(raw); ok {
		secs := make([]taskSection, len(p.Sections))
		for i, s := range p.Sections {
			s.Raw = rewrite(s.Raw)
			if s.Compact != "" {
				s.Compact = rewrite(s.Compact)
			}
			secs[i] = s
		}
		return secs, rewrite(p.Closing), p.Key, true
	}
	body, cl := splitClosing(rewrite(string(raw)))
	body = ensureTrailingNL(body)
	k := claimedKey(raw, false)
	if body == "" {
		return nil, cl, k, false
	}
	return []taskSection{{Kind: "plain", Raw: body}}, cl, k, false
}

// outputBudget tracks remaining inline stdout budget for a calling shell tool.
// On each axis: 0 = unlimited, >0 = remaining allowance, <0 = exhausted.
type outputBudget struct {
	maxBytes int
	maxLines int
}

func budgetFromLimit(l harness.OutputLimit) outputBudget {
	return outputBudget{maxBytes: l.MaxBytes, maxLines: l.MaxLines}
}

func (b outputBudget) limited() bool {
	return b.maxBytes != 0 || b.maxLines != 0
}

func (b outputBudget) hasAtLeast(minBytes, minLines int) bool {
	if b.maxBytes < 0 || (b.maxBytes > 0 && b.maxBytes < minBytes) {
		return false
	}
	if b.maxLines < 0 || (b.maxLines > 0 && b.maxLines < minLines) {
		return false
	}
	return true
}

func (b outputBudget) fits(s string) bool {
	return b.fitsSize(len(s), countTextLines(s))
}

func (b outputBudget) fitsSize(nBytes, nLines int) bool {
	if b.maxBytes < 0 || (b.maxBytes > 0 && nBytes > b.maxBytes) {
		return false
	}
	if b.maxLines < 0 || (b.maxLines > 0 && nLines > b.maxLines) {
		return false
	}
	return true
}

func (b outputBudget) sub(nBytes, nLines int) outputBudget {
	out := b
	if out.maxBytes > 0 {
		out.maxBytes -= nBytes
		if out.maxBytes <= 0 {
			out.maxBytes = -1
		}
	}
	if out.maxLines > 0 {
		out.maxLines -= nLines
		if out.maxLines <= 0 {
			out.maxLines = -1
		}
	}
	return out
}

func (b outputBudget) subText(s string) outputBudget {
	return b.sub(len(s), countTextLines(s))
}

// capWith tightens b by upper bounds maxBytes/maxLines (0 means leave b's axis as is).
func (b outputBudget) capWith(maxBytes, maxLines int) outputBudget {
	out := b
	if maxBytes > 0 && out.maxBytes >= 0 && (out.maxBytes == 0 || maxBytes < out.maxBytes) {
		out.maxBytes = maxBytes
	}
	if maxLines > 0 && out.maxLines >= 0 && (out.maxLines == 0 || maxLines < out.maxLines) {
		out.maxLines = maxLines
	}
	return out
}

func countTextLines(s string) int {
	if s == "" {
		return 0
	}
	n := strings.Count(s, "\n")
	if !strings.HasSuffix(s, "\n") {
		n++
	}
	return n
}

func ensureTrailingNL(s string) string {
	if s != "" && !strings.HasSuffix(s, "\n") {
		return s + "\n"
	}
	return s
}

// clipLineToBytes trims a single line (without trailing newline) to at most
// room valid UTF-8 bytes, preferring a word boundary when one lies in the
// second half of room.
func clipLineToBytes(raw string, room int) string {
	if room <= 0 || raw == "" {
		return ""
	}
	if len(raw) <= room {
		return strings.TrimRight(raw, " \t")
	}
	cut := room
	for cut > 0 && !utf8.RuneStart(raw[cut]) {
		cut--
	}
	if sp := strings.LastIndexByte(raw[:cut], ' '); sp > cut/2 {
		cut = sp
	}
	return strings.TrimRight(raw[:cut], " \t")
}

// fitTextLines is the single canonical text clipper for wp next output. It
// clips s to fit strictly within maxBytes and maxLines (0 = unlimited on that
// axis; <0 = exhausted -> returns ""). When either axis is too tight to leave
// meaningful content plus suffix, suffix is dropped cleanly so content still
// fits within both limits. Never returns whitespace-only text or invalid UTF-8.
func fitTextLines(s string, maxBytes, maxLines int, suffix string) string {
	if s == "" || maxBytes < 0 || maxLines < 0 {
		return ""
	}
	if (maxBytes == 0 || len(s) <= maxBytes) && (maxLines == 0 || countTextLines(s) <= maxLines) {
		return s
	}

	// Keep suffix only when BOTH byte and line limits leave room for real
	// content before suffix (including any leading blank separator line in s).
	suf := suffix
	sufBytes := len(suf)
	sufLines := countTextLines(suf)
	minContentLines := 1
	if strings.HasPrefix(s, "\n") {
		minContentLines = 2
	}
	if (maxBytes > 0 && maxBytes-sufBytes < 32) || (maxLines > 0 && maxLines-sufLines < minContentLines) {
		suf = ""
		sufBytes = 0
		sufLines = 0
	}

	bodyMaxB := 0
	if maxBytes > 0 {
		bodyMaxB = maxBytes - sufBytes
		if bodyMaxB <= 0 {
			return ""
		}
	}
	bodyMaxL := 0
	if maxLines > 0 {
		bodyMaxL = maxLines - sufLines
		if bodyMaxL <= 0 {
			return ""
		}
	}

	rawLines := strings.SplitAfter(s, "\n")
	if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}

	var b strings.Builder
	lines := 0
	hasContent := false
	for _, ln := range rawLines {
		lnLines := countTextLines(ln)
		overB := bodyMaxB > 0 && b.Len()+len(ln) > bodyMaxB
		overL := bodyMaxL > 0 && lines+lnLines > bodyMaxL
		if !overB && !overL {
			b.WriteString(ln)
			lines += lnLines
			if strings.TrimSpace(ln) != "" {
				hasContent = true
			}
			continue
		}
		if overB && (bodyMaxL == 0 || lines+1 <= bodyMaxL) {
			raw := strings.TrimRight(ln, "\r\n")
			avail := bodyMaxB - b.Len()
			if raw != "" && avail > 0 {
				const ellipsisNL = " …\n"
				switch {
				case hasContent && avail >= 64+len(ellipsisNL):
					if piece := clipLineToBytes(raw, avail-len(ellipsisNL)); piece != "" {
						b.WriteString(piece + ellipsisNL)
						hasContent = true
					}
				case !hasContent && avail >= 16+len(ellipsisNL):
					if piece := clipLineToBytes(raw, avail-len(ellipsisNL)); piece != "" {
						b.WriteString(piece + ellipsisNL)
						hasContent = true
					}
				case !hasContent && avail >= 2:
					if piece := clipLineToBytes(raw, avail-1); piece != "" {
						b.WriteString(piece + "\n")
						hasContent = true
					}
				}
			}
		}
		break
	}
	if !hasContent {
		return ""
	}
	out := b.String()
	if suf != "" {
		cand := out
		if !strings.HasSuffix(cand, "\n") {
			cand += "\n"
		}
		cand += suf
		if (maxBytes == 0 || len(cand) <= maxBytes) && (maxLines == 0 || countTextLines(cand) <= maxLines) {
			return cand
		}
	}
	if !strings.HasSuffix(out, "\n") && (maxBytes == 0 || len(out)+1 <= maxBytes) {
		out += "\n"
	}
	return out
}

// nextDoc holds the currently selected content of every slot in reading order.
// bodyChunks mirrors the server sections slot-for-slot so choosing every
// section's full level reproduces the server text byte-for-byte.
type nextDoc struct {
	bodyChunks      []string
	worktree        string
	checkout        string
	baselineNotes   []string
	criticalNotes   []string
	govDocsLines    []string
	govDocsTrimmed  bool
	govGlossLines   []string
	govGlossTrimmed bool
	prep            string
	code            string
	nitpicks        string
	delegation      string
	omittedNotice   string
	closing         string
}

func (d nextDoc) clone() nextDoc {
	out := d
	out.bodyChunks = slices.Clone(d.bodyChunks)
	out.baselineNotes = slices.Clone(d.baselineNotes)
	out.criticalNotes = slices.Clone(d.criticalNotes)
	out.govDocsLines = slices.Clone(d.govDocsLines)
	out.govGlossLines = slices.Clone(d.govGlossLines)
	return out
}

func (d nextDoc) render() string {
	var b strings.Builder
	var body strings.Builder
	for _, ch := range d.bodyChunks {
		body.WriteString(ch)
	}
	if body.Len() > 0 {
		b.WriteString(ensureTrailingNL(body.String()))
	}
	if d.worktree != "" {
		b.WriteByte('\n')
		b.WriteString(ensureTrailingNL(d.worktree))
	}
	if d.checkout != "" {
		b.WriteByte('\n')
		b.WriteString(ensureTrailingNL(d.checkout))
	}
	if len(d.baselineNotes) > 0 || len(d.criticalNotes) > 0 {
		notes := make([]string, 0, len(d.baselineNotes)+len(d.criticalNotes))
		notes = append(notes, d.baselineNotes...)
		notes = append(notes, d.criticalNotes...)
		if s := renderPreTaskNotes(notes); s != "" {
			b.WriteString(ensureTrailingNL(s))
		}
	}
	if briefText := d.renderBrief(); briefText != "" {
		b.WriteString("\nWhere to start:\n")
		b.WriteString(briefText)
	}
	if d.delegation != "" {
		b.WriteByte('\n')
		b.WriteString(ensureTrailingNL(d.delegation))
	}
	if d.omittedNotice != "" {
		b.WriteByte('\n')
		b.WriteString(ensureTrailingNL(d.omittedNotice))
	}
	if d.closing != "" {
		b.WriteByte('\n')
		b.WriteString(ensureTrailingNL(d.closing))
	}
	return b.String()
}

func (d nextDoc) renderGov() string {
	if len(d.govDocsLines) == 0 && len(d.govGlossLines) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(govHeader)
	for _, ln := range d.govDocsLines {
		b.WriteString(ln)
	}
	for _, ln := range d.govGlossLines {
		b.WriteString(ln)
	}
	if d.govDocsTrimmed || d.govGlossTrimmed {
		b.WriteString(govMoreLine)
	}
	return b.String()
}

func (d nextDoc) renderBrief() string {
	var b strings.Builder
	for _, sec := range []string{d.renderGov(), d.prep, d.code, d.nitpicks} {
		if strings.TrimSpace(sec) == "" {
			continue
		}
		b.WriteByte('\n')
		b.WriteString(ensureTrailingNL(sec))
	}
	return b.String()
}

// ratedItem is one candidate slot/level in the unified importance cascade.
type ratedItem struct {
	slot       string
	level      int
	importance int
	// apply attempts to place or upgrade this slot in trial within rem.
	// Returns ok=true if trial was updated with content to commit, plus an
	// optional omitHint when content was dropped or trimmed.
	apply func(trial *nextDoc, rem outputBudget) (ok bool, omitHint string)
}

// compileAndPrintTask assembles wp next / wp take / wp batch output through a
// single importance-rated cascade sized to the calling harness's shell output
// limit. When no harness limit is active (e.g. a person at a terminal), every
// rated item upgrades to its full level, reproducing the complete output.
func (c *cli) compileAndPrintTask(raw []byte, key string, fetched func() error, brief bool) error {
	if c.asJSON {
		return c.emit(raw, func() string { return string(raw) })
	}

	sections, closing, payloadKey, structured := decodeTaskSections(raw, c.absoluteAttachmentLinks)
	displayKey := key
	if displayKey == "" {
		displayKey = payloadKey
	}
	ck := c.collectCheckout(key, fetched)
	limit := harness.ShellOutputLimit(os.Getenv)
	if !structured {
		// An older server's plain text has no sections to rate, and clipping
		// it blind would cut the stage prompt, the also-claimed tasks and the
		// session warnings as the tail of a description, under a note that
		// `wp show` has them. Print everything, as wp did before the cascade:
		// what the calling tool then truncates is no more than it always did.
		limit = harness.OutputLimit{}
	}

	doc := nextDoc{bodyChunks: make([]string, len(sections))}

	var loader *compactBriefLoader
	if brief {
		loader = c.newCompactBriefLoader(key)
		defer loader.close()
	}

	// Track winning shown-item telemetry so noteShown is committed once at the
	// end exclusively for items that made it into the rendered output.
	var govDocShown, govGlossShown, prepShown []shownItem

	var items []ratedItem
	add := func(slot string, level, imp int, apply func(trial *nextDoc, rem outputBudget) (bool, string)) {
		items = append(items, ratedItem{slot: slot, level: level, importance: imp, apply: apply})
	}

	// addElastic registers a two-level variable-length prose section: L1 places
	// a bounded floor early (before small operational essentials), and L2
	// expands into remaining budget after essentials are safely committed.
	addElastic := func(slot string, idx int, text string, l1Imp, l2Imp, l1Bytes, l1Lines int, suf, omitLabel, fullLabel string) {
		add(slot, 1, l1Imp, func(d *nextDoc, rem outputBudget) (bool, string) {
			if !rem.limited() {
				d.bodyChunks[idx] = text
				return true, ""
			}
			l1Cap := rem.capWith(l1Bytes, l1Lines)
			if l1Cap.fits(text) {
				d.bodyChunks[idx] = text
				return true, ""
			}
			clipped := fitTextLines(text, l1Cap.maxBytes, l1Cap.maxLines, suf)
			if clipped == "" {
				return false, omitHintKey(omitLabel, "wp show", displayKey)
			}
			d.bodyChunks[idx] = clipped
			return true, omitHintKey(fullLabel, "wp show", displayKey)
		})
		add(slot, 2, l2Imp, func(d *nextDoc, rem outputBudget) (bool, string) {
			if d.bodyChunks[idx] == text {
				return true, ""
			}
			if !rem.limited() || rem.fits(text) {
				d.bodyChunks[idx] = text
				return true, ""
			}
			clipped := fitTextLines(text, rem.maxBytes, rem.maxLines, suf)
			if clipped == "" || len(clipped) <= len(d.bodyChunks[idx]) {
				return false, omitHintKey(fullLabel, "wp show", displayKey)
			}
			d.bodyChunks[idx] = clipped
			return true, omitHintKey(fullLabel, "wp show", displayKey)
		})
	}

	// Register server sections as rated slots (with progressive fidelity levels
	// for elastic prose, comments, parent, sub-tasks, related, and nearby work).
	for idx, sec := range sections {
		i, s := idx, sec
		slot := fmt.Sprintf("body:%02d:%s", i, s.Kind)
		switch s.Kind {
		case "head_title":
			add(slot, 1, impTaskTitle, func(d *nextDoc, rem outputBudget) (bool, string) {
				if !rem.limited() || rem.fits(s.Raw) {
					d.bodyChunks[i] = s.Raw
					return true, ""
				}
				clipped := fitTextLines(s.Raw, rem.maxBytes, rem.maxLines, "")
				if clipped == "" {
					return false, omitHintKey("task header", "wp show", displayKey)
				}
				d.bodyChunks[i] = clipped
				return true, omitHintKey("full task", "wp show", displayKey)
			})
		case "head_meta":
			addElastic(slot, i, s.Raw, impTaskHeadMeta, impTaskHeadFull, headMetaL1MaxBytes, headMetaL1MaxLines, "", "task header", "full task")
		case "goal":
			add(slot, 1, impGoal, func(d *nextDoc, _ outputBudget) (bool, string) {
				d.bodyChunks[i] = s.Raw
				return true, ""
			})
		case "desc":
			suf := "\n… (truncated to fit tool output; wp show " + displayKey + " has the full task)\n"
			if displayKey == "" {
				suf = "\n… (truncated to fit tool output)\n"
			}
			addElastic(slot, i, s.Raw, impTaskDescFloor, impTaskDescFull, descL1MaxBytes, descL1MaxLines, suf, "description", "full description")
		case "stage":
			suf := "\n… (stage instructions truncated; wp show " + displayKey + " has all)\n"
			if displayKey == "" {
				suf = "\n… (stage instructions truncated)\n"
			}
			addElastic(slot, i, s.Raw, impStageFloor, impStageFull, stageL1MaxBytes, stageL1MaxLines, suf, "stage instructions", "full stage instructions")
		case "comments":
			// L1: newest 1-2 comments within a bounded cap so comments cannot
			// starve imp 80..64 sections (batch, warnings, related keys, parent
			// pointer, delegation, governing ADR titles).
			add(slot, 1, impCommentsNewest, func(d *nextDoc, rem outputBudget) (bool, string) {
				if !rem.limited() {
					d.bodyChunks[i] = s.Raw
					return true, ""
				}
				l1Cap := rem.capWith(commentsL1MaxBytes, commentsL1MaxLines)
				trimmed, full, ok := trimCommentsChunk(s.Raw, displayKey, l1Cap, commentsL1MaxCount)
				if !ok {
					return false, omitHintKey("comments", "wp show", displayKey)
				}
				d.bodyChunks[i] = trimmed
				if full {
					return true, ""
				}
				return true, omitHintKey("earlier comments", "wp show", displayKey)
			})
			// L2: upgrade to the full comment thread (or as many earlier
			// comments as fit in whatever room remains at imp 62).
			add(slot, 2, impCommentsAll, func(d *nextDoc, rem outputBudget) (bool, string) {
				if d.bodyChunks[i] == s.Raw {
					return true, ""
				}
				if !rem.limited() || rem.fits(s.Raw) {
					d.bodyChunks[i] = s.Raw
					return true, ""
				}
				trimmed, full, ok := trimCommentsChunk(s.Raw, displayKey, rem, 0)
				if !ok || len(trimmed) <= len(d.bodyChunks[i]) {
					return false, omitHintKey("earlier comments", "wp show", displayKey)
				}
				d.bodyChunks[i] = trimmed
				if full {
					return true, ""
				}
				return true, omitHintKey("earlier comments", "wp show", displayKey)
			})
		case "parent":
			if s.Compact != "" && s.Compact != s.Raw {
				add(slot, 1, impParentPointer, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = s.Compact
					return true, ""
				})
				add(slot, 2, impParentDesc, func(d *nextDoc, rem outputBudget) (bool, string) {
					if rem.limited() && !rem.fits(s.Raw) {
						return false, omitHintKey("parent description", "wp show", s.Key)
					}
					d.bodyChunks[i] = s.Raw
					return true, ""
				})
			} else {
				add(slot, 1, impParentPointer, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = s.Raw
					return true, ""
				})
			}
		case "subtasks":
			if s.Compact != "" && s.Compact != s.Raw {
				add(slot, 1, impSubtasksKeys, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = s.Compact
					return true, ""
				})
				add(slot, 2, impSubtasksFull, func(d *nextDoc, rem outputBudget) (bool, string) {
					if rem.limited() && !rem.fits(s.Raw) {
						return false, omitHintKey("sub-task titles", "wp show", displayKey)
					}
					d.bodyChunks[i] = s.Raw
					return true, ""
				})
			} else {
				add(slot, 1, impSubtasksKeys, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = s.Raw
					return true, ""
				})
			}
		case "related":
			if s.Compact != "" && s.Compact != s.Raw {
				add(slot, 1, impRelatedKeys, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = s.Compact
					return true, ""
				})
				add(slot, 2, impRelatedFull, func(d *nextDoc, rem outputBudget) (bool, string) {
					if rem.limited() && !rem.fits(s.Raw) {
						return false, "related task titles (wp show KEY)"
					}
					d.bodyChunks[i] = s.Raw
					return true, ""
				})
			} else {
				add(slot, 1, impRelatedKeys, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = s.Raw
					return true, ""
				})
			}
		case "pages_design":
			add(slot, 1, impPagesDesign, func(d *nextDoc, _ outputBudget) (bool, string) {
				d.bodyChunks[i] = s.Raw
				return true, ""
			})
		case "nearby":
			if s.Compact != "" && s.Compact != s.Raw {
				add(slot, 1, impNearbyKeys, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = s.Compact
					return true, ""
				})
				add(slot, 2, impNearbyFull, func(d *nextDoc, rem outputBudget) (bool, string) {
					if rem.limited() && !rem.fits(s.Raw) {
						return false, omitHintKey("nearby details", "wp graph", displayKey)
					}
					d.bodyChunks[i] = s.Raw
					return true, ""
				})
			} else {
				add(slot, 1, impNearbyKeys, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = s.Raw
					return true, ""
				})
			}
		case "batch":
			add(slot, 1, impBatch, func(d *nextDoc, _ outputBudget) (bool, string) {
				d.bodyChunks[i] = s.Raw
				return true, ""
			})
		case "warnings":
			add(slot, 1, impWarnings, func(d *nextDoc, _ outputBudget) (bool, string) {
				d.bodyChunks[i] = s.Raw
				return true, ""
			})
		default:
			// A kind this wp doesn't know (a newer server's), or an older
			// server's "plain" text: kept whole or not at all.
			add(slot, 1, impWarnings, func(d *nextDoc, _ outputBudget) (bool, string) {
				d.bodyChunks[i] = s.Raw
				return true, ""
			})
		}
	}

	// Operational checkout, worktree, pre-task notes, delegation, and closing.
	if ck.worktree != "" {
		add("worktree", 1, impWorktree, func(d *nextDoc, _ outputBudget) (bool, string) {
			d.worktree = ck.worktree
			return true, ""
		})
	}
	if len(ck.criticalNotes) > 0 {
		add("pretask_critical", 1, impPreTaskCritical, func(d *nextDoc, _ outputBudget) (bool, string) {
			d.criticalNotes = ck.criticalNotes
			return true, ""
		})
	}
	if closing != "" {
		add("closing", 1, impClosing, func(d *nextDoc, _ outputBudget) (bool, string) {
			d.closing = closing
			return true, ""
		})
	}
	if ck.reportCore != "" {
		add("checkout", 1, impCheckoutCore, func(d *nextDoc, _ outputBudget) (bool, string) {
			d.checkout = ck.reportCore
			return true, ""
		})
		if ck.reportFull != "" && ck.reportFull != ck.reportCore {
			add("checkout", 2, impCheckoutExtras, func(d *nextDoc, rem outputBudget) (bool, string) {
				if rem.limited() && !rem.fits(ck.reportFull) {
					return false, "latest base commits and worktree count (git log, git worktree list)"
				}
				d.checkout = ck.reportFull
				return true, ""
			})
		}
	}
	if c.delegation != "" {
		add("delegation", 1, impDelegation, func(d *nextDoc, _ outputBudget) (bool, string) {
			d.delegation = c.delegation
			return true, ""
		})
	}
	if len(ck.baselineNotes) > 0 {
		add("pretask_baseline", 1, impPreTaskBaseline, func(d *nextDoc, rem outputBudget) (bool, string) {
			var kept []string
			total := 0
			for _, n := range ck.baselineNotes {
				if n = strings.TrimSpace(n); n == "" {
					continue
				}
				total++
				trial := append(slices.Clone(kept), n)
				d.baselineNotes = trial
				if !rem.limited() || rem.fits(strings.TrimPrefix(renderPreTaskNotes(trial), preTaskHeading)) {
					kept = trial
				}
			}
			if len(kept) == 0 {
				d.baselineNotes = nil
				if total == 0 {
					return false, ""
				}
				return false, omitHintKey("pre-task baseline notes", "wp pipeline pre-task", key)
			}
			d.baselineNotes = kept
			if len(kept) < total {
				return true, omitHintKey("some pre-task baseline notes", "wp pipeline pre-task", key)
			}
			return true, ""
		})
	}

	// Brief orientation pieces (lazy, multi-level, separated by true value:
	// governing ADRs/pages -> code files -> full code -> task prep -> glossary -> nitpicks).
	if loader != nil {
		add("gov_docs", 1, impGoverningTitles, func(d *nextDoc, rem outputBudget) (bool, string) {
			lines, shown, trimmed := loader.governingDocs(rem, false)
			if len(lines) == 0 {
				if trimmed {
					return false, omitHintKey("governing specs", "wp brief", key)
				}
				return false, ""
			}
			d.govDocsLines = lines
			d.govDocsTrimmed = trimmed
			govDocShown = shown
			if trimmed {
				return true, omitHintKey("governing specs", "wp brief", key)
			}
			return true, ""
		})
		add("gov_docs", 2, impGoverningSummary, func(d *nextDoc, rem outputBudget) (bool, string) {
			lines, shown, trimmed := loader.governingDocs(rem, true)
			// Under a tool limit, never trade away a governing spec's title just
			// to add summaries to fewer specs. In unlimited mode, always emit
			// summaries to match classic governingSection output.
			if len(lines) == 0 || (rem.limited() && len(lines) < len(d.govDocsLines)) {
				if trimmed {
					return false, omitHintKey("spec summaries", "wp brief", key)
				}
				return false, ""
			}
			d.govDocsLines = lines
			d.govDocsTrimmed = trimmed
			govDocShown = shown
			if trimmed {
				return true, omitHintKey("spec summaries", "wp brief", key)
			}
			return true, ""
		})

		add("code", 1, impCodeFiles, func(d *nextDoc, rem outputBudget) (bool, string) {
			text, trimmed := loader.codeFiles(rem)
			if text == "" {
				if trimmed {
					return false, omitHintKey("code brief", "wp brief", key)
				}
				return false, ""
			}
			d.code = text
			if trimmed {
				return true, omitHintKey("full code brief", "wp brief", key)
			}
			return true, ""
		})
		add("code", 2, impCodeFull, func(d *nextDoc, rem outputBudget) (bool, string) {
			text, trimmed := loader.codeFull(rem)
			// Never downgrade L1 by losing its Tests line or shrinking output.
			if text == "" || (rem.limited() && ((strings.Contains(d.code, "\nTests:") && !strings.Contains(text, "\nTests:")) || len(text) <= len(d.code))) {
				if trimmed {
					return false, omitHintKey("full code brief", "wp brief", key)
				}
				return false, ""
			}
			d.code = text
			if trimmed {
				return true, omitHintKey("full code brief", "wp brief", key)
			}
			return true, ""
		})

		add("prep", 1, impTaskPrepTop, func(d *nextDoc, rem outputBudget) (bool, string) {
			text, shown, trimmed := loader.prep(rem, true)
			if text == "" {
				if trimmed {
					return false, omitHintKey("task prep", "wp prep show", key)
				}
				return false, ""
			}
			d.prep = text
			prepShown = shown
			if trimmed {
				return true, omitHintKey("full task prep", "wp prep show", key)
			}
			return true, ""
		})
		add("prep", 2, impTaskPrepFull, func(d *nextDoc, rem outputBudget) (bool, string) {
			text, shown, trimmed := loader.prep(rem, false)
			if text == "" || (rem.limited() && len(text) <= len(d.prep)) {
				if trimmed {
					return false, omitHintKey("full task prep", "wp prep show", key)
				}
				return false, ""
			}
			d.prep = text
			prepShown = shown
			if trimmed {
				return true, omitHintKey("full task prep", "wp prep show", key)
			}
			return true, ""
		})

		add("glossary", 1, impGlossary, func(d *nextDoc, rem outputBudget) (bool, string) {
			lines, shown, trimmed := loader.glossary(rem)
			if len(lines) == 0 {
				if trimmed {
					return false, omitHintKey("glossary", "wp brief", key)
				}
				return false, ""
			}
			d.govGlossLines = lines
			d.govGlossTrimmed = trimmed
			govGlossShown = shown
			if trimmed {
				return true, omitHintKey("glossary", "wp brief", key)
			}
			return true, ""
		})

		add("nitpicks", 1, impNitpicks, func(d *nextDoc, rem outputBudget) (bool, string) {
			text, trimmed := loader.nitpicks(rem)
			if text == "" {
				if trimmed {
					return false, omitHintKey("nitpicks", "wp brief", key)
				}
				return false, ""
			}
			d.nitpicks = text
			if trimmed {
				return true, omitHintKey("nitpicks", "wp brief", key)
			}
			return true, ""
		})
	}

	// Sort candidates strictly by importance descending (stable on equal ratings).
	slices.SortStableFunc(items, func(a, b ratedItem) int {
		if a.importance != b.importance {
			return b.importance - a.importance
		}
		return a.level - b.level
	})

	totalBudget := budgetFromLimit(limit)
	allocBudget := totalBudget
	if totalBudget.limited() {
		// Reserve room for the omission line only when the budget is large
		// enough that subtracting the reserve will not underflow allocBudget.
		resB, resL := 0, 0
		if totalBudget.maxBytes > 400 {
			resB = omissionReserveBytes
		}
		if totalBudget.maxLines > 10 {
			resL = omissionReserveLines
		}
		if resB > 0 || resL > 0 {
			allocBudget = totalBudget.sub(resB, resL)
		}
	}

	chosenLevel := map[string]int{}
	slotHint := map[string]string{}
	var hintOrder []string
	recordHint := func(slot, hint string) {
		if hint == "" {
			delete(slotHint, slot)
			return
		}
		if _, exists := slotHint[slot]; !exists {
			hintOrder = append(hintOrder, slot)
		}
		slotHint[slot] = hint
	}

	for _, it := range items {
		if it.level <= chosenLevel[it.slot] {
			continue
		}
		if it.level > 1 && chosenLevel[it.slot] == 0 {
			continue
		}
		// Compute exact remaining budget with this slot cleared (so upgrades
		// are charged only their incremental cost over the lower level).
		base := doc.clone()
		clearSlot(&base, it.slot)
		rem := allocBudget
		if allocBudget.limited() {
			rem = allocBudget.subText(base.render())
			if hB, hL := containerOverhead(base, it.slot); hB > 0 || hL > 0 {
				rem = rem.sub(hB, hL)
			}
		}

		// Snapshot shown-item slices in case the trial doesn't fit and rolls back.
		prevGovDocs, prevGovGloss, prevPrep := govDocShown, govGlossShown, prepShown
		trial := doc.clone()
		ok, hint := it.apply(&trial, rem)
		if !ok {
			govDocShown, govGlossShown, prepShown = prevGovDocs, prevGovGloss, prevPrep
			if totalBudget.limited() && hint != "" {
				recordHint(it.slot, hint)
			}
			continue
		}
		if allocBudget.limited() && !allocBudget.fits(trial.render()) {
			govDocShown, govGlossShown, prepShown = prevGovDocs, prevGovGloss, prevPrep
			if hint == "" {
				if it.level > 1 {
					// The lower level stays in, and so does what it said it
					// left out: an upgrade that didn't fit changes neither.
					continue
				}
				hint = fallbackHintForSlot(it.slot, displayKey)
			}
			recordHint(it.slot, hint)
			continue
		}
		doc = trial
		chosenLevel[it.slot] = it.level
		recordHint(it.slot, hint)
	}

	// Commit telemetry exclusively for items that survived into the final output.
	if len(govDocShown) > 0 || len(govGlossShown) > 0 {
		all := make([]shownItem, 0, len(govDocShown)+len(govGlossShown))
		all = append(all, govDocShown...)
		all = append(all, govGlossShown...)
		c.noteShown("brief", all)
	}
	if doc.prep != "" {
		loader.markPrepShown()
		if len(prepShown) > 0 {
			c.noteShown("prep", prepShown)
		}
	}

	// Build a concise deduplicated omission notice if anything was trimmed/dropped.
	if totalBudget.limited() && len(slotHint) > 0 {
		var omitted []string
		seen := map[string]bool{}
		for _, slot := range hintOrder {
			h := slotHint[slot]
			if h == "" || seen[h] {
				continue
			}
			seen[h] = true
			omitted = append(omitted, h)
		}
		doc.omittedNotice = formatOmittedNotice(omitted, totalBudget.subText(doc.render()))
	}

	_, err := io.WriteString(c.out, doc.render())
	return err
}

func omitHintKey(label, cmd, key string) string {
	if key == "" {
		return label + " (" + cmd + ")"
	}
	return label + " (" + cmd + " " + key + ")"
}

// fallbackHintForSlot names what was left out when a slot's content did not
// fit and its apply gave no hint of its own. Most applies never look at the
// budget (worktree, checkout, blocking pre-task notes, closing, goal,
// warnings): without a name here they would vanish with no word in the
// omission notice. Every slot gets one, so nothing is dropped silently.
func fallbackHintForSlot(slot, key string) string {
	if strings.HasPrefix(slot, "body:") {
		kind := ""
		if parts := strings.SplitN(slot, ":", 3); len(parts) == 3 {
			kind = parts[2]
		}
		switch kind {
		case "head_title", "head_meta":
			return omitHintKey("task header", "wp show", key)
		case "goal":
			return omitHintKey("linked goal", "wp show", key)
		case "desc":
			return omitHintKey("description", "wp show", key)
		case "comments":
			return omitHintKey("comments", "wp show", key)
		case "parent":
			return omitHintKey("parent", "wp show", key)
		case "subtasks":
			return omitHintKey("sub-tasks", "wp show", key)
		case "related":
			return omitHintKey("related tasks", "wp show", key)
		case "pages_design":
			return omitHintKey("linked pages/design", "wp show", key)
		case "nearby":
			return omitHintKey("nearby work", "wp graph", key)
		case "stage":
			return omitHintKey("stage instructions", "wp show", key)
		case "batch":
			return "batch tasks (wp ls)"
		case "warnings":
			return "session warnings and answered requests (wp request ls --answered)"
		default:
			return omitHintKey("part of the task", "wp show", key)
		}
	}
	switch slot {
	case "worktree":
		return "worktree path (git worktree list)"
	case "checkout":
		return "checkout state (git status)"
	case "pretask_critical":
		return omitHintKey("blocking pre-task notes", "wp pipeline pre-task", key)
	case "pretask_baseline":
		return omitHintKey("pre-task baseline notes", "wp pipeline pre-task", key)
	case "closing":
		return "closing instructions"
	case "delegation":
		return "delegation guidance"
	case "gov_docs":
		return omitHintKey("governing specs", "wp brief", key)
	case "code":
		return omitHintKey("code brief", "wp brief", key)
	case "prep":
		return omitHintKey("task prep", "wp prep show", key)
	case "glossary":
		return omitHintKey("glossary", "wp brief", key)
	case "nitpicks":
		return omitHintKey("nitpicks", "wp brief", key)
	default:
		return "some output"
	}
}

func clearSlot(d *nextDoc, slot string) {
	if strings.HasPrefix(slot, "body:") {
		var idx int
		if _, err := fmt.Sscanf(slot, "body:%d:", &idx); err == nil && idx >= 0 && idx < len(d.bodyChunks) {
			d.bodyChunks[idx] = ""
		}
		return
	}
	switch slot {
	case "worktree":
		d.worktree = ""
	case "checkout":
		d.checkout = ""
	case "pretask_critical":
		d.criticalNotes = nil
	case "pretask_baseline":
		d.baselineNotes = nil
	case "gov_docs":
		d.govDocsLines = nil
		d.govDocsTrimmed = false
	case "glossary":
		d.govGlossLines = nil
		d.govGlossTrimmed = false
	case "prep":
		d.prep = ""
	case "code":
		d.code = ""
	case "nitpicks":
		d.nitpicks = ""
	case "delegation":
		d.delegation = ""
	case "closing":
		d.closing = ""
	}
}

// containerOverhead returns the extra bytes/lines that adding slot to base
// would introduce for enclosing headings ("Where to start:", "Governs this:",
// "Pre-task notes:") and blank-line separators.
func containerOverhead(base nextDoc, slot string) (bytes, lines int) {
	const whereHeader = "\nWhere to start:\n"
	hasBrief := base.renderBrief() != ""
	hasGov := len(base.govDocsLines) > 0 || len(base.govGlossLines) > 0
	switch slot {
	case "gov_docs", "glossary":
		if !hasBrief {
			bytes += len(whereHeader)
			lines += countTextLines(whereHeader)
		}
		if !hasGov {
			bytes += 1 + len(govHeader)
			lines += 1 + countTextLines(govHeader)
		}
	case "prep", "code", "nitpicks":
		if !hasBrief {
			bytes += len(whereHeader)
			lines += countTextLines(whereHeader)
		}
		bytes += 2 // leading '\n' plus potential trailing '\n' from ensureTrailingNL
		lines += 1
	case "pretask_baseline", "pretask_critical":
		if len(base.baselineNotes) == 0 && len(base.criticalNotes) == 0 {
			bytes += len(preTaskHeading)
			lines += 1
		}
	case "worktree", "checkout", "delegation", "closing":
		bytes += 1
		lines += 1
	}
	return bytes, lines
}

// formatOmittedNotice names what was left out, in the order given (the most
// important first). When the whole list doesn't fit it names as many as do
// and says there is more; when not even one name fits, a bare line still says
// that something was left out. "" only when rem has no room for that either.
func formatOmittedNotice(omitted []string, rem outputBudget) string {
	if len(omitted) == 0 {
		return ""
	}
	const prefix = "Omitted to fit tool output: "
	for i := len(omitted); i >= 1; i-- {
		line := prefix + strings.Join(omitted[:i], "; ")
		if i < len(omitted) {
			line += "; and more"
		}
		line += "."
		if rem.fits("\n" + line + "\n") {
			return line
		}
	}
	if rem.fits("\n" + omittedNoticeBare + "\n") {
		return omittedNoticeBare
	}
	return ""
}

// omittedNoticeBare is the omission notice when no omitted piece's name fits.
const omittedNoticeBare = "Some output omitted to fit tool output."

// commentEntryCount returns how many real comments an entry represents: 1 for a
// normal "[#ID ...]" comment, or N for a server elision line "  … N more between".
func commentEntryCount(entry string) int {
	if rest, ok := strings.CutPrefix(entry, "  … "); ok {
		if sp := strings.IndexByte(rest, ' '); sp > 0 {
			if n, err := strconv.Atoi(rest[:sp]); err == nil && n > 0 {
				return n
			}
		}
		return 0
	}
	return 1
}

// trimCommentsChunk keeps the newest comments that fit within budget (and at
// most maxKeep comments when maxKeep > 0). Returns (text, isFull, ok).
func trimCommentsChunk(raw, key string, budget outputBudget, maxKeep int) (text string, isFull, ok bool) {
	lead := ""
	rest := raw
	if strings.HasPrefix(rest, "\n") {
		lead = "\n"
		rest = rest[1:]
	}
	headEnd := strings.IndexByte(rest, '\n')
	if headEnd < 0 {
		return "", false, false
	}
	header := lead + rest[:headEnd+1]
	body := rest[headEnd+1:]

	var entries []string
	var cur strings.Builder
	for _, ln := range strings.SplitAfter(body, "\n") {
		if ln == "" {
			continue
		}
		if strings.HasPrefix(ln, "  [#") || strings.HasPrefix(ln, "  … ") {
			if cur.Len() > 0 {
				entries = append(entries, cur.String())
				cur.Reset()
			}
		}
		cur.WriteString(ln)
	}
	if cur.Len() > 0 {
		entries = append(entries, cur.String())
	}
	if len(entries) == 0 {
		return "", false, false
	}

	avail := budget.subText(header)
	showHint := "wp show " + key
	if key == "" {
		showHint = "wp show"
	}

	// Determine the minimum number of leading entries to skip for maxKeep.
	startSkip := 0
	if maxKeep > 0 && len(entries) > maxKeep {
		startSkip = len(entries) - maxKeep
	}
	// If everything fits and maxKeep doesn't drop anything, return verbatim.
	if startSkip == 0 && avail.fits(body) {
		return raw, true, true
	}

	omittedCount := func(skip int) int {
		n := 0
		for _, e := range entries[:skip] {
			n += commentEntryCount(e)
		}
		return n
	}

	// Keep as many of the newest comments as fit (always keeping at least 1
	// comment here; if even the newest comment alone does not fit whole, fall
	// through to newest-comment clipping below).
	for skip := max(1, startSkip); skip < len(entries); skip++ {
		nSkip := omittedCount(skip)
		note := fmt.Sprintf("  … %d earlier comment%s omitted to fit tool output (%s has every comment)\n", nSkip, plural(nSkip), showHint)
		cand := note + strings.Join(entries[skip:], "")
		if avail.fits(cand) {
			return header + cand, false, true
		}
	}

	// Even the single newest comment exceeded avail: clip it cleanly on
	// line/word boundaries so the latest comment is still visible.
	skip := len(entries) - 1
	note := ""
	if skip > 0 {
		nSkip := omittedCount(skip)
		note = fmt.Sprintf("  … %d earlier comment%s omitted to fit tool output (%s has every comment)\n", nSkip, plural(nSkip), showHint)
	}
	remForLast := avail.subText(note)
	if remForLast.hasAtLeast(100, 3) {
		lastClipped := fitTextLines(entries[len(entries)-1], remForLast.maxBytes, remForLast.maxLines, "    … (cut; "+showHint+" has all comments)\n")
		if lastClipped != "" && avail.fits(note+lastClipped) {
			return header + note + lastClipped, false, true
		}
	}

	// Last resort: collapse entire comments block to a single pointer line.
	total := omittedCount(len(entries))
	allOmitted := fmt.Sprintf("  … %d comment%s omitted to fit tool output (%s has every comment)\n", total, plural(total), showHint)
	if avail.fits(allOmitted) {
		return header + allOmitted, false, true
	}
	return "", false, false
}
