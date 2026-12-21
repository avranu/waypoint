package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

// cmpEvent is one thing in a session's main conversation.
type cmpEvent struct {
	kind byte
	ts   int64

	model           string
	in, out, cw, cr int64
	cw1h            int64
	split           bool

	chars int

	pk     byte
	review bool
	names  []string

	edit, lookup, orient bool
	paths                []string
	shell                bool
	key                  string
	own                  bool
	agent                bool
	adversarial          bool
	failed               bool
	inChars, resultChars int

	trigger      string
	pre          int64
	durMs        int64
	summaryChars int
	usd          float64
	restored     []string
	referenced   []string
	kept         []int
}

func (e *cmpEvent) ctx() int64 { return e.in + e.cw + e.cr }

var (
	// shell commands that only look something up
	cmpLookupRE = lazyre.New(`^(pwd|cat|head|tail|sed -n|less|ls|find|grep|rg|wc|tree|stat|jq|go doc|git (status|log|diff|show|branch|blame|rev-parse|ls-files|worktree list)|wp (show|next|brief|code|ls|spec|define|worklog|trace|usage|pr (show|check|log|todo)|page show|design (show|ls)|ci (status|log)))\b`)
	// those that ask where the work stands
	cmpOrientRE = lazyre.New(`^(pwd|ls|git (status|log|branch|rev-parse|worktree list|diff)|wp (next|show|brief|worklog|pr (show|check|todo)))\b`)
	// those that print a file
	cmpShowRE = lazyre.New(`^(cat|head|tail|sed -n|less)\b`)
	// a file such a command names: a path anywhere in it, or a bare name
	// with an extension (cat main.go) in its first simple command
	cmpPathRE = lazyre.New(`(?:^|\s)((?:~?/|\.{0,2}/)?[\w.@-]+(?:/[\w.@-]+)+\.\w{1,6})`)
	cmpBareRE = lazyre.New(`\s([\w@-][\w.@-]*\.[A-Za-z]\w{0,5})(?:\s|$)`)
	cmpCdRE   = lazyre.New(`^(cd [^;&]+(&&|;)\s*)+`)
	// a file name in a prompt's text
	cmpNameRE = lazyre.New(`[\w@-][\w.@-]*\.[A-Za-z]\w{0,5}\b`)
)

// cmpReviewPrompt starts the prompt Waypoint types for a review round. Read by
// its visible words, the one exception to WP-1370's digest rule: this is a
// local report over transcripts, where no typed record exists to ask.
const cmpReviewPrompt = "Waypoint autopilot review of "

// cmpPromptKind tells a prompt someone typed (0) from a report Claude Code
// or Waypoint types when a background task or subagent ends ('n') and from
// text that asks for no work ('x': a keep-warm ping, an interruption).
func cmpPromptKind(text string) byte {
	t := strings.TrimSpace(core.UnwrapPasted(text))
	switch {
	case strings.HasPrefix(t, "<task-notification"), strings.HasPrefix(t, "[SYSTEM NOTIFICATION"), strings.HasPrefix(t, "Another Claude session sent a message"):
		return 'n'
	case strings.HasPrefix(t, keepWarmMark), strings.HasPrefix(t, "[Request interrupted"):
		return 'x'
	}
	return 0
}

// cmpRedirect reads a command's first simple command: the file its output
// goes to (> FILE, >> FILE; not a descriptor like 2> or >&2, not /dev/null)
// and whether it reads a here-document. Quoted text is skipped.
func cmpRedirect(s string) (target string, heredoc bool) {
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0
			}
		case ch == '\'' || ch == '"':
			quote = ch
		case ch == '\\':
			i++
		case ch == '&' && i+1 < len(s) && s[i+1] == '>':
			continue
		case ch == '|' || ch == ';' || ch == '&':
			return target, heredoc
		case ch == '<':
			if strings.HasPrefix(s[i:], "<<") && !strings.HasPrefix(s[i:], "<<<") {
				heredoc = true
			}
			for i+1 < len(s) && s[i+1] == '<' {
				i++
			}
		case ch == '>':
			descriptor := i > 0 && s[i-1] >= '0' && s[i-1] <= '9' && (i == 1 || s[i-2] == ' ')
			j := i + 1
			if j < len(s) && s[j] == '>' {
				j++
			}
			if j < len(s) && s[j] == '&' {
				i = j
				continue
			}
			t := strings.TrimLeft(s[j:], " ")
			if k := strings.IndexAny(t, " <>|;&"); k >= 0 {
				t = t[:k]
			}
			if t = strings.Trim(t, `"'`); !descriptor && t != "" && t != "/dev/null" && target == "" {
				target = t
			}
			i = j - 1
		}
	}
	return target, heredoc
}

// cmpOwnTranscript reports a path or command that names a Claude Code
// transcript: after a compaction the summary tells the agent where its own is.
func cmpOwnTranscript(s string) bool {
	return strings.Contains(s, ".jsonl") && strings.Contains(s, "/.claude/projects/")
}

