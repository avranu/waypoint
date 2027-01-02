package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/harness"
)

func piSessionRoot(home string) string {
	if d := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_SESSION_DIR")); d != "" {
		return filepath.Clean(d)
	}
	if d := strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")); d != "" {
		return filepath.Join(filepath.Clean(d), "sessions")
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".pi", "agent", "sessions")
}

// piSessionIDFromFilename extracts the session UUID/ID from Pi's standard
// `<timestamp>_<session-id>.jsonl` naming (or falls back to the stem).
func piSessionIDFromFilename(name string) string {
	base := strings.TrimSuffix(name, ".jsonl")
	if i := strings.LastIndexByte(base, '_'); i >= 0 && i+1 < len(base) {
		return base[i+1:]
	}
	return base
}

func discoverPiTranscripts(home string) []usageFile {
	root := piSessionRoot(home)
	if root == "" {
		return nil
	}
	if _, err := os.Stat(root); err != nil { // #nosec G703 -- local Pi sessions dir
		return nil
	}
	var out []usageFile
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error { // #nosec G703
		if err != nil || d.IsDir() {
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		sid := piSessionIDFromFilename(d.Name())
		out = append(out, usageFile{
			Path:    p,
			Session: sanitizeTranscriptSession("pi-" + sid),
			Kind:    "pi",
			FileKey: "pi/main.jsonl",
			Harness: "pi",
			Main:    true,
		})
		return nil
	})
	return out
}

func discoverPiUsageFiles(home string, since time.Duration) []usageFile {
	all := discoverPiTranscripts(home)
	if since <= 0 {
		return all
	}
	cut := time.Now().Add(-since)
	var out []usageFile
	for _, f := range all {
		if fi, err := os.Lstat(f.Path); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 && fi.ModTime().After(cut) {
			out = append(out, f)
		}
	}
	return out
}

func piTranscriptOfSession(id string) string {
	if id == "" || !reSafeID.MatchString(id) || id == "." || id == ".." {
		return ""
	}
	home, _ := harnessHomeFn()
	root := piSessionRoot(home)
	if root == "" {
		return ""
	}
	var found string
	suffixA := "_" + id + ".jsonl"
	exact := id + ".jsonl"
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error { // #nosec G703
		if err != nil || d.IsDir() {
			return nil
		}
		name := d.Name()
		if name == exact || strings.HasSuffix(name, suffixA) {
			found = p
			return fs.SkipAll
		}
		return nil
	})
	return found
}

func piCwdOfFile(path string) string {
	fh, err := openTranscriptFile(path)
	if err != nil {
		return ""
	}
	defer func() { _ = fh.Close() }()
	br := bufio.NewReaderSize(io.LimitReader(fh.Reader(), 64<<10), 8<<10)
	line, _ := br.ReadBytes('\n')
	if len(bytes.TrimSpace(line)) == 0 {
		return ""
	}
	var hdr struct {
		Type string `json:"type"`
		Cwd  string `json:"cwd"`
	}
	if json.Unmarshal(line, &hdr) == nil && hdr.Type == "session" {
		return strings.TrimSpace(hdr.Cwd)
	}
	return ""
}

