package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// The run meter (WP-1400) tells a Fable or Opus main thread, once per run,
// what its own implementation run has cost: the stretch since it last
// started an agent, or since it began. It states facts at the moment the
// thread could delegate and leaves the choice to it; it says nothing about
// quota or the quota guard.

// runMeterLines is the code a run writes before the meter speaks. In the
// premium main-thread runs of Nov 21–Dec 14 (WP-1400), the runs that went
// past 400 lines spent about a quarter of all run cost after that point.
// With runMeterCost, the meter would have spoken 41 times in 29 sessions.
const runMeterLines = 400

// runMeterCost is what the run must have cost too (list price, USD): below
// it, a run that writes much costs little, like a short Opus session
// writing a few new files, and the figures would not be worth reading.
const runMeterCost = 5.0

// mainRun is the main thread's current run.
type mainRun struct {
	Agents      int     `json:"agents,omitempty"` // agents the thread started before this run
	Cost        float64 `json:"cost,omitempty"`
	Lines       int     `json:"lines,omitempty"` // lines of code written (Edit, Write, MultiEdit)
	Edits       int     `json:"edits,omitempty"`
	Reads       int     `json:"reads,omitempty"` // Read, Grep, Glob, and shell reads
	Compactions int     `json:"compactions,omitempty"`
	// Tokens by kind, to price the run at Sonnet's prices.
	In, Out, CR, CW5, CW1 int64 `json:",omitempty"`
	Told                  bool  `json:"told,omitempty"`
}

var (
	runToolMark    = []byte(`"tool_use"`)
	runCompactMark = []byte(`"compact_boundary"`)
	// Agents that read, check or plan: starting one takes no implementing
	// off the thread, so it doesn't end the run.
	reReaderAgent = lazyre.New(`(?i)review|probe|explore|verify|plan|guide|observer|statusline`)
	// A shell command that reads code: what the meter counts as a read.
	reRunRead = lazyre.New(`(?:^|[;&|(]\s*)(?:grep|rg|cat|head|tail|less|sed\s+-n|wp\s+code)\b`)
)

