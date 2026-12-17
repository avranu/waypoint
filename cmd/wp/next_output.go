package main

import (
	"fmt"
	"io"
	"os"
	"slices"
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
	impCommentsNewest   = 84  // newest task comment(s)
	impBatch            = 82  // also-claimed batch tasks
	impWarnings         = 80  // answered requests & task-session warnings
	impSubtasksKeys     = 74  // sub-task keys only
	impPagesDesign      = 72  // linked pages & design summary lines
	impRelatedKeys      = 70  // related task keys only
	impParentPointer    = 68  // parent key + title + wp show pointer
	impDelegation       = 66  // delegation policy/trial guidance
	impGoverningTitles  = 64  // governing ADR/decision/page codes + titles
	impCommentsAll      = 62  // full comment thread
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
// (0 means unlimited on that axis). If a single long paragraph line overflows
// maxBytes while room remains, it clips that line cleanly on a word/rune
// boundary. Returns "" if nothing fits.
func fitTextLines(s string, maxBytes, maxLines int, suffix string) string {
	if s == "" {
		return ""
	}
	if (maxBytes <= 0 || len(s) <= maxBytes) && (maxLines <= 0 || countTextLines(s) <= maxLines) {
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
			if maxBytes > 0 && (maxLines <= 0 || lines+1+sufLines <= maxLines) {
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
		if (maxBytes <= 0 || b.Len()+sufBytes <= maxBytes) && (maxLines <= 0 || lines+sufLines <= maxLines) {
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
	// unusually tight budget.
	essentialReserveBytes, essentialReserveLines := 0, 0
	addReserve := func(s string, extraBytes, extraLines int) {
		if s == "" {
			return
		}
		essentialReserveBytes += len(s) + extraBytes
		essentialReserveLines += countTextLines(s) + extraLines
	}
	for _, ch := range chunks {
		if ch.kind == chunkGoal || ch.kind == chunkStage {
			addReserve(ch.raw, 0, 0)
		}
	}
	addReserve(ck.worktree, 1, 1)
	addReserve(ck.reportCore, 1, 1)
	addReserve(renderPreTaskNotes(ck.criticalNotes), 0, 0)
	addReserve(closing, 2, 2)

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
			add(slot, 1, impTaskHead, func(d *nextDoc, _ outputBudget) (bool, string) {
				d.bodyChunks[i] = chunk.raw
				return true, ""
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
				// Reserve room for fixed essential operational sections so a
				// giant description clips cleanly instead of starving closing/worktree.
				avail := rem.sub(essentialReserveBytes, essentialReserveLines)
				if avail.fits(chunk.raw) {
					d.bodyChunks[i] = chunk.raw
					return true, ""
				}
				suf := "\n… (truncated to fit tool output; wp show " + key + " has the full task)\n"
				if key == "" {
					suf = "\n… (truncated to fit tool output)\n"
				}
				clipped := fitTextLines(chunk.raw, avail.maxBytes, avail.maxLines, suf)
				if clipped == "" {
					clipped = clipBodyHard(chunk.raw, max(256, avail.maxBytes), max(6, avail.maxLines), suf)
				}
				d.bodyChunks[i] = clipped
				if key != "" {
					return true, "full description (wp show " + key + ")"
				}
				return true, "full description"
			})
		case chunkStage:
			add(slot, 1, impStage, func(d *nextDoc, _ outputBudget) (bool, string) {
				d.bodyChunks[i] = chunk.raw
				return true, ""
			})
		case chunkComments:
			// L1: newest comment(s) that fit.
			add(slot, 1, impCommentsNewest, func(d *nextDoc, rem outputBudget) (bool, string) {
				if !rem.limited() || rem.fits(chunk.raw) {
					d.bodyChunks[i] = chunk.raw
					return true, ""
				}
				trimmed, ok := trimCommentsChunk(chunk.raw, key, rem)
				if !ok {
					return false, omitHintKey("comments", "wp show", key)
				}
				d.bodyChunks[i] = trimmed
				return true, omitHintKey("earlier comments", "wp show", key)
			})
			// L2: full comment thread.
			add(slot, 2, impCommentsAll, func(d *nextDoc, rem outputBudget) (bool, string) {
				if rem.limited() && !rem.fits(chunk.raw) {
					return false, omitHintKey("earlier comments", "wp show", key)
				}
				d.bodyChunks[i] = chunk.raw
				return true, ""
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
			compact := compactKeyListChunk(chunk.raw, "Sub-tasks", "wp show "+key+" for titles")
			if compact != "" && compact != chunk.raw {
				add(slot, 1, impSubtasksKeys, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = compact
					return true, ""
				})
				add(slot, 2, impSubtasksFull, func(d *nextDoc, rem outputBudget) (bool, string) {
					if rem.limited() && !rem.fits(chunk.raw) {
						return false, omitHintKey("sub-task titles", "wp show", key)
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
			compact := compactKeyListChunk(chunk.raw, "In progress nearby", "`wp graph "+key+"` for details")
			if compact != "" && compact != chunk.raw {
				add(slot, 1, impNearbyKeys, func(d *nextDoc, _ outputBudget) (bool, string) {
					d.bodyChunks[i] = compact
					return true, ""
				})
				add(slot, 2, impNearbyFull, func(d *nextDoc, rem outputBudget) (bool, string) {
					if rem.limited() && !rem.fits(chunk.raw) {
						return false, omitHintKey("nearby details", "wp graph", key)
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
				if !rem.limited() || rem.fits(renderPreTaskNotes(trial)) {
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
			// Never trade away a governing spec's title just to add summaries to fewer specs.
			if len(lines) == 0 || len(lines) < len(d.govDocsLines) {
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
			if text == "" {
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
			if text == "" {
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
		allocBudget = totalBudget.sub(omissionReserveBytes, omissionReserveLines)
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
				hint = fallbackHintForSlot(it.slot, key)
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
	if maxLines > 0 {
		lines := strings.SplitAfter(s, "\n")
		keep := max(1, maxLines-countTextLines(suffix))
		if len(lines) > keep {
			s = strings.Join(lines[:keep], "")
		}
	}
	if maxBytes > 0 {
		room := maxBytes - len(suffix)
		if room < 32 {
			room = max(0, maxBytes)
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
func parseTaskBody(body string) []bodyChunk {
	if body == "" {
		return nil
	}
	lines := strings.SplitAfter(body, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}

	var chunks []bodyChunk
	push := func(kind chunkKind, text string) {
		if text == "" {
			return
		}
		if len(chunks) > 0 && chunks[len(chunks)-1].kind == kind {
			chunks[len(chunks)-1].raw += text
			return
		}
		chunks = append(chunks, bodyChunk{kind: kind, raw: text})
	}

	i := 0
	// Phase 1: Header metadata block (up to the first blank line or a known
	// post-header section heading). Separate Goal: lines so goals carry their
	// own importance rating while staying in original reading order.
	for i < len(lines) {
		ln := lines[i]
		if ln == "\n" {
			break
		}
		if strings.HasPrefix(ln, "Goal:") {
			var gb strings.Builder
			gb.WriteString(ln)
			i++
			for i < len(lines) && strings.HasPrefix(lines[i], "  under goal ") {
				gb.WriteString(lines[i])
				i++
			}
			push(chunkGoal, gb.String())
			continue
		}
		if k, ok := postDescHeading(lines, i); ok {
			_ = k
			break
		}
		push(chunkHead, ln)
		i++
	}

	// Phase 2: Description and subsequent sections.
	inDesc := true
	for i < len(lines) {
		// Detect start of a known post-description section (possibly preceded by
		// a single blank separator line).
		lead := ""
		secIdx := i
		if lines[i] == "\n" && i+1 < len(lines) {
			if _, ok := postDescHeading(lines, i+1); ok {
				lead = lines[i]
				secIdx = i + 1
			}
		}
		kind, ok := postDescHeading(lines, secIdx)
		if !ok {
			if inDesc {
				push(chunkDesc, lines[i])
			} else {
				push(chunkWarnings, lines[i])
			}
			i++
			continue
		}
		inDesc = false
		i = secIdx

		switch kind {
		case chunkComments:
			var sb strings.Builder
			sb.WriteString(lead)
			sb.WriteString(lines[i])
			i++
			for i < len(lines) && strings.HasPrefix(lines[i], "  ") {
				sb.WriteString(lines[i])
				i++
			}
			push(chunkComments, sb.String())

		case chunkParent:
			var sb strings.Builder
			sb.WriteString(lead)
			sb.WriteString(lines[i])
			i++
			for i < len(lines) {
				if _, nextOK := postDescHeading(lines, i); nextOK {
					break
				}
				if lines[i] == "\n" && i+1 < len(lines) {
					if _, nextOK := postDescHeading(lines, i+1); nextOK {
						break
					}
				}
				sb.WriteString(lines[i])
				i++
			}
			push(chunkParent, sb.String())

		case chunkStage:
			var sb strings.Builder
			sb.WriteString(lead)
			sb.WriteString(lines[i])
			i++
			for i < len(lines) {
				if k2, nextOK := postDescHeading(lines, i); nextOK && k2 != chunkStage {
					break
				}
				if lines[i] == "\n" && i+1 < len(lines) {
					if k2, nextOK := postDescHeading(lines, i+1); nextOK && k2 != chunkStage {
						break
					}
				}
				sb.WriteString(lines[i])
				i++
			}
			push(chunkStage, sb.String())

		case chunkSubtasks, chunkNearby, chunkBatch:
			var sb strings.Builder
			sb.WriteString(lead)
			sb.WriteString(lines[i])
			i++
			for i < len(lines) && strings.HasPrefix(lines[i], "  ") {
				sb.WriteString(lines[i])
				i++
			}
			push(kind, sb.String())

		case chunkRelated:
			var sb strings.Builder
			sb.WriteString(lead)
			sb.WriteString(lines[i])
			i++
			for i < len(lines) && (strings.HasPrefix(lines[i], " ") || strings.HasPrefix(lines[i], "`wp show ")) {
				sb.WriteString(lines[i])
				i++
			}
			push(chunkRelated, sb.String())

		case chunkPagesDesign:
			push(chunkPagesDesign, lead+lines[i])
			i++

		case chunkWarnings:
			push(chunkWarnings, lead+lines[i])
			i++
		}
	}

	return chunks
}

func postDescHeading(lines []string, idx int) (chunkKind, bool) {
	if idx < 0 || idx >= len(lines) {
		return "", false
	}
	ln := lines[idx]
	switch {
	case ln == "Comments, oldest first (they can change the task; read them):\n":
		return chunkComments, true
	case strings.HasPrefix(ln, "Part of ") && strings.HasSuffix(strings.TrimRight(ln, "\n"), ":") && leadingKey(strings.TrimPrefix(ln, "Part of ")) != "":
		return chunkParent, true
	case strings.HasPrefix(ln, "## Deliverable: "),
		strings.HasPrefix(ln, "## Stage "),
		strings.HasPrefix(ln, "## Stage:"),
		strings.HasPrefix(ln, "Deliverable: "),
		strings.HasPrefix(ln, "Step ") && strings.Contains(ln, " of "):
		return chunkStage, true
	case ln == "Sub-tasks:\n":
		return chunkSubtasks, true
	case ln == "Related:\n":
		return chunkRelated, true
	case strings.HasPrefix(ln, "Pages: "), strings.HasPrefix(ln, "Design: "):
		return chunkPagesDesign, true
	case strings.HasPrefix(ln, "In progress nearby ("):
		return chunkNearby, true
	case ln == "Also claimed for you:\n":
		return chunkBatch, true
	case strings.Contains(ln, " answered request") && strings.Contains(ln, "wp request ls --answered"):
		return chunkWarnings, true
	}
	return "", false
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

func trimCommentsChunk(raw, key string, budget outputBudget) (string, bool) {
	lead := ""
	rest := raw
	if strings.HasPrefix(rest, "\n") {
		lead = "\n"
		rest = rest[1:]
	}
	headEnd := strings.IndexByte(rest, '\n')
	if headEnd < 0 {
		return "", false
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
		return "", false
	}

	avail := budget.subText(header)
	showHint := "wp show " + key
	if key == "" {
		showHint = "wp show"
	}

	// Keep as many of the newest comments as fit in avail.
	for skip := 1; skip <= len(entries); skip++ {
		note := fmt.Sprintf("  … %d earlier comment%s omitted to fit tool output (%s has every comment)\n", skip, plural(skip), showHint)
		cand := note + strings.Join(entries[skip:], "")
		if avail.fits(cand) {
			return header + cand, true
		}
	}

	// Try clipping the single newest comment if room permits.
	skip := len(entries) - 1
	note := ""
	if skip > 0 {
		note = fmt.Sprintf("  … %d earlier comment%s omitted to fit tool output (%s has every comment)\n", skip, plural(skip), showHint)
	}
	remForLast := avail.subText(note)
	if remForLast.hasAtLeast(100, 3) {
		lastClipped := fitTextLines(entries[len(entries)-1], remForLast.maxBytes, remForLast.maxLines, "    … (cut; "+showHint+" has all comments)\n")
		if lastClipped != "" && avail.fits(note+lastClipped) {
			return header + note + lastClipped, true
		}
	}
	allOmitted := fmt.Sprintf("  … %d comment%s omitted to fit tool output (%s has every comment)\n", len(entries), plural(len(entries)), showHint)
	if avail.fits(allOmitted) {
		return header + allOmitted, true
	}
	return "", false
}