// cmpTool classifies a tool call. Only tools whose inputs affect compaction
// metrics are JSON-unmarshaled, avoiding wasted decoding on large Write/MCP payloads.
func cmpTool(name string, input json.RawMessage) cmpEvent {
	e := cmpEvent{kind: 't', inChars: len(input)}
	switch name {
	case "Agent", "Task":
		var in struct {
			Subagent string `json:"subagent_type"`
		}
		_ = json.Unmarshal(input, &in)
		e.agent = true
		e.adversarial = strings.Contains(strings.ToLower(in.Subagent), "adversarial")
	case "Read":
		var in struct {
			FilePath string `json:"file_path"`
		}
		_ = json.Unmarshal(input, &in)
		e.lookup, e.own = true, cmpOwnTranscript(in.FilePath)
		if in.FilePath != "" {
			e.paths = []string{filepath.Base(in.FilePath)}
		}
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
		var in struct {
			FilePath string `json:"file_path"`
		}
		_ = json.Unmarshal(input, &in)
		e.edit = true
		if in.FilePath != "" {
			e.paths = []string{filepath.Base(in.FilePath)}
		}
	case "Grep", "Glob":
		var in struct {
			Pattern string `json:"pattern"`
			Path    string `json:"path"`
		}
		_ = json.Unmarshal(input, &in)
		e.lookup, e.key = true, name+" "+in.Pattern+" "+in.Path
	case "Bash":
		var in struct {
			Command string `json:"command"`
		}
		_ = json.Unmarshal(input, &in)
		raw := cmpCdRE.ReplaceAllString(strings.TrimSpace(in.Command), "")
		cmd := strings.Join(strings.Fields(raw), " ")
		e.edit = bashWrites(in.Command)
		e.lookup = !e.edit && cmpLookupRE.MatchString(cmd)
		if e.lookup {
			line, _, _ := strings.Cut(raw, "\n")
			if target, heredoc := cmpRedirect(line); target != "" {
				e.edit, e.lookup, e.shell = true, false, true
				if !strings.Contains(target, "$") {
					e.paths = []string{filepath.Base(target)}
				}
			} else if heredoc {
				e.lookup = false
			}
		}
		e.orient = e.lookup && cmpOrientRE.MatchString(cmd)
		if e.lookup && cmpShowRE.MatchString(cmd) {
			for _, m := range cmpPathRE.FindAllStringSubmatch(cmd, -1) {
				e.paths = append(e.paths, filepath.Base(m[1]))
			}
			first := cmd
			if i := strings.IndexAny(first, "|;&"); i >= 0 {
				first = first[:i]
			}
			for _, m := range cmpBareRE.FindAllStringSubmatch(strings.ReplaceAll(first, " ", "  "), -1) {
				if !slices.Contains(e.paths, m[1]) {
					e.paths = append(e.paths, m[1])
				}
			}
		}
		if e.lookup {
			e.own, e.shell = cmpOwnTranscript(cmd), len(e.paths) > 0
			if len(e.paths) == 0 {
				e.key = cmd
			}
		}
	}
	return e
}

// cmpAssistantMsg is an assistant line's message. Its id, model and usage
// must read, or the line is no call; its content is read as far as it reads.
type cmpAssistantMsg struct {
	ID      string             `json:"id"`
	Model   string             `json:"model"`
	Usage   *rawUsage          `json:"usage"`
	Content cmpAssistantBlocks `json:"content"`
}

// cmpAssistantBlocks is a message's content blocks, as many as read as
// blocks: content that is a string, or a block with a field of another type,
// costs the blocks and fields that don't read and never the message, whose
// call and usage count whatever it said (audit #5181.3).
type cmpAssistantBlocks []cmpAssistantBlock

func (v *cmpAssistantBlocks) UnmarshalJSON(raw []byte) error {
	var blocks []cmpAssistantBlock
	// The error is the first field that didn't fit; the rest is decoded.
	_ = json.Unmarshal(raw, &blocks)
	*v = blocks
	return nil
}

type cmpAssistantBlock struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Text  string          `json:"text"`
	Input json.RawMessage `json:"input"`
}

type cmpUserMsg struct {
	Content cmpUserContentVal `json:"content"`
}

type cmpToolResult struct {
	ToolUseID string
	IsError   bool
	Len       int
}

type cmpUserContentVal struct {
	Text    string
	Results []cmpToolResult
}

func (v *cmpUserContentVal) UnmarshalJSON(raw []byte) error {
	if len(raw) == 0 {
		return nil
	}
	if raw[0] == '"' {
		_ = json.Unmarshal(raw, &v.Text)
		return nil
	}
	if raw[0] != '[' {
		return nil
	}
	var blocks []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		ToolUseID string          `json:"tool_use_id"`
		IsError   bool            `json:"is_error"`
		Content   cmpResultLenVal `json:"content"`
	}
	// As with an assistant's blocks: what doesn't read is left out, and the
	// text and results that do are kept.
	_ = json.Unmarshal(raw, &blocks)
	var b strings.Builder
	for _, blk := range blocks {
		switch blk.Type {
		case "tool_result":
			v.Results = append(v.Results, cmpToolResult{
				ToolUseID: blk.ToolUseID,
				IsError:   blk.IsError,
				Len:       int(blk.Content),
			})
		case "text":
			b.WriteString(blk.Text)
		}
	}
	v.Text = b.String()
	return nil
}

