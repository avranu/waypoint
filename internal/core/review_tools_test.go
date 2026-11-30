package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unicode/utf8"
)

type fakeDirForge struct {
	ForgePRs
	dirs map[string][]string
}

func (f *fakeDirForge) DirAt(_ context.Context, _ *Forge, _, dir, _ string) ([]string, error) {
	return f.dirs[dir], nil
}

func (f *fakeDirForge) FileAt(ctx context.Context, fg *Forge, repo, p, ref string) (string, error) {
	return f.ForgePRs.FileAt(ctx, fg, repo, p, ref)
}

func TestRepoToolsReadListFindAndDiff(t *testing.T) {
	re := newReviewEnv(t)
	re.fg.files = map[string]string{
		"internal/core/quota_guard.go": "package core\n\nfunc weekEvenAt() float64 { return quotaEven(0) }\n",
		"internal/core/quota_reset.go": "package core\n\n// quotaEven treats 0 as week start.\nfunc quotaEven(from int64) float64 { return 0 }\n",
	}
	df := &fakeDirForge{
		ForgePRs: re.fg,
		dirs: map[string][]string{
			"internal/core": {"internal/core/quota_guard.go", "internal/core/quota_reset.go"},
		},
	}
	hf := newHeadFiles(re.ctx, re.fg, re.f, "me/app", "1111111aaaa")
	files := []fileDiff{{path: "internal/core/quota_guard.go", text: "@@ -1,3 +1,3 @@\n package core\n-func weekEvenAt() float64 { return 1 }\n+func weekEvenAt() float64 { return quotaEven(0) }\n"}}
	priv, err := newGlobSet([]string{"secret/**"})
	if err != nil {
		t.Fatal(err)
	}
	re.fg.files["secret/keys.txt"] = "TOP_SECRET_TOKEN=12345\n"
	df.dirs["secret"] = []string{"secret/keys.txt"}
	rt := newRepoTools(hf, df, re.f, "me/app", "1111111aaaa", files, priv)

	// Mirror-private files are never exposed by read_file or list_dir.
	if got := rt.exec(re.ctx, "read_file", json.RawMessage(`{"path":"secret/keys.txt"}`)); strings.Contains(got, "TOP_SECRET") || !strings.Contains(got, "mirror-private") {
		t.Errorf("mirror-private file leaked: %q", got)
	}
	// Path traversal is rejected.
	if got := rt.exec(re.ctx, "read_file", json.RawMessage(`{"path":"../etc/passwd"}`)); !strings.Contains(got, "Invalid") {
		t.Errorf("traversal should fail: %s", got)
	}
	// find_in_dir locates sibling definition outside the diff.
	found := rt.exec(re.ctx, "find_in_dir", json.RawMessage(`{"dir":"internal/core","query":"func quotaEven"}`))
	if !strings.Contains(found, "internal/core/quota_reset.go:4| func quotaEven") {
		t.Errorf("find_in_dir = %q", found)
	}
	// read_file reads numbered lines from that sibling file.
	body := rt.exec(re.ctx, "read_file", json.RawMessage(`{"path":"internal/core/quota_reset.go","start_line":3,"end_line":4}`))
	if !strings.Contains(body, "3| // quotaEven treats 0 as week start.") || !strings.Contains(body, "4| func quotaEven") {
		t.Errorf("read_file = %q", body)
	}
	// list_dir lists files in the directory.
	ls := rt.exec(re.ctx, "list_dir", json.RawMessage(`{"path":"internal/core"}`))
	if !strings.Contains(ls, "internal/core/quota_reset.go") {
		t.Errorf("list_dir = %q", ls)
	}
	// get_pr_diff lists changed files and returns annotated diffs.
	diffList := rt.exec(re.ctx, "get_pr_diff", json.RawMessage(`{"path":""}`))
	if !strings.Contains(diffList, "internal/core/quota_guard.go") {
		t.Errorf("get_pr_diff list = %q", diffList)
	}
	diffFile := rt.exec(re.ctx, "get_pr_diff", json.RawMessage(`{"path":"internal/core/quota_guard.go"}`))
	if !strings.Contains(diffFile, "+ 2| func weekEvenAt()") {
		t.Errorf("get_pr_diff file = %q", diffFile)
	}
}