func parsePiModelLine(line []byte) (model, effort string, ok bool) {
	if !bytes.Contains(line, markJSONModel) && !bytes.Contains(line, []byte(`"thinkingLevel"`)) {
		return "", "", false
	}
	var rec struct {
		Type          string `json:"type"`
		Provider      string `json:"provider"`
		ModelID       string `json:"modelId"`
		ThinkingLevel string `json:"thinkingLevel"`
		Message       *struct {
			Role          string `json:"role"`
			Provider      string `json:"provider"`
			Model         string `json:"model"`
			ResponseModel string `json:"responseModel"`
			ThinkingLevel string `json:"thinkingLevel"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &rec) != nil {
		return "", "", false
	}
	switch rec.Type {
	case "model_change":
		m := normalizeObservedModel(rec.ModelID)
		if m != "" {
			return m, "", true
		}
	case "thinking_level_change":
		e := strings.TrimSpace(rec.ThinkingLevel)
		if e != "" {
			return "", e, true
		}
	case "message":
		if rec.Message != nil && rec.Message.Role == "assistant" {
			m := normalizeObservedModel(orStr(rec.Message.ResponseModel, rec.Message.Model))
			e := strings.TrimSpace(rec.Message.ThinkingLevel)
			if m != "" || e != "" {
				return m, e, true
			}
		}
	}
	return "", "", false
}

func piTranscriptModel(path string) (model, effort string) {
	scanBoundedLines(path, func(line []byte) {
		m, e, ok := parsePiModelLine(line)
		if !ok {
			return
		}
		if m != "" {
			model = pickWeakerModel(model, m)
		}
		if e != "" {
			effort = pickWeakerEffort(effort, e)
		}
	})
	return model, effort
}

func piTranscriptLatestModel(path string) (model, effort string) {
	scanTailOnly(path, func(line []byte) {
		m, e, ok := parsePiModelLine(line)
		if !ok {
			return
		}
		if m != "" {
			if m != model {
				model, effort = m, e
			} else if e != "" {
				effort = e
			}
		} else if e != "" && model != "" {
			effort = e
		}
	})
	return model, effort
}

func parsePiTimestamp(raw string, fallbackMS int64) int64 {
	if raw != "" {
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return t.UnixMilli()
		}
	}
	return fallbackMS
}

// parsePiHarnessFile parses a Pi v3 JSONL session file and emits normalized
// harnessCall entries for `wp report usage` and `wp report usage --session`.
func parsePiHarnessFile(f usageFile, emit func(harnessCall)) error {
	fh, err := openTranscriptFile(f.Path)
	if err != nil {
		return err
	}
	defer func() { _ = fh.Close() }()

	sessID := f.Session
	if sessID == "" {
		sessID = sanitizeTranscriptSession("pi-" + piSessionIDFromFilename(filepath.Base(f.Path)))
	}
	cwd := f.Cwd
	var firstPrompt string
	var trig harnessTriggerState
	var lineNo int

	br := bufio.NewReaderSize(fh.Reader(), 256<<10)
	for {
		line, rerr := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			lineNo++
			var entry struct {
				Type      string `json:"type"`
				ID        string `json:"id"`
				Timestamp string `json:"timestamp"`
				Cwd       string `json:"cwd"`
				Provider  string `json:"provider"`
				Model     string `json:"model"`
				Kind      string `json:"kind"`
				Usage     *struct {
					Input        int64 `json:"input"`
					Output       int64 `json:"output"`
					CacheRead    int64 `json:"cacheRead"`
					CacheWrite   int64 `json:"cacheWrite"`
					CacheWrite1h int64 `json:"cacheWrite1h"`
					Cost         struct {
						Total float64 `json:"total"`
					} `json:"cost"`
				} `json:"usage"`
				Message *struct {
					Role          string          `json:"role"`
					Provider      string          `json:"provider"`
					Model         string          `json:"model"`
					ResponseModel string          `json:"responseModel"`
					StopReason    string          `json:"stopReason"`
					ErrorMessage  string          `json:"errorMessage"`
					Timestamp     int64           `json:"timestamp"`
					Content       json.RawMessage `json:"content"`
					Usage         *struct {
						Input        int64 `json:"input"`
						Output       int64 `json:"output"`
						CacheRead    int64 `json:"cacheRead"`
						CacheWrite   int64 `json:"cacheWrite"`
						CacheWrite1h int64 `json:"cacheWrite1h"`
						Cost         struct {
							Total float64 `json:"total"`
						} `json:"cost"`
					} `json:"usage"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &entry) == nil {
				switch entry.Type {
				case "session":
					if entry.ID != "" {
						sessID = sanitizeTranscriptSession("pi-" + entry.ID)
					}
					if entry.Cwd != "" {
						cwd = entry.Cwd
					}
				case "compaction":
					trig.onCompact()
					emit(harnessCall{
						Key:     fmt.Sprintf("pi-compact-%s-%d", entry.ID, lineNo),
						Session: sessID,
						AgentID: "main",
						Kind:    "main",
						Main:    true,
						Harness: "pi",
						File:    f.Path,
						Cwd:     cwd,
						Prompt:  firstPrompt,
						TS:      parsePiTimestamp(entry.Timestamp, 0),
						Compact: true,
					})
				case "usage":
					if u := entry.Usage; u != nil && (u.Input+u.Output+u.CacheRead+u.CacheWrite > 0 || u.Cost.Total > 0) {
						cw5 := u.CacheWrite - u.CacheWrite1h
						if cw5 < 0 {
							cw5 = 0
						}
						emit(harnessCall{
							Key:      fmt.Sprintf("pi-usage-%s-%d", entry.ID, lineNo),
							Session:  sessID,
							AgentID:  "main",
							Kind:     orStr(entry.Kind, "main"),
							Main:     true,
							Harness:  "pi",
							File:     f.Path,
							Cwd:      cwd,
							Prompt:   firstPrompt,
							TS:       parsePiTimestamp(entry.Timestamp, 0),
							Model:    orStr(entry.Model, "unknown"),
							Input:    u.Input,
							Output:   u.Output,
							CW5:      cw5,
							CW1:      u.CacheWrite1h,
							CR:       u.CacheRead,
							CostHint: u.Cost.Total,
							Trigger:  orStr(entry.Kind, "background usage"),
						})
					}
				case "message":
					if entry.Message == nil {
						break
					}
					switch entry.Message.Role {
					case "user":
						if firstPrompt == "" {
							firstPrompt = extractPiMessageText(entry.Message.Content)
						}
						trig.onUser(true, false)
					case "assistant":
						var tools []harnessToolCall
						var blocks []struct {
							Type      string          `json:"type"`
							ID        string          `json:"id"`
							Name      string          `json:"name"`
							Arguments json.RawMessage `json:"arguments"`
						}
						if json.Unmarshal(entry.Message.Content, &blocks) == nil {
							for _, b := range blocks {
								if b.Type == "toolCall" && b.Name != "" {
									normName, normInput := harness.NormalizeTool("pi", b.Name, b.Arguments)
									tools = append(tools, harnessToolCall{
										CallID: b.ID,
										Name:   normName,
										Input:  normInput,
									})
								}
							}
						}
						errored := entry.Message.StopReason == "error"
						u := entry.Message.Usage
						hasUsage := u != nil && (u.Input+u.Output+u.CacheRead+u.CacheWrite > 0 || u.Cost.Total > 0)
						if hasUsage || errored {
							var inTok, outTok, cw5, cw1, cr int64
							var costHint float64
							if u != nil {
								inTok = u.Input
								outTok = u.Output // Pi includes reasoning inside output; do not double-count
								cr = u.CacheRead
								cw1 = u.CacheWrite1h
								cw5 = u.CacheWrite - u.CacheWrite1h
								if cw5 < 0 {
									cw5 = 0
								}
								costHint = u.Cost.Total
							}
							model := orStr(entry.Message.ResponseModel, entry.Message.Model)
							if model == "" {
								model = "unknown"
							}
							emit(harnessCall{
								Key:      fmt.Sprintf("pi-%s-%d", entry.ID, lineNo),
								Session:  sessID,
								AgentID:  "main",
								Kind:     "main",
								Main:     true,
								Harness:  "pi",
								File:     f.Path,
								Cwd:      cwd,
								Prompt:   firstPrompt,
								TS:       parsePiTimestamp(entry.Timestamp, entry.Message.Timestamp),
								Model:    model,
								Input:    inTok,
								Output:   outTok,
								CW5:      cw5,
								CW1:      cw1,
								CR:       cr,
								CostHint: costHint,
								Trigger:  trig.next(true),
								Tools:    tools,
								Error:    entry.Message.ErrorMessage,
							})
							trig.afterCall(tools, errored)
						} else {
							trig.afterNoUsage(tools)
						}
					}
				}
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				break
			}
			return rerr
		}
	}
	return nil
}

func extractPiMessageText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		for _, p := range parts {
			if p.Type == "text" && strings.TrimSpace(p.Text) != "" {
				return strings.TrimSpace(p.Text)
			}
		}
	}
	return ""
}