// cmpResultLenVal measures a tool_result's decoded text length in-place during
// a single JSON unmarshal without allocating a multi-megabyte string copy.
type cmpResultLenVal int

func (n *cmpResultLenVal) UnmarshalJSON(raw []byte) error {
	*n = cmpResultLenVal(resultTextLen(raw, 1<<24))
	return nil
}

type cmpAttachmentVal struct {
	Type     string `json:"type"`
	Filename string `json:"filename"`
}

type cmpCompactMetaVal struct {
	Trigger           string `json:"trigger"`
	PreTokens         int64  `json:"preTokens"`
	DurationMs        int64  `json:"durationMs"`
	PreservedMessages *struct {
		UUIDs []string `json:"uuids"`
	} `json:"preservedMessages"`
}

var (
	markToolResult    = []byte(`"tool_result"`)
	jsonTypeAssistant = []byte(`"assistant"`)
	jsonTypeUser      = []byte(`"user"`)
	jsonTypeAttach    = []byte(`"attachment"`)
	jsonTypeSystem    = []byte(`"system"`)
	jsonSubBoundary   = []byte(`"compact_boundary"`)
	jsonLiteralTrue   = []byte("true")
)

type topLineFields struct {
	kind             byte // 'a', 'u', 't' (attachment), 's' (system)
	uuid             []byte
	timestamp        []byte
	subtype          []byte
	isMeta           bool
	isCompactSummary bool
	message          []byte
	attachment       []byte
	compactMetadata  []byte
}

// scanTopLevelFields scans depth-1 fields of a JSON object line in a single
// zero-allocation byte pass. Non-message lines (such as huge "type":"progress"
// subagent echoes, which contain nested "type":"assistant"/"user") and
// isSidechain:true lines exit immediately without scanning nested payloads.
func scanTopLevelFields(line []byte) (topLineFields, bool) {
	var f topLineFields
	n := len(line)
	i := 0
	for i < n && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r' || line[i] == '\n') {
		i++
	}
	if i >= n || line[i] != '{' {
		return f, false
	}
	i++
	for i < n {
		for i < n && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r' || line[i] == '\n' || line[i] == ',') {
			i++
		}
		if i >= n {
			return f, false
		}
		if line[i] == '}' {
			break
		}
		if line[i] != '"' {
			return f, false
		}
		kStart := i + 1
		kEnd := scanJSONStringEnd(line, i)
		if kEnd < 0 {
			return f, false
		}
		key := line[kStart : kEnd-1]
		i = kEnd
		for i < n && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r' || line[i] == '\n') {
			i++
		}
		if i >= n || line[i] != ':' {
			return f, false
		}
		i++
		for i < n && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r' || line[i] == '\n') {
			i++
		}
		if i >= n {
			return f, false
		}
		vStart := i
		vEnd := skipJSONValue(line, vStart)
		if vEnd < 0 {
			return f, false
		}
		val := line[vStart:vEnd]
		i = vEnd

		switch string(key) {
		case "type":
			switch {
			case bytes.Equal(val, jsonTypeAssistant):
				f.kind = 'a'
			case bytes.Equal(val, jsonTypeUser):
				f.kind = 'u'
			case bytes.Equal(val, jsonTypeAttach):
				f.kind = 't'
			case bytes.Equal(val, jsonTypeSystem):
				f.kind = 's'
			default:
				// Immediately abandon progress / file-history-snapshot / queue-operation lines.
				return f, false
			}
		case "isSidechain":
			if bytes.Equal(val, jsonLiteralTrue) {
				return f, false
			}
		case "subtype":
			f.subtype = val
			if f.kind == 's' && !bytes.Equal(val, jsonSubBoundary) {
				return f, false
			}
		case "isMeta":
			f.isMeta = bytes.Equal(val, jsonLiteralTrue)
		case "isCompactSummary":
			f.isCompactSummary = bytes.Equal(val, jsonLiteralTrue)
		case "uuid":
			f.uuid = val
		case "timestamp":
			f.timestamp = val
		case "message":
			f.message = val
		case "attachment":
			f.attachment = val
		case "compactMetadata":
			f.compactMetadata = val
		}
	}
	if i >= n || line[i] != '}' {
		return f, false
	}
	if f.kind == 0 {
		return f, false
	}
	if f.kind == 's' && !bytes.Equal(f.subtype, jsonSubBoundary) {
		return f, false
	}
	return f, true
}