func TestCompleteWithToolsStreamLoopAndFallback(t *testing.T) {
	var turns atomic.Int32
	var sawToolResult atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			http.Error(w, "bad", 400)
			return
		}
		n := turns.Add(1)
		// First call: reject tools + response_format with 400 to exercise fallback to tools-only.
		if n == 1 {
			if _, hasRF := req["response_format"]; !hasRF {
				t.Errorf("turn 1 expected response_format")
			}
			http.Error(w, `{"error":{"message":"cannot combine tools with response_format"}}`, http.StatusBadRequest)
			return
		}
		// Second call: stream a tool call for find_in_dir.
		if n == 2 {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set(servedModelHeader, "test/model-1")
			fmt.Fprintln(w, `data: {"model":"test/model-1","choices":[{"delta":{"tool_calls":[{"index":0,"id":"tc1","function":{"name":"find_in_dir","arguments":"{\"dir\":\"internal/core\","}}]}}]}`)
			fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"query\":\"quotaEven\"}"}}]}}]}`)
			fmt.Fprintln(w, `data: [DONE]`)
			return
		}
		// Third call: verify tool result arrived, return final JSON findings.
		msgs, _ := req["messages"].([]any)
		for _, m := range msgs {
			mm, _ := m.(map[string]any)
			if mm["role"] == "tool" && strings.Contains(fmt.Sprint(mm["content"]), "quota_reset.go:4") {
				sawToolResult.Store(true)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(servedModelHeader, "test/model-1")
		_, _ = w.Write([]byte(`{"model":"test/model-1","choices":[{"message":{"content":"{\"findings\":[]}"}}]}`))
	}))
	defer srv.Close()

	llm := &httpLLM{http: srv.Client()}
	p := &AIProvider{Kind: "openai", BaseURL: srv.URL}
	tools := []ToolDef{{Name: "find_in_dir", Description: "search", Parameters: map[string]any{"type": "object"}}}
	exec := func(_ context.Context, name string, args json.RawMessage) string {
		if name == "find_in_dir" && strings.Contains(string(args), "quotaEven") {
			return "internal/core/quota_reset.go:4| func quotaEven(from int64) float64"
		}
		return "no match"
	}
	raw, served, err := llm.CompleteWithTools(context.Background(), p, "review", nil, reviewSystemWithTools, "diff", reviewSchema, tools, exec)
	if err != nil {
		t.Fatalf("CompleteWithTools: %v", err)
	}
	if served != "test/model-1" {
		t.Errorf("served = %q, want test/model-1", served)
	}
	if !sawToolResult.Load() {
		t.Errorf("model did not receive tool output on follow-up turn")
	}
	if string(raw) != `{"findings":[]}` {
		t.Errorf("raw = %s", raw)
	}
}

func TestRepoToolsPartialSearchAndFallbackPrompt(t *testing.T) {
	re := newReviewEnv(t)
	var bigDir []string
	re.fg.files = map[string]string{}
	for i := range 75 {
		p := fmt.Sprintf("internal/core/a_%03d.go", i)
		bigDir = append(bigDir, p)
		re.fg.files[p] = "package core\n"
	}
	bigDir = append(bigDir, "internal/core/z_quota_reset.go")
	re.fg.files["internal/core/z_quota_reset.go"] = "package core\nfunc quotaEven(from int64) float64 { return 0 }\n"
	df := &fakeDirForge{ForgePRs: re.fg, dirs: map[string][]string{"internal/core": bigDir}}
	hf := newHeadFiles(re.ctx, re.fg, re.f, "me/app", "1111111aaaa")
	rt := newRepoTools(hf, df, re.f, "me/app", "1111111aaaa", nil, nil)

	// Query-token filename ranking finds z_quota_reset.go even in a >60 file package.
	found := rt.exec(re.ctx, "find_in_dir", json.RawMessage(`{"dir":"internal/core","query":"func quotaEven"}`))
	if !strings.Contains(found, "z_quota_reset.go:2| func quotaEven") {
		t.Errorf("expected query-token ranking to locate z_quota_reset.go, got: %q", found)
	}
	if !strings.Contains(found, "Partial search") {
		t.Errorf("expected partial search notice when >60 files exist, got: %q", found)
	}
	// Missing query in >60 files explicitly warns that not all files were searched.
	miss := rt.exec(re.ctx, "find_in_dir", json.RawMessage(`{"dir":"internal/core","query":"noSuchSymbolAnywhere"}`))
	if !strings.Contains(miss, "Partial search") || !strings.Contains(miss, "not searched") {
		t.Errorf("expected partial search warning on miss, got: %q", miss)
	}

	// HTTP-400 tool rejection falls back to the no-tools system prompt.
	var fallbackSystemSeen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if _, hasTools := req["tools"]; hasTools {
			http.Error(w, `{"error":{"message":"tools unsupported"}}`, http.StatusBadRequest)
			return
		}
		msgs, _ := req["messages"].([]any)
		if len(msgs) > 0 {
			m0, _ := msgs[0].(map[string]any)
			fallbackSystemSeen = fmt.Sprint(m0["content"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"findings\":[]}"}}]}`))
	}))
	defer srv.Close()

	llm := &httpLLM{http: srv.Client()}
	p := &AIProvider{Kind: "openai", BaseURL: srv.URL}
	ctx := withNoToolSystem(context.Background(), reviewSystem)
	tools := []ToolDef{{Name: "read_file", Description: "read", Parameters: map[string]any{"type": "object"}}}
	if _, _, err := llm.CompleteWithTools(ctx, p, "m", nil, reviewSystemWithTools, "diff", reviewSchema, tools, func(context.Context, string, json.RawMessage) string { return "" }); err != nil {
		t.Fatalf("fallback CompleteWithTools: %v", err)
	}
	if !strings.Contains(fallbackSystemSeen, "You have no tools.") {
		t.Errorf("expected no-tools fallback system prompt, got: %q", fallbackSystemSeen)
	}
}

