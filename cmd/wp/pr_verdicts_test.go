package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The verdict verbs take the same ids, whichever the person types: cNNN comment,
// 280 or #280 bot finding, 12.1 audit finding; reject and --dismiss are
// dismiss's other names (WP-2619).
func TestPRVerdictVerbsTakeEveryKindOfID(t *testing.T) {
	type call struct {
		path string
		body map[string]any
	}
	var calls []call
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		calls = append(calls, call{r.URL.Path, body})
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/review-comments/dismiss":
			_, _ = w.Write([]byte(`[{"id":"c1","verdict":"dismissed"},{"id":"c2","verdict":"dismissed"}]`))
		case "/api/v1/review-comments/fixed", "/api/v1/review-comments/ack":
			_, _ = w.Write([]byte(`[{"id":"c1","verdict":"fixed"}]`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer ts.Close()
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
	t.Setenv("WAYPOINT_SERVER", ts.URL)
	t.Setenv("WAYPOINT_TOKEN", "tok")
	t.Chdir(gitRepo(t, "git@git.example.com:robin/waypoint.git"))

	do := func(args ...string) string {
		t.Helper()
		calls = nil
		var out bytes.Buffer
		if code := run(args, &out, &out); code != 0 {
			t.Fatalf("wp %s: exit %d\n%s", strings.Join(args, " "), code, out.String())
		}
		return out.String()
	}
	ids := func(c call) string { return strings.Join(anyStrings(c.body["ids"]), ",") }

	// Several comments in one verb are one request, so they share one review.
	do("pr", "dismiss", "c1", "c2", "-m", "out of scope here")
	if len(calls) != 1 || calls[0].path != "/api/v1/review-comments/dismiss" || ids(calls[0]) != "c1,c2" || calls[0].body["note"] != "out of scope here" {
		t.Errorf("wp pr dismiss c1 c2: %+v", calls)
	}

	// reject is dismiss.
	do("pr", "reject", "c1", "-m", "not a bug")
	if len(calls) != 1 || calls[0].path != "/api/v1/review-comments/dismiss" || ids(calls[0]) != "c1" {
		t.Errorf("wp pr reject c1: %+v", calls)
	}

	// --dismiss on ack routes comments through /dismiss (same as wp pr dismiss).
	do("pr", "ack", "c1", "--dismiss", "-m", "not a bug")
	if len(calls) != 1 || calls[0].path != "/api/v1/review-comments/dismiss" || ids(calls[0]) != "c1" {
		t.Errorf("wp pr ack c1 --dismiss: %+v", calls)
	}

	// A bot's finding by its number is dismissed as a finding (which settles
	// its comment on the server), by ack's --reject or by dismiss.
	do("pr", "ack", "280", "--reject", "-m", "the caller checks it")
	if len(calls) != 1 || calls[0].path != "/api/v1/findings/280/dismiss" || calls[0].body["note"] != "the caller checks it" {
		t.Errorf("wp pr ack 280 --reject: %+v", calls)
	}
	do("pr", "dismiss", "#280", "-m", "n")
	if len(calls) != 1 || calls[0].path != "/api/v1/findings/280/dismiss" {
		t.Errorf("wp pr dismiss #280: %+v", calls)
	}

	// c12 is a comment and 280 a finding, never mixed up; both in one verb.
	do("pr", "dismiss", "c12", "280", "-m", "n")
	if len(calls) != 2 || calls[0].path != "/api/v1/review-comments/dismiss" || ids(calls[0]) != "c12" || calls[1].path != "/api/v1/findings/280/dismiss" {
		t.Errorf("wp pr dismiss c12 280: %+v", calls)
	}

	// fixed takes a finding's number and an audit finding.
	do("pr", "fixed", "280")
	if len(calls) != 1 || calls[0].path != "/api/v1/review-comments/fixed" || ids(calls[0]) != "f280" {
		t.Errorf("wp pr fixed 280: %+v", calls)
	}
	do("pr", "fixed", "12.1", "-m", "guarded")
	if len(calls) != 1 || calls[0].path != "/api/v1/audits/findings" || calls[0].body["state"] != "fixed" || !strings.Contains(ids(calls[0]), "12.1") {
		t.Errorf("wp pr fixed 12.1: %+v", calls)
	}
	do("pr", "ack", "12.1", "--fixed", "-m", "guarded")
	if len(calls) != 1 || calls[0].path != "/api/v1/audits/findings" || calls[0].body["state"] != "fixed" {
		t.Errorf("wp pr ack 12.1 --fixed: %+v", calls)
	}
	do("pr", "ack", "12.1", "--reject", "-m", "n")
	if len(calls) != 1 || calls[0].path != "/api/v1/audits/findings" || calls[0].body["state"] != "rejected" {
		t.Errorf("wp pr ack 12.1 --reject: %+v", calls)
	}
	do("pr", "fixed", "c1", "280")
	if len(calls) != 1 || calls[0].path != "/api/v1/review-comments/fixed" || ids(calls[0]) != "c1,f280" {
		t.Errorf("wp pr fixed c1 280: %+v", calls)
	}

	// Mixed ids under --json emit one valid JSON array, never concatenated documents.
	for _, argv := range [][]string{
		{"pr", "dismiss", "c1", "280", "-m", "n", "--json"},
		{"pr", "ack", "c1", "12.1", "--accept", "--json"},
		{"pr", "fixed", "c1", "12.1", "--json"},
	} {
		out := do(argv...)
		var arr []json.RawMessage
		if err := json.Unmarshal([]byte(out), &arr); err != nil || len(arr) < 2 {
			t.Errorf("wp %s: want one JSON array, got err=%v out=%q", strings.Join(argv, " "), err, out)
		}
	}
}