// scanJSONStringEnd returns the index immediately after the closing '"' of a
// JSON string starting at b[start] == '"', or -1 if malformed.
func scanJSONStringEnd(b []byte, start int) int {
	n := len(b)
	i := start + 1
	for i < n {
		// Tight scan for quote or backslash.
		c := b[i]
		if c == '"' {
			return i + 1
		}
		if c == '\\' {
			i += 2
			continue
		}
		i++
	}
	return -1
}

// skipJSONValue advances past one JSON value starting at b[start] and returns
// the index immediately after it, or -1 if malformed.
func skipJSONValue(b []byte, start int) int {
	n := len(b)
	if start >= n {
		return -1
	}
	switch b[start] {
	case '"':
		return scanJSONStringEnd(b, start)
	case '{', '[':
		depth := 0
		for i := start; i < n; i++ {
			switch b[i] {
			case '"':
				end := scanJSONStringEnd(b, i)
				if end < 0 {
					return -1
				}
				i = end - 1
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1
				}
			}
		}
		return -1
	default:
		i := start
		for i < n {
			c := b[i]
			if c == ',' || c == '}' || c == ']' || c == ' ' || c == '\t' || c == '\r' || c == '\n' {
				return i
			}
			i++
		}
		return i
	}
}

func unquoteFastJSONString(raw []byte) string {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return ""
	}
	body := raw[1 : len(raw)-1]
	if bytes.IndexByte(body, '\\') < 0 && utf8.Valid(body) {
		return string(body)
	}
	var s string
	_ = json.Unmarshal(raw, &s)
	return s
}

// compactFileInfo is a discovered main transcript file ready for cache lookup
// and direct sequential streaming without re-stating or walking subagents.
type compactFileInfo struct {
	Logical string
	Real    string
	Gz      bool
	Size    int64
	ModNano int64
}

func isDirPath(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// discoverMainTranscripts walks <root>/projects/* in parallel and returns only
// main-session .jsonl / .jsonl.gz transcripts modified within since (plain wins
// when both exist; symlinked project directories are walked while symlinked
// transcript files are ignored, matching discoverTranscripts).
func discoverMainTranscripts(root string, since time.Duration) ([]compactFileInfo, error) {
	projects := filepath.Join(root, "projects")
	entries, err := os.ReadDir(projects)
	if err != nil {
		return nil, fmt.Errorf("no Claude Code transcripts at %s (use --dir if your config lives elsewhere)", projects)
	}
	var cut time.Time
	if since > 0 {
		cut = time.Now().Add(-since)
	}
	var dirs []string
	for _, de := range entries {
		full := filepath.Join(projects, de.Name())
		if de.IsDir() || (de.Type()&os.ModeSymlink != 0 && isDirPath(full)) {
			dirs = append(dirs, full)
		}
	}
	if len(dirs) == 0 {
		return nil, nil
	}

	workers := max(4, min(runtime.NumCPU()*2, 32))
	if workers > len(dirs) {
		workers = len(dirs)
	}
	ch := make(chan string, len(dirs))
	for _, d := range dirs {
		ch <- d
	}
	close(ch)

	chunks := make([][]compactFileInfo, workers)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			var local []compactFileInfo
			for dir := range ch {
				fents, rerr := os.ReadDir(dir)
				if rerr != nil {
					continue
				}
				type pair struct {
					plain *compactFileInfo
					gz    *compactFileInfo
				}
				byStem := map[string]*pair{}
				for _, fe := range fents {
					if fe.IsDir() || fe.Type()&os.ModeSymlink != 0 {
						continue
					}
					stem, gz, ok := transcriptName(fe.Name())
					if !ok {
						continue
					}
					fi, ierr := fe.Info()
					if ierr != nil || !fi.Mode().IsRegular() {
						continue
					}
					realPath := filepath.Join(dir, fe.Name())
					logicalPath := filepath.Join(dir, stem+transcriptExt)
					info := &compactFileInfo{
						Logical: logicalPath,
						Real:    realPath,
						Gz:      gz,
						Size:    fi.Size(),
						ModNano: fi.ModTime().UnixNano(),
					}
					p := byStem[stem]
					if p == nil {
						p = &pair{}
						byStem[stem] = p
					}
					if gz {
						p.gz = info
					} else {
						p.plain = info
					}
				}
				for _, p := range byStem {
					chosen := p.plain
					if chosen == nil {
						chosen = p.gz
					}
					if chosen == nil {
						continue
					}
					if !cut.IsZero() && !time.Unix(0, chosen.ModNano).After(cut) {
						continue
					}
					local = append(local, *chosen)
				}
			}
			chunks[slot] = local
		}(w)
	}
	wg.Wait()

	total := 0
	for _, c := range chunks {
		total += len(c)
	}
	out := make([]compactFileInfo, 0, total)
	for _, c := range chunks {
		out = append(out, c...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Logical < out[j].Logical })
	return out, nil
}