// runLine counts one line of the main transcript toward the run.
func (t *burnTree) runLine(line []byte) {
	if t.Run == nil {
		t.Run = &mainRun{}
	}
	if bytes.Contains(line, runCompactMark) {
		var l struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
		}
		if json.Unmarshal(line, &l) == nil && l.Type == "system" && l.Subtype == "compact_boundary" {
			t.Run.Compactions++
		}
		return
	}
	if !bytes.Contains(line, runToolMark) {
		return
	}
	var l struct {
		Type    string `json:"type"`
		Message *struct {
			Content []struct {
				Type  string          `json:"type"`
				ID    string          `json:"id"`
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &l) != nil || l.Type != "assistant" || l.Message == nil {
		return
	}
	for _, b := range l.Message.Content {
		if b.Type != "tool_use" {
			continue
		}
		// A tool call is counted once, however many records repeat it.
		if b.ID != "" {
			if t.Seen == nil {
				t.Seen = map[string]bool{}
			}
			if t.Seen["tu:"+b.ID] {
				continue
			}
			t.Seen["tu:"+b.ID] = true
		}
		switch b.Name {
		case "Agent", "Task":
			var in struct {
				Type string `json:"subagent_type"`
			}
			if json.Unmarshal(b.Input, &in) == nil && !reReaderAgent.MatchString(in.Type) {
				t.Run = &mainRun{Agents: t.Run.Agents + 1}
			}
		case "Edit", "Write", "MultiEdit":
			if n := codeLinesWritten(b.Name, b.Input); n > 0 {
				t.Run.Lines += n
				t.Run.Edits++
			}
		case "Read", "Grep", "Glob":
			t.Run.Reads++
		case "Bash":
			var in struct {
				Command string `json:"command"`
			}
			if json.Unmarshal(b.Input, &in) != nil {
				continue
			}
			if n := shellLinesWritten(in.Command); n > 0 {
				t.Run.Lines += n
				t.Run.Edits++
			} else if reRunRead.MatchString(in.Command) {
				t.Run.Reads++
			}
		}
	}
}

var (
	// A heredoc that writes a code file: cat > f.go <<EOF, or a script that
	// opens a file for writing.
	reShellCatWrite = lazyre.New(`\bcat\s+>>?\s*['"]?([\w./-]+\.\w+)`)
	reShellPyWrite  = lazyre.New(`open\([^)]*['"][wa]['"]|\.write_text\(|\.write\(`)
	// The code file a script names, quoted.
	reShellCodeFile = lazyre.New(`['"]([\w./-]+\.(?:go|ts|tsx|js|jsx|mjs|py|sql|sh|rs|java|kt|swift|c|h|cc|cpp|css|scss|html|vue|rb|php|cs|yaml|yml|toml|json))['"]`)
)

// shellLinesWritten is how many lines a shell command writes to code files
// through a heredoc. Main threads edit this way about as often as with Edit.
// A script that replaces text carries the old text too, so it counts half.
func shellLinesWritten(cmd string) int {
	head, body, ok := strings.Cut(cmd, "<<")
	if !ok {
		return 0
	}
	if m := reShellCatWrite.FindStringSubmatch(head); m != nil {
		if !isCodePath(m[1]) {
			return 0
		}
	} else if m := reShellCodeFile.FindStringSubmatch(body); m == nil || !reShellPyWrite.MatchString(body) || !isCodePath(m[1]) {
		return 0
	}
	n := max(strings.Count(body, "\n")-1, 0)
	if strings.Contains(body, ".replace(") {
		n /= 2
	}
	return n
}

// codeLinesWritten is how many lines an edit tool call writes to a project
// file: notes (.md, .txt) and scratch files are the thread's own thinking,
// not implementation, and don't count.
func codeLinesWritten(tool string, input json.RawMessage) int {
	var in struct {
		FilePath  string `json:"file_path"`
		NewString string `json:"new_string"`
		Content   string `json:"content"`
		Edits     []struct {
			NewString string `json:"new_string"`
		} `json:"edits"`
	}
	if json.Unmarshal(input, &in) != nil || !isCodePath(in.FilePath) {
		return 0
	}
	lines := func(s string) int {
		if s == "" {
			return 0
		}
		return strings.Count(strings.TrimSuffix(s, "\n"), "\n") + 1
	}
	switch tool {
	case "Edit":
		return lines(in.NewString)
	case "Write":
		return lines(in.Content)
	}
	n := 0
	for _, e := range in.Edits {
		n += lines(e.NewString)
	}
	return n
}

func isCodePath(p string) bool {
	if p == "" {
		return false
	}
	switch strings.ToLower(filepath.Ext(p)) {
	case ".md", ".txt", "":
		return false
	}
	s := filepath.ToSlash(p)
	return !strings.HasPrefix(s, "/tmp/") && !strings.Contains(s, "/.claude/") && !strings.Contains(s, "/scratch")
}

// runCost adds one main-thread API call to the run.
func (t *burnTree) runCost(cost float64, in, out, cr, cw5, cw1 int64) {
	if t.Run == nil {
		t.Run = &mainRun{}
	}
	r := t.Run
	r.Cost += cost
	r.In += in
	r.Out += out
	r.CR += cr
	r.CW5 += cw5
	r.CW1 += cw1
}

// runNote is the meter's line, once per run: "" until the run has written
// runMeterLines lines on a Fable or Opus main thread. The bool: whether the
// state changed.
func (t *burnTree) runNote(prices []burnPrice) (string, bool) {
	r, main := t.Run, t.Agents["main"]
	if r == nil || r.Told || r.Lines < runMeterLines || r.Cost < runMeterCost || main == nil {
		return "", false
	}
	fam := premiumFamily(main.Model)
	if fam == "" {
		return "", false
	}
	r.Told = true
	since := "began"
	if r.Agents > 0 {
		since = "last started an agent that edits"
	}
	comp := ""
	switch r.Compactions {
	case 0:
	case 1:
		comp = ", 1 compaction"
	default:
		comp = fmt.Sprintf(", %d compactions", r.Compactions)
	}
	s := burnPriceFor(prices, "claude-sonnet-5-5")
	sonnet := (float64(r.In)*s.Input + float64(r.Out)*s.Output + float64(r.CR)*s.CacheRead +
		float64(r.CW5)*s.CacheWrite5m + float64(r.CW1)*s.CacheWrite1h) / 1e6
	return fmt.Sprintf("Run meter: since this session %s, it has written %d lines of code in %d edits, with %d reads%s; those calls cost about $%.0f on %s at list price (the same tokens at Sonnet's prices: about $%.0f).",
		since, r.Lines, r.Edits, r.Reads, comp, r.Cost, fam, sonnet), true
}
