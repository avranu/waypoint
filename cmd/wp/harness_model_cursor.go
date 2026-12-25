package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"git.jmann.me/claude/waypoint/internal/harness"
)

// Cursor's hooks name the model without its effort ("grok-4.7"); the chat's own
// database has both ("grok-4.7-medium"), for a sub-agent's chat as well.

// cursorChatOfSession is the database of a Cursor CLI chat: chats/<the folder's
// hash>/<session>/store.db. The editor keeps its chats elsewhere.
func cursorChatOfSession(sessionID string) string {
	home, _ := harnessHomeFn()
	dir := harness.CursorConfigDir(home, os.Getenv)
	if dir == "" || sessionID == "" || sessionID != harness.SanitizeSessionID(sessionID) {
		return ""
	}
	chats, err := os.ReadDir(filepath.Join(dir, "chats"))
	if err != nil {
		return ""
	}
	for _, d := range chats {
		p := filepath.Join(dir, "chats", d.Name(), sessionID, "store.db")
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
			return p
		}
	}
	return ""
}

// cursorChatModel is the model of the chat's latest answer that names one. A
// blob is a message as JSON, or the chat's state: a list of the hashes of its
// messages, then the answer being written, as JSON. Other blobs hold text the
// model or a tool wrote, which could name any model.
func cursorChatModel(dbPath string) string {
	esc := strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(filepath.ToSlash(dbPath))
	db, err := sql.Open("sqlite", "file:"+esc+"?mode=ro&_pragma=busy_timeout(200)&_pragma=query_only(1)")
	if err != nil {
		return ""
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT data FROM blobs WHERE instr(data, CAST('"modelName"' AS BLOB))
		AND (substr(data, 1, 1) = CAST('{' AS BLOB) OR substr(data, 1, 2) = x'0a20') ORDER BY rowid DESC LIMIT 20`)
	if err != nil {
		return ""
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var data []byte
		if rows.Scan(&data) != nil {
			return ""
		}
		if m := cursorMessageModel(data); m != "" {
			return m
		}
	}
	return ""
}

// cursorMessageModel is the model named by the answer in a blob, or "".
func cursorMessageModel(blob []byte) string {
	type options struct {
		Cursor struct {
			ModelName string `json:"modelName"`
		} `json:"cursor"`
	}
	for {
		i := bytes.Index(blob, []byte(`{"`))
		if i < 0 {
			return ""
		}
		var msg struct {
			Role    string          `json:"role"`
			Options options         `json:"providerOptions"`
			Content json.RawMessage `json:"content"`
		}
		if json.NewDecoder(bytes.NewReader(blob[i:])).Decode(&msg) != nil || msg.Role == "" {
			blob = blob[i+2:]
			continue
		}
		var parts []struct {
			Options options `json:"providerOptions"`
		}
		if msg.Role != "assistant" || json.Unmarshal(msg.Content, &parts) != nil {
			return ""
		}
		model := msg.Options.Cursor.ModelName
		for _, p := range parts {
			model = cmpStr(p.Options.Cursor.ModelName, model)
		}
		return model
	}
}
