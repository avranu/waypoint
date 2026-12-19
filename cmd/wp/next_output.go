package main

import (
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
// highest to lowest importance, upgrading slots from compact forms (e.g. codes
// or titles) to fuller forms (e.g. descriptions or summaries) whenever their
// incremental cost fits within the calling tool's stdout budget.
const (
	impTaskHead         = 100 // key, title, provenance, metadata
	impTaskDesc         = 98  // task description (essential)
	impWorktree         = 95  // worktree creation/reuse (cd path)
	impStage            = 94  // workflow step / stage prompt / done condition
	impPreTaskCritical  = 93  // blocking pre-task warnings & stack-base notes
	impClosing          = 90  // ship / hold / ask / release instructions
	impCheckoutCore     = 88  // checkout path, branch, dirty files, task branches
	impGoal             = 86  // linked goal(s) with goal title
	impCommentsNewest   = 84  // newest task comment(s), capped so L1 cannot starve imp 82..64
	impBatch            = 82  // also-claimed batch tasks
	impWarnings         = 80  // answered requests & task-session warnings
	impSubtasksKeys     = 74  // sub-task keys only
	impPagesDesign      = 72  // linked pages & design summary lines
	impRelatedKeys      = 70  // related task keys only
	impParentPointer    = 68  // parent key + title + wp show pointer
	impDelegation       = 66  // delegation policy/trial guidance
	impGoverningTitles  = 64  // governing ADR/decision/page codes + titles
	impCommentsAll      = 62  // full comment thread (upgrades L1 when room allows)
	impNearbyKeys       = 60  // nearby in-progress task keys only
	impCodeFiles        = 58  // top ranked code files + test command
	impSubtasksFull     = 54  // sub-tasks with titles & statuses
	impRelatedFull      = 48  // related tasks with titles & statuses
	impGoverningSummary = 44  // governing ADR/decision/page body summaries
	impParentDesc       = 42  // parent issue description
	impCodeFull         = 40  // full compact code brief (watch-out, docs, symbols)
	impNearbyFull       = 38  // nearby in-progress tasks with titles & graph routes
	impPreTaskBaseline  = 34  // non-blocking pre-task baseline notes
	impCheckoutExtras   = 32  // latest commits on base & worktree count
	impTaskPrepTop      = 24  // task prep top symbol/file/test pointers
	impTaskPrepFull     = 18  // full compact task prep (earlier tasks, questions)
	impGlossary         = 12  // glossary term definitions (very low)
	impNitpicks         = 5   // open bot nitpicks (lowest of all)
)

const (
	commentsL1MaxCount = 2
	commentsL1MaxBytes = 1200
	commentsL1MaxLines = 25
)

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

// fitTextLines clips s at line boundaries to fit within maxBytes and maxLines
// (0 means unlimited on that axis; negative means exhausted -> returns "").
// If a single long paragraph line overflows maxBytes while room remains, it
// clips that line cleanly on a word/rune boundary. Returns "" if nothing fits.
func fitTextLines(s string, maxBytes, maxLines int, suffix string) string {
	if s == "" || maxBytes < 0 || maxLines < 0 {
		return ""
	}
	if (maxBytes == 0 || len(s) <= maxBytes) && (maxLines == 0 || countTextLines(s) <= maxLines) {
		return s
	}
	rawLines := strings.SplitAfter(s, "\n")
	if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}
	sufBytes := len(suffix)
	sufLines := countTextLines(suffix)
	var b strings.Builder
	lines := 0
	for _, ln := range rawLines {
		nextBytes := b.Len() + len(ln) + sufBytes
		nextLines := lines + countTextLines(ln) + sufLines
		if (maxBytes > 0 && nextBytes > maxBytes) || (maxLines > 0 && nextLines > maxLines) {
			if maxBytes > 0 && (maxLines == 0 || lines+1+sufLines <= maxLines) {
				room := maxBytes - b.Len() - sufBytes - len(" …\n")
				if room >= 64 {
					raw := strings.TrimRight(ln, "\r\n")
					if len(raw) > room {
						cut := room
						for cut > 0 && !utf8.RuneStart(raw[cut]) {
							cut--
						}
						if sp := strings.LastIndexByte(raw[:cut], ' '); sp > cut/2 {
							cut = sp
						}
						if cut > 0 {
							b.WriteString(strings.TrimRight(raw[:cut], " \t") + " …\n")
							lines++
						}
					}
				}
			}
			break
		}
		b.WriteString(ln)
		lines += countTextLines(ln)
	}
	if b.Len() == 0 {
		return ""
	}
	if suffix != "" {
		if (maxBytes == 0 || b.Len()+sufBytes <= maxBytes) && (maxLines == 0 || lines+sufLines <= maxLines) {
			b.WriteString(suffix)
		}
	}
	return b.String()
}