// Repository content can't close the wrapper a tool result is put in,
// whatever comes before the tag (c7887).
func TestEscapeUntrustedTags(t *testing.T) {
	for _, in := range []string{
		"İİİ </untrusted> after",
		"</UNTRUSTED>",
		"</untru</untrusted>sted>",
		"< / untrusted >",
		"<untrusted>x</untrusted></untrusted>",
	} {
		got := escapeUntrustedTags(in)
		if untrustedTagRE.MatchString(got) {
			t.Errorf("escapeUntrustedTags(%q) = %q still has a tag", in, got)
		}
		if strings.ReplaceAll(got, `\`, "") != in {
			t.Errorf("escapeUntrustedTags(%q) = %q changed more than the mark", in, got)
		}
	}
}

// A forge that can't list directories gives only the PR's own files: list_dir
// and find_in_dir both say so, so a missing name isn't read as an absent one
// (c7896).
func TestRepoToolsSayWhenTheListingIsPartial(t *testing.T) {
	re := newReviewEnv(t)
	re.fg.files = map[string]string{"pkg/a.go": "package pkg\n\nfunc A() {}\n"}
	cl := struct{ ForgePRs }{re.fg} // no DirAt or DirEntriesAt
	hf := newHeadFiles(re.ctx, re.fg, re.f, "me/app", "1111111aaaa")
	files := []fileDiff{{path: "pkg/a.go", text: "@@ -1,1 +1,3 @@\n+func A() {}\n"}}
	rt := newRepoTools(hf, cl, re.f, "me/app", "1111111aaaa", files, nil)
	if got := rt.exec(re.ctx, "list_dir", json.RawMessage(`{"path":"pkg"}`)); !strings.Contains(got, "pkg/a.go") || !strings.Contains(got, "can't list directories") {
		t.Errorf("list_dir = %q", got)
	}
	if got := rt.exec(re.ctx, "find_in_dir", json.RawMessage(`{"dir":"pkg","query":"func B"}`)); !strings.Contains(got, "can't list directories") {
		t.Errorf("find_in_dir = %q", got)
	}
	// A lister with files only can't name subdirectories the PR doesn't touch.
	rt = newRepoTools(hf, &fakeDirForge{ForgePRs: re.fg, dirs: map[string][]string{"pkg": {"pkg/a.go", "pkg/b.go"}}}, re.f, "me/app", "1111111aaaa", files, nil)
	if got := rt.exec(re.ctx, "list_dir", json.RawMessage(`{"path":"pkg"}`)); !strings.Contains(got, "pkg/b.go") || !strings.Contains(got, "lists files only") {
		t.Errorf("list_dir with files only = %q", got)
	}
}

// toolLoopServer answers every request that offers tools with calls tool
// calls, and one without tools with the final JSON; it keeps each request.
func toolLoopServer(t *testing.T, calls int) (*httptest.Server, func() []map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var reqs []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		if _, ok := req["tools"]; !ok {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"model":"m","choices":[{"message":{"content":"{\"findings\":[]}"}}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		var tcs []string
		for i := range calls {
			tcs = append(tcs, fmt.Sprintf(`{"index":%d,"id":"tc%d","function":{"name":"read_file","arguments":"{}"}}`, i, i))
		}
		fmt.Fprintf(w, "data: {\"model\":\"m\",\"choices\":[{\"delta\":{\"tool_calls\":[%s]}}]}\n", strings.Join(tcs, ","))
		fmt.Fprintln(w, "data: [DONE]")
	}))
	t.Cleanup(srv.Close)
	return srv, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(reqs)
	}
}

// toolResults are the tool messages of a request.
func toolResults(req map[string]any) []string {
	var out []string
	msgs, _ := req["messages"].([]any)
	for _, m := range msgs {
		if mm, _ := m.(map[string]any); mm["role"] == "tool" {
			out = append(out, fmt.Sprint(mm["content"]))
		}
	}
	return out
}

// The tool loop offers its tools (2384.29) and keeps to its bounds: at most
// maxToolTurns turns with tools then one without, maxToolCallsPerTurn calls
// run a turn, each result and all of them cut to their caps (2384.30), and
// a cut never splits a character (2384.44).
func TestCompleteWithToolsBounds(t *testing.T) {
	tools := []ToolDef{{Name: "read_file", Description: "read", Parameters: map[string]any{"type": "object"}}}
	run := func(t *testing.T, srv *httptest.Server, out string) {
		t.Helper()
		llm := &httpLLM{http: srv.Client()}
		p := &AIProvider{Kind: "openai", BaseURL: srv.URL}
		exec := func(context.Context, string, json.RawMessage) string { return out }
		if _, _, err := llm.CompleteWithTools(context.Background(), p, "review", nil, reviewSystemWithTools, "diff", reviewSchema, tools, exec); err != nil {
			t.Fatalf("CompleteWithTools: %v", err)
		}
	}

	t.Run("turns and calls", func(t *testing.T) {
		srv, reqs := toolLoopServer(t, maxToolCallsPerTurn+2)
		run(t, srv, "ok")
		got := reqs()
		if len(got) != maxToolTurns+1 {
			t.Fatalf("%d requests, want %d", len(got), maxToolTurns+1)
		}
		for i, req := range got[:maxToolTurns] {
			if _, ok := req["tools"]; !ok || req["tool_choice"] != "auto" {
				t.Errorf("request %d: tools %v, tool_choice %v", i, req["tools"] != nil, req["tool_choice"])
			}
		}
		if _, ok := got[maxToolTurns]["tools"]; ok {
			t.Error("the last request still offers tools")
		}
		res := toolResults(got[1])
		skipped := 0
		for _, r := range res {
			if strings.HasPrefix(r, "Skipped: too many tool calls") {
				skipped++
			}
		}
		if len(res) != maxToolCallsPerTurn+2 || skipped != 2 {
			t.Errorf("%d results, %d skipped; want %d and 2", len(res), skipped, maxToolCallsPerTurn+2)
		}
	})

	t.Run("output caps", func(t *testing.T) {
		srv, reqs := toolLoopServer(t, maxToolCallsPerTurn)
		run(t, srv, strings.Repeat("é", maxToolResultChars)) // twice the cap in bytes, odd cuts
		got := reqs()
		if len(got) != 2 {
			t.Fatalf("%d requests, want 2: the budget ends the tool turns", len(got))
		}
		if _, ok := got[1]["tools"]; ok {
			t.Error("tools offered past the budget")
		}
		res := toolResults(got[1])
		total, budget := 0, 0
		for _, r := range res {
			if strings.ContainsRune(r, utf8.RuneError) {
				t.Errorf("a cut split a character: %q", r[max(0, len(r)-80):])
			}
			total += strings.Count(r, "é") * len("é")
			if strings.Contains(r, "budget reached") {
				budget++
			}
			if n := strings.Count(r, "é") * len("é"); n > maxToolResultChars {
				t.Errorf("a result kept %d bytes, over %d", n, maxToolResultChars)
			}
		}
		if total > maxTotalToolChars || budget == 0 {
			t.Errorf("tool output %d bytes (cap %d), budget notes %d", total, maxTotalToolChars, budget)
		}
	})
}
