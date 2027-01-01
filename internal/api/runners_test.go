package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

func rid(n int64) string { return strconv.FormatInt(n, 10) }

func TestRunnerAPI(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	mk := func(name string, admin bool) (*core.Actor, *client) {
		u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: name, Email: name + "@example.com", Password: "correct horse battery", IsAdmin: admin})
		if err != nil {
			t.Fatal(err)
		}
		a := &core.Actor{User: u}
		tok, _, err := svc.CreateToken(ctx, a, core.TokenSpec{Name: "laptop"})
		if err != nil {
			t.Fatal(err)
		}
		return a, &client{t: t, base: ts.URL, http: http.DefaultClient, token: tok}
	}
	robin, jc := mk("robin", true)
	_, bc := mk("bob", false)
	agentTok, _, _ := svc.CreateToken(ctx, robin, core.TokenSpec{Name: "claude", Agent: "anthropic/claude-code"})
	agent := &client{t: t, base: ts.URL, http: http.DefaultClient, token: agentTok}
	roTok, _, _ := svc.CreateToken(ctx, robin, core.TokenSpec{Name: "ro", ReadOnly: true})
	ro := &client{t: t, base: ts.URL, http: http.DefaultClient, token: roTok}

	reg := map[string]any{"name": "laptop", "hostname": "laptop.local", "os": "linux", "arch": "amd64", "version": "v1",
		"labels": []string{"fast"}, "allowed_dirs": []string{"/work"}, "clis": []map[string]any{{"name": "claude", "signed_in": true}}}
	var runner struct {
		ID     int64
		Online bool
		Owner  struct{ Username string }
		CLIs   []struct {
			Name     string
			SignedIn bool `json:"signed_in"`
		}
	}
	if code := jc.json("POST", "/api/v1/runner/register", reg, &runner); code != 200 || runner.ID == 0 || !runner.Online || runner.Owner.Username != "robin" || len(runner.CLIs) != 1 {
		t.Fatalf("register: %d %+v", code, runner)
	}
	var again struct{ ID int64 }
	jc.json("POST", "/api/v1/runner/register", reg, &again)
	if again.ID != runner.ID {
		t.Errorf("register twice made %d and %d", runner.ID, again.ID)
	}
	if code, _ := agent.do("POST", "/api/v1/runner/register", reg); code != 400 {
		t.Errorf("an agent token registered a runner: %d", code)
	}
	if code, _ := ro.do("POST", "/api/v1/runner/register", reg); code != 403 {
		t.Errorf("a read-only token registered a runner: %d", code)
	}
	if code, b := jc.do("POST", "/api/v1/runner/register", map[string]any{"name": "x", "colour": "red"}); code != 400 {
		t.Errorf("unknown field: %d %s", code, b)
	}

	stalled := map[string]any{"runner": runner.ID, "jobs": []map[string]any{{"session": "no-such-session", "task": "b1", "pid": 7, "command": "sleep 9999", "quiet_minutes": 30}}}
	var told struct {
		Jobs []struct{ Task, Outcome string }
	}
	if code := jc.json("POST", "/api/v1/runner/stalled-jobs", stalled, &told); code != 200 || len(told.Jobs) != 1 || !strings.HasPrefix(told.Jobs[0].Outcome, "no open Waypoint session") {
		t.Errorf("stalled jobs: %d %+v", code, told)
	}
	if code, b := bc.do("POST", "/api/v1/runner/stalled-jobs", stalled); code != 404 {
		t.Errorf("bob reported robin's runner's jobs: %d %s", code, b)
	}
	if code, b := agent.do("POST", "/api/v1/runner/stalled-jobs", stalled); code != 400 {
		t.Errorf("an agent reported stalled jobs: %d %s", code, b)
	}

	job := map[string]any{"kind": "command", "input": map[string]any{"command": "echo hi", "dir": "/work/app"}}
	if code, b := agent.do("POST", "/api/v1/runner-jobs", job); code != 403 {
		t.Errorf("an agent queued a command: %d %s", code, b)
	}
	if code, b := bc.do("POST", "/api/v1/runner-jobs", job); code != 400 || !strings.Contains(string(b), "no runner") {
		t.Errorf("bob has no runner: %d %s", code, b)
	}
	if code, b := jc.do("POST", "/api/v1/runner-jobs", map[string]any{"kind": "command", "input": map[string]any{"command": "ls", "dir": "/etc"}}); code != 400 || !strings.Contains(string(b), "allows") {
		t.Errorf("dir outside the allowed ones: %d %s", code, b)
	}
	var queued struct {
		ID      int64
		State   string
		Waiting string
		Source  string
	}
	if code := jc.json("POST", "/api/v1/runner-jobs", job, &queued); code != 200 || queued.State != "queued" || queued.Source != "manual" || queued.Waiting == "" {
		t.Fatalf("enqueue: %d %+v", code, queued)
	}

	var work struct {
		Job *struct {
			ID    int64
			Kind  string
			Input map[string]any
		}
		Cancel []int64
	}
	if code := bc.json("POST", "/api/v1/runner/poll", map[string]any{"runner": runner.ID, "wait": 0}, nil); code != 404 {
		t.Errorf("bob polled robin's runner: %d", code)
	}
	if code := jc.json("POST", "/api/v1/runner/poll", map[string]any{"runner": runner.ID, "wait": 0, "free": 1, "running": []int64{}}, &work); code != 200 || work.Job == nil || work.Job.ID != queued.ID || work.Job.Input["command"] != "echo hi" {
		t.Fatalf("poll: %d %+v", code, work)
	}
	var ack struct {
		Size   int64
		Cancel bool
	}
	jc.json("POST", "/api/v1/runner/jobs/"+rid(queued.ID)+"/log", map[string]any{"offset": 0, "text": "hi\n"}, &ack)
	if ack.Size != 3 || ack.Cancel {
		t.Errorf("log ack = %+v", ack)
	}
	if code, _ := bc.do("POST", "/api/v1/runner/jobs/"+rid(queued.ID)+"/log", map[string]any{"offset": 3, "text": "x"}); code != 404 {
		t.Errorf("bob logged to robin's job: %d", code)
	}
	var running struct {
		State   string
		Log     string
		LogSize int64 `json:"log_size"`
		Input   map[string]any
	}
	jc.json("GET", "/api/v1/runner-jobs/"+rid(queued.ID)+"?after=1", nil, &running)
	if running.State != "running" || running.Log != "i\n" || running.LogSize != 3 || running.Input["dir"] != "/work/app" {
		t.Errorf("job while running: %+v", running)
	}
	if code, b := jc.do("GET", "/api/v1/runner-jobs/"+rid(queued.ID)+"?after=abc", nil); code != 400 {
		t.Errorf("a bad ?after returned the log: %d %s", code, b)
	}
	var fin struct{ State string }
	if code := jc.json("POST", "/api/v1/runner/jobs/"+rid(queued.ID)+"/finish", map[string]any{"state": "done", "exit_code": 0, "result": map[string]any{"ok": true}}, &fin); code != 200 || fin.State != "done" {
		t.Fatalf("finish: %d %+v", code, fin)
	}
	var done struct {
		State    string
		ExitCode *int `json:"exit_code"`
		Result   map[string]any
		Log      string
	}
	jc.json("GET", "/api/v1/runner-jobs/"+rid(queued.ID)+"?log=1", nil, &done)
	if done.State != "done" || done.ExitCode == nil || *done.ExitCode != 0 || done.Result["ok"] != true || done.Log != "hi\n" {
		t.Errorf("finished job: %+v", done)
	}

	var jobs []struct{ ID int64 }
	jc.json("GET", "/api/v1/runner-jobs?runner="+rid(runner.ID)+"&state=done,failed&source=manual", nil, &jobs)
	if len(jobs) != 1 || jobs[0].ID != queued.ID {
		t.Errorf("filtered list = %+v", jobs)
	}
	bc.json("GET", "/api/v1/runner-jobs", nil, &jobs)
	if len(jobs) != 0 {
		t.Errorf("bob sees %d jobs", len(jobs))
	}
	if code, _ := bc.do("GET", "/api/v1/runner-jobs/"+rid(queued.ID), nil); code != 404 {
		t.Errorf("bob read robin's job: %d", code)
	}
	var runners []struct{ ID int64 }
	bc.json("GET", "/api/v1/runners", nil, &runners)
	if len(runners) != 0 {
		t.Errorf("bob sees %d runners", len(runners))
	}
	if code, _ := bc.do("GET", "/api/v1/runners?all=1", nil); code != 403 {
		t.Errorf("a member asked for all runners: %d", code)
	}
	jc.json("GET", "/api/v1/runners?all=1", nil, &runners)
	if len(runners) != 1 {
		t.Errorf("admin sees %d runners", len(runners))
	}

	var j2 struct{ ID int64 }
	jc.json("POST", "/api/v1/runner-jobs", job, &j2)
	jc.json("POST", "/api/v1/runner/poll", map[string]any{"runner": runner.ID, "wait": 0}, &work)
	if code := jc.json("POST", "/api/v1/runner/jobs/"+rid(j2.ID)+"/cancel", nil, nil); code != 200 {
		t.Fatalf("cancel: %d", code)
	}
	jc.json("POST", "/api/v1/runner/poll", map[string]any{"runner": runner.ID, "wait": 0}, &work)
	if len(work.Cancel) != 1 || work.Cancel[0] != j2.ID {
		t.Errorf("cancel list = %v", work.Cancel)
	}
	huge := map[string]any{"state": "done", "result": map[string]any{"pad": strings.Repeat("x", core.RunnerResultMax+10)}}
	if code, b := jc.do("POST", "/api/v1/runner/jobs/"+rid(j2.ID)+"/finish", huge); code != 400 || !strings.Contains(string(b), core.RunnerResultTooLarge) {
		t.Errorf("a result over the most: %d %s", code, b)
	}
	big := strings.Repeat("y", 1536<<10)
	if code := jc.json("POST", "/api/v1/runner/jobs/"+rid(j2.ID)+"/finish", map[string]any{"state": "done", "result": map[string]any{"pad": big}}, nil); code != 200 {
		t.Fatalf("a 1.5 MB result: %d", code)
	}
	var stored struct {
		State  string
		Result map[string]any
	}
	jc.json("GET", "/api/v1/runner-jobs/"+rid(j2.ID), nil, &stored)
	if pad, _ := stored.Result["pad"].(string); stored.State != "done" || pad != big {
		t.Errorf("the stored result is %d bytes (%s), want %d", len(pad), stored.State, len(big))
	}

	got := make(chan int64, 1)
	go func() {
		var w struct{ Job *struct{ ID int64 } }
		jc.json("POST", "/api/v1/runner/poll", map[string]any{"runner": runner.ID, "wait": 10, "free": 1}, &w)
		if w.Job != nil {
			got <- w.Job.ID
		}
	}()
	time.Sleep(200 * time.Millisecond)
	var j3 struct{ ID int64 }
	jc.json("POST", "/api/v1/runner-jobs", job, &j3)
	select {
	case id := <-got:
		if id != j3.ID {
			t.Errorf("woken with job %d, want %d", id, j3.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("held poll not woken")
	}

	if code, _ := bc.do("DELETE", "/api/v1/runners/"+rid(runner.ID), nil); code != 404 {
		t.Errorf("bob removed robin's runner: %d", code)
	}
	if code, _ := jc.do("DELETE", "/api/v1/runners/"+rid(runner.ID), nil); code != 204 {
		t.Errorf("remove: %d", code)
	}
}

// A runner job's own token (WP-418) does an agent's work and nothing a
// person decides: no tokens, runners, admin pages or answering requests.
func TestRunnerJobTokenRoutes(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: "robin", Email: "robin@example.com", Password: "correct horse battery", IsAdmin: true})
	if err != nil {
		t.Fatal(err)
	}
	robin := &core.Actor{User: u}
	r, err := svc.RegisterRunner(ctx, robin, core.RunnerRegistration{Name: "box", Hostname: "box", OS: "linux", Arch: "amd64", Version: "test",
		AllowedDirs: []string{"/work"}, CLIs: []core.RunnerCLI{{Name: "claude"}}})
	if err != nil {
		t.Fatal(err)
	}
	input := `{"cli":"claude","prompt":"hi","repo":"https://x.test/a/b.git","permission":"edit_run"}`
	if _, err := svc.EnqueueRunnerJob(ctx, robin, core.RunnerJobInput{Kind: core.JobAgent, Input: []byte(input)}); err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	w, err := svc.RunnerPoll(ctx, robin, core.RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil || w.Job == nil || w.Job.Token == "" {
		t.Fatalf("poll: %v %+v", err, w)
	}
	job := &client{t: t, base: ts.URL, http: http.DefaultClient, token: w.Job.Token}
	if code, b := job.do("GET", "/api/v1/me", nil); code != 200 {
		t.Errorf("the job's token can't say who it is: %d %s", code, b)
	}
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/v1/me/tokens"},
		{"POST", "/api/v1/me/tokens"},
		{"POST", "/api/v1/runner/poll"},
		{"POST", "/api/v1/runner-jobs"},
		{"GET", "/api/v1/admin/users"},
		{"POST", "/api/v1/requests/R-1/decide"},
	} {
		if code, b := job.do(c.method, c.path, map[string]any{}); code != 403 && code != 400 {
			t.Errorf("%s %s with a job's token: %d %s", c.method, c.path, code, b)
		}
	}
}