// nextDoc holds the currently selected content of every slot in reading order.
// bodyChunks mirrors the server task text slot-for-slot so choosing every
// chunk's full level reproduces the server text byte-for-byte.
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
	// apply attempts to place or upgrade this slot in trial within remBudget.
	// Returns ok=true if trial was updated with content to commit, plus an
	// optional omitHint when content was dropped or trimmed.
	apply func(trial *nextDoc, rem outputBudget) (ok bool, omitHint string)
}

// minClipBytes/minClipLines are the smallest share a clipped head or
// description is given when reserving room for essentials would leave it less.
const (
	minClipBytes = 256
	minClipLines = 6
)

// reserveAxisCap caps one axis (bytes or lines) of a clippable chunk. It
// leaves soft free when that still leaves floor; otherwise it leaves only hard
// free, giving the chunk at most floor. 0 means unlimited; -1 means no room.
func reserveAxisCap(room, soft, hard, floor int) int {
	if room <= 0 {
		return room
	}
	if v := room - soft; v >= floor {
		return v
	}
	v := room - hard
	if v <= 0 {
		return -1
	}
	return min(floor, v)
}

// preTaskHeading is the shared heading of the pre-task notes block. Its room
// is already charged to rem (by the critical notes, or by containerOverhead),
// so fit checks on baseline notes alone must not count it again.
const preTaskHeading = "Pre-task notes:\n"

const (
	omissionReserveBytes = 180
	omissionReserveLines = 2
)

