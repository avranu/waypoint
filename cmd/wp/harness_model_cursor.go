package main

import (
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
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
	rows, err := db.Query(`SELECT id, data FROM blobs WHERE instr(data, CAST('"modelName"' AS BLOB))
		AND (substr(data, 1, 1) = CAST('{' AS BLOB) OR substr(data, 1, 2) = x'0a20') ORDER BY rowid DESC LIMIT 20`)
	if err != nil {
		return ""
	}
	type blobRow struct {
		id   string
		data []byte
	}
	var candidates []blobRow
	for rows.Next() {
		var r blobRow
		if rows.Scan(&r.id, &r.data) != nil {
			_ = rows.Close()
			return ""
		}
		candidates = append(candidates, r)
	}
	_ = rows.Close()
	for _, r := range candidates {
		hasBlob := func(hash []byte) bool {
			var one int
			return db.QueryRow(`SELECT 1 FROM blobs WHERE id = ? AND id != ? LIMIT 1`, hex.EncodeToString(hash), r.id).Scan(&one) == nil
		}
		if m := cursorMessageModel(r.data, hasBlob); m != "" {
			return m
		}
	}
	return ""
}

// cursorMessageModel is the model named by the assistant answer in a blob, or "".
// A Cursor store.db blob is either a standalone JSON message object (starting
// with '{') or a protobuf chat state blob starting with one or more repeated
// field-1 32-byte SHA-256 hash entries (tag 0x0a, length 0x20, 32 bytes)
// referencing existing blobs in store.db, followed by canonical protobuf fields
// carrying an inline assistant JSON message.
func cursorMessageModel(blob []byte, hasBlob func(hash []byte) bool) string {
	if len(blob) == 0 {
		return ""
	}
	if blob[0] == '{' {
		return parseCursorAssistantJSON(blob)
	}
	if len(blob) < 34 || blob[0] != 0x0a || blob[1] != 0x20 {
		return ""
	}
	rest := blob
	for len(rest) >= 34 && rest[0] == 0x0a && rest[1] == 0x20 {
		if hasBlob == nil || !hasBlob(rest[2:34]) {
			return ""
		}
		rest = rest[34:]
	}
	if len(rest) == 0 {
		return ""
	}
	return cursorProtobufModel(rest)
}

func parseCursorAssistantJSON(raw []byte) string {
	type options struct {
		Cursor struct {
			ModelName string `json:"modelName"`
		} `json:"cursor"`
	}
	var msg struct {
		Role    string          `json:"role"`
		Options options         `json:"providerOptions"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(raw, &msg) != nil || msg.Role != "assistant" {
		return ""
	}
	var parts []struct {
		Options options `json:"providerOptions"`
	}
	if json.Unmarshal(msg.Content, &parts) != nil {
		return ""
	}
	model := msg.Options.Cursor.ModelName
	for _, p := range parts {
		model = cmpStr(p.Options.Cursor.ModelName, model)
	}
	return model
}

// cursorProtobufModel walks strict protobuf wire-format fields after the
// leading hash entries and returns the assistant model from any length-delimited
// JSON message payload, rejecting malformed or trailing non-protobuf data.
func cursorProtobufModel(b []byte) string {
	model := ""
	for len(b) > 0 {
		tag, n := binary.Uvarint(b)
		if n <= 0 || tag == 0 {
			return ""
		}
		b = b[n:]
		fieldNum, wireType := tag>>3, tag&0x7
		if fieldNum == 0 {
			return ""
		}
		switch wireType {
		case 0: // varint
			_, vn := binary.Uvarint(b)
			if vn <= 0 {
				return ""
			}
			b = b[vn:]
		case 1: // 64-bit
			if len(b) < 8 {
				return ""
			}
			b = b[8:]
		case 2: // length-delimited
			l, ln := binary.Uvarint(b)
			if ln <= 0 || ln > len(b) || l > math.MaxInt {
				return ""
			}
			b = b[ln:]
			size := int(l)
			if size > len(b) {
				return ""
			}
			payload := b[:size]
			b = b[size:]
			if len(payload) > 0 && payload[0] == '{' {
				if m := parseCursorAssistantJSON(payload); m != "" {
					model = m
				}
			}
		case 5: // 32-bit
			if len(b) < 4 {
				return ""
			}
			b = b[4:]
		default:
			return ""
		}
	}
	return model
}