// compactScanner holds reusable per-worker read buffers and maps so scanning
// thousands of transcripts avoids gigabytes of per-file allocations.
type compactScanner struct {
	br     *bufio.Reader
	gzr    *gzip.Reader
	long   []byte
	calls  map[string]int
	tools  map[string]int
	texts  map[string]bool
	byLine map[string][]int
}

const compactReadBuf = 64 << 10

func newCompactScanner() *compactScanner {
	return &compactScanner{
		br:     bufio.NewReaderSize(nil, compactReadBuf),
		long:   make([]byte, 0, compactReadBuf),
		calls:  make(map[string]int, 64),
		tools:  make(map[string]int, 128),
		texts:  make(map[string]bool, 64),
		byLine: make(map[string][]int, 64),
	}
}

func (sc *compactScanner) readInfo(info compactFileInfo) ([]cmpEvent, error) {
	f, err := openRegularTranscript(info.Real)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var r io.Reader = f
	if info.Gz {
		if sc.gzr == nil {
			sc.gzr, err = gzip.NewReader(f)
		} else {
			err = sc.gzr.Reset(f)
		}
		if err != nil {
			return nil, err
		}
		defer func() { _ = sc.gzr.Close() }()
		r = io.LimitReader(sc.gzr, transcriptMaxUnpacked+1)
	}
	return sc.readStream(r)
}

func (sc *compactScanner) readPath(path string) ([]cmpEvent, error) {
	logical := logicalTranscript(path)
	if f, err := openRegularTranscript(logical); err == nil {
		defer func() { _ = f.Close() }()
		return sc.readStream(f)
	} else if !errors.Is(err, os.ErrNotExist) || !strings.HasSuffix(logical, transcriptExt) {
		return nil, err
	}
	gp := logical + ".gz"
	f, err := openRegularTranscript(gp)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if sc.gzr == nil {
		sc.gzr, err = gzip.NewReader(f)
	} else {
		err = sc.gzr.Reset(f)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = sc.gzr.Close() }()
	return sc.readStream(io.LimitReader(sc.gzr, transcriptMaxUnpacked+1))
}

// readCompactFile reads a main transcript into its events.
func readCompactFile(path string) ([]cmpEvent, error) {
	return newCompactScanner().readPath(path)
}

