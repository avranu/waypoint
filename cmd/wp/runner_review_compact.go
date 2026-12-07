package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core"
)

// transcriptCompaction is what a session's transcript says about its last
// compaction and latest context size.
type transcriptCompaction struct {
	compacted     bool
	replies       int
	contextTokens int64
}

// readCompaction reads a Claude Code transcript for its last compaction
// (a compact_boundary), the main conversation's replies since, and the context
// size carried by the latest non-synthetic assistant call. A compaction is
// followed only by its summary and command output until the next prompt, so a
// reply means the session has worked since.
func readCompaction(path string) (transcriptCompaction, error) {
	var out transcriptCompaction
	f, err := os.Open(path) // #nosec G304 -- Claude Code's own transcript of the session
	if err != nil {
		return out, err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	seen := map[string]bool{}
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, []byte(`compact_boundary`)) && !bytes.Contains(line, []byte(`"assistant"`)) {
			continue
		}
		var e struct {
			Type      string `json:"type"`
			Subtype   string `json:"subtype"`
			Sidechain bool   `json:"isSidechain"`
			Message   struct {
				ID    string `json:"id"`
				Model string `json:"model"`
				Usage struct {
					Input      int64 `json:"input_tokens"`
					CacheWrite int64 `json:"cache_creation_input_tokens"`
					CacheRead  int64 `json:"cache_read_input_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &e) != nil || e.Sidechain {
			continue
		}
		switch {
		case e.Type == "system" && e.Subtype == "compact_boundary":
			out.compacted, out.replies, out.contextTokens = true, 0, 0
			clear(seen)
		case e.Type == "assistant" && strings.HasPrefix(e.Message.Model, "<"):
		case e.Type == "assistant":
			if e.Message.ID == "" || !seen[e.Message.ID] {
				out.replies++
				seen[e.Message.ID] = e.Message.ID != ""
			}
			if ctx := e.Message.Usage.Input + e.Message.Usage.CacheWrite + e.Message.Usage.CacheRead; ctx > 0 {
				out.contextTokens = ctx
			}
		}
	}
	return out, sc.Err()
}

// reviewCompaction decides whether the review job compacts the session
// before typing its review, and says why. Context below compactMin (default
// core.DefaultReviewCompactMin) is never compacted (WP-1183).
func reviewCompaction(transcript string, serverSaysCompacted bool, compactMin, serverContextTokens int64) (compact bool, why string) {
	if compactMin <= 0 {
		compactMin = core.DefaultReviewCompactMin
	}
	small := func(tokens int64) (bool, string) {
		if tokens > 0 && tokens < compactMin {
			return true, fmt.Sprintf("its context is %dk (under %dk), so compacting wouldn't pay", tokens/1000, compactMin/1000)
		}
		return false, ""
	}
	if transcript == "" {
		if serverSaysCompacted {
			return false, "it was compacted while its review waited for the audit (no transcript here to check)"
		}
		if ok, reason := small(serverContextTokens); ok {
			return false, reason
		}
		return true, "it wasn't compacted for its review yet"
	}
	c, err := readCompaction(transcript)
	if err == nil {
		// A transcript that already shows a fresh compaction with no replies
		// since doesn't need compaction, and its reset contextTokens=0 must
		// not fall back to the server's pre-compaction size (audit 3042.11).
		if c.compacted && c.replies == 0 {
			if serverSaysCompacted {
				return false, "it was compacted while its review waited for the audit, and its transcript shows nothing since"
			}
			return false, "its transcript shows it compacted with nothing since"
		}
		if ok, reason := small(c.contextTokens); ok {
			return false, reason
		}
		if c.contextTokens == 0 {
			if ok, reason := small(serverContextTokens); ok {
				return false, reason
			}
		}
	} else if !serverSaysCompacted {
		if ok, reason := small(serverContextTokens); ok {
			return false, reason
		}
	}
	switch {
	case err != nil && serverSaysCompacted:
		return false, fmt.Sprintf("it was compacted while its review waited for the audit (its transcript couldn't be read: %v)", err)
	case err != nil:
		return true, fmt.Sprintf("it wasn't compacted for its review yet (its transcript couldn't be read: %v)", err)
	case !c.compacted:
		if serverSaysCompacted {
			return true, "Waypoint had it compacted, but its transcript shows no compaction"
		}
		return true, "it has never been compacted"
	case c.replies > 0:
		replies := fmt.Sprintf("%d %s", c.replies, pluralWord(c.replies, "reply", "replies"))
		if serverSaysCompacted {
			return true, "it was compacted while its review waited, but has worked since (" + replies + ")"
		}
		return true, "it has worked since its last compaction (" + replies + ")"
	case serverSaysCompacted:
		return false, "it was compacted while its review waited for the audit, and its transcript shows nothing since"
	default:
		return false, "its transcript shows it compacted with nothing since"
	}
}