// The routes a runner hands an audit's checkout to the LLM gateway
// through (WP-617): a multipart upload, for the runner's own job, which
// must be an audit the gateway runs.
func TestRunnerGatewayRoutes(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	person := func(name string) *core.Actor {
		t.Helper()
		u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: name, Email: name + "@example.com", Password: "correct horse battery", IsAdmin: true})
		if err != nil {
			t.Fatal(err)
		}
		return &core.Actor{User: u}
	}
	with := func(a *core.Actor, spec core.TokenSpec) *client {
		t.Helper()
		tok, _, err := svc.CreateToken(ctx, a, spec)
		if err != nil {
			t.Fatal(err)
		}
		return &client{t: t, base: ts.URL, http: http.DefaultClient, token: tok}
	}
	robin := person("robin")
	jc, ro := with(robin, core.TokenSpec{Name: "box"}), with(robin, core.TokenSpec{Name: "ro", ReadOnly: true})
	sam := with(person("sam"), core.TokenSpec{Name: "box"})
	r, err := svc.RegisterRunner(ctx, robin, core.RunnerRegistration{Name: "box", Hostname: "box", OS: "linux", Arch: "amd64", Version: "test",
		AllowedDirs: []string{"/work"}, CLIs: []core.RunnerCLI{{Name: "claude"}}, Features: []string{core.FeatureAudit, core.FeatureGatewayAudit}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EnqueueRunnerJob(ctx, robin, core.RunnerJobInput{Kind: core.JobAgent,
		Input: []byte(`{"cli":"claude","prompt":"hi","repo":"https://x.test/a/b.git","permission":"edit_run"}`)}); err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	w, err := svc.RunnerPoll(ctx, robin, core.RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil || w.Job == nil {
		t.Fatalf("poll: %v %+v", err, w)
	}
	path := "/api/v1/runner/jobs/" + rid(w.Job.ID) + "/gateway"
	upload := func(c *client, path string, parts map[string]string) (int, string) {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		for name, v := range parts {
			if name == "repo" {
				f, _ := mw.CreateFormFile("repo", "repo.tar.gz")
				_, _ = f.Write([]byte(v))
				continue
			}
			_ = mw.WriteField(name, v)
		}
		_ = mw.Close()
		req, _ := http.NewRequest("POST", c.base+path, &body)
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := c.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	whole := map[string]string{"prompt": "Audit it.", "repo": "a packed checkout"}

	if code, b := jc.do("POST", path, map[string]any{"prompt": "Audit it."}); code != 400 || !strings.Contains(string(b), "multipart/form-data") {
		t.Errorf("a JSON body: %d %s", code, b)
	}
	if code, b := upload(jc, path, whole); code != 400 || !strings.Contains(b, "isn't an audit through the gateway") {
		t.Errorf("an agent job: %d %s", code, b)
	}
	if code, b := jc.do("GET", path, nil); code != 400 || !strings.Contains(string(b), "isn't an audit through the gateway") {
		t.Errorf("asking about it: %d %s", code, b)
	}
	if code, b := jc.do("POST", path+"/cancel", nil); code != 400 {
		t.Errorf("stopping it: %d %s", code, b)
	}
	if code, b := upload(sam, path, whole); code != 404 {
		t.Errorf("another person's job: %d %s", code, b)
	}
	if code, b := sam.do("GET", path, nil); code != 404 {
		t.Errorf("another person's job: %d %s", code, b)
	}
	// A job that isn't a gateway audit is turned away before its body is
	// read, however large.
	limit := int(svc.GatewayTaskLimits(ctx).ArchiveBytes)
	if code, b := upload(jc, path, map[string]string{"prompt": "Audit it.", "repo": strings.Repeat("x", limit+core.GatewayPromptMax+2<<20)}); code != 400 || !strings.Contains(b, "isn't an audit through the gateway") {
		t.Errorf("a body past the limit: %d %.200s", code, b)
	}
	if code, b := upload(jc, "/api/v1/runner/jobs/99999/gateway", whole); code != 404 {
		t.Errorf("no such job: %d %s", code, b)
	}
	if code, b := upload(ro, path, whole); code != 403 {
		t.Errorf("a read-only token: %d %s", code, b)
	}
	if code, b := upload(&client{t: t, base: ts.URL, http: http.DefaultClient}, path, whole); code != 401 {
		t.Errorf("no token: %d %s", code, b)
	}
}

// The body cap of the gateway route is the archive limit the job was packed
// against (its input says it), not the default: a body between the default
// 20 MiB and a raised 64 MiB is read, not cut off.
func TestRunnerGatewayBodyCapIsTheJobs(t *testing.T) {
	ts, svc, d := setupServerDB(t, nil)
	ctx := context.Background()
	u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: "robin", Email: "robin@example.com", Password: "correct horse battery", IsAdmin: true})
	if err != nil {
		t.Fatal(err)
	}
	robin := &core.Actor{User: u}
	tok, _, err := svc.CreateToken(ctx, robin, core.TokenSpec{Name: "box"})
	if err != nil {
		t.Fatal(err)
	}
	jc := &client{t: t, base: ts.URL, http: http.DefaultClient, token: tok}
	r, err := svc.RegisterRunner(ctx, robin, core.RunnerRegistration{Name: "box", Hostname: "box", OS: "linux", Arch: "amd64", Version: "test",
		AllowedDirs: []string{"/work"}, CLIs: []core.RunnerCLI{{Name: "claude"}}, Features: []string{core.FeatureAudit, core.FeatureGatewayAudit}})
	if err != nil {
		t.Fatal(err)
	}
	job, err := svc.EnqueueRunnerJob(ctx, robin, core.RunnerJobInput{Kind: core.JobAudit, Source: "audit", SourceID: 1,
		Input: []byte(`{"cli":"gateway","model":"audit","prompt":"hi","repo":"https://x.test/a/b.git"}`)})
	if err != nil {
		t.Fatal(err)
	}
	// The limits Waypoint writes into the job as it queues it are the
	// gateway's (a caller can't set them): as if it had said 64 MiB then.
	if _, err := d.W.ExecContext(ctx, `UPDATE runner_jobs SET input = json_set(input, '$.gateway_archive_max', 67108864, '$.gateway_file_max', 8388608) WHERE id = ?`, job.ID); err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	w, err := svc.RunnerPoll(ctx, robin, core.RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil || w.Job == nil {
		t.Fatalf("poll: %v %+v", err, w)
	}
	upload := func(repo int) (int, string) {
		t.Helper()
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("prompt", "Audit it.")
		if repo >= 0 {
			f, _ := mw.CreateFormFile("repo", "repo.tar.gz")
			_, _ = f.Write(bytes.Repeat([]byte("x"), repo))
		}
		_ = mw.Close()
		req, _ := http.NewRequest("POST", ts.URL+"/api/v1/runner/jobs/"+rid(w.Job.ID)+"/gateway", &body)
		req.Header.Set("Authorization", "Bearer "+jc.token)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := jc.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, b := upload(-1); code != 400 || !strings.Contains(b, "repo") {
		t.Errorf("no repo: %d %s", code, b)
	}
	// No gateway is set up here, so the task is refused: after the body was read.
	if code, b := upload(25 << 20); code != 200 || !strings.Contains(b, "no_gateway") {
		t.Errorf("a 25 MiB archive for a 64 MiB job: %d %.200s", code, b)
	}
	// Past the job's limit and the prompt's room: cut off before it is read.
	if code, b := upload(64<<20 + core.GatewayPromptMax + 2<<20); code != 400 || !strings.Contains(b, "too large") {
		t.Errorf("a body past the job's limit: %d %.200s", code, b)
	}
}

// WP-2227: POST /api/v1/runner/poll returns HTTP 404 with code "runner_removed"
// both when the runner row was deleted and when polled by another user (uniform
// response: preserves pre-change 404 runner shutdown and avoids an ID existence
// oracle, while distinguishing Waypoint removal from proxy 404s).
func TestRunnerPollRemovedReturnsCode(t *testing.T) {
	ts, svc := setup(t)
	ctx := context.Background()
	mk := func(name string, admin bool) (*core.Actor, *client) {
		u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: name, Email: name + "@example.com", Password: "correct horse battery", IsAdmin: admin})
		if err != nil {
			t.Fatal(err)
		}
		a := &core.Actor{User: u}
		tok, _, err := svc.CreateToken(ctx, a, core.TokenSpec{Name: "runner"})
		if err != nil {
			t.Fatal(err)
		}
		return a, &client{t: t, base: ts.URL, http: http.DefaultClient, token: tok}
	}
	robin, rc := mk("robin", true)
	_, bc := mk("bob", false)

	r, err := svc.RegisterRunner(ctx, robin, core.RunnerRegistration{Name: "runner1", Hostname: "runner1", OS: "linux", Arch: "amd64", Version: "test"})
	if err != nil {
		t.Fatal(err)
	}

	// Cross-user poll returns identical 404 + code "runner_removed" (no existence oracle).
	otherCode, otherRaw := bc.do("POST", "/api/v1/runner/poll", map[string]any{"runner": r.ID, "wait": 0})
	var body map[string]string
	_ = json.Unmarshal(otherRaw, &body)
	if otherCode != http.StatusNotFound || body["code"] != "runner_removed" || body["error"] != core.ErrRunnerRemoved.Error() {
		t.Fatalf("bob polling robin's runner: %d %s", otherCode, otherRaw)
	}

	// Delete the runner and poll again -> identical 404 + code "runner_removed".
	if err := svc.DeleteRunner(ctx, robin, r.ID); err != nil {
		t.Fatal(err)
	}
	delCode, delRaw := rc.do("POST", "/api/v1/runner/poll", map[string]any{"runner": r.ID, "wait": 0})
	if delCode != otherCode || string(delRaw) != string(otherRaw) {
		t.Fatalf("deleted poll (%d %s) differs from cross-user poll (%d %s)", delCode, delRaw, otherCode, otherRaw)
	}

	// Missing runner job log & finish return 404 + code "runner_job_not_found".
	for _, tc := range []struct {
		path string
		body map[string]any
	}{
		{"/api/v1/runner/jobs/999999/log", map[string]any{"offset": 0, "text": "x"}},
		{"/api/v1/runner/jobs/999999/finish", map[string]any{"state": "done"}},
	} {
		code, raw := rc.do("POST", tc.path, tc.body)
		var b map[string]string
		_ = json.Unmarshal(raw, &b)
		if code != http.StatusNotFound || b["code"] != "runner_job_not_found" || b["error"] != core.ErrRunnerJobNotFound.Error() {
			t.Fatalf("%s missing job: got %d %s, want 404 code=runner_job_not_found", tc.path, code, raw)
		}
	}
}

// TestRunnerGatewayHelperChatEndpoint verifies HTTP auth, job scoping, body
// size caps, and OpenLLMs gateway proxying on POST /api/v1/runner/jobs/{id}/gateway/chat
// without ever leaking the server's LLM gateway key (WP-2742).
func TestRunnerGatewayHelperChatEndpoint(t *testing.T) {
	const serverKey = "olm_api_test_secret_key"
	ts, svc, _ := setupServerDB(t, nil)
	ctx := context.Background()

	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+serverKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-OpenLLMs-Model", "deepseek/deepseek-v4.1-flash")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"leads\":[]}"}}],"usage":{"prompt_tokens":20,"completion_tokens":8}}`))
	}))
	defer gw.Close()
	if err := svc.EnsureLLMGateway(ctx, core.GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     serverKey,
		Extensions: core.GatewayExtensions,
	}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}

	mk := func(name string, admin bool) (*core.Actor, *client) {
		u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: name, Email: name + "@example.com", Password: "correct horse battery", IsAdmin: admin})
		if err != nil {
			t.Fatal(err)
		}
		a := &core.Actor{User: u}
		tok, _, err := svc.CreateToken(ctx, a, core.TokenSpec{Name: "runner"})
		if err != nil {
			t.Fatal(err)
		}
		return a, &client{t: t, base: ts.URL, http: http.DefaultClient, token: tok}
	}
	robin, rc := mk("robin", true)
	_, sam := mk("sam", false)
	roTok, _, err := svc.CreateToken(ctx, robin, core.TokenSpec{Name: "ro", ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	ro := &client{t: t, base: ts.URL, http: http.DefaultClient, token: roTok}

	yes := true
	r, err := svc.RegisterRunner(ctx, robin, core.RunnerRegistration{
		Name: "runner1", Hostname: "runner1", OS: "linux", Arch: "amd64", Version: "test",
		CLIs:     []core.RunnerCLI{{Name: "cursor", SignedIn: &yes}},
		Features: []string{core.FeatureAudit, core.FeatureGatewayHelpers},
	})
	if err != nil {
		t.Fatal(err)
	}
	rawIn, _ := json.Marshal(core.AgentJob{
		CLI:        "cursor",
		Model:      "grok-4.7",
		Prompt:     "Audit diff",
		Repo:       "https://x.test/a/b.git",
		ReadOnly:   true,
		Permission: core.AgentRead,
		Helpers: &core.AuditHelpers{
			CLI:           "claude",
			Model:         "haiku",
			FallbackCLI:   "opencode",
			FallbackModel: "openllms/review-verify",
			Verify:        true,
		},
	})
	job, err := svc.EnqueueRunnerJob(ctx, core.SystemActor(), core.RunnerJobInput{
		Kind:     core.JobAudit,
		OwnerID:  robin.User.ID,
		Source:   "audit",
		SourceID: 7,
		Input:    rawIn,
		Timeout:  600,
	})
	if err != nil {
		t.Fatal(err)
	}
	zero := 0.0
	w, err := svc.RunnerPoll(ctx, robin, core.RunnerPoll{Runner: r.ID, Wait: &zero})
	if err != nil || w.Job == nil || w.Job.ID != job.ID {
		t.Fatalf("poll: %v %+v", err, w)
	}

	path := "/api/v1/runner/jobs/" + rid(job.ID) + "/gateway/chat"
	validBody := map[string]any{
		"role":     "panel",
		"messages": []map[string]any{{"role": "user", "content": "audit a.go"}},
	}

	if code, b := (&client{t: t, base: ts.URL, http: http.DefaultClient}).do("POST", path, validBody); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d %s", code, b)
	}
	if code, b := ro.do("POST", path, validBody); code != http.StatusForbidden {
		t.Fatalf("read-only token: %d %s", code, b)
	}
	if code, b := sam.do("POST", path, validBody); code != http.StatusNotFound {
		t.Fatalf("other user: %d %s", code, b)
	}
	code, raw := rc.do("POST", path, validBody)
	if code != http.StatusOK {
		t.Fatalf("valid helper chat: %d %s", code, raw)
	}
	var got core.GatewayHelperChatResponse
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal response: %v (%s)", err, raw)
	}
	if got.Model != "deepseek/deepseek-v4.1-flash" || got.Content != `{"leads":[]}` || got.InputTokens != 20 || got.OutputTokens != 8 {
		t.Fatalf("got = %+v", got)
	}
	if strings.Contains(string(raw), serverKey) || strings.Contains(string(raw), gw.URL) {
		t.Fatalf("response leaked gateway secret/URL: %s", raw)
	}

	// Oversized request body is rejected.
	big := map[string]any{
		"role":     "panel",
		"messages": []map[string]any{{"role": "user", "content": strings.Repeat("x", core.GatewayHelperChatBodyMax+1024)}},
	}
	if code, b := rc.do("POST", path, big); code != http.StatusBadRequest && code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body: %d %.200s", code, b)
	}
}

// TestRunnerOpenLLMsProxyEndpoint verifies HTTP auth, streaming SSE forwarding,
// openllms_proxy flags on register/poll, and fail-closed enforcement on
// /api/v1/runner/jobs/{id}/openllms/* without ever exposing server gateway
// credentials (WP-3057).
func TestRunnerOpenLLMsProxyEndpoint(t *testing.T) {
	const serverKey = "olm_api_streaming_secret_3057"
	ts, svc, _ := setupServerDB(t, nil)
	ctx := context.Background()

	chunk2Gate := make(chan struct{})
	var abortMidStream bool
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+serverKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"code"}]}`))
			return
		}
		if abortMidStream {
			hj, ok := w.(http.Hijacker)
			if !ok {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			// Send valid chunked 200 SSE headers + first chunk, then drop TCP
			// without the terminating 0-length chunk so proxy reads io.ErrUnexpectedEOF.
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
			chunk := "data: {\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n"
			_, _ = rw.WriteString(strconv.FormatInt(int64(len(chunk)), 16) + "\r\n" + chunk + "\r\n")
			_ = rw.Flush()
			_ = conn.Close()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-OpenLLMs-Model", "deepseek/deepseek-v4.1-code")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"chunk1\"}}]}\n\n"))
		if fl != nil {
			fl.Flush()
		}
		select {
		case <-chunk2Gate:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"chunk2\"}}]}\n\ndata: [DONE]\n\n"))
		if fl != nil {
			fl.Flush()
		}
	}))
	defer gw.Close()

	mk := func(name string, admin bool) (*core.Actor, *client) {
		u, err := svc.CreateUser(ctx, core.SystemActor(), core.CreateUserInput{Username: name, Email: name + "@example.com", Password: "correct horse battery", IsAdmin: admin})
		if err != nil {
			t.Fatal(err)
		}
		a := &core.Actor{User: u}
		tok, _, err := svc.CreateToken(ctx, a, core.TokenSpec{Name: "runner"})
		if err != nil {
			t.Fatal(err)
		}
		return a, &client{t: t, base: ts.URL, http: http.DefaultClient, token: tok}
	}
	robin, rc := mk("robin", true)
	_, sam := mk("sam", false)
	roTok, _, err := svc.CreateToken(ctx, robin, core.TokenSpec{Name: "ro", ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	ro := &client{t: t, base: ts.URL, http: http.DefaultClient, token: roTok}

	// Register BEFORE configuring server gateway -> openllms_proxy is false and FeatureOpenLLMs is absent.
	regBody := map[string]any{
		"name": "runner1", "hostname": "runner1", "os": "linux", "arch": "amd64", "version": "test",
		"clis":     []map[string]any{{"name": "opencode", "signed_in": false}},
		"features": []string{core.FeatureConfine, core.FeatureOpenLLMsProxy},
	}
	code, raw := rc.do("POST", "/api/v1/runner/register", regBody)
	if code != http.StatusOK {
		t.Fatalf("register before gw: %d %s", code, raw)
	}
	var regBefore struct {
		ID            int64    `json:"id"`
		Features      []string `json:"features"`
		OpenLLMsProxy *bool    `json:"openllms_proxy"`
	}
	_ = json.Unmarshal(raw, &regBefore)
	if regBefore.OpenLLMsProxy == nil || *regBefore.OpenLLMsProxy || slices.Contains(regBefore.Features, core.FeatureOpenLLMs) {
		t.Fatalf("before gw: got openllms_proxy=%v features=%v (raw=%s)", regBefore.OpenLLMsProxy, regBefore.Features, raw)
	}

	// Audit #7519.1: /runner/poll MUST serialize explicit "openllms_proxy": false
	// (not omit it) when no gateway is configured so runners decoding into *bool
	// detect proxy removal without staying stuck at true.
	code, raw = rc.do("POST", "/api/v1/runner/poll", map[string]any{"runner": regBefore.ID, "wait": 0})
	if code != http.StatusOK {
		t.Fatalf("poll before gw: %d %s", code, raw)
	}
	var pollBefore struct {
		OpenLLMsProxy *bool `json:"openllms_proxy"`
	}
	_ = json.Unmarshal(raw, &pollBefore)
	if pollBefore.OpenLLMsProxy == nil || *pollBefore.OpenLLMsProxy {
		t.Fatalf("poll before gw: openllms_proxy=%v (raw=%s), want explicit false", pollBefore.OpenLLMsProxy, raw)
	}

	// Configure server LLM gateway -> register returns openllms_proxy=true and FeatureOpenLLMs.
	if err := svc.EnsureLLMGateway(ctx, core.GatewaySetup{
		BaseURL:    gw.URL,
		APIKey:     serverKey,
		Extensions: core.GatewayExtensions,
	}); err != nil {
		t.Fatalf("EnsureLLMGateway: %v", err)
	}
	code, raw = rc.do("POST", "/api/v1/runner/register", regBody)
	if code != http.StatusOK {
		t.Fatalf("register after gw: %d %s", code, raw)
	}
	var regAfter struct {
		ID            int64    `json:"id"`
		Features      []string `json:"features"`
		OpenLLMsProxy bool     `json:"openllms_proxy"`
	}
	_ = json.Unmarshal(raw, &regAfter)
	if !regAfter.OpenLLMsProxy {
		t.Fatalf("after gw: openllms_proxy = false, want true (%s)", raw)
	}
	if !slices.Contains(regAfter.Features, core.FeatureOpenLLMs) {
		t.Fatalf("after gw: register features = %v, want %q", regAfter.Features, core.FeatureOpenLLMs)
	}

	// Enqueue an opencode/openllms/code job and claim it via /api/v1/runner/poll.
	rawIn, _ := json.Marshal(core.AgentJob{
		CLI:            "opencode",
		Model:          "openllms/code",
		Prompt:         "Fix CI",
		Repo:           "https://x.test/a/b.git",
		Permission:     core.AgentEditRun,
		GatewayWeakest: "qwen3-coder-30b",
		GatewayPaid:    "never",
	})
	job, err := svc.EnqueueRunnerJob(ctx, core.SystemActor(), core.RunnerJobInput{
		Kind:    core.JobAgent,
		OwnerID: robin.User.ID,
		Input:   rawIn,
		Timeout: 600,
	})
	if err != nil {
		t.Fatal(err)
	}
	code, raw = rc.do("POST", "/api/v1/runner/poll", map[string]any{"runner": regAfter.ID, "wait": 0})
	if code != http.StatusOK {
		t.Fatalf("poll: %d %s", code, raw)
	}
	var pollAns struct {
		Job           *core.RunnerClaim `json:"job"`
		OpenLLMsProxy bool              `json:"openllms_proxy"`
	}
	_ = json.Unmarshal(raw, &pollAns)
	if !pollAns.OpenLLMsProxy || pollAns.Job == nil || pollAns.Job.ID != job.ID {
		t.Fatalf("poll = %+v, want openllms_proxy=true and job #%d", pollAns, job.ID)
	}

	chatPath := "/api/v1/runner/jobs/" + rid(job.ID) + "/openllms/chat/completions"
	responsesPath := "/api/v1/runner/jobs/" + rid(job.ID) + "/openllms/responses"
	modelsPath := "/api/v1/runner/jobs/" + rid(job.ID) + "/openllms/models"
	validBody := map[string]any{
		"model":    "code",
		"stream":   true,
		"messages": []map[string]any{{"role": "user", "content": "hi"}},
	}

	// Auth and ownership checks fail closed.
	if code, b := (&client{t: t, base: ts.URL, http: http.DefaultClient}).do("POST", chatPath, validBody); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d %s", code, b)
	}
	if code, b := ro.do("POST", chatPath, validBody); code != http.StatusForbidden {
		t.Fatalf("ro POST: %d %s", code, b)
	}
	if code, b := ro.do("GET", modelsPath, nil); code != http.StatusForbidden {
		t.Fatalf("ro GET models: %d %s", code, b)
	}
	if pollAns.Job.Token == "" {
		t.Fatalf("poll returned empty job token; cannot verify job-token refusal (c13154)")
	}
	jobCl := &client{t: t, base: ts.URL, http: http.DefaultClient, token: pollAns.Job.Token}
	if code, b := jobCl.do("POST", chatPath, validBody); code != http.StatusForbidden {
		t.Fatalf("job token POST: %d %s, want 403", code, b)
	}
	if code, b := jobCl.do("GET", modelsPath, nil); code != http.StatusForbidden {
		t.Fatalf("job token GET models: %d %s, want 403", code, b)
	}
	if code, b := sam.do("POST", chatPath, validBody); code != http.StatusNotFound {
		t.Fatalf("other user: %d %s", code, b)
	}

	// True incremental streaming check: chunk1 must arrive before chunk2Gate closes.
	bodyBytes, _ := json.Marshal(validBody)
	streamCtx, streamCancel := context.WithTimeout(ctx, 10*time.Second)
	defer streamCancel()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodPost, ts.URL+chatPath, strings.NewReader(string(bodyBytes)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+rc.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("streaming POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("streaming status = %d %s", resp.StatusCode, b)
	}
	if resp.Header.Get("X-OpenLLMs-Model") != "deepseek/deepseek-v4.1-code" {
		t.Fatalf("X-OpenLLMs-Model = %q", resp.Header.Get("X-OpenLLMs-Model"))
	}
	if resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("X-Accel-Buffering = %q, want no", resp.Header.Get("X-Accel-Buffering"))
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q, want nosniff", resp.Header.Get("X-Content-Type-Options"))
	}
	if resp.Header.Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
		t.Fatalf("Content-Security-Policy = %q, want sandboxed default-src none", resp.Header.Get("Content-Security-Policy"))
	}
	buf := make([]byte, 512)
	n, err := resp.Body.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "chunk1") {
		close(chunk2Gate)
		t.Fatalf("first streaming read = %q (err=%v), want chunk1 before gate closes", string(buf[:n]), err)
	}
	close(chunk2Gate)
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read remainder: %v", err)
	}
	full := string(buf[:n]) + string(rest)
	if !strings.Contains(full, "chunk2") || !strings.Contains(full, "[DONE]") {
		t.Fatalf("full SSE stream = %q", full)
	}
	if strings.Contains(full, serverKey) || strings.Contains(full, gw.URL) {
		t.Fatalf("stream leaked server secret/URL: %s", full)
	}

	// GET /openllms/models and POST /openllms/responses succeed at the HTTP layer (audit #7497.5).
	if code, raw := rc.do("GET", modelsPath, nil); code != http.StatusOK || !strings.Contains(string(raw), `"code"`) {
		t.Fatalf("GET models: %d %s", code, raw)
	}
	if code, raw := rc.do("POST", responsesPath, map[string]any{"model": "code", "input": "ping"}); code != http.StatusOK || !strings.Contains(string(raw), "chunk1") {
		t.Fatalf("POST responses: %d %s", code, raw)
	}

	// Oversized body is rejected at the HTTP layer with 413 (audit #7497.6).
	oversizedReq, _ := http.NewRequest(http.MethodPost, ts.URL+chatPath, io.LimitReader(zeroReader{}, core.OpenLLMsProxyBodyMax+1024))
	oversizedReq.Header.Set("Authorization", "Bearer "+rc.token)
	oversizedReq.Header.Set("Content-Type", "application/json")
	oversizedResp, err := http.DefaultClient.Do(oversizedReq)
	if err != nil {
		t.Fatalf("oversized POST: %v", err)
	}
	_, _ = io.ReadAll(oversizedResp.Body)
	_ = oversizedResp.Body.Close()
	if oversizedResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status = %d, want 413", oversizedResp.StatusCode)
	}

	// Audit #7579.1: unauthorized / nonexistent jobs must fail BEFORE reading an
	// oversized 32 MiB body (returning 404 / 403 rather than buffering and returning 413).
	unauthOverReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/runner/jobs/999999/openllms/chat/completions", io.LimitReader(zeroReader{}, core.OpenLLMsProxyBodyMax+1024))
	unauthOverReq.Header.Set("Authorization", "Bearer "+rc.token)
	unauthOverReq.Header.Set("Content-Type", "application/json")
	unauthOverResp, err := http.DefaultClient.Do(unauthOverReq)
	if err != nil {
		t.Fatalf("nonexistent oversized POST: %v", err)
	}
	_, _ = io.ReadAll(unauthOverResp.Body)
	_ = unauthOverResp.Body.Close()
	if unauthOverResp.StatusCode != http.StatusNotFound {
		t.Fatalf("nonexistent job oversized status = %d, want 404 (must authorize before reading body)", unauthOverResp.StatusCode)
	}
	roOverReq, _ := http.NewRequest(http.MethodPost, ts.URL+chatPath, io.LimitReader(zeroReader{}, core.OpenLLMsProxyBodyMax+1024))
	roOverReq.Header.Set("Authorization", "Bearer "+ro.token)
	roOverReq.Header.Set("Content-Type", "application/json")
	roOverResp, err := http.DefaultClient.Do(roOverReq)
	if err != nil {
		t.Fatalf("ro oversized POST: %v", err)
	}
	_, _ = io.ReadAll(roOverResp.Body)
	_ = roOverResp.Body.Close()
	if roOverResp.StatusCode != http.StatusForbidden {
		t.Fatalf("ro oversized status = %d, want 403 (must authorize before reading body)", roOverResp.StatusCode)
	}

	// Mid-stream upstream drop MUST abort the HTTP response rather than sending
	// a clean chunked EOF (audit #7487.4).
	abortMidStream = true
	reqAbort, _ := http.NewRequest(http.MethodPost, ts.URL+chatPath, strings.NewReader(string(bodyBytes)))
	reqAbort.Header.Set("Authorization", "Bearer "+rc.token)
	reqAbort.Header.Set("Content-Type", "application/json")
	reqAbort.Header.Set("Accept", "text/event-stream")
	respAbort, err := http.DefaultClient.Do(reqAbort)
	if err != nil {
		t.Fatalf("abort streaming POST: %v", err)
	}
	_, readAbortErr := io.ReadAll(respAbort.Body)
	_ = respAbort.Body.Close()
	abortMidStream = false
	if readAbortErr == nil {
		t.Fatal("mid-stream upstream drop returned clean EOF instead of transport error")
	}

	// Finish job -> subsequent proxy calls fail closed with 400.
	if _, err := svc.FinishRunnerJob(ctx, robin, job.ID, core.RunnerFinish{State: "done"}); err != nil {
		t.Fatal(err)
	}
	if code, b := rc.do("POST", chatPath, validBody); code != http.StatusBadRequest {
		t.Fatalf("finished job: %d %s, want 400", code, b)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

// TestStreamAbortLogsWarnWithoutPanicStack proves audit #7497.4: intentional
// http.ErrAbortHandler aborts (used by runnerOpenLLMsProxy and transcriptRead)
// still terminate the HTTP transfer as broken, while logging at WARN without an
// ERROR "request panicked" record or stack trace.
func TestStreamAbortLogsWarnWithoutPanicStack(t *testing.T) {
	rl := &recordedLog{}
	s := &Server{done: make(chan struct{}), log: slog.New(rl), abandonedAfter: time.Hour}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/runner/jobs/{id}/openllms/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("data: partial\n\n"))
		w.(http.Flusher).Flush()
		if n := noteFrom(r); n != nil {
			n.err = io.ErrUnexpectedEOF
		}
		panic(http.ErrAbortHandler)
	})
	ts := httptest.NewServer(s.middleware(mux))
	defer ts.Close()

	resp, err := http.Post(ts.URL+"/api/v1/runner/jobs/1/openllms/chat/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr == nil {
		t.Fatal("aborted stream returned clean EOF")
	}
	if errs := rl.above(slog.LevelError); len(errs) != 0 {
		t.Fatalf("expected no ERROR log on http.ErrAbortHandler, got %+v", errs)
	}
	warns := rl.above(slog.LevelWarn)
	if len(warns) != 1 || warns[0].Level != slog.LevelWarn || warns[0].Message != "request stream aborted" {
		t.Fatalf("expected 1 WARN 'request stream aborted', got %+v", warns)
	}
	if _, m := attrsOf(warns[0]); m["stack"] != nil || m["panic"] != nil {
		t.Fatalf("aborted stream log unexpectedly included panic/stack attrs: %v", m)
	}
}