func (sc *compactScanner) readStream(r io.Reader) ([]cmpEvent, error) {
	sc.br.Reset(r)
	clear(sc.calls)
	clear(sc.tools)
	clear(sc.texts)
	clear(sc.byLine)
	var ev []cmpEvent
	lastBoundary, pendingSummary := -1, 0
	sc.long = sc.long[:0]
	for {
		line, err := sc.br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			sc.long = append(sc.long, line...)
			continue
		}
		if len(sc.long) > 0 {
			sc.long = append(sc.long, line...)
			line = sc.long
		}
		if len(line) > 0 {
			if f, ok := scanTopLevelFields(line); ok {
				switch f.kind {
				case 'a':
					if len(f.message) == 0 || f.message[0] != '{' {
						break
					}
					var msg cmpAssistantMsg
					if json.Unmarshal(f.message, &msg) != nil {
						break
					}
					// A "<synthetic>" record is a REPL script's inner tool call replayed
					// into the transcript: a real tool run, not a model request. Its
					// tools are events at its own time; it is no call and has no usage.
					virtual := strings.HasPrefix(msg.Model, "<")
					i := -1
					ts := int64(0)
					if !virtual {
						var seenCall bool
						i, seenCall = sc.calls[msg.ID]
						if !seenCall || msg.ID == "" {
							ts = parseTS(unquoteFastJSONString(f.timestamp))
							ev = append(ev, cmpEvent{kind: 'c', ts: ts, model: cleanModel(msg.Model)})
							i = len(ev) - 1
							sc.calls[msg.ID] = i
							pendingSummary = 0
						}
						if u := msg.Usage; u != nil {
							c := &ev[i]
							c.in, c.out, c.cw, c.cr = max(c.in, u.Input), max(c.out, u.Output), max(c.cw, u.CacheCreation), max(c.cr, u.CacheRead)
							if u.CC != nil {
								c.cw1h, c.split = max(c.cw1h, u.CC.E1h), true
							}
						}
					}
					uuid := ""
					for _, b := range msg.Content {
						switch b.Type {
						case "text":
							if virtual {
								continue
							}
							if k := msg.ID + "\x00" + b.Text; msg.ID != "" {
								if sc.texts[k] {
									continue
								}
								sc.texts[k] = true
							}
							ev[i].chars += len(b.Text)
						case "tool_use":
							if _, dup := sc.tools[b.ID]; dup && b.ID != "" {
								continue
							}
							t := cmpTool(b.Name, b.Input)
							if virtual {
								if ts == 0 {
									ts = parseTS(unquoteFastJSONString(f.timestamp))
								}
								t.ts = ts
							} else {
								t.ts = ev[i].ts
							}
							ev = append(ev, t)
							sc.tools[b.ID] = len(ev) - 1
							if len(f.uuid) > 2 {
								if uuid == "" {
									uuid = unquoteFastJSONString(f.uuid)
								}
								if uuid != "" {
									sc.byLine[uuid] = append(sc.byLine[uuid], len(ev)-1)
								}
							}
						}
					}
				case 'u':
					if len(f.message) == 0 || f.message[0] != '{' {
						break
					}
					if f.isMeta && !f.isCompactSummary && !bytes.Contains(f.message, markToolResult) {
						break
					}
					var msg cmpUserMsg
					if json.Unmarshal(f.message, &msg) != nil {
						break
					}
					text, results := msg.Content.Text, msg.Content.Results
					switch {
					case f.isCompactSummary:
						if lastBoundary >= 0 && ev[lastBoundary].summaryChars == 0 && lastBoundary == lastOfKind(ev, "cb") {
							ev[lastBoundary].summaryChars = len(text)
						} else {
							pendingSummary = len(text)
						}
					case len(results) > 0:
						for _, r := range results {
							if idx, foundTool := sc.tools[r.ToolUseID]; foundTool {
								ev[idx].failed, ev[idx].resultChars = r.IsError, r.Len
							}
						}
					case f.isMeta || text == "" || strings.HasPrefix(text, "<local-command") || strings.HasPrefix(text, "<command-"):
					default:
						p := cmpEvent{
							kind:   'p',
							ts:     parseTS(unquoteFastJSONString(f.timestamp)),
							chars:  len(text),
							pk:     cmpPromptKind(text),
							review: strings.HasPrefix(strings.TrimSpace(core.UnwrapPasted(text)), cmpReviewPrompt),
							names:  cmpNames(text),
						}
						ev = append(ev, p)
					}
				case 't':
					if lastBoundary < 0 || lastBoundary != lastOfKind(ev, "cb") || len(f.attachment) == 0 || f.attachment[0] != '{' {
						break
					}
					var att cmpAttachmentVal
					if json.Unmarshal(f.attachment, &att) != nil || att.Filename == "" {
						break
					}
					switch name := filepath.Base(att.Filename); att.Type {
					case "file":
						ev[lastBoundary].restored = append(ev[lastBoundary].restored, name)
					case "compact_file_reference":
						ev[lastBoundary].referenced = append(ev[lastBoundary].referenced, name)
					}
				case 's':
					b := cmpEvent{kind: 'b', ts: parseTS(unquoteFastJSONString(f.timestamp)), summaryChars: pendingSummary}
					if len(f.compactMetadata) > 0 && f.compactMetadata[0] == '{' {
						// The fields that read are kept: one of another type
						// (a fractional duration) doesn't cost the trigger.
						var m cmpCompactMetaVal
						_ = json.Unmarshal(f.compactMetadata, &m)
						b.trigger, b.pre, b.durMs = m.Trigger, m.PreTokens, m.DurationMs
						if m.PreservedMessages != nil {
							for _, u := range m.PreservedMessages.UUIDs {
								b.kept = append(b.kept, sc.byLine[u]...)
							}
						}
					}
					clear(sc.byLine)
					if b.trigger != "manual" {
						b.trigger = "auto"
					}
					ev = append(ev, b)
					lastBoundary, pendingSummary = len(ev)-1, 0
				}
			}
		}
		if len(sc.long) > 0 {
			sc.long = sc.long[:0]
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	return ev, nil
}

// resultTextLen returns len(resultText(raw, limit)) without allocating a
// multi-megabyte string for JSON string tool results.
func resultTextLen(raw json.RawMessage, limit int) int {
	if len(raw) == 0 || limit <= 0 {
		return 0
	}
	if raw[0] == '"' {
		return jsonStringDecodedLen(raw, limit)
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return 0
	}
	total := 0
	for _, b := range blocks {
		if total+len(b.Text) >= limit {
			return limit
		}
		total += len(b.Text)
	}
	return total
}

func jsonStringDecodedLen(raw []byte, limit int) int {
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return 0
	}
	body := raw[1 : len(raw)-1]
	n := 0
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c >= 0x20 && c < 0x80 && c != '\\' && c != '"' {
			n++
			if n >= limit {
				return limit
			}
			continue
		}
		if c < 0x20 || c == '"' {
			return 0
		}
		if c >= 0x80 {
			r, sz := utf8.DecodeRune(body[i:])
			if r == utf8.RuneError && sz == 1 {
				// encoding/json replaces each invalid UTF-8 byte with U+FFFD (3 bytes).
				n += utf8.RuneLen(utf8.RuneError)
			} else {
				n += sz
				i += sz - 1
			}
			if n >= limit {
				return limit
			}
			continue
		}
		// c == '\\'
		i++
		if i >= len(body) {
			return 0
		}
		switch body[i] {
		case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
			n++
		case 'u':
			if i+4 >= len(body) {
				return 0
			}
			r1, ok := parseHex4(body[i+1 : i+5])
			if !ok {
				return 0
			}
			i += 4
			r := rune(r1)
			if utf16.IsSurrogate(r) && i+6 < len(body) && body[i+1] == '\\' && body[i+2] == 'u' {
				if r2, ok2 := parseHex4(body[i+3 : i+7]); ok2 {
					dec := utf16.DecodeRune(r, rune(r2))
					if dec != utf8.RuneError {
						r = dec
						i += 6
					}
				}
			}
			rl := utf8.RuneLen(r)
			if rl < 0 {
				rl = utf8.RuneLen(utf8.RuneError)
			}
			n += rl
		default:
			return 0
		}
		if n >= limit {
			return limit
		}
	}
	return n
}