// compileAndPrintTask assembles wp next / wp take / wp batch output through a
// single importance-rated cascade sized to the calling harness's shell output
// limit. When no harness limit is active (e.g. a person at a terminal), every
// rated item upgrades to its full level, reproducing the complete output.
func (c *cli) compileAndPrintTask(raw []byte, key string, fetched func() error, brief bool) error {
	if c.asJSON {
		return c.emit(raw, func() string { return string(raw) })
	}

	body, closing := splitClosing(c.absoluteAttachmentLinks(string(raw)))
	body = ensureTrailingNL(body)
	displayKey := key
	if displayKey == "" {
		displayKey = claimedKey(raw, false)
	}
	ck := c.collectCheckout(key, fetched)
	limit := harness.ShellOutputLimit(os.Getenv)

	chunks := parseTaskBody(body)
	doc := nextDoc{bodyChunks: make([]string, len(chunks))}

	var loader *compactBriefLoader
	if brief {
		loader = c.newCompactBriefLoader(key)
		defer loader.close()
	}

	// Track winning shown-item telemetry so noteShown is committed once at the
	// end exclusively for items that made it into the rendered output.
	var govDocShown, govGlossShown, prepShown []shownItem

	// Compute the fixed cost of small high-importance operational items so a
	// huge task description clips gracefully instead of starving worktree cd,
	// blocking warnings, checkout core, goal, or closing instructions on an
	// unusually tight budget. (Stage prompts can be arbitrarily large so they
	// reserve at most a bounded share rather than starving the description.)
	// hard* is the room for items that must survive (goal, worktree cd,
	// checkout core, blocking notes, closing); soft* adds the bounded share
	// held for a stage prompt. Clippable chunks (head, description) are capped
	// to leave the soft reserve free, and fall back to leaving only the hard
	// reserve free on a very tight budget, so they never starve it.
	hardResB, hardResL, softResB, softResL := 0, 0, 0, 0
	addReserve := func(s string, extraBytes, extraLines int) {
		if s == "" {
			return
		}
		hardResB += len(s) + extraBytes
		hardResL += countTextLines(s) + extraLines
	}
	descFloorB, descFloorL := 0, 0
	for _, ch := range chunks {
		switch ch.kind {
		case chunkGoal:
			addReserve(ch.raw, 0, 0)
		case chunkStage:
			softResB += min(len(ch.raw), 1200)
			softResL += min(countTextLines(ch.raw), 25)
		case chunkDesc:
			descFloorB += min(len(ch.raw), minClipBytes)
			descFloorL += min(countTextLines(ch.raw), minClipLines)
		}
	}
	addReserve(ck.worktree, 1, 1)
	addReserve(ck.reportCore, 1, 1)
	addReserve(renderPreTaskNotes(ck.criticalNotes), 0, 0)
	addReserve(closing, 2, 2)
	softResB += hardResB
	softResL += hardResL
	// clipCaps returns the byte/line caps for a clippable chunk given the
	// room left and an extra amount to keep free for later chunks.
	clipCaps := func(rem outputBudget, extraB, extraL int) (int, int) {
		return reserveAxisCap(rem.maxBytes, softResB+extraB, hardResB+extraB, minClipBytes),
			reserveAxisCap(rem.maxLines, softResL+extraL, hardResL+extraL, minClipLines)
	}

	var items []ratedItem
	add := func(slot string, level, imp int, apply func(trial *nextDoc, rem outputBudget) (bool, string)) {
		items = append(items, ratedItem{slot: slot, level: level, importance: imp, apply: apply})
	}

	// Register server body chunks as rated slots (with progressive fidelity
	// levels for comments, parent, sub-tasks, related, and nearby work).
	for idx, ch := range chunks {
		i, chunk := idx, ch
		slot := fmt.Sprintf("body:%02d:%s", i, chunk.kind)
		switch chunk.kind {
		case chunkHead:
			add(slot, 1, impTaskHead, func(d *nextDoc, rem outputBudget) (bool, string) {
				if !rem.limited() {
					d.bodyChunks[i] = chunk.raw
					return true, ""
				}
				// Cap the header so a very long objective diagnosis cannot
				// starve the description, worktree, notes, or closing.
				capBytes, capLines := clipCaps(rem, descFloorB, descFloorL)
				if capBytes < 0 || capLines < 0 || rem.maxBytes < 0 || rem.maxLines < 0 {
					return false, omitHintKey("task header", "wp show", displayKey)
				}
				if (capBytes == 0 || len(chunk.raw) <= capBytes) && (capLines == 0 || countTextLines(chunk.raw) <= capLines) {
					d.bodyChunks[i] = chunk.raw
					return true, ""
				}
				clipped := fitTextLines(chunk.raw, capBytes, capLines, "")
				if clipped == "" {
					clipped = clipBodyHard(chunk.raw, capBytes, capLines, "")
				}
				if clipped == "" {
					return false, omitHintKey("task header", "wp show", displayKey)
				}
				d.bodyChunks[i] = clipped
				return true, omitHintKey("full task", "wp show", displayKey)
			})
		case chunkGoal:
			add(slot, 1, impGoal, func(d *nextDoc, _ outputBudget) (bool, string) {
				d.bodyChunks[i] = chunk.raw
				return true, ""
			})
		case chunkDesc:
			add(slot, 1, impTaskDesc, func(d *nextDoc, rem outputBudget) (bool, string) {
				if !rem.limited() {
					d.bodyChunks[i] = chunk.raw
					return true, ""
				}
				if rem.maxBytes < 0 || rem.maxLines < 0 {
					return false, omitHintKey("description", "wp show", displayKey)
				}
				// Reserve room for fixed essential operational sections so a
				// giant description clips cleanly instead of starving closing/worktree,
				// while never passing negative/exhausted caps to fitTextLines.
				capBytes, capLines := clipCaps(rem, 0, 0)
				if capBytes < 0 || capLines < 0 {
					return false, omitHintKey("description", "wp show", displayKey)
				}
				if (capBytes == 0 || len(chunk.raw) <= capBytes) && (capLines == 0 || countTextLines(chunk.raw) <= capLines) {
					d.bodyChunks[i] = chunk.raw
					return true, ""
				}
				suf := "\n… (truncated to fit tool output; wp show " + displayKey + " has the full task)\n"
				if displayKey == "" {
					suf = "\n… (truncated to fit tool output)\n"
				}
				clipped := fitTextLines(chunk.raw, capBytes, capLines, suf)
				if clipped == "" {
					clipped = clipBodyHard(chunk.raw, capBytes, capLines, suf)
				}
				if clipped == "" {
					return false, omitHintKey("description", "wp show", displayKey)
				}
				d.bodyChunks[i] = clipped
				return true, omitHintKey("full description", "wp show", displayKey)
			})
		case chunkStage:
			add(slot, 1, impStage, func(d *nextDoc, rem outputBudget) (bool, string) {
				if !rem.limited() || rem.fits(chunk.raw) {
					d.bodyChunks[i] = chunk.raw
					return true, ""
				}
				suf := "\n… (stage instructions truncated; wp show " + displayKey + " has all)\n"
				if displayKey == "" {
					suf = "\n… (stage instructions truncated)\n"
				}
				clipped := fitTextLines(chunk.raw, rem.maxBytes, rem.maxLines, suf)
				if clipped == "" {
					return false, omitHintKey("stage instructions", "wp show", displayKey)
				}
				d.bodyChunks[i] = clipped
				return true, omitHintKey("full stage instructions", "wp show", displayKey)
			})
		case chunkComments:
			// L1: newest 1-2 comments within a bounded cap so comments cannot
			// starve imp 82..64 sections (batch, warnings, related keys, parent
			// pointer, delegation, governing ADR titles).
			add(slot, 1, impCommentsNewest, func(d *nextDoc, rem outputBudget) (bool, string) {
				if !rem.limited() {
					d.bodyChunks[i] = chunk.raw
					return true, ""
				}
				l1Cap := rem.capWith(commentsL1MaxBytes, commentsL1MaxLines)
				trimmed, full, ok := trimCommentsChunk(chunk.raw, displayKey, l1Cap, commentsL1MaxCount)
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
				if d.bodyChunks[i] == chunk.raw {
					return true, ""
				}
				if !rem.limited() || rem.fits(chunk.raw) {
					d.bodyChunks[i] = chunk.raw
					return true, ""
				}
				trimmed, full, ok := trimCommentsChunk(chunk.raw, displayKey, rem, 0)
				if !ok || len(trimmed) <= len(d.bodyChunks[i]) {
					return false, omitHintKey("earlier comments", "wp show", displayKey)
				}
				d.bodyChunks[i] = trimmed
				if full {
					return true, ""
				}
				return true, omitHintKey("earlier comments", "wp show", displayKey)
			})
		case chunkParent:
			parentKey, pointer := compactParentChunk(chunk.raw)
			if pointer != "" && pointer != chunk.raw {
				// L1: parent key + title + pointer.
				add(slot, 1, impParentPointer, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = pointer
					return true, ""
				})
				// L2: full parent description.
				add(slot, 2, impParentDesc, func(d *nextDoc, rem outputBudget) (bool, string) {
					if rem.limited() && !rem.fits(chunk.raw) {
						return false, omitHintKey("parent description", "wp show", parentKey)
					}
					d.bodyChunks[i] = chunk.raw
					return true, ""
				})
			} else {
				add(slot, 1, impParentPointer, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = chunk.raw
					return true, ""
				})
			}
		case chunkSubtasks:
			showRef := displayKey
			if showRef == "" {
				showRef = "KEY"
			}
			compact := compactKeyListChunk(chunk.raw, "Sub-tasks", "wp show "+showRef+" for titles")
			if compact != "" && compact != chunk.raw {
				add(slot, 1, impSubtasksKeys, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = compact
					return true, ""
				})
				add(slot, 2, impSubtasksFull, func(d *nextDoc, rem outputBudget) (bool, string) {
					if rem.limited() && !rem.fits(chunk.raw) {
						return false, omitHintKey("sub-task titles", "wp show", displayKey)
					}
					d.bodyChunks[i] = chunk.raw
					return true, ""
				})
			} else {
				add(slot, 1, impSubtasksKeys, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = chunk.raw
					return true, ""
				})
			}
		case chunkRelated:
			compact := compactKeyListChunk(chunk.raw, "Related", "`wp show KEY1 KEY2...` for titles/details")
			if compact != "" && compact != chunk.raw {
				add(slot, 1, impRelatedKeys, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = compact
					return true, ""
				})
				add(slot, 2, impRelatedFull, func(d *nextDoc, rem outputBudget) (bool, string) {
					if rem.limited() && !rem.fits(chunk.raw) {
						return false, "related task titles (wp show KEY)"
					}
					d.bodyChunks[i] = chunk.raw
					return true, ""
				})
			} else {
				add(slot, 1, impRelatedKeys, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = chunk.raw
					return true, ""
				})
			}
		case chunkPagesDesign:
			add(slot, 1, impPagesDesign, func(d *nextDoc, _ outputBudget) (bool, string) {
				d.bodyChunks[i] = chunk.raw
				return true, ""
			})
		case chunkNearby:
			graphRef := displayKey
			if graphRef == "" {
				graphRef = "KEY"
			}
			compact := compactKeyListChunk(chunk.raw, "In progress nearby", "`wp graph "+graphRef+"` for details")
			if compact != "" && compact != chunk.raw {
				add(slot, 1, impNearbyKeys, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = compact
					return true, ""
				})
				add(slot, 2, impNearbyFull, func(d *nextDoc, rem outputBudget) (bool, string) {
					if rem.limited() && !rem.fits(chunk.raw) {
						return false, omitHintKey("nearby details", "wp graph", displayKey)
					}
					d.bodyChunks[i] = chunk.raw
					return true, ""
				})
			} else {
				add(slot, 1, impNearbyKeys, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = chunk.raw
					return true, ""
				})
			}
		case chunkBatch:
			add(slot, 1, impBatch, func(d *nextDoc, _ outputBudget) (bool, string) {
				d.bodyChunks[i] = chunk.raw
				return true, ""
			})
		case chunkWarnings:
			add(slot, 1, impWarnings, func(d *nextDoc, _ outputBudget) (bool, string) {
				d.bodyChunks[i] = chunk.raw
				return true, ""
			})
		default:
			add(slot, 1, impClosing, func(d *nextDoc, _ outputBudget) (bool, string) {
				d.bodyChunks[i] = chunk.raw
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
			add("checkout", 2, impCheckoutExtras, func(d *nextDoc, _ outputBudget) (bool, string) {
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
			for _, n := range ck.baselineNotes {
				if n = strings.TrimSpace(n); n == "" {
					continue
				}
				trial := append(slices.Clone(kept), n)
				d.baselineNotes = trial
				if !rem.limited() || rem.fits(strings.TrimPrefix(renderPreTaskNotes(trial), preTaskHeading)) {
					kept = trial
				}
			}
			if len(kept) == 0 {
				return false, ""
			}
			d.baselineNotes = kept
			return true, ""
		})
	}

	// Brief orientation pieces (lazy, multi-level, separated by true value:
	// governing ADRs/pages -> code files -> full code -> task prep -> glossary -> nitpicks).
	if loader != nil {
		// Governing ADRs/decisions/pages: L1 titles (64), L2 titles + summaries (44).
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

		// Code index: L1 top files + tests (58), L2 full compact code brief (40).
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

		// Task prep: L1 top symbols/files/tests (24), L2 full compact prep (18).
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

		// Glossary definitions: very low importance (12).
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

		// Nitpicks: lowest importance of all (5).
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
	if len(prepShown) > 0 {
		c.noteShown("prep", prepShown)
		loader.markPrepShown()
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

func fallbackHintForSlot(slot, key string) string {
	if strings.HasPrefix(slot, "body:") {
		parts := strings.SplitN(slot, ":", 3)
		if len(parts) == 3 {
			switch chunkKind(parts[2]) {
			case chunkComments:
				return omitHintKey("comments", "wp show", key)
			case chunkParent:
				return omitHintKey("parent", "wp show", key)
			case chunkSubtasks:
				return omitHintKey("sub-tasks", "wp show", key)
			case chunkRelated:
				return omitHintKey("related tasks", "wp show", key)
			case chunkPagesDesign:
				return omitHintKey("linked pages/design", "wp show", key)
			case chunkNearby:
				return omitHintKey("nearby work", "wp graph", key)
			case chunkStage:
				return omitHintKey("stage instructions", "wp show", key)
			case chunkBatch:
				return "batch tasks (wp ls)"
			}
		}
	}
	switch slot {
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
		return ""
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
			const h = "Pre-task notes:\n"
			bytes += len(h)
			lines += 1
		}
	case "worktree", "checkout", "delegation", "closing":
		bytes += 1
		lines += 1
	}
	return bytes, lines
}

func formatOmittedNotice(omitted []string, rem outputBudget) string {
	if len(omitted) == 0 {
		return ""
	}
	line := "Omitted to fit tool output: " + strings.Join(omitted, "; ") + "."
	if rem.fits("\n" + line + "\n") {
		return line
	}
	for i := len(omitted) - 1; i >= 1; i-- {
		short := "Omitted to fit tool output: " + strings.Join(omitted[:i], "; ") + "."
		if rem.fits("\n" + short + "\n") {
			return short
		}
	}
	return ""
}

func clipBodyHard(s string, maxBytes, maxLines int, suffix string) string {
	if maxBytes < 0 || maxLines < 0 {
		return ""
	}
	if maxLines > 0 {
		lines := strings.SplitAfter(s, "\n")
		keep := max(1, maxLines-countTextLines(suffix))
		if len(lines) > keep {
			s = strings.Join(lines[:keep], "")
		}
	}
	if maxBytes > 0 {
		// Keep a byte for the trailing newline ensureTrailingNL adds, so a
		// cut that ends mid-line still fits maxBytes.
		room := maxBytes - len(suffix) - 1
		if room < 32 {
			room = max(0, maxBytes-1)
			suffix = ""
		}
		if len(s) > room {
			cut := room
			for cut > 0 && !utf8.RuneStart(s[cut]) {
				cut--
			}
			if i := strings.LastIndexByte(s[:cut], '\n'); i > cut/2 {
				cut = i
			}
			s = strings.TrimRight(s[:cut], "\n")
		}
	}
	return ensureTrailingNL(s + suffix)
}

type chunkKind string

const (
	chunkHead        chunkKind = "head"
	chunkGoal        chunkKind = "goal"
	chunkDesc        chunkKind = "desc"
	chunkComments    chunkKind = "comments"
	chunkParent      chunkKind = "parent"
	chunkStage       chunkKind = "stage"
	chunkSubtasks    chunkKind = "subtasks"
	chunkRelated     chunkKind = "related"
	chunkPagesDesign chunkKind = "pages_design"
	chunkNearby      chunkKind = "nearby"
	chunkBatch       chunkKind = "batch"
	chunkWarnings    chunkKind = "warnings"
)

type bodyChunk struct {
	kind chunkKind
	raw  string
}

// parseTaskBody splits the server's agentTaskText (with closing already split
// off) into lossless ordered chunks whose concatenation equals body verbatim.
//
// Well-structured tail sections (warnings, batch, nearby, design, pages,
// related, sub-tasks) are peeled bottom-up with strict structural validation
// before parsing description/comments/parent/stage, so prose inside a task
// description or stage prompt (e.g. "Design: ..." or "Related:") is never
// mistaken for a server-emitted section.
func parseTaskBody(body string) []bodyChunk {
	if body == "" {
		return nil
	}
	lines := strings.SplitAfter(body, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	// Step 1: Peel well-structured tail sections from the bottom in reverse
	// emission order (matching internal/api/agent.go:agentTaskText + note + warning).
	end := len(lines)
	var tail []bodyChunk // collected bottom-up, reversed at the end
	peelTail := func(kind chunkKind, from, to int) {
		if from < to {
			tail = append(tail, bodyChunk{kind: kind, raw: strings.Join(lines[from:to], "")})
			end = from
		}
	}
	withLeadNL := func(idx int) int {
		if idx > 0 && lines[idx-1] == "\n" {
			return idx - 1
		}
		return idx
	}

	// Trailing task-session warnings ("Note: ... claimed ... anyway...") and
	// answered-requests lines ("N answered request(s): wp request ls --answered").
	for end > 0 {
		ln := lines[end-1]
		if isWarningLine(ln) {
			peelTail(chunkWarnings, withLeadNL(end-1), end)
			continue
		}
		break
	}

	// "Also claimed for you:\n  KEY ..."
	if from, ok := matchTailIndentedKeyBlock(lines[:end], "Also claimed for you:\n"); ok {
		peelTail(chunkBatch, withLeadNL(from), end)
	}

	// "In progress nearby (another session may be changing the same code; `wp graph KEY` shows more):\n  KEY ..."
	if from, ok := matchTailIndentedKeyBlock(lines[:end], "In progress nearby (another session may be changing the same code; `wp graph KEY` shows more):\n"); ok {
		peelTail(chunkNearby, withLeadNL(from), end)
	}

	// "Design: #N ..." and "Pages: ..." lines (server emits Pages then Design).
	for end > 0 {
		ln := lines[end-1]
		if isDesignLine(ln) || isPagesLine(ln) {
			peelTail(chunkPagesDesign, end-1, end)
			continue
		}
		break
	}

	// "Related:\n KEY \"...\" [...]\n`wp show KEY1 KEY2...` for more information.\n"
	if from, ok := matchTailRelatedBlock(lines[:end]); ok {
		peelTail(chunkRelated, withLeadNL(from), end)
	}

	// "Sub-tasks:\n  KEY ... [Status]\n"
	if from, ok := matchTailSubtasksBlock(lines[:end]); ok {
		peelTail(chunkSubtasks, withLeadNL(from), end)
	}

	slices.Reverse(tail)

	// Step 2: Parse head + Goal lines from the top of lines[:end].
	var head []bodyChunk
	pushHead := func(kind chunkKind, text string) {
		if text == "" {
			return
		}
		if len(head) > 0 && head[len(head)-1].kind == kind {
			head[len(head)-1].raw += text
			return
		}
		head = append(head, bodyChunk{kind: kind, raw: text})
	}

	i := 0
	for i < end {
		ln := lines[i]
		if ln == "\n" {
			break
		}
		if strings.HasPrefix(ln, "Goal:") {
			var gb strings.Builder
			gb.WriteString(ln)
			i++
			for i < end && (strings.HasPrefix(lines[i], "  under goal ") || strings.HasPrefix(lines[i], "  (")) {
				gb.WriteString(lines[i])
				i++
			}
			pushHead(chunkGoal, gb.String())
			continue
		}
		pushHead(chunkHead, ln)
		i++
	}

	// Step 3: Parse the middle slice lines[i:end] (description -> comments ->
	// parent -> stage) in strict monotonic order so prose inside description or
	// parent cannot falsely trigger earlier/repeated headings.
	mid := lines[i:end]
	midChunks := parseMiddleBody(mid)

	out := make([]bodyChunk, 0, len(head)+len(midChunks)+len(tail))
	out = append(out, head...)
	out = append(out, midChunks...)
	out = append(out, tail...)
	return out
}

// parseMiddleBody splits description, comments, parent, and stage prompt in
// strict monotonic server emission order (internal/api/agent.go:260-282).
func parseMiddleBody(lines []string) []bodyChunk {
	if len(lines) == 0 {
		return nil
	}
	// Find exact Comments block (at most once: literal server header followed by "  [#").
	commentsStart, commentsEnd := -1, -1
	for idx := 0; idx < len(lines); idx++ {
		if lines[idx] == "Comments, oldest first (they can change the task; read them):\n" &&
			idx+1 < len(lines) && strings.HasPrefix(lines[idx+1], "  [#") {
			commentsStart = idx
			if idx > 0 && lines[idx-1] == "\n" {
				commentsStart = idx - 1
			}
			j := idx + 1
			for j < len(lines) && strings.HasPrefix(lines[j], "  ") {
				j++
			}
			commentsEnd = j
			break
		}
	}

	// Search for StagePrompt / Step / Deliverable AFTER comments (or from the
	// last valid stage heading if no comments) and Parent strictly between
	// comments (or desc) and stage.
	afterComments := 0
	if commentsEnd >= 0 {
		afterComments = commentsEnd
	}

	stageStart := -1
	for idx := len(lines) - 1; idx >= afterComments; idx-- {
		if isStageHeading(lines[idx]) && (idx == 0 || lines[idx-1] == "\n") {
			stageStart = idx
			if idx > afterComments && lines[idx-1] == "\n" {
				stageStart = idx - 1
			}
			break
		}
	}

	parentLimit := len(lines)
	if stageStart >= 0 {
		parentLimit = stageStart
	}
	parentStart := -1
	for idx := parentLimit - 1; idx >= afterComments; idx-- {
		if isParentHeading(lines[idx]) && (idx == 0 || lines[idx-1] == "\n") {
			parentStart = idx
			if idx > afterComments && lines[idx-1] == "\n" {
				parentStart = idx - 1
			}
			break
		}
	}

	var out []bodyChunk
	emit := func(kind chunkKind, from, to int) {
		if from < to {
			out = append(out, bodyChunk{kind: kind, raw: strings.Join(lines[from:to], "")})
		}
	}

	pos := 0
	if commentsStart >= 0 {
		emit(chunkDesc, pos, commentsStart)
		emit(chunkComments, commentsStart, commentsEnd)
		pos = commentsEnd
	}
	if parentStart >= pos {
		emit(chunkDesc, pos, parentStart)
		endParent := parentLimit
		emit(chunkParent, parentStart, endParent)
		pos = endParent
	}
	if stageStart >= pos {
		emit(chunkDesc, pos, stageStart)
		emit(chunkStage, stageStart, len(lines))
		pos = len(lines)
	}
	emit(chunkDesc, pos, len(lines))
	return out
}

func isWarningLine(ln string) bool {
	if strings.Contains(ln, " answered request") && strings.Contains(ln, "wp request ls --answered") {
		return true
	}
	if strings.HasPrefix(ln, "Note: ") && (strings.Contains(ln, "claimed here anyway") || strings.Contains(ln, "is claimed anyway.)")) {
		return true
	}
	return false
}

func isDesignLine(ln string) bool {
	rest, ok := strings.CutPrefix(ln, "Design: #")
	if !ok || len(rest) == 0 || rest[0] < '0' || rest[0] > '9' {
		return false
	}
	return strings.Contains(rest, " [") && strings.Contains(rest, "]")
}

func isPagesLine(ln string) bool {
	rest, ok := strings.CutPrefix(ln, "Pages: ")
	if !ok {
		return false
	}
	f := strings.Fields(rest)
	return len(f) >= 2 && (strings.HasPrefix(f[0], "#") || pageCodeRE.MatchString(f[0]))
}

func isParentHeading(ln string) bool {
	rest, ok := strings.CutPrefix(ln, "Part of ")
	if !ok || !strings.HasSuffix(ln, "\":\n") {
		return false
	}
	k := leadingKey(rest)
	return k != "" && strings.HasPrefix(rest, k+" \"")
}

func isStageHeading(ln string) bool {
	switch {
	case strings.HasPrefix(ln, "## Deliverable: "),
		strings.HasPrefix(ln, "## Stage "),
		strings.HasPrefix(ln, "## Stage:"),
		strings.HasPrefix(ln, "Deliverable: "):
		return true
	case strings.HasPrefix(ln, "Step "):
		// Matches "Step N/M of <workflow>: <step>\n".
		rest := strings.TrimPrefix(ln, "Step ")
		slash := strings.IndexByte(rest, '/')
		if slash <= 0 {
			return false
		}
		if _, err := strconv.Atoi(rest[:slash]); err != nil {
			return false
		}
		return strings.Contains(rest[slash+1:], " of ")
	}
	return false
}

func matchTailIndentedKeyBlock(lines []string, header string) (int, bool) {
	if len(lines) < 2 {
		return 0, false
	}
	i := len(lines) - 1
	count := 0
	for i >= 0 && strings.HasPrefix(lines[i], "  ") && leadingKey(strings.TrimSpace(lines[i])) != "" {
		count++
		i--
	}
	if count > 0 && i >= 0 && lines[i] == header {
		return i, true
	}
	return 0, false
}

func matchTailSubtasksBlock(lines []string) (int, bool) {
	if len(lines) < 2 {
		return 0, false
	}
	i := len(lines) - 1
	count := 0
	for i >= 0 && strings.HasPrefix(lines[i], "  ") && leadingKey(strings.TrimSpace(lines[i])) != "" && strings.HasSuffix(strings.TrimRight(lines[i], "\n"), "]") {
		count++
		i--
	}
	if count > 0 && i >= 0 && lines[i] == "Sub-tasks:\n" {
		return i, true
	}
	return 0, false
}

func matchTailRelatedBlock(lines []string) (int, bool) {
	if len(lines) < 3 {
		return 0, false
	}
	i := len(lines) - 1
	if lines[i] != "`wp show KEY1 KEY2...` for more information.\n" {
		return 0, false
	}
	i--
	count := 0
	for i >= 0 && strings.HasPrefix(lines[i], " ") && leadingKey(strings.TrimSpace(lines[i])) != "" {
		count++
		i--
	}
	if count > 0 && i >= 0 && lines[i] == "Related:\n" {
		return i, true
	}
	return 0, false
}

func compactParentChunk(raw string) (parentKey, compact string) {
	lead := ""
	rest := raw
	if strings.HasPrefix(rest, "\n") {
		lead = "\n"
		rest = rest[1:]
	}
	headEnd := strings.IndexByte(rest, '\n')
	if headEnd < 0 {
		return "", raw
	}
	headLine := rest[:headEnd]
	parentKey = leadingKey(strings.TrimPrefix(headLine, "Part of "))
	if parentKey == "" {
		return "", raw
	}
	bodyPart := rest[headEnd+1:]
	if strings.HasPrefix(bodyPart, "(Its description is in `wp show ") {
		return parentKey, raw
	}
	ptrLine := fmt.Sprintf("(Parent description omitted; `wp show %s` has it.)\n", parentKey)
	if len(bodyPart) <= len(ptrLine) {
		return parentKey, raw
	}
	return parentKey, lead + headLine + "\n" + ptrLine
}

// compactKeyListChunk compresses a multi-line keyed list (Sub-tasks, Related,
// In progress nearby) down to codes only (e.g. "Related: WP-1, WP-2 (hint)")
// for its compact L1 fidelity level.
func compactKeyListChunk(raw, heading, hint string) string {
	lead := ""
	rest := raw
	if strings.HasPrefix(rest, "\n") {
		lead = "\n"
		rest = rest[1:]
	}
	lines := strings.Split(rest, "\n")
	if len(lines) < 2 {
		return raw
	}
	var keys []string
	seen := map[string]bool{}
	for _, ln := range lines[1:] {
		if k := leadingKey(strings.TrimSpace(ln)); k != "" && !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return raw
	}
	compact := fmt.Sprintf("%s%s: %s (%s)\n", lead, heading, strings.Join(keys, ", "), hint)
	if len(compact) >= len(raw) {
		return raw
	}
	return compact
}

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
