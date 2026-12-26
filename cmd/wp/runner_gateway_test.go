//go:build !windows

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// unpack lists a packed checkout: each file's name, mode and content.
func unpack(t *testing.T, packed []byte) map[string]string {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for tr := tar.NewReader(zr); ; {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		if h.Typeflag != tar.TypeReg {
			t.Errorf("%s isn't a regular file (%c)", h.Name, h.Typeflag)
		}
		out[h.Name] = os.FileMode(h.Mode).String() + " " + string(body)
	}
}

func TestPackCheckout(t *testing.T) {
	work := t.TempDir()
	write := func(name, body string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("a.txt", "one\n", 0o600)
	write("cmd/run.sh", "#!/bin/sh\n", 0o700)
	write(".git/config", "[remote]\n\turl = https://token@git.example/me/app.git\n", 0o600)
	write("vendor/mod/.git", "gitdir: ../../.git/modules/mod\n", 0o600)
	write("vendor/mod/m.go", "package mod\n", 0o600)
	write(".waypoint-audit/change.diff", "+new\n", 0o600)
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("a key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(work, "linked-dir")); err != nil {
		t.Fatal(err)
	}
	big, err := os.Create(filepath.Join(work, "data.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if err := big.Truncate(gatewayFileFallback + 1); err != nil {
		t.Fatal(err)
	}
	_ = big.Close()

	var buf bytes.Buffer
	opt := packOptions{ArchiveMax: gatewayArchiveFallback, FileMax: gatewayFileFallback}
	res, err := packCheckout(work, &buf, opt)
	if err != nil {
		t.Fatal(err)
	}
	files, left := res.Files, res.Left
	got := unpack(t, buf.Bytes())
	want := map[string]string{
		"a.txt": "-rw-r--r-- one\n", "cmd/run.sh": "-rwxr-xr-x #!/bin/sh\n", "vendor/mod/m.go": "-rw-r--r-- package mod\n",
		".waypoint-audit/change.diff": "-rw-r--r-- +new\n",
	}
	if files != len(want) || len(got) != len(want)+1 || len(left) != 1 || left[0].Path != "data.bin" || left[0].Reason != "binary" {
		t.Errorf("packed %d files (%d in the archive), left %v", files, len(got), left)
	}
	for name, body := range want {
		if got[name] != body {
			t.Errorf("%s = %q, want %q", name, got[name], body)
		}
	}
	// What was left out is listed, in the archive only.
	if list := got[".waypoint-audit/left-out.txt"]; !strings.Contains(list, "not a finding") || !strings.HasSuffix(list, fmt.Sprintf("data.bin\t%d\tbinary\n", gatewayFileFallback+1)) {
		t.Errorf("the list of what's left out: %q", list)
	}
	if _, err := os.Stat(filepath.Join(work, ".waypoint-audit/left-out.txt")); err == nil {
		t.Error("the list was written into the checkout")
	}

	noise := make([]byte, 64<<10)
	for i := range noise {
		noise[i] = byte(i*7 + i>>8*13 + i>>3)
	}
	write("noise.bin", string(noise), 0o600)
	if _, err := packCheckout(work, io.Discard, packOptions{ArchiveMax: 300, FileMax: gatewayFileFallback}); !errors.Is(err, errArchiveTooLarge) {
		t.Errorf("past the limit: %v", err)
	}
	if _, err := packCheckout(filepath.Join(work, "missing"), io.Discard, packOptions{ArchiveMax: 300, FileMax: gatewayFileFallback}); err == nil || errors.Is(err, errArchiveTooLarge) {
		t.Errorf("no checkout: %v", err)
	}
}

// fakeRelay is Waypoint's side of a job's gateway task: what each upload
// and each question is answered with, in turn (the last answer stays).
type fakeRelay struct {
	mu      sync.Mutex
	starts  []any
	polls   []any
	prompts []string
	packed  [][]byte
	asked   int
	cancels int
}

func (f *fakeRelay) next(list *[]any) any {
	if len(*list) == 0 {
		return http.StatusInternalServerError
	}
	v := (*list)[0]
	if len(*list) > 1 {
		*list = (*list)[1:]
	}
	return v
}

func (f *fakeRelay) serve(t *testing.T) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var answer any
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/runner/jobs/7/gateway":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Errorf("the upload isn't a form: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			file, head, err := r.FormFile("repo")
			if err != nil {
				t.Errorf("the upload has no repo: %v", err)
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			packed, _ := io.ReadAll(file)
			if head.Filename != "repo.tar.gz" || head.Header.Get("Content-Type") != "application/gzip" || r.Header.Get("Authorization") != "Bearer wp_test" {
				t.Errorf("upload = %q %q as %q", head.Filename, head.Header.Get("Content-Type"), r.Header.Get("Authorization"))
			}
			f.prompts, f.packed = append(f.prompts, r.FormValue("prompt")), append(f.packed, packed)
			answer = f.next(&f.starts)
		case "GET /api/v1/runner/jobs/7/gateway":
			f.asked++
			answer = f.next(&f.polls)
		case "POST /api/v1/runner/jobs/7/gateway/cancel":
			f.cancels++
			w.WriteHeader(http.StatusNoContent)
			return
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if status, ok := answer.(int); ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"the relay says no"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("WAYPOINT_SERVER", srv.URL)
	t.Setenv("WAYPOINT_TOKEN", "wp_test")
	t.Setenv("WAYPOINT_CONFIG_DIR", t.TempDir())
}

func (f *fakeRelay) counts() (uploads, asked, cancels int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.prompts), f.asked, f.cancels
}

func quickGatewayPolls(t *testing.T) {
	t.Helper()
	old := gatewayPollEvery
	gatewayPollEvery = 5 * time.Millisecond
	t.Cleanup(func() { gatewayPollEvery = old })
}

// The whole job: the checkout is made as for any audit, packed without
// git's directory and handed to Waypoint with the prompt; the runner waits
// out a busy gateway and a queued task, and reports the answer as a CLI's
// audit would, with the model that ran it.
func TestGatewayAuditJob(t *testing.T) {
	quickGatewayPolls(t)
	remote := newGitRepo(t)
	p := newTestProc(t)
	findings := json.RawMessage(`{"summary":"Read it.","findings":[{"title":"Merge reads a nil map"}]}`)
	relay := &fakeRelay{
		starts: []any{
			gatewayTaskView{Status: "refused", ErrorKind: "queue_full", Error: "2 tasks are waiting", RetryAfter: 1},
			gatewayTaskView{ID: "task_1", Status: "queued"},
		},
		polls: []any{
			gatewayTaskView{ID: "task_1", Status: "queued"},
			http.StatusBadGateway,
			gatewayTaskView{ID: "task_1", Status: "unknown", ErrorKind: "unreachable", RetryAfter: 30},
			gatewayTaskView{ID: "task_1", Status: "running"},
			gatewayTaskView{ID: "task_1", Status: "succeeded", Model: "deepseek/deepseek-v4.1-flash", Text: "(as JSON)", JSON: findings, InputTokens: 9000, OutputTokens: 700, CostUSD: 0.002},
		},
	}
	relay.serve(t)
	run := newRun(time.Minute)
	o := p.execAgent(context.Background(), run, "audit", agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit this checkout.", Repo: remote, Base: "main", ReadOnly: true, JSONSchema: `{"type":"object"}`})
	if o.State != "done" {
		t.Fatalf("outcome = %+v\n%s", o, run.out.text())
	}
	res, _ := o.Result.(map[string]any)
	raw, _ := json.Marshal(res)
	var got struct {
		CLI, Model, Answer, Base string
		Task                     string `json:"gateway_task"`
		Structured               struct {
			Findings []struct{ Title string }
		}
		Tokens struct {
			Input, Output int64
			CostUSD       float64 `json:"cost_usd"`
		}
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.CLI != gatewayCLI || got.Model != "deepseek/deepseek-v4.1-flash" || got.Task != "task_1" || got.Answer != "(as JSON)" || len(got.Base) != 40 ||
		len(got.Structured.Findings) != 1 || got.Tokens.Input != 9000 || got.Tokens.Output != 700 || res["gateway_error"] != nil {
		t.Errorf("result = %s", raw)
	}
	uploads, asked, cancels := relay.counts()
	if uploads != 2 || asked != 5 || cancels != 0 || relay.prompts[1] != "Audit this checkout." || !bytes.Equal(relay.packed[0], relay.packed[1]) {
		t.Errorf("%d uploads, %d questions, %d cancels; prompts %q", uploads, asked, cancels, relay.prompts)
	}
	files := unpack(t, relay.packed[1])
	if files["a.txt"] != "-rw-r--r-- one\n" || files["src/b.txt"] == "" {
		t.Errorf("the checkout as packed: %v", files)
	}
	for name := range files {
		if strings.HasPrefix(name, ".git/") {
			t.Fatalf("git's directory went along: %s", name)
		}
	}
	for _, want := range []string{"Packed the checkout for the gateway", "The gateway is busy (queue_full)", "took the audit as task task_1", "Task task_1 is running", "deepseek/deepseek-v4.1-flash answered"} {
		if !strings.Contains(run.out.text(), want) {
			t.Errorf("the log lacks %q:\n%s", want, run.out.text())
		}
	}
}

// How a task that doesn't answer ends the job: the gateway's kind goes in
// the result, where Waypoint reads what the audit's chain does next.
func TestGatewayAuditJobFailures(t *testing.T) {
	quickGatewayPolls(t)
	exec := func(t *testing.T, relay *fakeRelay, ctx context.Context, timeout time.Duration) (outcome, map[string]any, *jobRun) {
		t.Helper()
		relay.serve(t)
		work := t.TempDir()
		if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("one\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		run := newRun(timeout)
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		p := newTestProc(t)
		if err := os.MkdirAll(p.cacheDir(), 0o750); err != nil {
			t.Fatal(err)
		}
		o := p.execGatewayAudit(ctx, run, agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it."}, work, nil, map[string]any{"cli": gatewayCLI})
		res, _ := o.Result.(map[string]any)
		return o, res, run
	}
	taken := gatewayTaskView{ID: "task_1", Status: "queued"}

	for name, c := range map[string]struct {
		relay            *fakeRelay
		kind, says       string
		uploads, cancels int
	}{
		"refused for good": {&fakeRelay{starts: []any{gatewayTaskView{Status: "refused", ErrorKind: "not_found", Error: "no model named audit"}}}, "not_found", "no model named audit", 1, 0},
		"spent":            {&fakeRelay{starts: []any{gatewayTaskView{Status: "refused", ErrorKind: "quota", Error: "the allowance is spent"}}}, "quota", "allowance", 1, 0},
		"a wait past the job's patience": {&fakeRelay{starts: []any{gatewayTaskView{Status: "refused", ErrorKind: "rate_limit", RetryAfter: int(gatewayAdmitWait/time.Second) + 1}}},
			"rate_limit", "didn't take the audit", 1, 0},
		"Waypoint refuses": {&fakeRelay{starts: []any{http.StatusBadRequest}}, "refused", "Waypoint didn't take", 1, 0},
		"Waypoint is away": {&fakeRelay{starts: []any{http.StatusBadGateway}}, "unreachable", "Waypoint didn't take", 1, 0},
		"failed there": {&fakeRelay{starts: []any{taken}, polls: []any{gatewayTaskView{ID: "task_1", Status: "failed", Model: "cerebras/gpt-oss-120b", ErrorKind: "invalid_output", Error: "not the schema", Text: "I found nothing."}}},
			"invalid_output", "not the schema", 1, 0},
		"cancelled there": {&fakeRelay{starts: []any{taken}, polls: []any{gatewayTaskView{ID: "task_1", Status: "cancelled"}}}, "server", "was cancelled there", 1, 0},
		"restarted under it, again and again": {&fakeRelay{starts: []any{taken}, polls: []any{gatewayTaskView{ID: "task_1", Status: "failed", ErrorKind: "interrupted", Error: "the gateway restarted"}}},
			"interrupted", "restarted", 1 + gatewayResends, 0},
		"more findings than a result holds": {&fakeRelay{starts: []any{taken}, polls: []any{gatewayTaskView{ID: "task_1", Status: "succeeded", Model: "m/x",
			JSON: json.RawMessage(`{"summary":"` + strings.Repeat("x", gatewayJSONMax) + `"}`)}}}, "output_limit", "more than a job's result holds", 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			o, res, run := exec(t, c.relay, context.Background(), time.Minute)
			if o.State != "failed" || res["gateway_error"] != c.kind || !strings.Contains(o.Error, c.says) || res["cli"] != gatewayCLI {
				t.Errorf("outcome = %s %q, result %v\n%s", o.State, o.Error, res, run.out.text())
			}
			if uploads, _, cancels := c.relay.counts(); uploads != c.uploads || cancels != c.cancels {
				t.Errorf("%d uploads, %d cancels", uploads, cancels)
			}
		})
	}
	t.Run("the answer is kept", func(t *testing.T) {
		_, res, _ := exec(t, &fakeRelay{starts: []any{taken}, polls: []any{gatewayTaskView{ID: "task_1", Status: "failed", Model: "cerebras/gpt-oss-120b", ErrorKind: "invalid_output", Text: "I found nothing."}}},
			context.Background(), time.Minute)
		if res["answer"] != "I found nothing." || res["model"] != "cerebras/gpt-oss-120b" || res["gateway_task"] != "task_1" {
			t.Errorf("result = %v", res)
		}
	})
	t.Run("a task interrupted once is sent again", func(t *testing.T) {
		relay := &fakeRelay{starts: []any{taken, gatewayTaskView{ID: "task_2", Status: "running"}},
			polls: []any{gatewayTaskView{ID: "task_1", Status: "failed", ErrorKind: "interrupted"}, gatewayTaskView{ID: "task_2", Status: "succeeded", Model: "m/x", Text: "Nothing found."}}}
		o, res, run := exec(t, relay, context.Background(), time.Minute)
		if o.State != "done" || res["gateway_task"] != "task_2" || res["structured"] != nil || !strings.Contains(run.out.text(), "sending the audit again") {
			t.Errorf("outcome = %+v\n%s", o, run.out.text())
		}
	})
	t.Run("out of time", func(t *testing.T) {
		relay := &fakeRelay{starts: []any{taken}, polls: []any{gatewayTaskView{ID: "task_1", Status: "running"}}}
		o, res, _ := exec(t, relay, context.Background(), 300*time.Millisecond)
		if _, _, cancels := relay.counts(); o.State != "failed" || res["gateway_error"] != "timeout" || res["gateway_task"] != "task_1" || cancels != 1 || !strings.Contains(o.Error, "timed out") {
			t.Errorf("outcome = %+v (%d cancels)", o, cancels)
		}
	})
	t.Run("stopped", func(t *testing.T) {
		relay := &fakeRelay{starts: []any{taken}, polls: []any{gatewayTaskView{ID: "task_1", Status: "running"}}}
		ctx, stop := context.WithCancel(context.Background())
		time.AfterFunc(200*time.Millisecond, stop)
		o, _, _ := exec(t, relay, ctx, time.Minute)
		if _, _, cancels := relay.counts(); o.State != "cancelled" || cancels != 1 {
			t.Errorf("outcome = %+v (%d cancels)", o, cancels)
		}
	})
	t.Run("Waypoint forgot the task", func(t *testing.T) {
		relay := &fakeRelay{starts: []any{taken}, polls: []any{http.StatusNotFound}}
		o, _, _ := exec(t, relay, context.Background(), time.Minute)
		if o.State != "failed" || !strings.Contains(o.Error, "no longer knows") {
			t.Errorf("outcome = %+v", o)
		}
	})
}

// noise is n bytes that gzip can't shrink and git takes for text: random,
// none of them NUL.
func noise(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	for i := range b {
		if b[i] == 0 {
			b[i] = 1
		}
	}
	return string(b)
}

// leftList reads the packed archive's list of what was left out: path to reason.
func leftList(t *testing.T, packed []byte) map[string]string {
	t.Helper()
	list, ok := unpack(t, packed)[".waypoint-audit/left-out.txt"]
	if !ok {
		return nil
	}
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(strings.TrimPrefix(list, "-rw-r--r-- ")), "\n") {
		if f := strings.Split(line, "\t"); len(f) == 3 {
			out[f[0]] = f[2]
		}
	}
	return out
}

func TestPackCheckoutLeavesOutWhatItIsAskedTo(t *testing.T) {
	work := t.TempDir()
	write := func(name, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("code.go", "package x\n")
	write("model.npz", "PK\x00\x01binary")
	write("late-nul.dat", strings.Repeat("a", 7999)+"\x00")
	write("after-8000.dat", strings.Repeat("a", 8000)+"\x00") // git looks at the first 8000 bytes only
	write("big.txt", strings.Repeat("a", 20000))
	write("gen/out.txt", "generated")
	write(".waypoint-audit/change.diff", "diff --git a/big.txt b/big.txt\n")
	var buf bytes.Buffer
	res, err := packCheckout(work, &buf, packOptions{ArchiveMax: 1 << 20, FileMax: 10000, Over: 100,
		Out:  func(p string) bool { return strings.HasPrefix(p, "gen/") },
		Keep: func(p string) bool { return p == "big.txt" || strings.HasPrefix(p, ".waypoint-audit/") }})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"model.npz": "binary", "late-nul.dat": "binary", "big.txt": "large", "gen/out.txt": "out of scope", "after-8000.dat": "over 100 B"}
	got := leftList(t, buf.Bytes())
	for name, reason := range want {
		if got[name] != reason {
			t.Errorf("%s left out as %q, want %q (%v)", name, got[name], reason, got)
		}
	}
	if len(got) != len(want) || res.Files != 2 || res.leftOutText() == "" {
		t.Errorf("left out %v; %d files packed", got, res.Files)
	}
	packed := unpack(t, buf.Bytes())
	if packed["code.go"] == "" || packed[".waypoint-audit/change.diff"] == "" {
		t.Errorf("packed %v", packed)
	}
}

func TestLeftOutText(t *testing.T) {
	for name, c := range map[string]struct {
		left []leftOut
		want string
	}{
		"nothing":    {nil, ""},
		"one binary": {[]leftOut{{"a.npz", 1 << 20, "binary"}}, "1 binary file (1 MiB)"},
		"two kinds": {[]leftOut{{"a", 3 << 19, "binary"}, {"b", 1 << 19, "binary"}, {"c", 3 << 20, "over 256 KiB"}, {"d", 1 << 20, "over 256 KiB"}},
			"2 binary files (2 MiB), 2 files over 256 KiB (4 MiB)"},
		"scope and large": {[]leftOut{{"a", 6 << 20, "large"}, {"b", 100 << 10, "out of scope"}}, "1 file over the gateway's per-file limit (6 MiB), 1 file out of scope (100 KiB)"},
		"three large":     {[]leftOut{{"a", 6 << 20, "large"}, {"b", 6 << 20, "large"}, {"c", 6 << 20, "large"}}, "3 files over the gateway's per-file limit (18 MiB)"},
	} {
		if got := (packResult{Left: c.left}).leftOutText(); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// The change's files are the ones git lists, not names read back out of the
// diff: a rename into a path with " b/" in it stays, an untouched file a
// split header would name doesn't, and diff.noprefix in the runner's git
// config (no a/ and b/ in the headers) changes nothing.
func TestPackForGatewayKeepsWhatGitLists(t *testing.T) {
	for name, cfg := range map[string]string{"plain": "", "noprefix": "[diff]\n\tnoprefix = true\n"} {
		t.Run(name, func(t *testing.T) {
			conf := filepath.Join(t.TempDir(), "gitconfig")
			if err := os.WriteFile(conf, []byte("[user]\n\tname = T\n\temail = t@example.test\n"+cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GIT_CONFIG_GLOBAL", conf)
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			work := t.TempDir()
			write := func(p string) {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(work, p)), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(work, p), []byte(noise(t, 100<<10)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			gitOut(t, work, "init", "-q", "-b", "main")
			for _, f := range []string{"old.go", "mod.go", "new.go"} {
				write(f)
			}
			gitOut(t, work, "add", "-A")
			gitOut(t, work, "commit", "-q", "-m", "one")
			from := gitOut(t, work, "rev-parse", "HEAD")
			if err := os.Mkdir(filepath.Join(work, "dir b"), 0o750); err != nil {
				t.Fatal(err)
			}
			gitOut(t, work, "mv", "old.go", "dir b/new.go") // diff --git a/old.go b/dir b/new.go
			f, err := os.OpenFile(filepath.Join(work, "mod.go"), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = f.WriteString("// one more line\n")
			_ = f.Close()
			gitOut(t, work, "add", "-A")
			gitOut(t, work, "commit", "-q", "-m", "two")
			p, run := newTestProc(t), newRun(time.Minute)
			r := &auditRange{from: from, to: gitOut(t, work, "rev-parse", "HEAD")}
			if _, err := p.auditDiff(context.Background(), work, r, 1<<20); err != nil {
				t.Fatal(err)
			}
			archive, err := os.CreateTemp(t.TempDir(), "pack")
			if err != nil {
				t.Fatal(err)
			}
			defer archive.Close()
			// Room for two of the three 100 KiB files: the 64 KiB pass leaves
			// out all but the change's.
			res, _, err := p.packForGateway(context.Background(), run, agentJob{}, work, r.files, archive, 250<<10, 5<<20)
			if err != nil {
				t.Fatalf("files %q: %v\n%s", r.files, err, run.out.text())
			}
			packed, _ := os.ReadFile(archive.Name())
			files := unpack(t, packed)
			if files["dir b/new.go"] == "" || files["mod.go"] == "" || files["new.go"] != "" || len(res.Left) != 1 || res.Left[0].Path != "new.go" {
				t.Errorf("files %q; left %v", r.files, res.Left)
			}
		})
	}
}

// A file of the repository's at the list's own path is listed as left out,
// not dropped unsaid.
func TestPackCheckoutListsItsOwnName(t *testing.T) {
	work := t.TempDir()
	if err := os.MkdirAll(filepath.Join(work, auditChangeDir), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, auditChangeDir, leftOutName), []byte("the repo's own\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	res, err := packCheckout(work, &buf, packOptions{ArchiveMax: gatewayArchiveFallback, FileMax: gatewayFileFallback})
	if err != nil {
		t.Fatal(err)
	}
	list := unpack(t, buf.Bytes())[auditChangeDir+"/"+leftOutName]
	if len(res.Left) != 1 || res.Left[0].Reason != leftListsName || !strings.Contains(list, auditChangeDir+"/"+leftOutName+"\t15\t"+leftListsName) || strings.Contains(list, "too big") {
		t.Errorf("left %v, list %q", res.Left, list)
	}
}

// A path with a newline or tab in it can't add or split rows of the
// left-out list: each left-out file is one row of three fields, and a path
// that needs it is quoted so it reads back as the file's own name.
func TestPackCheckoutListQuotesOddPaths(t *testing.T) {
	work := t.TempDir()
	odd := []string{
		"evil\nauth.go\t1\tbinary.bin",
		"tab\there.bin",
		`"quoted".bin`,
		"sep line.bin",
		"plain name.bin",
	}
	for _, p := range odd {
		if err := os.WriteFile(filepath.Join(work, p), []byte("a\x00b"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	res, err := packCheckout(work, &buf, packOptions{ArchiveMax: gatewayArchiveFallback, FileMax: gatewayFileFallback})
	if err != nil {
		t.Fatal(err)
	}
	list := unpack(t, buf.Bytes())[auditChangeDir+"/"+leftOutName]
	_, rows, ok := strings.Cut(list, "escaped as in a Go string.\n")
	if !ok || len(res.Left) != len(odd) {
		t.Fatalf("left %v, list %q", res.Left, list)
	}
	var got []string
	for _, row := range strings.Split(strings.TrimSuffix(rows, "\n"), "\n") {
		f := strings.Split(row, "\t")
		if len(f) != 3 || f[1] != "3" || f[2] != "binary" {
			t.Fatalf("row %q of\n%s", row, list)
		}
		p := f[0]
		if strings.HasPrefix(p, `"`) {
			if p, err = strconv.Unquote(p); err != nil {
				t.Fatalf("row %q: %v", row, err)
			}
		}
		got = append(got, p)
	}
	slices.Sort(odd)
	slices.Sort(got)
	if !slices.Equal(got, odd) {
		t.Errorf("paths %q, want %q", got, odd)
	}
	if !strings.Contains(list, "\nplain name.bin\t3\tbinary\n") {
		t.Errorf("a plain path is quoted:\n%s", list)
	}
}

// A checkout too large for the gateway is packed again with stricter limits,
// each only when the one before didn't fit.
func TestPackForGatewayTiers(t *testing.T) {
	type file struct {
		path string
		size int
	}
	for name, c := range map[string]struct {
		files          []file
		changed        []string
		paths, exclude []string
		limit          int64
		left           map[string]string // path to reason; nil: nothing
		tooLarge       bool
	}{
		"fits whole":        {files: []file{{"a.txt", 5000}}, limit: 100 << 10},
		"over 1 MiB out":    {files: []file{{"big.txt", 2 << 20}, {"s.txt", 300 << 10}}, limit: 400 << 10, left: map[string]string{"big.txt": "over 1 MiB"}},
		"over 256 KiB out":  {files: []file{{"x.txt", 600 << 10}, {"y.txt", 100 << 10}}, limit: 300 << 10, left: map[string]string{"x.txt": "over 256 KiB"}},
		"over 64 KiB out":   {files: []file{{"x.txt", 100 << 10}, {"y.txt", 100 << 10}, {"z.txt", 30 << 10}}, limit: 80 << 10, left: map[string]string{"x.txt": "over 64 KiB", "y.txt": "over 64 KiB"}},
		"outside the paths": {files: []file{{"src/in.txt", 100 << 10}, {"other/out.txt", 200 << 10}}, paths: []string{"src"}, limit: 150 << 10, left: map[string]string{"other/out.txt": "out of scope"}},
		"excluded":          {files: []file{{"src/in.txt", 100 << 10}, {"gen/out.txt", 200 << 10}}, exclude: []string{"gen"}, limit: 150 << 10, left: map[string]string{"gen/out.txt": "out of scope"}},
		"scope is no help":  {files: []file{{"src/a.txt", 100 << 10}, {"src/b.txt", 100 << 10}, {"src/c.txt", 30 << 10}}, paths: []string{"src"}, limit: 80 << 10, left: map[string]string{"src/a.txt": "over 64 KiB", "src/b.txt": "over 64 KiB"}},
		"the change stays":  {files: []file{{"c.txt", 600 << 10}, {"o.txt", 200 << 10}}, changed: []string{"c.txt"}, limit: 700 << 10, left: map[string]string{"o.txt": "over 64 KiB"}},
		"the change stays in scope's tier": {files: []file{{"in/c.txt", 100 << 10}, {"out/o.txt", 100 << 10}}, changed: []string{"out/o.txt"}, paths: []string{"in"}, limit: 150 << 10,
			left: map[string]string{"in/c.txt": "over 64 KiB"}},
		"still too large": {files: []file{{"c.txt", 600 << 10}}, changed: []string{"c.txt"}, limit: 300 << 10, tooLarge: true},
	} {
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			gitOut(t, work, "init", "-q")
			for _, f := range c.files {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(work, f.path)), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(work, f.path), []byte(noise(t, f.size)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			gitOut(t, work, "add", "-A")
			if err := os.MkdirAll(filepath.Join(work, ".waypoint-audit"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, ".waypoint-audit/change.diff"), []byte("+x\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			archive, err := os.CreateTemp(t.TempDir(), "pack")
			if err != nil {
				t.Fatal(err)
			}
			defer archive.Close()
			p, run := newTestProc(t), newRun(time.Minute)
			_, tier, err := p.packForGateway(context.Background(), run, agentJob{DiffPaths: c.paths, DiffExclude: c.exclude}, work, c.changed, archive, c.limit, 5<<20)
			if c.tooLarge {
				if !errors.Is(err, errArchiveTooLarge) {
					t.Fatalf("err = %v\n%s", err, run.out.text())
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v\n%s", err, run.out.text())
			}
			size, _ := archive.Seek(0, io.SeekCurrent)
			if size > c.limit {
				t.Errorf("packed %d bytes, limit %d", size, c.limit)
			}
			packed, _ := os.ReadFile(archive.Name())
			files := unpack(t, packed)
			got := leftList(t, packed)
			if len(got) != len(c.left) || (c.left == nil) != (tier == "") {
				t.Errorf("left out %v (tier %q), want %v\n%s", got, tier, c.left, run.out.text())
			}
			for path, reason := range c.left {
				if got[path] != reason || files[path] != "" {
					t.Errorf("%s: %q, in the archive: %v", path, got[path], files[path] != "")
				}
			}
			for _, f := range c.files {
				if _, out := c.left[f.path]; !out && files[f.path] == "" {
					t.Errorf("%s is missing", f.path)
				}
			}
			if files[".waypoint-audit/change.diff"] == "" {
				t.Error("the change's own copy is missing")
			}
		})
	}
}

// With no way to tell the audit's scope, only sizes tighten, and the log says so.
func TestPackForGatewayScopeUnknown(t *testing.T) {
	work := t.TempDir() // not a git repository
	for f, n := range map[string]int{"x.txt": 100 << 10, "y.txt": 30 << 10} {
		if err := os.WriteFile(filepath.Join(work, f), []byte(noise(t, n)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	archive, err := os.CreateTemp(t.TempDir(), "pack")
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	p, run := newTestProc(t), newRun(time.Minute)
	res, _, err := p.packForGateway(context.Background(), run, agentJob{DiffPaths: []string{"src"}}, work, nil, archive, 110<<10, 5<<20)
	if err != nil || len(res.Left) != 1 || res.Left[0].Reason != "over 64 KiB" || !strings.Contains(run.out.text(), "going by file sizes alone") {
		t.Errorf("%+v, %v\n%s", res, err, run.out.text())
	}
}

// The limits a job carries are the gateway's; without them the runner's own.
func TestGatewayAuditJobLimits(t *testing.T) {
	quickGatewayPolls(t)
	run := func(t *testing.T, in agentJob, files map[string]string) (outcome, *fakeRelay, *jobRun) {
		t.Helper()
		relay := &fakeRelay{starts: []any{gatewayTaskView{ID: "task_1", Status: "queued"}},
			polls: []any{gatewayTaskView{ID: "task_1", Status: "succeeded", Model: "m/x", Text: "Nothing found."}}}
		relay.serve(t)
		work := t.TempDir()
		for name, body := range files {
			if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		p := newTestProc(t)
		if err := os.MkdirAll(p.cacheDir(), 0o750); err != nil {
			t.Fatal(err)
		}
		in.CLI, in.Model, in.Prompt = gatewayCLI, "audit", "Audit it."
		r := newRun(time.Minute)
		return p.execGatewayAudit(context.Background(), r, in, work, nil, map[string]any{"cli": gatewayCLI}), relay, r
	}
	t.Run("the job's file limit", func(t *testing.T) {
		o, relay, r := run(t, agentJob{GatewayFileMax: 100 << 10}, map[string]string{"a.txt": "one\n", "b.txt": strings.Repeat("b", 100<<10+1)})
		res, _ := o.Result.(map[string]any)
		if o.State != "done" || res["left_out"] != "1 file over the gateway's per-file limit (100.0 KiB)" {
			t.Fatalf("outcome = %+v\n%s", o, r.out.text())
		}
		if got := leftList(t, relay.packed[0]); got["b.txt"] != "large" || len(got) != 1 {
			t.Errorf("left out %v", got)
		}
		if p := relay.prompts[0]; !strings.HasPrefix(p, "Audit it.") || !strings.Contains(p, ".waypoint-audit/left-out.txt") || !strings.Contains(p, "1 file over") {
			t.Errorf("prompt = %q", p)
		}
		if !strings.Contains(r.out.text(), "Left out 1 file") {
			t.Errorf("log:\n%s", r.out.text())
		}
	})
	t.Run("the fallback without them", func(t *testing.T) {
		o, relay, _ := run(t, agentJob{}, map[string]string{"a.txt": "one\n", "b.txt": strings.Repeat("b", gatewayFileFallback+1)})
		res, _ := o.Result.(map[string]any)
		if o.State != "done" || !strings.HasPrefix(fmt.Sprint(res["left_out"]), "1 file over") || leftList(t, relay.packed[0])["b.txt"] != "large" {
			t.Errorf("outcome = %+v", o)
		}
	})
	t.Run("nothing left out says nothing", func(t *testing.T) {
		o, relay, _ := run(t, agentJob{}, map[string]string{"a.txt": "one\n"})
		res, _ := o.Result.(map[string]any)
		if _, ok := res["left_out"]; ok || o.State != "done" || relay.prompts[0] != "Audit it." || leftList(t, relay.packed[0]) != nil {
			t.Errorf("outcome = %+v, prompt %q", o, relay.prompts[0])
		}
	})
	t.Run("past the job's archive limit", func(t *testing.T) {
		o, relay, _ := run(t, agentJob{GatewayArchiveMax: 20 << 10}, map[string]string{"a.txt": noise(t, 30<<10)})
		res, _ := o.Result.(map[string]any)
		if uploads, _, _ := relay.counts(); o.State != "failed" || res["gateway_error"] != "body_too_large" || !strings.Contains(o.Error, "20 KiB") || !strings.Contains(o.Error, "64 KiB") || uploads != 0 {
			t.Errorf("outcome = %+v", o)
		}
		if strings.Contains(o.Error, "paths") {
			t.Errorf("no scope, but the error speaks of one: %s", o.Error)
		}
	})
	// The failed attempt says what was left out, and, with a scope, that the
	// last pass left out what the audit's paths do.
	t.Run("too large with files left out", func(t *testing.T) {
		o, relay, _ := run(t, agentJob{GatewayArchiveMax: 20 << 10}, map[string]string{"a.txt": noise(t, 30<<10), "b.bin": "x\x00y"})
		res, _ := o.Result.(map[string]any)
		if uploads, _, _ := relay.counts(); o.State != "failed" || res["gateway_error"] != "body_too_large" || res["left_out"] != "1 binary file (3 B)" || uploads != 0 {
			t.Errorf("outcome = %+v", o)
		}
	})
	t.Run("too large with a scope", func(t *testing.T) {
		work := t.TempDir()
		gitOut(t, work, "init", "-q")
		for name, body := range map[string]string{"src/in.txt": noise(t, 30<<10), "other/out.txt": "outside\n"} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		gitOut(t, work, "add", "-A")
		p := newTestProc(t)
		if err := os.MkdirAll(p.cacheDir(), 0o750); err != nil {
			t.Fatal(err)
		}
		relay := &fakeRelay{}
		relay.serve(t)
		o := p.execGatewayAudit(context.Background(), newRun(time.Minute), agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayArchiveMax: 20 << 10, DiffPaths: []string{"src"}}, work, nil, map[string]any{})
		res, _ := o.Result.(map[string]any)
		if o.State != "failed" || res["gateway_error"] != "body_too_large" || !strings.Contains(o.Error, "outside the audit's paths") || res["left_out"] != "1 file out of scope (8 B)" {
			t.Errorf("outcome = %+v", o)
		}
	})
}

// An untracked file under the audit's paths is in scope.
func TestScopeOutCountsUntrackedFiles(t *testing.T) {
	work := t.TempDir()
	gitOut(t, work, "init", "-q")
	for _, name := range []string{"specs/tracked.md", "specs/untracked.md", "gen/tracked.go", "gen/untracked.go", "other/x.go"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, name), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitOut(t, work, "add", "specs/tracked.md", "gen/tracked.go", "other/x.go")
	p, run := newTestProc(t), newRun(time.Minute)
	out := p.scopeOut(context.Background(), run, work, agentJob{DiffPaths: []string{"specs"}, DiffExclude: []string{"gen"}})
	if out == nil {
		t.Fatalf("no scope:\n%s", run.out.text())
	}
	for path, want := range map[string]bool{"specs/tracked.md": false, "specs/untracked.md": false, "gen/tracked.go": true, "gen/untracked.go": true, "other/x.go": true} {
		if got := out(path); got != want {
			t.Errorf("out(%s) = %v, want %v", path, got, want)
		}
	}
}

// git's rule is a NUL in the first 8000 bytes: one later doesn't make a file
// binary, and with no size limit set it stays.
func TestPackCheckoutNulAfter8000Stays(t *testing.T) {
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "late.dat"), []byte(strings.Repeat("a", 8000)+"\x00tail"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	res, err := packCheckout(work, &buf, packOptions{ArchiveMax: 1 << 20, FileMax: 1 << 20})
	if err != nil || res.Files != 1 || len(res.Left) != 0 {
		t.Fatalf("%+v, %v", res, err)
	}
	if got := unpack(t, buf.Bytes()); !strings.HasSuffix(got["late.dat"], "\x00tail") {
		t.Errorf("packed %d files", len(got))
	}
}

// The list's header names the reasons that apply: size and scope only when
// the whole checkout was too big.
func TestLeftOutHeader(t *testing.T) {
	plain := leftOutHeader([]leftOut{{"a", 1, "binary"}, {"b", 1, "large"}})
	tight := leftOutHeader([]leftOut{{"a", 1, "binary"}, {"b", 1, "over 256 KiB"}, {"c", 1, "out of scope"}})
	for name, h := range map[string]string{"plain": plain, "tight": tight} {
		for _, want := range []string{"binary", "per-file limit", "Their absence is not a finding.", "path, bytes, reason, tab-separated", "escaped as in a Go string"} {
			if !strings.Contains(h, want) {
				t.Errorf("%s header lacks %q:\n%s", name, want, h)
			}
		}
		if strings.ContainsAny(h, "\u2013\u2014") || strings.Contains(h, " - ") {
			t.Errorf("%s header has a dash:\n%s", name, h)
		}
	}
	if strings.Contains(plain, "too big") || strings.Contains(plain, "audit's paths") {
		t.Errorf("plain header speaks of the fit cuts:\n%s", plain)
	}
	if !strings.Contains(tight, "too big for the gateway") || !strings.Contains(tight, "audit's paths") {
		t.Errorf("tight header:\n%s", tight)
	}
}

// WP-2101: a gateway audit wedged in queued is cancelled once it waited the
// job's GatewayQueueMax, so Waypoint can go on to a local model, an "unknown"
// answer in between not starting the wait again. A job without that bound
// (no model to go on to, or a prep trial) waits as long as it has; a running
// task is left to the gateway, which counts no tokens until an attempt ends.
func TestGatewayAuditStallCancelsPromptly(t *testing.T) {
	quickGatewayPolls(t)
	runCase := func(t *testing.T, relay *fakeRelay, queueMax int64) (outcome, map[string]any, int) {
		t.Helper()
		relay.serve(t)
		work := t.TempDir()
		if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("one\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		run := newRun(10 * time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		p := newTestProc(t)
		if err := os.MkdirAll(p.cacheDir(), 0o750); err != nil {
			t.Fatal(err)
		}
		in := agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: queueMax}
		o := p.execGatewayAudit(ctx, run, in, work, nil, map[string]any{"cli": gatewayCLI})
		res, _ := o.Result.(map[string]any)
		_, _, cancels := relay.counts()
		return o, res, cancels
	}
	// times answers view n times, then the task succeeded.
	times := func(n int, views ...gatewayTaskView) []any {
		var out []any
		for i := range n {
			out = append(out, views[i%len(views)])
		}
		return append(out, gatewayTaskView{ID: views[0].ID, Status: "succeeded"})
	}
	queued := gatewayTaskView{ID: "task_q", Status: "queued"}

	for name, polls := range map[string][]any{
		"stuck queued":                {queued},
		"queued with unknown between": times(2000, queued, gatewayTaskView{ID: "task_q", Status: "unknown"}),
	} {
		t.Run(name, func(t *testing.T) {
			o, res, cancels := runCase(t, &fakeRelay{starts: []any{queued}, polls: polls}, 1)
			if o.State != "failed" || res["gateway_error"] != "queued_too_long" || !strings.Contains(o.Error, "stayed queued") || cancels != 1 {
				t.Fatalf("outcome=%+v res=%v cancels=%d", o, res, cancels)
			}
		})
	}

	t.Run("no explicit bound still enforces default queue max", func(t *testing.T) {
		base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		relay := &fakeRelay{starts: []any{queued}, polls: []any{queued}}
		relay.serve(t)
		work := t.TempDir()
		if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("one\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		run := newRun(10 * time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		p := newTestProc(t)
		p.now = func() time.Time {
			_, asked, _ := relay.counts()
			return base.Add(time.Duration(asked) * 5 * time.Minute)
		}
		if err := os.MkdirAll(p.cacheDir(), 0o750); err != nil {
			t.Fatal(err)
		}
		o := p.execGatewayAudit(ctx, run, agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 0}, work, nil, map[string]any{"cli": gatewayCLI})
		res, _ := o.Result.(map[string]any)
		_, _, cancels := relay.counts()
		if o.State != "failed" || res["gateway_error"] != "queued_too_long" || cancels != 1 {
			t.Fatalf("expected default queue max to cancel stuck queued task: outcome=%+v res=%v cancels=%d", o, res, cancels)
		}
	})

	t.Run("running past queue bound with no tokens counted yet succeeds", func(t *testing.T) {
		running := gatewayTaskView{ID: "task_r", Status: "running"}
		o, _, cancels := runCase(t, &fakeRelay{starts: []any{running}, polls: times(300, running)}, 1)
		if o.State != "done" || cancels != 0 {
			t.Fatalf("outcome=%+v cancels=%d", o, cancels)
		}
	})
}

// WP-2743: a running gateway task is bounded by GatewayRunMax (or
// gatewayDefaultRunMax when 0) so tasks stuck in gateway cooldown/retry loops
// cancel cleanly and fail over to the next audit model instead of hanging for
// hours. Within GatewayRunMax, 0 reported tokens still completes normally
// because OpenLLMs only counts tokens when an attempt ends.
func TestGatewayAuditRunningTaskStallBound(t *testing.T) {
	quickGatewayPolls(t)
	base := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

	runWithClock := func(t *testing.T, relay *fakeRelay, in agentJob, step time.Duration) (outcome, map[string]any, int, int) {
		t.Helper()
		relay.serve(t)
		work := t.TempDir()
		if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("one\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		p := newTestProc(t)
		p.now = func() time.Time {
			_, asked, _ := relay.counts()
			return base.Add(time.Duration(asked) * step)
		}
		if err := os.MkdirAll(p.cacheDir(), 0o750); err != nil {
			t.Fatal(err)
		}
		o := p.execGatewayAudit(ctx, newRun(30*time.Second), in, work, nil, map[string]any{"cli": gatewayCLI})
		res, _ := o.Result.(map[string]any)
		_, asked, cancels := relay.counts()
		return o, res, asked, cancels
	}

	t.Run("running within GatewayRunMax with 0 tokens succeeds", func(t *testing.T) {
		running := gatewayTaskView{ID: "task_ok", Status: "running", Model: "m/slow"}
		// 4 polls 5m apart = 20m (< 25m bound), then succeeds.
		polls := []any{running, running, running, running, gatewayTaskView{ID: "task_ok", Status: "succeeded", Model: "m/slow", Text: "Clean."}}
		o, _, _, cancels := runWithClock(t, &fakeRelay{starts: []any{running}, polls: polls},
			agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1500}, 5*time.Minute)
		if o.State != "done" || cancels != 0 {
			t.Fatalf("running within GatewayRunMax must finish: outcome=%+v cancels=%d", o, cancels)
		}
	})

	t.Run("running past explicit GatewayRunMax cancels and reports gateway_stalled", func(t *testing.T) {
		running := gatewayTaskView{ID: "task_stalled", Status: "running", Model: "m/slow"}
		o, res, asked, cancels := runWithClock(t, &fakeRelay{starts: []any{running}, polls: []any{running}},
			agentJob{CLI: gatewayCLI, Model: "free", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1200}, 5*time.Minute)
		if o.State != "failed" || res["gateway_error"] != core.GatewayStalled || res["gateway_task"] != "task_stalled" || asked != 4 || cancels != 1 || !strings.Contains(o.Error, "stayed running") {
			t.Fatalf("expected gateway_stalled cancel at poll 4: outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
		}
	})

	t.Run("unknown poll between running polls does not reset runningSince", func(t *testing.T) {
		running := gatewayTaskView{ID: "task_unk", Status: "running"}
		unk := gatewayTaskView{ID: "task_unk", Status: "unknown"}
		// Start running at t=0; polls at 5m(unk), 10m(running), 15m(unk), 20m(running).
		// Must cancel on poll 4 (20m == GatewayRunMax) before reaching poll 5 (succeeded).
		// If unknown reset runningSince, poll 4 would not cancel and poll 5 would succeed.
		polls := []any{unk, running, unk, running, gatewayTaskView{ID: "task_unk", Status: "succeeded", Text: "Too late."}}
		o, res, asked, cancels := runWithClock(t, &fakeRelay{starts: []any{running}, polls: polls},
			agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1200}, 5*time.Minute)
		if o.State != "failed" || res["gateway_error"] != core.GatewayStalled || asked != 4 || cancels != 1 {
			t.Fatalf("unknown between running polls must not reset bound: outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
		}
	})

	t.Run("zero GatewayRunMax enforces default runner bound", func(t *testing.T) {
		running := gatewayTaskView{ID: "task_def", Status: "running"}
		o, res, asked, cancels := runWithClock(t, &fakeRelay{starts: []any{running}, polls: []any{running}},
			agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 0}, 10*time.Minute)
		if o.State != "failed" || res["gateway_error"] != core.GatewayStalled || asked != 3 || cancels != 1 {
			t.Fatalf("expected default run max to cancel stalled running task at poll 3: outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
		}
	})

	t.Run("queued then running measures running bound from transition", func(t *testing.T) {
		queued := gatewayTaskView{ID: "task_qr", Status: "queued"}
		running := gatewayTaskView{ID: "task_qr", Status: "running"}
		// 3 polls queued (15m < 20m queue bound), then enters running on poll 4 (t=20m).
		// With 20m run bound, polls 5..7 (running 5m, 10m, 15m) still succeed on poll 8.
		polls := []any{queued, queued, queued, running, running, running, running, gatewayTaskView{ID: "task_qr", Status: "succeeded", Text: "Clean."}}
		o, _, _, cancels := runWithClock(t, &fakeRelay{starts: []any{queued}, polls: polls},
			agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1200}, 5*time.Minute)
		if o.State != "done" || cancels != 0 {
			t.Fatalf("queued time must not eat running budget: outcome=%+v cancels=%d", o, cancels)
		}
	})

	t.Run("running flapping back to queued does not reset runningSince", func(t *testing.T) {
		queued := gatewayTaskView{ID: "task_flap", Status: "queued"}
		running := gatewayTaskView{ID: "task_flap", Status: "running"}
		// Start running at t=0; polls at 5m(queued), 10m(running), 15m(queued), 20m(running).
		// Must cancel on poll 4 (20m == GatewayRunMax) before reaching poll 5 (succeeded).
		// If queued reset runningSince, poll 4 would not cancel and poll 5 would succeed.
		polls := []any{queued, running, queued, running, gatewayTaskView{ID: "task_flap", Status: "succeeded", Text: "Too late."}}
		o, res, asked, cancels := runWithClock(t, &fakeRelay{starts: []any{running}, polls: polls},
			agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1200}, 5*time.Minute)
		if o.State != "failed" || res["gateway_error"] != core.GatewayStalled || asked != 4 || cancels != 1 {
			t.Fatalf("flapping running->queued must not reset runningSince: outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
		}
	})

	// c11701: runner clock skew relative to the Waypoint server must neither
	// falsely cancel healthy tasks (runner ahead of server) nor silently
	// drop elapsed running time (runner behind server).
	t.Run("runner clock ahead of server does not falsely cancel healthy task", func(t *testing.T) {
		// Server clock is 30 minutes behind runner's clock (base).
		srvStart := base.Add(-30 * time.Minute)
		pollView := func(offset time.Duration, status string) gatewayTaskView {
			v := gatewayTaskView{
				ID:        "task_skew_ahead",
				Status:    status,
				Model:     "m/slow",
				ServerNow: srvStart.Add(offset).UnixMilli(),
				CreatedAt: srvStart.UnixMilli(),
				RunningAt: srvStart.UnixMilli(),
			}
			if status == "succeeded" {
				v.Text = "Clean."
			}
			return v
		}
		// 3 polls at 5m, 10m, 15m (< 20m runMax), then succeeded at 20m.
		// Previously runnerNow - RunningAt was 35m on poll 1, cancelling immediately.
		polls := []any{
			pollView(5*time.Minute, "running"),
			pollView(10*time.Minute, "running"),
			pollView(15*time.Minute, "running"),
			pollView(20*time.Minute, "succeeded"),
		}
		o, _, _, cancels := runWithClock(t, &fakeRelay{starts: []any{pollView(0, "running")}, polls: polls},
			agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1200}, 5*time.Minute)
		if o.State != "done" || cancels != 0 {
			t.Fatalf("runner clock ahead of server must not falsely cancel healthy task: outcome=%+v cancels=%d", o, cancels)
		}
	})

	// Audit #5892.2: non-unreachable "unknown" (e.g. gateway status "paused")
	// must never bypass queue or running stall bounds and hang until the 4h10m
	// outer job timeout.
	t.Run("running then stuck unknown cancels at GatewayRunMax", func(t *testing.T) {
		running := gatewayTaskView{ID: "task_r_unk", Status: "running"}
		unk := gatewayTaskView{ID: "task_r_unk", Status: "unknown"}
		o, res, asked, cancels := runWithClock(t, &fakeRelay{starts: []any{running}, polls: []any{unk}},
			agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1200}, 5*time.Minute)
		if o.State != "failed" || res["gateway_error"] != core.GatewayStalled || asked != 4 || cancels != 1 {
			t.Fatalf("running then unknown must cancel as gateway_stalled at poll 4: outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
		}
	})

	t.Run("unknown from start cancels at GatewayRunMax", func(t *testing.T) {
		unk := gatewayTaskView{ID: "task_start_unk", Status: "unknown"}
		o, res, asked, cancels := runWithClock(t, &fakeRelay{starts: []any{unk}, polls: []any{unk}},
			agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1200}, 5*time.Minute)
		if o.State != "failed" || res["gateway_error"] != core.GatewayStalled || asked != 4 || cancels != 1 {
			t.Fatalf("unknown from start must cancel as gateway_stalled at poll 4: outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
		}
	})

	// Audit #5892.2 / #5892.5: a queued task returning non-unreachable "unknown"
	// polls is cancelled at GatewayQueueMax (so it can never drift past
	// queueMax+runMax and be backdated on a later running poll), while a brief
	// unknown interval inside GatewayQueueMax followed by running still gets a
	// full GatewayRunMax window.
	t.Run("queued then stuck unknown cancels at GatewayQueueMax before running", func(t *testing.T) {
		queued := gatewayTaskView{ID: "task_q_unk", Status: "queued"}
		unk := gatewayTaskView{ID: "task_q_unk", Status: "unknown"}
		// 10 polls of unknown (50m > queueMax 20m + runMax 20m), then running.
		// Must cancel at queueMax (20m, poll 4) as queued_too_long, never reaching the late running poll.
		polls := []any{unk, unk, unk, unk, unk, unk, unk, unk, unk, unk, gatewayTaskView{ID: "task_q_unk", Status: "running"}}
		o, res, asked, cancels := runWithClock(t, &fakeRelay{starts: []any{queued}, polls: polls},
			agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1200}, 5*time.Minute)
		if o.State != "failed" || res["gateway_error"] != "queued_too_long" || asked != 4 || cancels != 1 {
			t.Fatalf("queued then stuck unknown must cancel at queueMax (poll 4): outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
		}
	})

	t.Run("queued then brief unknown inside queueMax then running gets full run window", func(t *testing.T) {
		queued := gatewayTaskView{ID: "task_q_brief_unk", Status: "queued"}
		unk := gatewayTaskView{ID: "task_q_brief_unk", Status: "unknown"}
		running := gatewayTaskView{ID: "task_q_brief_unk", Status: "running"}
		// Polls 1..2 (5m, 10m): unknown (< 20m queueMax).
		// Poll 3 (15m): running (fresh run window 15m..35m).
		// Polls 4..6 (20m, 25m, 30m): running (still < 20m runMax).
		// Poll 7 (35m): succeeded!
		polls := []any{unk, unk, running, running, running, running, gatewayTaskView{ID: "task_q_brief_unk", Status: "succeeded", Text: "Clean."}}
		o, _, _, cancels := runWithClock(t, &fakeRelay{starts: []any{queued}, polls: polls},
			agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 1200, GatewayRunMax: 1200}, 5*time.Minute)
		if o.State != "done" || cancels != 0 {
			t.Fatalf("brief unknown inside queueMax then running must finish: outcome=%+v cancels=%d", o, cancels)
		}
	})

	// c11875 / Audit #5892.5: effectiveGatewayRunningSince must derive running
	// start strictly from runningSince / server RunningAt, never backdating it
	// to taskSince+queueMax or queuedSince+queueMax when a task enters running
	// past queueMax (e.g. after a brief unreachable blip).
	t.Run("task entering running after brief unreachable blip past queueMax gets full GatewayRunMax", func(t *testing.T) {
		// AuditCheck-like bounds: queueMax=5m, runMax=15m.
		// t=0: queued; t=4m: queued; t=11m (7m blip < 10m fail-fast): running (RunningAt=11m);
		// t=16m (ran 5m), t=21m (ran 10m), t=25m (ran 14m): still < 15m runMax;
		// t=26m: succeeded!
		// With created_at+queueMax backdating (5m), t=21m counted as 16m >= 15m and cancelled early.
		times := []time.Time{
			base,
			base.Add(4 * time.Minute),
			base.Add(11 * time.Minute),
			base.Add(16 * time.Minute),
			base.Add(21 * time.Minute),
			base.Add(25 * time.Minute),
			base.Add(26 * time.Minute),
		}
		mkView := func(at time.Time, status string, runAt time.Time) gatewayTaskView {
			v := gatewayTaskView{
				ID:        "task_no_backdate",
				Status:    status,
				Model:     "m/ok",
				ServerNow: at.UnixMilli(),
				CreatedAt: base.UnixMilli(),
			}
			if !runAt.IsZero() {
				v.RunningAt = runAt.UnixMilli()
			}
			if status == "succeeded" {
				v.Text = "Clean."
			}
			return v
		}
		runStart := base.Add(11 * time.Minute)
		relay := &fakeRelay{
			starts: []any{mkView(times[0], "queued", time.Time{})},
			polls: []any{
				mkView(times[1], "queued", time.Time{}),
				mkView(times[2], "running", runStart),
				mkView(times[3], "running", runStart),
				mkView(times[4], "running", runStart),
				mkView(times[5], "running", runStart),
				mkView(times[6], "succeeded", runStart),
			},
		}
		relay.serve(t)
		p := newTestProc(t)
		if err := os.MkdirAll(p.cacheDir(), 0o750); err != nil {
			t.Fatal(err)
		}
		p.now = func() time.Time {
			_, asked, _ := relay.counts()
			if asked >= len(times) {
				return times[len(times)-1]
			}
			return times[asked]
		}
		work := t.TempDir()
		if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("one\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		in := agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it.", GatewayQueueMax: 300, GatewayRunMax: 900}
		o := p.execGatewayAudit(ctx, newRun(30*time.Second), in, work, nil, map[string]any{"cli": gatewayCLI})
		_, _, cancels := relay.counts()
		if o.State != "done" || cancels != 0 {
			t.Fatalf("running clock must not backdate to taskSince+queueMax: outcome=%+v cancels=%d", o, cancels)
		}
	})
}

// gatewayMissTracker charges each unanswered poll the wall time since the
// previous poll ended (c10128), floored at one poll interval (c10130).
func TestGatewayMissTracker(t *testing.T) {
	base := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	const every = 10 * time.Second

	t.Run("slow polls flapping with successes trip the window", func(t *testing.T) {
		// c10128: each poll takes 10s on top of the 10s timer, and every third
		// poll answers, so the streak never reaches gatewayPollMinMisses. Two
		// thirds of 20 minutes unanswered is past the 12m window budget.
		m := newGatewayMissTracker(base, every)
		now := base
		for i := 1; ; i++ {
			now = now.Add(2 * every)
			if i%3 == 0 {
				m.answered(now)
				continue
			}
			if detail, tooLong := m.missed(now, "502"); tooLong {
				if !strings.Contains(detail, "cumulative") || now.Sub(base) > gatewayPollWindow {
					t.Fatalf("tripped on %q after %s, want the window's duration budget within %s", detail, now.Sub(base), gatewayPollWindow)
				}
				return
			}
			if now.Sub(base) > 2*gatewayPollWindow {
				t.Fatalf("never tripped after %s of two-thirds unreachability", now.Sub(base))
			}
		}
	})

	t.Run("a clock stepping backward charges a full interval", func(t *testing.T) {
		m := newGatewayMissTracker(base, every)
		now := base
		for range 10 {
			now = now.Add(-time.Second)
			m.missed(now, "502")
			m.answered(now)
		}
		var total time.Duration
		for _, w := range m.window {
			total += w.dur
		}
		if total != 10*every {
			t.Fatalf("window charged %s for 10 misses on a backward clock, want %s", total, 10*every)
		}
	})

	t.Run("a long gap between polls is capped", func(t *testing.T) {
		m := newGatewayMissTracker(base, every)
		m.missed(base.Add(time.Hour), "502")
		if got := m.window[0].dur; got != gatewayMissSpanMax {
			t.Fatalf("a poll an hour after the last charged %s, want %s", got, gatewayMissSpanMax)
		}
	})

	t.Run("a long pause inside a streak is capped too", func(t *testing.T) {
		// c10139: two misses, then the runner sleeps 15m; the third miss
		// after waking must charge the streak at most gatewayMissSpanMax
		// for the gap, not the 15m of wall clock since the streak began.
		m := newGatewayMissTracker(base, every)
		now := base.Add(every)
		m.missed(now, "502")
		now = now.Add(every)
		m.missed(now, "502")
		now = now.Add(15 * time.Minute)
		if detail, tooLong := m.missed(now, "502"); tooLong {
			t.Fatalf("a streak of 3 across a 15m pause tripped: %s", detail)
		}
		if want := every + gatewayMissSpanMax; m.streakDur != want {
			t.Fatalf("streak charged %s, want %s", m.streakDur, want)
		}
	})

	t.Run("a short outage passes", func(t *testing.T) {
		m := newGatewayMissTracker(base, every)
		now := base
		for range 30 {
			now = now.Add(2 * every)
			if _, tooLong := m.missed(now, "502"); tooLong {
				t.Fatalf("a %s outage tripped", now.Sub(base))
			}
		}
	})
}

// WP-2154: repeated HTTP 502s (or consecutive "unknown" answers) on
// GET /api/v1/runner/jobs/<id>/gateway must fail fast as unreachable instead
// of pinning the runner until the 4h+ timeout, while transient blips recover.
func TestGatewayAuditFailsFastOnRepeatedPoll502AndUnknown(t *testing.T) {
	quickGatewayPolls(t)
	runCase := func(t *testing.T, relay *fakeRelay, clockFn func() time.Time) (outcome, map[string]any, int, int) {
		t.Helper()
		relay.serve(t)
		work := t.TempDir()
		if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("one\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		run := newRun(time.Minute)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		p := newTestProc(t)
		p.now = clockFn
		if err := os.MkdirAll(p.cacheDir(), 0o750); err != nil {
			t.Fatal(err)
		}
		o := p.execGatewayAudit(ctx, run, agentJob{CLI: gatewayCLI, Model: "audit", Prompt: "Audit it."}, work, nil, map[string]any{"cli": gatewayCLI})
		res, _ := o.Result.(map[string]any)
		_, asked, cancels := relay.counts()
		return o, res, asked, cancels
	}
	taken := gatewayTaskView{ID: "task_502", Status: "running"}

	t.Run("repeated 502 fails fast at max misses", func(t *testing.T) {
		o, res, asked, cancels := runCase(t, &fakeRelay{starts: []any{taken}, polls: []any{http.StatusBadGateway}}, nil)
		if o.State != "failed" || res["gateway_error"] != "unreachable" || res["gateway_task"] != "task_502" || cancels != 1 || asked != gatewayPollMaxMisses {
			t.Fatalf("outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
		}
	})

	t.Run("slow 502 fails fast on duration cap", func(t *testing.T) {
		base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		relay := &fakeRelay{starts: []any{taken}, polls: []any{http.StatusBadGateway}}
		clock := func() time.Time {
			_, asked, _ := relay.counts()
			// Each 502 poll takes gatewayMissSpanMax, the longest a poll can
			// honestly take (a longer gap is the runner's, not the gateway's,
			// c10139): the streak spends gatewayPollFailAfter after its
			// first miss plus that many such polls, rounded up.
			return base.Add(time.Duration(max(asked-1, 0)) * gatewayMissSpanMax)
		}
		want := 1 + int((gatewayPollFailAfter+gatewayMissSpanMax-1)/gatewayMissSpanMax)
		o, res, asked, cancels := runCase(t, relay, clock)
		if o.State != "failed" || res["gateway_error"] != "unreachable" || cancels != 1 || asked != want || want >= gatewayPollMaxMisses {
			t.Fatalf("outcome=%+v res=%v asked=%d cancels=%d (want %d)", o, res, asked, cancels, want)
		}
	})

	t.Run("repeated unknown unreachable fails fast", func(t *testing.T) {
		unk := gatewayTaskView{ID: "task_502", Status: "unknown", ErrorKind: "unreachable", Error: "gateway 502"}
		o, res, asked, cancels := runCase(t, &fakeRelay{starts: []any{taken}, polls: []any{unk}}, nil)
		if o.State != "failed" || res["gateway_error"] != "unreachable" || cancels != 1 || asked != gatewayPollMaxMisses || !strings.Contains(o.Error, "gateway 502") {
			t.Fatalf("outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
		}
	})

	t.Run("unknown without unreachable error_kind resets consecutive 502 streak within window budget", func(t *testing.T) {
		var polls []any
		for range gatewayPollMaxMisses / 2 {
			polls = append(polls, http.StatusBadGateway)
		}
		polls = append(polls, gatewayTaskView{ID: "task_502", Status: "unknown"})
		for range gatewayPollMaxMisses / 2 {
			polls = append(polls, http.StatusBadGateway)
		}
		polls = append(polls, gatewayTaskView{ID: "task_502", Status: "succeeded", Model: "m/x", Text: "Clean."})
		o, _, _, cancels := runCase(t, &fakeRelay{starts: []any{taken}, polls: polls}, nil)
		if o.State != "done" || cancels != 0 {
			t.Fatalf("outcome=%+v cancels=%d", o, cancels)
		}
	})

	t.Run("transient 502 blip recovers on known status and succeeds", func(t *testing.T) {
		var polls []any
		for range gatewayPollMaxMisses / 2 {
			polls = append(polls, http.StatusBadGateway)
		}
		polls = append(polls, gatewayTaskView{ID: "task_502", Status: "running"})
		for range gatewayPollMaxMisses / 2 {
			polls = append(polls, gatewayTaskView{ID: "task_502", Status: "unknown", ErrorKind: "unreachable"})
		}
		polls = append(polls, gatewayTaskView{ID: "task_502", Status: "succeeded", Model: "m/x", Text: "Clean."})
		o, _, _, cancels := runCase(t, &fakeRelay{starts: []any{taken}, polls: polls}, nil)
		if o.State != "done" || cancels != 0 {
			t.Fatalf("outcome=%+v cancels=%d", o, cancels)
		}
	})

	t.Run("flapping 502s with occasional 200 fail fast on sliding window cap", func(t *testing.T) {
		var polls []any
		for range gatewayPollMaxMisses - 1 {
			polls = append(polls, http.StatusBadGateway)
		}
		polls = append(polls, gatewayTaskView{ID: "task_502", Status: "running"})
		for range gatewayPollMaxMisses - 1 {
			polls = append(polls, gatewayTaskView{ID: "task_502", Status: "unknown", ErrorKind: "unreachable"})
		}
		polls = append(polls, gatewayTaskView{ID: "task_502", Status: "succeeded", Model: "m/x", Text: "Clean."})
		o, res, asked, cancels := runCase(t, &fakeRelay{starts: []any{taken}, polls: polls}, nil)
		if o.State != "failed" || res["gateway_error"] != "unreachable" || cancels != 1 || asked != gatewayPollWindowMaxMisses+1 {
			t.Fatalf("flapping should fail fast on window cap: outcome=%+v res=%v asked=%d cancels=%d", o, res, asked, cancels)
		}
	})

	t.Run("slow flapping 502s fail fast on sliding window duration cap", func(t *testing.T) {
		base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		var polls []any
		for range 5 {
			polls = append(polls, http.StatusBadGateway, http.StatusBadGateway, gatewayTaskView{ID: "task_502", Status: "running"})
		}
		polls = append(polls, gatewayTaskView{ID: "task_502", Status: "succeeded", Model: "m/x", Text: "Clean."})
		relay := &fakeRelay{starts: []any{taken}, polls: polls}
		clock := func() time.Time {
			_, asked, _ := relay.counts()
			// Each poll advances 2m so consecutive misses stay at 2 (< 3) while
			// cumulative unreachable duration crosses gatewayPollWindowFailAfter (12m)
			// on the 6th unreachable poll (within 20m window).
			return base.Add(time.Duration(asked) * 2 * time.Minute)
		}
		o, res, _, cancels := runCase(t, relay, clock)
		if o.State != "failed" || res["gateway_error"] != "unreachable" || cancels != 1 {
			t.Fatalf("slow flapping should fail fast: outcome=%+v res=%v cancels=%d", o, res, cancels)
		}
	})

	t.Run("7-minute deploy outage recovers cleanly under 10m consecutive window", func(t *testing.T) {
		base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		var polls []any
		// 42 consecutive 502s at 10s simulated intervals = 7m (< 10m gatewayPollFailAfter, < 60 misses).
		for range 42 {
			polls = append(polls, http.StatusBadGateway)
		}
		polls = append(polls, gatewayTaskView{ID: "task_502", Status: "succeeded", Model: "m/x", Text: "Clean."})
		relay := &fakeRelay{starts: []any{taken}, polls: polls}
		clock := func() time.Time {
			_, asked, _ := relay.counts()
			return base.Add(time.Duration(asked) * 10 * time.Second)
		}
		o, _, _, cancels := runCase(t, relay, clock)
		if o.State != "done" || cancels != 0 {
			t.Fatalf("7m outage should recover cleanly: outcome=%+v cancels=%d", o, cancels)
		}
	})

	t.Run("backward clock jump does not fail a healthy task", func(t *testing.T) {
		base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
		var polls []any
		for range 10 {
			polls = append(polls, http.StatusBadGateway)
		}
		polls = append(polls, gatewayTaskView{ID: "task_502", Status: "succeeded", Model: "m/x", Text: "Clean."})
		relay := &fakeRelay{starts: []any{taken}, polls: polls}
		clock := func() time.Time {
			_, asked, _ := relay.counts()
			// Clock steps backward 1s per poll; TestGatewayMissTracker checks the
			// floor itself, this checks the poll loop still finishes cleanly.
			return base.Add(-time.Duration(asked) * time.Second)
		}
		o, _, _, cancels := runCase(t, relay, clock)
		if o.State != "done" || cancels != 0 {
			t.Fatalf("backward clock jump caused false failure: outcome=%+v cancels=%d", o, cancels)
		}
	})
}