func parseHex4(b []byte) (uint16, bool) {
	var v uint16
	for _, c := range b {
		v <<= 4
		switch {
		case c >= '0' && c <= '9':
			v |= uint16(c - '0')
		case c >= 'a' && c <= 'f':
			v |= uint16(c-'a') + 10
		case c >= 'A' && c <= 'F':
			v |= uint16(c-'A') + 10
		default:
			return 0, false
		}
	}
	return v, true
}

// cmpNames is the distinct file names in a prompt's text (its first 40,000
// characters).
func cmpNames(text string) []string {
	if len(text) > 40000 {
		text = text[:40000]
	}
	var out []string
	seen := map[string]bool{}
	for _, m := range cmpNameRE.FindAllString(text, -1) {
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

// lastOfKind is the index of the last event whose kind is in kinds.
func lastOfKind(ev []cmpEvent, kinds string) int {
	for i := len(ev) - 1; i >= 0; i-- {
		if strings.IndexByte(kinds, ev[i].kind) >= 0 {
			return i
		}
	}
	return -1
}

// cmpWindowCalls is how many calls after a point are looked at.
const cmpWindowCalls = 30

// cmpWindow is what followed a point in a session.
type cmpWindow struct {
	Calls, Lookups, Tools, Failed int
	FileLookups, Reconsults       int   // lookups of a file; of one already in context before the point
	ReconsultChars                int64 // what those put back
	Orient                        int
	Reached                       bool // an edit came within the window
	CallsToEdit, LookupsToEdit    int
	Out                           int64 // output tokens of its calls
	Again                         int   // lookups naming no file that asked what one before the point had
	Own                           bool  // it read a Claude Code transcript
	Agents                        int   // subagents started
	USD                           cmpUSD
}

// cmpUSD is what calls cost at list prices, by part.
type cmpUSD struct{ Write, Read, Out, In float64 }

func (u cmpUSD) total() float64 { return u.Write + u.Read + u.Out + u.In }

func (u *cmpUSD) add(v cmpUSD) {
	u.Write, u.Read, u.Out, u.In = u.Write+v.Write, u.Read+v.Read, u.Out+v.Out, u.In+v.In
}

// cmpFollow reads the window after ev[at] (at -1: the session's start), up
// to end. firstSeen is each file's first event in the session.
func cmpFollow(ev []cmpEvent, at, end int, firstSeen map[string]int, usd func(*cmpEvent) cmpUSD) cmpWindow {
	var w cmpWindow
	for i := at + 1; i < end; i++ {
		e := &ev[i]
		switch e.kind {
		case 'c':
			if w.Calls == cmpWindowCalls {
				return w
			}
			w.Calls++
			w.Out += e.out
			w.USD.add(usd(e))
		case 't':
			w.Tools++
			if e.failed {
				w.Failed++
			}
			if e.edit && !w.Reached {
				w.Reached, w.CallsToEdit, w.LookupsToEdit = true, w.Calls, w.Lookups
			}
			if e.agent {
				w.Agents++
			}
			if !e.lookup {
				continue
			}
			w.Lookups++
			w.Own = w.Own || e.own
			if e.orient {
				w.Orient++
			}
			if len(e.paths) == 0 {
				if first, ok := firstSeen[cmpKeyPrefix+e.key]; ok && first <= at {
					w.Again++
				}
				continue
			}
			w.FileLookups++
			for _, p := range e.paths {
				if first, ok := firstSeen[p]; ok && first <= at {
					w.Reconsults++
					w.ReconsultChars += int64(e.resultChars)
					break
				}
			}
		}
	}
	return w
}

// cmpKeyPrefix keeps what a lookup asked apart from file names in cmpFirstSeen.
const cmpKeyPrefix = "\x00"

// cmpFirstSeen maps each file a session put in context, and each thing a
// lookup naming no file asked, to its first event.
func cmpFirstSeen(ev []cmpEvent) map[string]int {
	m := map[string]int{}
	for i := range ev {
		for _, p := range ev[i].paths {
			if _, ok := m[p]; !ok {
				m[p] = i
			}
		}
		if ev[i].key != "" {
			if _, ok := m[cmpKeyPrefix+ev[i].key]; !ok {
				m[cmpKeyPrefix+ev[i].key] = i
			}
		}
	}
	return m
}

// The sets of files a compaction could carry over, replayed against what
// the agent looked up again (WP-1097).
const (
	carryRestored = iota
	carryReferenced
	carryLast5
	carryLast10
	carryLast20
	carryEdited
	carryPrompt
	carryEditedPrompt
	carrySets
)

// cmpCarryCap is the most of one file a set carries, in characters: Claude
// Code's own limit of 5,000 tokens a restored file.
const cmpCarryCap = 18000

// cmpCarried is one set at one compaction.
type cmpCarried struct {
	Files, Covered      int
	Chars, CoveredChars int64
}

// cmpCarry is the files looked up again in the window after a compaction.
type cmpCarry struct {
	Again                                       int // files, each counted once
	AgainChars                                  int64
	Restored, Referenced, ShellOnly, ThenEdited int
	Kept                                        int // those still in the messages Claude Code left in place
	Sets                                        [carrySets]cmpCarried
}

// cmpReplay reads which files the window after the compaction at ev[at]
// looked up again, and what each set of files would have covered.
func cmpReplay(ev []cmpEvent, at, end int) cmpCarry {
	type file struct {
		last           int
		chars          int
		edited, tool   bool
		again, edited2 bool
		againChars     int
		kept           bool
	}
	files := map[string]*file{}
	for i := 0; i < at; i++ {
		e := &ev[i]
		for _, p := range e.paths {
			f := files[p]
			if f == nil {
				f = &file{}
				files[p] = f
			}
			f.last = i
			f.edited = f.edited || e.edit
			f.tool = f.tool || !e.shell
			if e.lookup {
				f.chars = max(f.chars, e.resultChars)
			}
		}
	}
	for _, i := range ev[at].kept {
		if !ev[i].lookup {
			continue
		}
		for _, p := range ev[i].paths {
			if f := files[p]; f != nil {
				f.kept = true
			}
		}
	}
	var c cmpCarry
	calls := 0
	for i := at + 1; i < end && calls <= cmpWindowCalls; i++ {
		e := &ev[i]
		if e.kind == 'c' {
			calls++
			continue
		}
		for _, p := range e.paths {
			f := files[p]
			switch {
			case f == nil:
			case e.lookup && !f.again:
				f.again, f.againChars = true, e.resultChars
			case e.edit && f.again:
				f.edited2 = true
			}
		}
	}
	var sets [carrySets]map[string]bool
	for i := range sets {
		sets[i] = map[string]bool{}
	}
	for _, p := range ev[at].restored {
		sets[carryRestored][p], sets[carryReferenced][p] = true, true
	}
	for _, p := range ev[at].referenced {
		sets[carryReferenced][p] = true
	}
	for i := at + 1; i < end && ev[i].kind != 'c'; i++ {
		for _, p := range ev[i].names {
			if files[p] != nil {
				sets[carryPrompt][p], sets[carryEditedPrompt][p] = true, true
			}
		}
	}
	names := make([]string, 0, len(files))
	for p, f := range files {
		names = append(names, p)
		if f.edited {
			sets[carryEdited][p], sets[carryEditedPrompt][p] = true, true
		}
	}
	sort.Slice(names, func(i, j int) bool {
		if a, b := files[names[i]].last, files[names[j]].last; a != b {
			return a > b
		}
		return names[i] < names[j]
	})
	for i, p := range names {
		if i < 5 {
			sets[carryLast5][p] = true
		}
		if i < 10 {
			sets[carryLast10][p] = true
		}
		if i < 20 {
			sets[carryLast20][p] = true
		}
	}
	for p, f := range files {
		if f.again {
			c.Again++
			c.AgainChars += int64(f.againChars)
			if sets[carryRestored][p] {
				c.Restored++
			} else if sets[carryReferenced][p] {
				c.Referenced++
			}
			if !f.tool {
				c.ShellOnly++
			}
			if f.edited2 {
				c.ThenEdited++
			}
			if f.kept {
				c.Kept++
			}
		}
		if f.kept {
			continue
		}
		for s := range sets {
			if !sets[s][p] {
				continue
			}
			c.Sets[s].Files++
			c.Sets[s].Chars += int64(min(f.chars, cmpCarryCap))
			if f.again {
				c.Sets[s].Covered++
				c.Sets[s].CoveredChars += int64(f.againChars)
			}
		}
	}
	return c
}

// cmpHistory is the characters of a session between two events as a
// summariser of ours would read them: prompts, replies, tool inputs and
// tool results, the results in full and cut to capAt characters each.
func cmpHistory(ev []cmpEvent, from, to, capAt int) (full, capped int64) {
	for i := max(from, 0); i < to; i++ {
		e := &ev[i]
		switch e.kind {
		case 'b':
			full += int64(e.summaryChars)
			capped += int64(e.summaryChars)
		case 't':
			full += int64(e.inChars + e.resultChars)
			capped += int64(min(e.inChars, capAt) + min(e.resultChars, capAt))
		default:
			full += int64(e.chars)
			capped += int64(e.chars)
		}
	}
	return full, capped
}
