package core

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"slices"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/kernel"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

const (
	// GatewayCLI is the chain entry "gateway/<model>": no CLI on the
	// runner's machine, but the gateway's agent (FeatureGatewayAudit).
	GatewayCLI = "gateway"
	// gatewayAuditModel is the gateway's purpose for audits, whose models it
	// ranks by the reports below; gatewayFreeModel is every free model it has.
	gatewayAuditModel = "audit"
	gatewayFreeModel  = "free"

	// gatewayAuditTimeout is the runner job's outer wall-clock ceiling
	// (seconds, unchanged from main at 4h10m): it stays strictly below
	// reviewAuditWait (5h) even with helpersMaxExtra (35m), and exceeds
	// (1 + GatewayResends) full gateway admit+upload+queue+run cycles
	// (216m + 2m slack = 218m, leaving 32m for checkout and packing). It is
	// intentionally an outer safety ceiling rather than the sum of every
	// per-command git timeout: if multiple git commands hang and three full
	// gateway cycles also stall, stopping the job before reviewAuditWait is
	// the intended bound. Individual stalled tasks are bounded tighter by
	// per-job GatewayRunMax (15-30m), gatewayTaskRunCap sent to OpenLLMs,
	// and CheckAudits recovery (WP-2743).
	gatewayAuditTimeout = 15000
	gatewayTaskRunMax   = 3600
	gatewayTaskRunMin   = 60
	gatewayTaskSlack    = 120

	// GatewayTasksInFlight is the default active concurrency limit when the
	// gateway's /key response doesn't state its own tasks_in_flight /
	// max_concurrent limit (WP-1064, WP-2005, WP-2362). Runtime gating uses
	// gatewayTaskLimit(ctx) and separates active executing tasks from queued
	// or unreachable ones so wedged tasks never cause head-of-line blocking.
	GatewayTasksInFlight        = 6
	gatewayTasksInFlightCeiling = 32

	// Running gateway tasks are bounded by per-job GatewayRunMax (20-30m
	// depending on audit purpose and pool, WP-2743) because OpenLLMs only
	// counts tokens when an attempt ends and can otherwise spend 2-4 hours
	// looping on model cooldowns/retries while reporting status="running".
	// StartGatewayTask also forwards GatewayRunMax + gatewayTaskRunSlack as
	// timeout_seconds so orphaned tasks terminate at the gateway even if a
	// runner disappears, and CheckAudits auto-recovers running tasks past
	// GatewayRunMax + gatewayServerRunRecoverGrace. Finer-grained per-attempt
	// liveness signals remain tracked in WP-2382.

	// gatewayPollStaleAfter is how long a running gateway job may go without
	// a successful status poll once a task exists before its slot is treated
	// as unreachable/unhealthy rather than actively executing.
	gatewayPollStaleAfter = 5 * time.Minute

	gatewayHealthWindow     = 10 * time.Minute
	gatewayWarnErrThreshold = 5
	gatewayWarnCooldown     = 2 * time.Minute
	gatewayBackpressureMax  = 5 * time.Minute
	gatewayJobFlapThreshold = 6

	// GatewayArchiveMax is the gateway's limit for a repository's archive
	// and GatewayFileMax its limit for one file, as far as Waypoint knows
	// until the gateway says (its key's task_limits, GatewayTaskLimits):
	// these are the defaults for a gateway that doesn't.
	// One up to gatewayJSONArchiveMax goes inside the JSON body as base64,
	// which the gateway also caps at 20 MiB; a larger one as an upload.
	GatewayArchiveMax     = 20 << 20
	GatewayFileMax        = 5 << 20
	gatewayJSONArchiveMax = 14 << 20
	// gatewayArchiveFloor and gatewayArchiveCeiling bound an archive limit
	// Waypoint believes, whether the gateway states it or a job carries it.
	gatewayArchiveFloor   = 1 << 20
	gatewayArchiveCeiling = 512 << 20
	// GatewayPromptMax: an audit's prompt (200 KB at most) and the change's
	// diff the runner adds.
	GatewayPromptMax = 512 << 10
	// gatewayTasksPerJob bounds the tasks one job may start: its first and
	// the ones sent again after the gateway restarted under them.
	gatewayTasksPerJob = 4

	gatewayUploadTimeout = 10 * time.Minute
	gatewayCallTimeout   = 30 * time.Second
	// gatewayProgressTimeout bounds the look a job's page takes at its task.
	gatewayProgressTimeout = 5 * time.Second
	// gatewayBusyRetry is how long a runner waits before sending again
	// when the gateway said busy without saying how long.
	gatewayBusyRetry = 30 * time.Second
	// gatewayIntakeRetry is that wait after the gateway timed out reading
	// the task's body (HTTP 408).
	gatewayIntakeRetry = 2 * time.Minute
	// gatewayRefusedFor: a model the gateway refused this key outright
	// isn't asked for again this long, so an audit doesn't spend a clone
	// and an upload on learning it again.
	gatewayRefusedFor = time.Hour
)

// The task's states as a runner sees them: the gateway's own, and two of
// the relay's. Refused: the gateway took no task (ErrorKind says why, and
// RetryAfter when sending it again later may work). Unknown: the gateway
// couldn't be asked just now; ask again.
const (
	GatewayTaskSucceeded  = "succeeded"
	GatewayTaskFailed     = "failed"
	GatewayTaskCancelled  = "cancelled"
	gatewayTaskCancelling = "cancelling"
	GatewayTaskRefused    = "refused"
	GatewayTaskUnknown    = "unknown"
)

// gatewayNoModelAtBar is the gateway's code for a task no model at its
// quality bar can take.
const gatewayNoModelAtBar = "no_model_at_bar"

// gatewayNoMatchingFamily is the gateway's code (OPEN-966) for a task whose
// routing.families / routing.exclude_families filter leaves no candidate.
const gatewayNoMatchingFamily = "no_matching_family"

// gatewayExcludedModel is the relay's kind for a task the gateway ran on a
// model the job's exclude list kept out (or outside its council family): the
// gateway answered, so it is no sign that its other models are out, and
// never a reason to waive the author's family (auditFamilyWaiver).
const gatewayExcludedModel = "excluded_model"

// gatewayTaskSpec is what Waypoint asks of a task, beyond the repository.
type gatewayTaskSpec struct {
	Model   string
	Prompt  string
	Schema  string // a JSON Schema the answer must match ("": plain text)
	Timeout int    // seconds the agent may run
	Exclude []string
	// Weakest is the task's quality bar (routing.weakest): no model the gateway rates below it for the purpose runs the
	// task. "": none.
	Weakest string
	// Priority and Paid are routing.priority and routing.paid ("": normal,
	// and a paid model only as the fallback); Arm labels the task for the
	// gateway's comparisons. Name is the answer schema's name.
	Priority, Paid, Arm, Name string
	// Purpose, PriorFamilies, WarmKey, and WarmSession are optional routing
	// hints forwarded under routing.* (purpose, prior_families, session_key,
	// warm_session; WP-2573, WP-ADR178).
	Purpose       string
	PriorFamilies []string
	WarmKey       string
	WarmSession   string
	// Families and ExcludeFamilies pass first-class model family selection and
	// hard family exclusion under routing.families and routing.exclude_families
	// so OpenLLMs owns family/quota routing (WP-3004, OPEN-966).
	Families        []string
	ExcludeFamilies []string
}

// gatewayTask is a task as the gateway describes it.
type gatewayTask struct {
	ID       string `json:"id"`
	Status   string `json:"status"`
	ServedBy string `json:"served_by"`
	Result   *struct {
		Text string          `json:"text"`
		JSON json.RawMessage `json:"json"`
	} `json:"result"`
	Error *struct {
		Kind    string `json:"kind"`
		Message string `json:"message"`
	} `json:"error"`
	Usage *struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	CostUSD float64 `json:"cost_usd"`
	// Bar is the response's X-OpenLLMs-Bar header, when it had one (WP-1440).
	Bar string `json:"-"`
}

// gatewayTaskLLM is a gateway that runs agent tasks over an uploaded
// repository (the gateway: /v1/tasks).
type gatewayTaskLLM interface {
	// CreateTask sends the task with size bytes of archive (a tar file,
	// gzipped or not). A gateway that doesn't take it answers a
	// *gatewayRefusal.
	CreateTask(ctx context.Context, p *AIProvider, spec gatewayTaskSpec, archive io.Reader, size int64) (*gatewayTask, error)
	Task(ctx context.Context, p *AIProvider, id string) (*gatewayTask, error)
	CancelTask(ctx context.Context, p *AIProvider, id string) error
}

// gatewayRefusal is the gateway's answer to a task request it didn't take:
// the status, and the code and message of its error envelope.
type gatewayRefusal struct {
	status     int
	code, msg  string
	retryAfter time.Duration
}

func (e *gatewayRefusal) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.status, cmp(e.msg, cmp(e.code, "no reason given")))
}

var gatewayTaskIDRE = lazyre.New(`^[A-Za-z0-9_-]{1,100}$`)

// readerCloser is a request body whose Close stops what feeds it.
type readerCloser struct {
	io.Reader
	close func() error
}

func (r readerCloser) Close() error { return r.close() }

// CreateTask posts a read-only agent task with the repository. The archive
// is streamed, never held whole: inside the JSON as base64 while that fits
// the gateway's body limit, else as the repo part of a multipart upload.
func (c *httpLLM) CreateTask(ctx context.Context, p *AIProvider, spec gatewayTaskSpec, archive io.Reader, size int64) (*gatewayTask, error) {
	routing := map[string]any{"paid": cmp(spec.Paid, "fallback")}
	task := map[string]any{"model": spec.Model, "prompt": spec.Prompt, "profile": "readonly", "timeout_seconds": spec.Timeout, "routing": routing}
	if spec.Weakest != "" {
		routing["weakest"] = spec.Weakest
	}
	if spec.Priority != "" {
		routing["priority"] = spec.Priority
	}
	if spec.Purpose != "" {
		routing["purpose"] = spec.Purpose
	}
	if len(spec.PriorFamilies) > 0 {
		routing["prior_families"] = spec.PriorFamilies
	}
	if spec.WarmKey != "" {
		routing["session_key"] = spec.WarmKey
	}
	if spec.WarmSession != "" {
		routing["warm_session"] = spec.WarmSession
	}
	if len(spec.Families) > 0 {
		routing["families"] = spec.Families
	}
	if len(spec.ExcludeFamilies) > 0 {
		routing["exclude_families"] = spec.ExcludeFamilies
	}
	if spec.Arm != "" {
		task["arm"] = spec.Arm
	}
	if len(spec.Exclude) > 0 {
		task["exclude"] = spec.Exclude
	}
	if spec.Schema != "" {
		task["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": cmp(spec.Name, "audit"), "schema": json.RawMessage(spec.Schema)}}
	}
	head, err := json.Marshal(task)
	if err != nil {
		return nil, err
	}
	archive = io.LimitReader(archive, size)
	if size > gatewayJSONArchiveMax {
		var pre bytes.Buffer
		mw := multipart.NewWriter(&pre)
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", `form-data; name="task"`)
		h.Set("Content-Type", "application/json")
		w, err := mw.CreatePart(h)
		if err != nil {
			return nil, err
		}
		_, _ = w.Write(head)
		h = textproto.MIMEHeader{}
		h.Set("Content-Disposition", `form-data; name="repo"; filename="repo.tar.gz"`)
		h.Set("Content-Type", "application/gzip")
		if _, err := mw.CreatePart(h); err != nil {
			return nil, err
		}
		end := "\r\n--" + mw.Boundary() + "--\r\n"
		body := readerCloser{io.MultiReader(bytes.NewReader(pre.Bytes()), archive, strings.NewReader(end)), func() error { return nil }}
		return c.taskCall(ctx, p, http.MethodPost, "/tasks", mw.FormDataContentType(), body, int64(pre.Len())+size+int64(len(end)))
	}
	pre := append(head[:len(head)-1:len(head)-1], `,"repo":{"archive_base64":"`...)
	const end = `"}}`
	pr, pw := io.Pipe()
	go func() {
		enc := base64.NewEncoder(base64.StdEncoding, pw)
		_, err := io.Copy(enc, archive)
		if cerr := enc.Close(); err == nil {
			err = cerr
		}
		pw.CloseWithError(err)
	}()
	body := readerCloser{io.MultiReader(bytes.NewReader(pre), pr, strings.NewReader(end)), pr.Close}
	return c.taskCall(ctx, p, http.MethodPost, "/tasks", "application/json", body, int64(len(pre))+int64(base64.StdEncoding.EncodedLen(int(size)))+int64(len(end)))
}

// Task reads a task's state.
func (c *httpLLM) Task(ctx context.Context, p *AIProvider, id string) (*gatewayTask, error) {
	if !gatewayTaskIDRE.MatchString(id) {
		return nil, invalid("%q isn't a task id", id)
	}
	return c.taskCall(ctx, p, http.MethodGet, "/tasks/"+id, "", nil, 0)
}

// CancelTask stops a task; one that ended already is left as it is.
func (c *httpLLM) CancelTask(ctx context.Context, p *AIProvider, id string) error {
	if !gatewayTaskIDRE.MatchString(id) {
		return invalid("%q isn't a task id", id)
	}
	_, err := c.taskCall(ctx, p, http.MethodPost, "/tasks/"+id+"/cancel", "", nil, 0)
	return err
}

// taskCall does one task request, once: the caller decides about a retry,
// because a task request that was sent again could run twice. Any status
// but a success is a *gatewayRefusal read from the gateway's error
// envelope.
func (c *httpLLM) taskCall(ctx context.Context, p *AIProvider, method, path, contentType string, body io.ReadCloser, length int64) (*gatewayTask, error) {
	var rd io.Reader
	if body != nil {
		rd = body
		defer body.Close()
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(p.BaseURL, "/")+path, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", contentType)
		req.ContentLength = length
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := c.http.Do(req)
	usageSinkOf(ctx).sentOne(resp)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		eb, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var env gatewayErrorEnvelope
		_ = json.Unmarshal(eb, &env)
		r := &gatewayRefusal{status: resp.StatusCode}
		if env.Error != nil {
			r.code = gatewayWord(rawJSONString(env.Error.Code))
			r.msg = excerpt(rawJSONString(env.Error.Message), 300)
		}
		if r.code == "" && r.msg == "" {
			r.msg = excerpt(string(eb), 300)
		}
		if wait, ok := retryAfter(resp.Header.Get("Retry-After"), time.Now()); ok {
			r.retryAfter = wait
		}
		return nil, r
	}
	var t gatewayTask
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(&t); err != nil {
		return nil, fmt.Errorf("read the gateway's task: %w", err)
	}
	t.Bar = excerpt(resp.Header.Get(barHeader), 300)
	return &t, nil
}

// gatewayErrorEnvelope is the gateway's error body. Fields decode via
// json.RawMessage so unusual proxies (e.g. a numeric "code": 429) still
// parse as a structured envelope rather than falling back to substring checks.
type gatewayErrorEnvelope struct {
	Error *struct {
		Message json.RawMessage `json:"message"`
		Type    json.RawMessage `json:"type"`
		Code    json.RawMessage `json:"code"`
	} `json:"error"`
}

func rawJSONString(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

// gatewayErrorFields reads the structured error type and code from a gateway
// JSON error envelope. ok is true only when body decoded as an envelope with
// an "error" object.
func gatewayErrorFields(body string) (errType, errCode string, ok bool) {
	var env gatewayErrorEnvelope
	if err := json.Unmarshal([]byte(body), &env); err != nil || env.Error == nil {
		return "", "", false
	}
	return gatewayWord(rawJSONString(env.Error.Type)), gatewayWord(rawJSONString(env.Error.Code)), true
}

// gatewayWord keeps a code or kind of the gateway's to a short word, as it
// goes into job results and is matched on.
func gatewayWord(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) > 40 {
		s = s[:40]
	}
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return ""
		}
	}
	return s
}

// gatewayModelName keeps the name of the model that ran a task to the
// characters model names have: it is the gateway's text, and goes into the
// audit's record and a round's prompt.
func gatewayModelName(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if b.Len() >= 100 {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', strings.ContainsRune("._:/@+-", r):
			b.WriteRune(r)
		}
	}
	return b.String()
}

// gatewayFamilies maps the words a session's model name may hold to the
// globs that leave that model's family out at the gateway (its exclude
// takes globs whose * also crosses "/").
var gatewayFamilies = []struct {
	name  string
	words []string
	globs []string
}{
	{"claude", []string{"claude", "opus", "sonnet", "haiku", "fable", "mythos"}, []string{"*claude*"}},
	{"gpt", []string{"gpt", "codex", "o1", "o3", "o4"}, []string{"*gpt*", "*codex*"}},
	{"gemini", []string{"gemini", "neon", "helium", "hydrogen", "carbon", "argon"}, []string{"*gemini*"}},
	{"grok", []string{"grok"}, []string{"*grok*"}},
	{"mistral", []string{"mistral", "codestral", "devstral", "mixtral", "magistral", "ministral", "pixtral"}, []string{"*mistral*", "*codestral*", "*devstral*", "*mixtral*", "*magistral*", "*ministral*", "*pixtral*"}},
	{"deepseek", []string{"deepseek"}, []string{"*deepseek*"}},
	{"muse", []string{"muse"}, []string{"*muse*"}},
	{"qwen", []string{"qwen", "qwq", "qvq"}, []string{"*qwen*"}},
}

// isKnownGatewayFamily reports whether fam matches a canonical gatewayFamilies name.
func isKnownGatewayFamily(fam string) bool {
	fam = strings.ToLower(strings.TrimSpace(fam))
	for _, f := range gatewayFamilies {
		if f.name == fam {
			return true
		}
	}
	return false
}

// modelFamilyOf returns the canonical model family name (grok, claude, gemini,
// mistral, deepseek, gpt, muse) for a model string, or "".
func modelFamilyOf(model string) string {
	low := strings.ToLower(strings.TrimSpace(model))
	for _, f := range gatewayFamilies {
		if slices.ContainsFunc(f.words, func(w string) bool { return familyWordIn(low, w) }) {
			return f.name
		}
	}
	return ""
}

// familyWordIn says whether a lowercased model name holds a family's word.
// Short o-series words and Gemini codenames must stand alone between
// separators or the name's ends (openai/o3-mini, not nemo3; gemini-helium, not
// unrelated substrings).
func familyWordIn(name, word string) bool {
	switch word {
	case "o1", "o3", "o4", "qwq", "qvq", "neon", "helium", "hydrogen", "carbon", "argon":
		parts := strings.FieldsFunc(name, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') })
		return slices.Contains(parts, word)
	default:
		return strings.Contains(name, word)
	}
}

// gatewayExcludeForFamilies returns deduplicated exclude globs for every named family.
func gatewayExcludeForFamilies(families []string) []string {
	var out []string
	for _, fam := range families {
		fam = strings.ToLower(strings.TrimSpace(fam))
		for _, f := range gatewayFamilies {
			if f.name == fam {
				for _, g := range f.globs {
					if !slices.Contains(out, g) {
						out = append(out, g)
					}
				}
			}
		}
	}
	return out
}

// gatewayExtraNonCouncilGlobs excludes common non-council model families at
// OpenLLMs when steering a targeted family audit so tokens aren't spent on an
// unrequested family that gatewayView would then reject (WP-2067, 2459.3).
// Combined with up to 14 excluded globs from gatewayFamilies (15 total across
// all 8 families minus the kept family's globs) plus up to 3 OpenAI o-series
// globs when keepFamily != "gpt", 14 + 15 + 3 = 32 stays within the gateway's
// 32-glob limit (Audit #2493.40, #2518.8).
var gatewayExtraNonCouncilGlobs = []string{
	"*kimi*", "*glm*", "*llama*", "*minimax*", "*yi-*",
	"*cohere*", "*command*", "*nemotron*", "*phi-*", "*gemma*",
	"*granite*", "*step-*", "*doubao*", "*hunyuan*", "*sealion*",
}

var gatewayGPTOSeriesGlobs = []string{"*openai/o1*", "*openai/o3*", "*openai/o4*"}

// gatewayExcludeExceptFamily returns exclude globs for every known model family
// EXCEPT keepFamily plus common non-council families, steering a gateway/audit
// task to keepFamily (WP-2067, 2459.3, 2518.8).
func gatewayExcludeExceptFamily(keepFamily string) []string {
	keep := strings.ToLower(strings.TrimSpace(keepFamily))
	var others []string
	for _, f := range gatewayFamilies {
		if f.name != keep {
			others = append(others, f.name)
		}
	}
	out := gatewayExcludeForFamilies(others)
	if keep != "gpt" {
		for _, g := range gatewayGPTOSeriesGlobs {
			if !slices.Contains(out, g) && len(out) < 32 {
				out = append(out, g)
			}
		}
	}
	for _, g := range gatewayExtraNonCouncilGlobs {
		if !slices.Contains(out, g) && len(out) < 32 {
			out = append(out, g)
		}
	}
	return out
}

// gatewayRefusalKey isolates gateway refusal cooldowns per (model, targetFamily)
// so a refusal for one council family (e.g. mistral) never cools down other
// families or un-targeted gateway/audit requests (WP-2067 H11).
func gatewayRefusalKey(model, targetFamily string) string {
	fam := strings.ToLower(strings.TrimSpace(targetFamily))
	if fam == "" {
		return model
	}
	return model + ":family:" + fam
}

// gatewayInFlightCount counts all globally active gateway audit jobs (not
// queued-at-gateway or unreachable jobs that would otherwise wedge
// council launches) plus Waypoint-queued gateway audit jobs owned by ownerID
// so another user's offline-runner queue never starves this user's council
// while this user's own queued launches stay capped (WP-2067, 2459.11, WP-2362).
// When either read fails, its term fails safe as gatewayTaskLimit(ctx), so
// council callers never over-launch past the gateway cap on a guess of zero
// (Audit #4380.5, 4424.1).
func (s *Service) gatewayInFlightCount(ctx context.Context, ownerID int64) int {
	st, err := s.gatewaySlotState(ctx)
	active := st.active
	if err != nil {
		if readFault(err) {
			s.log.WarnContext(ctx, "gateway in-flight count: read slot state", "err", err)
		}
		active = s.gatewayTaskLimit(ctx)
	}
	var queued int
	if qerr := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM runner_jobs
		WHERE kind = ? AND cli = ? AND state = 'queued' AND owner_id = ?`,
		JobAudit, GatewayCLI, ownerID).Scan(&queued); qerr != nil {
		if readFault(qerr) {
			s.log.WarnContext(ctx, "gateway in-flight count: read queued jobs", "owner", ownerID, "err", qerr)
		}
		queued = s.gatewayTaskLimit(ctx)
	}
	return active + queued
}

// gatewayExcludeFor is the globs that keep the gateway from auditing code
// with the family of the model that wrote it; none for a model no family
// here knows, or when nobody says who wrote it.
func gatewayExcludeFor(author string) []string {
	author = strings.ToLower(author)
	var out []string
	for _, f := range gatewayFamilies {
		if slices.ContainsFunc(f.words, func(w string) bool { return familyWordIn(author, w) }) {
			out = append(out, f.globs...)
		}
	}
	return out
}

// auditFamilyExclude is the globs an audit held to the bar weakest keeps
// away from the code of author: the author's family (gatewayExcludeFor),
// except at trustedAuditBar, where the bar is what trusts the reviewer and
// any family may answer (WP-1752, WP-ADR102).
func auditFamilyExclude(weakest, author string) []string {
	if weakest == trustedAuditBar {
		return nil
	}
	return gatewayExcludeFor(author)
}

var gatewayGlobRE = lazyre.New(`^[A-Za-z0-9*][A-Za-z0-9._:/@+*-]{0,99}$`)

// gatewayWeakestRE is a model name as a task's quality bar takes it: an id
// or a loose name, never a pattern.
var gatewayWeakestRE = lazyre.New(`^[A-Za-z0-9][A-Za-z0-9._:/@+ -]{0,99}$`)

// gatewayArmRE: an arm label a task is compared under at the gateway.
var gatewayArmRE = lazyre.New(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// gatewayFamilyRE: a canonical model family name passed under routing.families
// or routing.exclude_families (WP-3004, OPEN-966).
var gatewayFamilyRE = lazyre.New(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// cleanGatewayFamilies validates and normalizes a list of model family names
// for OpenLLMs routing.families / routing.exclude_families (max 32).
func cleanGatewayFamilies(families []string) ([]string, error) {
	if len(families) > 32 {
		return nil, invalid("at most 32 model families can be listed")
	}
	var out []string
	for _, raw := range families {
		fam := strings.ToLower(strings.TrimSpace(raw))
		if fam == "" {
			continue
		}
		if !gatewayFamilyRE.MatchString(fam) {
			return nil, invalid("%q isn't a model family name", raw)
		}
		if !slices.Contains(out, fam) {
			out = append(out, fam)
		}
	}
	return out, nil
}

// cleanGatewayExclude checks a job's exclude globs (the gateway takes 32).
func cleanGatewayExclude(globs []string) ([]string, error) {
	if len(globs) > 32 {
		return nil, invalid("at most 32 models can be excluded")
	}
	for _, g := range globs {
		if !gatewayGlobRE.MatchString(g) {
			return nil, invalid("%q isn't a model pattern", g)
		}
	}
	return globs, nil
}

// gatewayGlobMatch: does name match the glob, as the gateway reads one
// (letters' case aside, * is any run of characters, "/" included)?
func gatewayGlobMatch(glob, name string) bool {
	parts := strings.Split(strings.ToLower(glob), "*")
	name = strings.ToLower(name)
	if len(parts) == 1 {
		return name == parts[0]
	}
	if !strings.HasPrefix(name, parts[0]) {
		return false
	}
	name = name[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, p := range parts[1 : len(parts)-1] {
		i := strings.Index(name, p)
		if i < 0 {
			return false
		}
		name = name[i+len(p):]
	}
	return strings.HasSuffix(name, last)
}

// GatewayLimits is what the gateway takes of a task's upload (the archive
// in all and one file in it) and its reported concurrency ceiling (WP-2005,
// WP-2362: 0 means unreported, so Waypoint falls back to GatewayTasksInFlight).
type GatewayLimits struct {
	ArchiveBytes  int64 `json:"archive_bytes"`
	FileBytes     int64 `json:"file_bytes"`
	TasksInFlight int   `json:"tasks_in_flight,omitempty"`
}

const (
	// gatewayLimitsTTL is how long the gateway's task limits are believed;
	// gatewayLimitsRetry how long before a failed ask is made again, and
	// gatewayLimitsTimeout how long one ask may take (it can hold an audit's
	// lock or an upload).
	gatewayLimitsTTL     = 10 * time.Minute
	gatewayLimitsRetry   = time.Minute
	gatewayLimitsTimeout = 5 * time.Second
)

// taskLimitsLLM is a gateway client that can read the key's task limits.
type taskLimitsLLM interface {
	// TaskLimits reads the upload limits the gateway's key response states
	// (task_limits): 0 for one it doesn't state.
	TaskLimits(ctx context.Context, p *AIProvider) (GatewayLimits, error)
}

type cachedGatewayLimits struct {
	at  time.Time
	lim GatewayLimits
	// failed: the ask failed, lim is the last good figure (or the defaults).
	failed bool
}

// TaskLimits reads the gateway key's task_limits and documented concurrency
// ceilings (GET /key): policy.limits.tasks_in_flight (audit_gateway.go / llm.go),
// task_limits.tasks_in_flight / task_limits.max_concurrent, and
// sandbox.max_concurrent (WP-2005). When multiple positive bounds are reported,
// the tighter bound governs (WP-2005, WP-2362).
func (c *httpLLM) TaskLimits(ctx context.Context, p *AIProvider) (GatewayLimits, error) {
	var out struct {
		TaskLimits struct {
			ArchiveBytes  int64 `json:"archive_bytes"`
			FileBytes     int64 `json:"file_bytes"`
			TasksInFlight int   `json:"tasks_in_flight"`
			MaxConcurrent int   `json:"max_concurrent"`
		} `json:"task_limits"`
		Policy struct {
			Limits struct {
				TasksInFlight int `json:"tasks_in_flight"`
			} `json:"limits"`
		} `json:"policy"`
		Sandbox struct {
			MaxConcurrent int `json:"max_concurrent"`
		} `json:"sandbox"`
	}
	if err := c.call(ctx, p, http.MethodGet, "/key", nil, &out); err != nil {
		return GatewayLimits{}, err
	}
	inFlight := 0
	for _, n := range []int{
		out.TaskLimits.TasksInFlight,
		out.TaskLimits.MaxConcurrent,
		out.Policy.Limits.TasksInFlight,
		out.Sandbox.MaxConcurrent,
	} {
		if n > 0 && (inFlight == 0 || n < inFlight) {
			inFlight = n
		}
	}
	return GatewayLimits{
		ArchiveBytes:  out.TaskLimits.ArchiveBytes,
		FileBytes:     out.TaskLimits.FileBytes,
		TasksInFlight: inFlight,
	}, nil
}

// GatewayTaskLimits is what the gateway takes of an audit's upload now: the
// figures its key response states, kept ten minutes, or the defaults
// (GatewayArchiveMax, GatewayFileMax) where it states none, states one out of
// range (1 MiB to 512 MiB for the archive, 64 KiB to the archive for a file)
// or can't be asked. Whatever fails on the way to asking (reading which
// gateway is set up, reading its provider, the ask itself), the last figures
// it did state stay (stale beats the default), and a failed ask never
// overwrites a good answer another caller stored meanwhile; a failed ask is
// made again after a minute.
func (s *Service) GatewayTaskLimits(ctx context.Context) GatewayLimits {
	def := GatewayLimits{ArchiveBytes: GatewayArchiveMax, FileBytes: GatewayFileMax}
	ll, ok := s.LLM.(taskLimitsLLM)
	if _, tasks := s.LLM.(gatewayTaskLLM); !ok || !tasks {
		return def
	}
	pid, err := s.gatewayWithErr(ctx, GatewayTasks)
	if err != nil {
		s.log.Debug("read the gateway setting for its task limits", "err", err)
		return s.lastGatewayLimits(def)
	}
	if pid == 0 {
		return def
	}
	last, had := s.gatewayLimits.Load(pid)
	prev, _ := last.(cachedGatewayLimits)
	if had {
		ttl := gatewayLimitsTTL
		if prev.failed {
			ttl = gatewayLimitsRetry
		}
		if s.now().Sub(prev.at) <= ttl {
			return prev.lim
		}
	}
	p, err := s.aiProvider(ctx, pid)
	if err != nil {
		s.log.Debug("read the gateway's provider for its task limits", "err", err)
		if had {
			return prev.lim
		}
		return def
	}
	cctx, cancel := context.WithTimeout(ctx, gatewayLimitsTimeout)
	defer cancel()
	got, err := ll.TaskLimits(cctx, p)
	lim := def
	switch {
	case err != nil:
		s.log.Debug("read the gateway's task limits", "err", err)
		if had {
			lim = prev.lim
		}
		// Only over what this ask started from: a good answer another
		// caller stored while it was on its way stays, and is the answer.
		failed := cachedGatewayLimits{at: s.now(), lim: lim, failed: true}
		var stored bool
		if had {
			stored = s.gatewayLimits.CompareAndSwap(pid, last, failed)
		} else {
			_, loaded := s.gatewayLimits.LoadOrStore(pid, failed)
			stored = !loaded
		}
		if !stored {
			if cur, ok := s.gatewayLimits.Load(pid); ok {
				if c, ok := cur.(cachedGatewayLimits); ok {
					return c.lim
				}
			}
		}
		return lim
	case got.ArchiveBytes >= gatewayArchiveFloor && got.ArchiveBytes <= gatewayArchiveCeiling:
		lim.ArchiveBytes = got.ArchiveBytes
		if got.FileBytes >= 64<<10 && got.FileBytes <= got.ArchiveBytes {
			lim.FileBytes = got.FileBytes
		} else {
			// The default file limit may be above a small archive limit.
			lim.FileBytes = min(GatewayFileMax, got.ArchiveBytes)
		}
	case got.ArchiveBytes == 0 && got.FileBytes >= 64<<10 && got.FileBytes <= GatewayArchiveMax:
		lim.FileBytes = got.FileBytes
	}
	if got.TasksInFlight > 0 {
		lim.TasksInFlight = min(got.TasksInFlight, gatewayTasksInFlightCeiling)
	}
	s.gatewayLimits.Store(p.ID, cachedGatewayLimits{at: s.now(), lim: lim})
	return lim
}

// lastGatewayLimits is the newest figures any gateway stated (the gateway
// setting couldn't be read), else def.
func (s *Service) lastGatewayLimits(def GatewayLimits) GatewayLimits {
	var newest cachedGatewayLimits
	s.gatewayLimits.Range(func(_, v any) bool {
		if c, ok := v.(cachedGatewayLimits); ok && c.at.After(newest.at) {
			newest = c
		}
		return true
	})
	if newest.at.IsZero() {
		return def
	}
	return newest.lim
}

// withGatewayLimits writes the gateway's limits into the input of a job it
// runs (EnqueueRunnerJob does, for every such job), so the runner packs
// against them and the upload is held to them (archiveMax).
func (s *Service) withGatewayLimits(ctx context.Context, input json.RawMessage) (json.RawMessage, error) {
	var in AgentJob
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, err
	}
	lim := s.GatewayTaskLimits(ctx)
	in.GatewayArchiveMax, in.GatewayFileMax = lim.ArchiveBytes, lim.FileBytes
	return json.Marshal(in)
}

// archiveMax is the most archive a job's upload may be: what the job was
// told (the server wrote it into the job's input when it queued it, and the
// runner packed against it), else the gateway's limit as known now. A
// figure outside the range GatewayTaskLimits believes is not the job's to
// set, so the upload's cap never passes gatewayArchiveCeiling.
func (s *Service) archiveMax(ctx context.Context, j *gatewayJob) int64 {
	if j != nil && j.in.GatewayArchiveMax >= gatewayArchiveFloor && j.in.GatewayArchiveMax <= gatewayArchiveCeiling {
		return j.in.GatewayArchiveMax
	}
	return s.GatewayTaskLimits(ctx).ArchiveBytes
}

// GatewayUploadMax is the most archive StartGatewayTask takes for the job:
// the figure the job carries, or the gateway's current one when it has none.
// A job that isn't this runner's gateway job is the error StartGatewayTask
// would give, so the upload is turned away before any of it is read.
func (s *Service) GatewayUploadMax(ctx context.Context, actor *Actor, jobID int64) (int64, error) {
	j, err := s.gatewayJobFor(ctx, actor, jobID)
	if err != nil {
		return 0, err
	}
	return s.archiveMax(ctx, j), nil
}

// gatewayTasksLLM is the gateway and its provider, or why audits can't go
// through it.
func (s *Service) gatewayTasksLLM(ctx context.Context) (gatewayTaskLLM, *AIProvider, string) {
	tl, ok := s.LLM.(gatewayTaskLLM)
	pid := s.gatewayWith(ctx, GatewayTasks)
	if !ok || pid == 0 {
		return nil, nil, "no LLM gateway that runs agent tasks is set up on this Waypoint"
	}
	p, err := s.aiProvider(ctx, pid)
	if err != nil {
		return nil, nil, "no LLM gateway that runs agent tasks is set up on this Waypoint"
	}
	return tl, p, ""
}

// gatewayAuditWhy says why an audit can't be sent to the gateway's model
// just now ("" when it can): no gateway, or it refused this key the model
// within the hour.
func (s *Service) gatewayAuditWhy(ctx context.Context, model string) string {
	return s.gatewayAuditWhyFor(ctx, model, "")
}

// gatewayAuditWhyFor checks refusal cooldowns for model and, when targetFamily
// is set, for the isolated per-family key (WP-2067 H11).
func (s *Service) gatewayAuditWhyFor(ctx context.Context, model, targetFamily string) string {
	if _, _, why := s.gatewayTasksLLM(ctx); why != "" {
		return why
	}
	checkKey := func(key, label string) string {
		if v, ok := s.gatewayRefused.Load(key); ok {
			r := v.(gatewayRefusedModel)
			if s.now().Before(r.until) {
				return fmt.Sprintf("The gateway refused %s (%s); it is asked again after %s", label, r.why, r.until.UTC().Format("15:04 UTC"))
			}
			s.gatewayRefused.Delete(key)
		}
		return ""
	}
	if why := checkKey(model, model); why != "" {
		return why
	}
	if targetFamily != "" {
		k := gatewayRefusalKey(model, targetFamily)
		if why := checkKey(k, model+" ("+targetFamily+")"); why != "" {
			return why
		}
	}
	return ""
}

// gatewaySkip says why an audit's chain passes over a gateway entry
// without sending anything ("" when it is sent), and the outcome that is:
// unavailable, or what the gateway's entry before it met this round. Busy
// and spent are the gateway's own state (its queue, its allowance), which
// its next model name would meet again after another clone and upload.
func (s *Service) gatewaySkip(ctx context.Context, a *CodeAudit, m AgentModel) (outcome, why string) {
	if why := s.gatewayAuditWhyFor(ctx, m.Model, a.targetFamily); why != "" {
		return "unavailable", why
	}
	for _, x := range a.Attempts {
		// The free pool is separate from the paid audit route: gateway/free
		// being busy or spent says nothing about gateway/audit (WP-2570).
		if x.Model == auditModelName(AgentModel{CLI: GatewayCLI, Model: gatewayFreeModel}) && m.Model != gatewayFreeModel {
			continue
		}
		if x.Round == a.Retries && strings.HasPrefix(x.Model, GatewayCLI+"/") && (x.Outcome == "busy" || x.Outcome == "spent") {
			return x.Outcome, "The gateway was " + map[string]string{"busy": "busy", "spent": "out of allowance"}[x.Outcome] + " for " + x.Model + " just before"
		}
	}
	return "", ""
}

// gatewayRefusedModel is a model the gateway refused this key, until when
// it isn't asked for.
type gatewayRefusedModel struct {
	until time.Time
	why   string
}

// GatewayTaskView is what a runner sees of its audit's task at the gateway.
type GatewayTaskView struct {
	ID     string `json:"id,omitempty"`
	Status string `json:"status"` // queued, running, succeeded, failed, cancelled; refused, unknown
	// Model is the provider/model that ran the task to its end.
	Model string          `json:"model,omitempty"`
	Text  string          `json:"text,omitempty"`
	JSON  json.RawMessage `json:"json,omitempty"`
	// ErrorKind is the gateway's kind for a failed task or its code for a
	// refused one (or the relay's: unreachable, excluded_model, no_gateway,
	// too_late, too_many), and Error its words.
	ErrorKind string `json:"error_kind,omitempty"`
	Error     string `json:"error,omitempty"`
	// RetryAfter (seconds): the same request may work after this long.
	RetryAfter int `json:"retry_after,omitempty"`
	// ServerNow, CreatedAt, and RunningAt (Unix ms, server clock) let the
	// runner compute server-measured elapsed task and running durations
	// (ServerNow - CreatedAt, ServerNow - RunningAt) without mixing two
	// machines' clocks across clock skew or runner restarts (WP-2743).
	ServerNow    int64   `json:"server_now,omitempty"`
	CreatedAt    int64   `json:"created_at,omitempty"`
	RunningAt    int64   `json:"running_at,omitempty"`
	InputTokens  int     `json:"input_tokens,omitempty"`
	OutputTokens int     `json:"output_tokens,omitempty"`
	CostUSD      float64 `json:"cost_usd,omitempty"`
}

// gatewayJob is the audit job a runner speaks for: an audit's, or an
// agentic prep trial's (WP-250), whose task is issueID.
type gatewayJob struct {
	id, auditID, issueID int64
	in                   AgentJob
	left                 time.Duration
	running              bool
}

// gatewayJobFor reads a job a runner asks the gateway about: its owner's
// own, and an audit's or a prep trial's whose model is the gateway's.
func (s *Service) gatewayJobFor(ctx context.Context, actor *Actor, id int64) (*gatewayJob, error) {
	if err := runnerActor(actor); err != nil {
		return nil, err
	}
	var owner, sourceID, timeout int64
	var started sql.NullInt64
	var state, kind, input, source string
	err := s.db.R.QueryRowContext(ctx, `SELECT owner_id, state, kind, input, source, source_id, timeout, started_at FROM runner_jobs WHERE id = ?`, id).
		Scan(&owner, &state, &kind, &input, &source, &sourceID, &timeout, &started)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != actor.User.ID) {
		return nil, notFound("job")
	}
	if err != nil {
		return nil, err
	}
	j := &gatewayJob{id: id, running: state == "running"}
	switch source {
	case auditSource:
		j.auditID = sourceID
	case prepAgentSource:
		j.issueID = sourceID
	}
	if kind != JobAudit || sourceID == 0 || (j.auditID == 0 && j.issueID == 0) || json.Unmarshal([]byte(input), &j.in) != nil || j.in.CLI != GatewayCLI {
		return nil, invalid("job %d isn't an audit through the gateway", id)
	}
	if started.Valid {
		j.left = time.Duration(timeout)*time.Second - s.now().Sub(msTime(started.Int64))
	}
	return j, nil
}

// StartGatewayTask sends a running audit job's checkout (size bytes of tar
// archive) and prompt to the gateway as an agent task, with the gateway's
// key. What to run it on, the answer's form and the models left out are
// the job's own, as Waypoint queued it, not the runner's to say. A gateway
// that doesn't take the task is a view with status refused, not an error.
func (s *Service) StartGatewayTask(ctx context.Context, actor *Actor, jobID int64, prompt string, archive io.Reader, size int64) (*GatewayTaskView, error) {
	j, err := s.gatewayJobFor(ctx, actor, jobID)
	if err != nil {
		return nil, err
	}
	if !j.running {
		return nil, invalid("job %d isn't running", jobID)
	}
	if strings.TrimSpace(prompt) == "" || len(prompt) > GatewayPromptMax {
		return nil, invalid("the task needs a prompt (up to %d KB)", GatewayPromptMax>>10)
	}
	if max := s.archiveMax(ctx, j); size <= 0 || size > max {
		return nil, kernel.Invalid("the checkout's archive is %s, and the gateway takes up to %s", humanBytes(size), humanBytes(max))
	}
	refused := func(kind, why string) (*GatewayTaskView, error) {
		return &GatewayTaskView{Status: GatewayTaskRefused, ErrorKind: kind, Error: why}, nil
	}
	tl, p, why := s.gatewayTasksLLM(ctx)
	if why != "" {
		return refused("no_gateway", why)
	}
	var sent int
	if err := s.db.R.QueryRowContext(ctx, `SELECT count(*) FROM gateway_tasks WHERE job_id = ?`, jobID).Scan(&sent); err != nil {
		return nil, err
	}
	if sent >= gatewayTasksPerJob {
		return refused("too_many", fmt.Sprintf("this job already started %d tasks", sent))
	}
	run := min(gatewayTaskRunCap(j.in.GatewayRunMax), int(j.left.Seconds())-gatewayTaskSlack)
	if run < gatewayTaskRunMin {
		return refused("too_late", "too little of the job's time is left to run a task")
	}
	cctx, cancel := context.WithTimeout(ctx, gatewayUploadTimeout)
	defer cancel()
	spec := gatewayTaskSpec{Model: j.in.Model, Prompt: prompt, Schema: j.in.JSONSchema, Timeout: run, Exclude: j.in.GatewayExclude, Weakest: j.in.GatewayWeakest,
		Priority: j.in.GatewayPriority, Paid: j.in.GatewayPaid, Arm: j.in.GatewayArm,
		Purpose: j.in.GatewayPurpose, PriorFamilies: j.in.GatewayPriorFamilies, WarmKey: j.in.GatewayWarmKey, WarmSession: j.in.GatewayWarmSession,
		Families: j.in.GatewayFamilies, ExcludeFamilies: j.in.GatewayExcludeFamilies}
	if j.issueID != 0 {
		spec.Name = "prep"
	}
	t, err := tl.CreateTask(cctx, p, spec, archive, size)
	if err != nil {
		v := gatewayRefusedView(err)
		var r *gatewayRefusal
		if errors.As(err, &r) && (r.status == http.StatusForbidden || r.status == http.StatusNotFound) {
			refKey := gatewayRefusalKey(j.in.Model, j.in.GatewayTargetFamily)
			s.gatewayRefused.Store(refKey, gatewayRefusedModel{until: s.now().Add(gatewayRefusedFor), why: excerpt(cmp(r.msg, v.ErrorKind), 120)})
		}
		if warn, n := s.gwHealth.noteCreateRefused(s.now(), v.ErrorKind, v.Error, time.Duration(v.RetryAfter)*time.Second); warn {
			s.log.WarnContext(ctx, "gateway audit: gateway unreachable", "job", jobID, "model", j.in.Model, "kind", v.ErrorKind, "errors_10m", n, "err", v.Error)
		}
		s.log.Info("gateway audit: the task was not taken", "job", jobID, "model", j.in.Model, "family", j.in.GatewayTargetFamily, "kind", v.ErrorKind, "err", err)
		return v, nil
	}
	s.gwHealth.noteCreateAdmitted(s.now())
	if !gatewayTaskIDRE.MatchString(t.ID) {
		return refused(gatewayServerError, "the gateway answered without a task id")
	}
	reportFB := 1
	if j.in.GatewayNoFeedback {
		reportFB = 0
	}
	err = s.write(ctx, actor, func(tx *tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO gateway_tasks(task_id, audit_id, issue_id, job_id, model, served_by, created_at, bar, report_feedback) VALUES (?,?,?,?,?,?,?,?,?)`,
			t.ID, nullID(j.auditID), nullID(j.issueID), jobID, j.in.Model, gatewayModelName(t.ServedBy), s.nowMS(), t.Bar, reportFB)
		return err
	})
	if err == nil && t.Bar != "" {
		s.log.Info("gateway audit: the task's bar", "job", jobID, "task", t.ID, "bar", t.Bar)
	}
	if err != nil {
		bg, stop := context.WithTimeout(context.WithoutCancel(ctx), gatewayCallTimeout)
		defer stop()
		_ = tl.CancelTask(bg, p, t.ID)
		return nil, err
	}
	if j.auditID != 0 && gatewayModelName(t.ServedBy) != "" {
		s.wakePRAuditPeerForAudit(context.WithoutCancel(ctx), j.auditID)
	}
	return s.gatewayView(ctx, j, t), nil
}

// GatewayTask reads how a job's (latest) task goes at the gateway.
func (s *Service) GatewayTask(ctx context.Context, actor *Actor, jobID int64) (*GatewayTaskView, error) {
	j, err := s.gatewayJobFor(ctx, actor, jobID)
	if err != nil {
		return nil, err
	}
	id, err := s.gatewayJobTask(ctx, jobID)
	if err != nil {
		return nil, err
	}
	tl, p, why := s.gatewayTasksLLM(ctx)
	if why != "" {
		s.gwHealth.clearJob(jobID)
		v := &GatewayTaskView{ID: id, Status: GatewayTaskFailed, ErrorKind: "no_gateway", Error: why}
		s.noteGatewayProgress(ctx, v)
		return v, nil
	}
	cctx, cancel := context.WithTimeout(ctx, gatewayCallTimeout)
	defer cancel()
	t, err := tl.Task(cctx, p, id)
	if err != nil {
		var r *gatewayRefusal
		if errors.As(err, &r) && r.status >= 400 && r.status < 500 && r.status != http.StatusTooManyRequests {
			s.gwHealth.clearJob(jobID)
			v := &GatewayTaskView{ID: id, Status: GatewayTaskFailed, ErrorKind: cmp(r.code, "not_found"), Error: r.Error()}
			s.noteGatewayProgress(ctx, v)
			return v, nil
		}
		errMsg := excerpt(aiPublicError(err), 300)
		if warn, n := s.gwHealth.notePollUnreachable(s.now(), jobID, id, errMsg); warn {
			s.log.WarnContext(ctx, "gateway audit: gateway unreachable", "job", jobID, "task", id, "errors_10m", n, "err", errMsg)
		}
		return &GatewayTaskView{ID: id, Status: GatewayTaskUnknown, ErrorKind: "unreachable", Error: errMsg, RetryAfter: int(gatewayBusyRetry.Seconds())}, nil
	}
	s.gwHealth.notePollReachable(s.now(), jobID, id)
	t.ID = id
	return s.gatewayView(ctx, j, t), nil
}

// gatewayProgress is how a running job's task goes at the gateway, for a
// person or agent asking whether a long audit still makes progress: its
// status and the tokens it has used so far. nil when the job has no task
// yet or there is no gateway; a gateway that doesn't answer in time leaves
// it unknown.
func (s *Service) gatewayProgress(ctx context.Context, jobID int64) *GatewayTaskView {
	id, err := s.gatewayJobTask(ctx, jobID)
	if err != nil {
		return nil
	}
	tl, p, why := s.gatewayTasksLLM(ctx)
	if why != "" {
		return nil
	}
	cctx, cancel := context.WithTimeout(ctx, gatewayProgressTimeout)
	defer cancel()
	t, err := tl.Task(cctx, p, id)
	if err != nil {
		return &GatewayTaskView{ID: id, Status: GatewayTaskUnknown}
	}
	v := &GatewayTaskView{ID: id, Status: gatewayWord(t.Status), Model: gatewayModelName(t.ServedBy), CostUSD: t.CostUSD}
	if t.Usage != nil {
		v.InputTokens, v.OutputTokens = t.Usage.PromptTokens, t.Usage.CompletionTokens
	}
	return v
}

// CancelGatewayTask stops a job's task at the gateway: its runner was told
// to stop, or ran out of time. A gateway that can't be told is left for
// settleAuditMode / recovery to retry via cancelGatewayTaskForJob while the
// task ends at its own timeout.
func (s *Service) CancelGatewayTask(ctx context.Context, actor *Actor, jobID int64) error {
	if _, err := s.gatewayJobFor(ctx, actor, jobID); err != nil {
		return err
	}
	id, err := s.gatewayJobTask(ctx, jobID)
	if err != nil {
		return err
	}
	// The runner only calls CancelGatewayTask when it has finished polling this
	// task. Clear per-job gateway unreachability so a prior unreachable streak
	// cannot prematurely kill a healthy local helper panel (c11719).
	s.gwHealth.clearJob(jobID)
	nextStatus := gatewayTaskCancelling
	tl, p, why := s.gatewayTasksLLM(ctx)
	if why == "" {
		cctx, cancel := context.WithTimeout(ctx, gatewayCallTimeout)
		defer cancel()
		if err := tl.CancelTask(cctx, p, id); err != nil {
			s.log.Info("gateway audit: cancel a task", "job", jobID, "task", id, "err", err)
		} else {
			nextStatus = GatewayTaskCancelled
		}
	}
	if _, uerr := s.db.W.ExecContext(context.WithoutCancel(ctx),
		`UPDATE gateway_tasks SET status = ?, polled_at = ? WHERE task_id = ? AND status NOT IN (?, ?, ?)`,
		nextStatus, s.nowMS(), id, GatewayTaskSucceeded, GatewayTaskFailed, GatewayTaskCancelled); uerr != nil {
		s.log.WarnContext(ctx, "gateway audit: record task cancellation", "task", id, "err", uerr)
	}
	return nil
}

// gatewayJobTask is the id of the last task a job started.
func (s *Service) gatewayJobTask(ctx context.Context, jobID int64) (string, error) {
	var id string
	err := s.db.R.QueryRowContext(ctx, `SELECT task_id FROM gateway_tasks WHERE job_id = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`, jobID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", notFound("task")
	}
	return id, err
}

// gatewayView is a gateway's task as its runner sees it. A task that ended
// has the model that ran it recorded; one that succeeded on a model the
// job left out (a gateway that didn't honour the exclusion) is failed here,
// because the audit must not come from the author's own family.
func (s *Service) gatewayView(ctx context.Context, j *gatewayJob, t *gatewayTask) *GatewayTaskView {
	v := &GatewayTaskView{ID: t.ID, Status: gatewayWord(t.Status), Model: gatewayModelName(t.ServedBy), CostUSD: t.CostUSD}
	if t.Usage != nil {
		v.InputTokens, v.OutputTokens = t.Usage.PromptTokens, t.Usage.CompletionTokens
	}
	if t.Result != nil {
		v.Text, v.JSON = t.Result.Text, t.Result.JSON
		if string(v.JSON) == "null" {
			v.JSON = nil
		}
	}
	if t.Error != nil {
		v.ErrorKind, v.Error = gatewayWord(t.Error.Kind), excerpt(t.Error.Message, 600)
	}
	if v.Status == GatewayTaskSucceeded {
		for _, g := range j.in.GatewayExclude {
			if gatewayGlobMatch(g, v.Model) {
				v.Status, v.ErrorKind = GatewayTaskFailed, gatewayExcludedModel
				v.Error = fmt.Sprintf("The gateway ran the audit on %s, which the job left out (%s): it is the family of the model that wrote the code.", v.Model, g)
				v.Text, v.JSON = "", nil
				break
			}
		}
		// An answer that names no model can't be shown to be the family's either
		// (Audit #2544.1).
		if v.Status == GatewayTaskSucceeded && j.in.GatewayTargetFamily != "" {
			if gotFam := modelFamilyOf(v.Model); gotFam != j.in.GatewayTargetFamily {
				v.Status, v.ErrorKind = GatewayTaskFailed, gatewayExcludedModel
				v.Error = fmt.Sprintf("The gateway ran the audit on %s (family %q), not the requested council family %q.", cmp(v.Model, "a model it didn't name"), cmp(gotFam, "other"), j.in.GatewayTargetFamily)
				v.Text, v.JSON = "", nil
			}
		}
		if v.Status == GatewayTaskSucceeded && len(j.in.GatewayFamilies) > 0 {
			gotFam := modelFamilyOf(v.Model)
			matched := gotFam != "" && slices.Contains(j.in.GatewayFamilies, gotFam)
			if !matched && gotFam == "" && v.Model != "" {
				lowModel := strings.ToLower(v.Model)
				for _, reqFam := range j.in.GatewayFamilies {
					if !isKnownGatewayFamily(reqFam) && familyWordIn(lowModel, reqFam) {
						matched = true
						break
					}
				}
			}
			if !matched {
				v.Status, v.ErrorKind = GatewayTaskFailed, gatewayExcludedModel
				v.Error = fmt.Sprintf("The gateway ran the audit on %s (family %q), outside requested families %v.", cmp(v.Model, "a model it didn't name"), cmp(gotFam, "other"), j.in.GatewayFamilies)
				v.Text, v.JSON = "", nil
			}
		}
		if v.Status == GatewayTaskSucceeded && len(j.in.GatewayExcludeFamilies) > 0 {
			gotFam := modelFamilyOf(v.Model)
			excluded := gotFam != "" && slices.Contains(j.in.GatewayExcludeFamilies, gotFam)
			if !excluded && gotFam == "" && v.Model != "" {
				lowModel := strings.ToLower(v.Model)
				for _, exFam := range j.in.GatewayExcludeFamilies {
					if !isKnownGatewayFamily(exFam) && familyWordIn(lowModel, exFam) {
						excluded = true
						gotFam = exFam
						break
					}
				}
			}
			if excluded {
				v.Status, v.ErrorKind = GatewayTaskFailed, gatewayExcludedModel
				v.Error = fmt.Sprintf("The gateway ran the audit on %s (family %q), which the job excluded.", v.Model, gotFam)
				v.Text, v.JSON = "", nil
			}
		}
	}
	s.noteGatewayProgress(ctx, v)
	recordServedBy := func() {
		if v.Model == "" {
			return
		}
		var cur string
		if s.db.R.QueryRowContext(ctx, `SELECT served_by FROM gateway_tasks WHERE task_id = ?`, v.ID).Scan(&cur) == nil && cur == v.Model {
			return
		}
		res, err := s.db.W.ExecContext(ctx, `UPDATE gateway_tasks SET served_by = ? WHERE task_id = ? AND served_by != ?`, v.Model, v.ID, v.Model)
		if err != nil {
			s.log.WarnContext(ctx, "gateway audit: record the task's model", "task", v.ID, "err", err)
		} else if n, _ := res.RowsAffected(); n > 0 && j.auditID != 0 {
			s.wakePRAuditPeerForAudit(context.WithoutCancel(ctx), j.auditID)
		}
	}
	switch v.Status {
	case "queued", "running":
		recordServedBy()
		v.Text, v.JSON = "", nil
		return v
	case GatewayTaskSucceeded:
	case GatewayTaskFailed, GatewayTaskCancelled:
		if v.ErrorKind == "" {
			v.ErrorKind = cmp(map[string]string{GatewayTaskCancelled: "cancelled"}[v.Status], gatewayServerError)
		}
		if v.Status == GatewayTaskFailed && v.ErrorKind == "cancelled" {
			v.ErrorKind = "interrupted"
			v.Error = "The gateway stopped the task's sandbox under it (" + cmp(v.Error, "the task was cancelled") + "); it is safe to send again"
		}
	default:
		v.Status, v.RetryAfter = GatewayTaskUnknown, int(gatewayBusyRetry.Seconds())
		return v
	}
	recordServedBy()
	return v
}

// noteGatewayProgress keeps how a task goes as its runner just heard it:
// its status, its tokens and when they last grew, for /wp review (WP-562)
// to read without asking the gateway inside a hook. Bookkeeping only: a
// failed write loses one look.
//
// running_at records the first instant status="running" was observed and is
// never overwritten or backdated from queue wait (WP-2743, c11875). A start
// missed during a poll gap (a runner handoff) makes this clock late: the
// gateway still ends the task at its own timeout_seconds (gatewayTaskRunCap).
//
// A final state stays, and only a final state replaces "cancelling": a later
// "running" or "queued" answer would count a stopped task as active again.
func (s *Service) noteGatewayProgress(ctx context.Context, v *GatewayTaskView) {
	if v.ID == "" || v.Status == GatewayTaskRefused {
		return
	}
	now := s.nowMS()
	in, out := int64(v.InputTokens), int64(v.OutputTokens)
	var createdAt, runningAt int64
	if v.Status == "" || v.Status == GatewayTaskUnknown {
		// Still stamp polled_at and return created_at/running_at without
		// clobbering a previously observed status (e.g. "running"), so the
		// runner always gets server-measured task/running ages even if the
		// gateway literally reports "unknown" or "".
		if err := s.db.W.QueryRowContext(ctx, `UPDATE gateway_tasks SET polled_at = ? WHERE task_id = ? RETURNING created_at, running_at`,
			now, v.ID).Scan(&createdAt, &runningAt); err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.log.WarnContext(ctx, "gateway audit: read task timestamps", "task", v.ID, "err", err)
		}
	} else {
		if err := s.db.W.QueryRowContext(ctx, `UPDATE gateway_tasks SET
			status = CASE WHEN status IN (?, ?, ?) OR (status = ? AND ? NOT IN (?, ?, ?)) THEN status ELSE ? END,
			polled_at = ?,
			running_at = CASE WHEN ? = 'running' AND running_at = 0 THEN ? ELSE running_at END,
			grew_at = CASE WHEN ? + ? > input_tokens + output_tokens THEN ? ELSE grew_at END,
			input_tokens = max(input_tokens, ?), output_tokens = max(output_tokens, ?) WHERE task_id = ?
			RETURNING created_at, running_at`,
			GatewayTaskSucceeded, GatewayTaskFailed, GatewayTaskCancelled,
			gatewayTaskCancelling, v.Status, GatewayTaskSucceeded, GatewayTaskFailed, GatewayTaskCancelled, v.Status,
			now,
			v.Status, now,
			in, out, now, in, out, v.ID).Scan(&createdAt, &runningAt); err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.log.WarnContext(ctx, "gateway audit: note the task's progress", "task", v.ID, "err", err)
		}
	}
	v.ServerNow = now
	if createdAt > 0 {
		v.CreatedAt = createdAt
	}
	if runningAt > 0 {
		v.RunningAt = runningAt
	}
}

// gatewayRefusedView reads why the gateway took no task. Busy answers
// carry how long to wait before sending it again.
func gatewayRefusedView(err error) *GatewayTaskView {
	v := &GatewayTaskView{Status: GatewayTaskRefused, Error: excerpt(aiPublicError(err), 300)}
	var r *gatewayRefusal
	if !errors.As(err, &r) {
		v.ErrorKind, v.RetryAfter = "unreachable", int(gatewayBusyRetry.Seconds())
		return v
	}
	v.Error = r.Error()
	wait := int(max(r.retryAfter, gatewayBusyRetry).Seconds())
	switch {
	case r.code == gatewayNoModelAtBar:
		v.ErrorKind = gatewayNoModelAtBar
		if r.retryAfter > 0 {
			v.RetryAfter = wait
		}
	case r.code == gatewayNoMatchingFamily:
		v.ErrorKind = gatewayNoMatchingFamily
		if r.retryAfter > 0 {
			v.RetryAfter = wait
		}
	case r.status == http.StatusTooManyRequests && r.code == "quota":
		v.ErrorKind = "quota"
	case r.status == http.StatusTooManyRequests:
		v.ErrorKind, v.RetryAfter = cmp(r.code, "rate_limit"), wait
	case r.status >= 500:
		v.ErrorKind, v.RetryAfter = "unavailable", wait
	case r.status == http.StatusRequestTimeout:
		v.ErrorKind, v.RetryAfter = "intake_timeout", int(max(r.retryAfter, gatewayIntakeRetry).Seconds())
	case r.status == http.StatusUnauthorized:
		v.ErrorKind = "auth"
	case r.status == http.StatusForbidden:
		v.ErrorKind = cmp(r.code, "permission")
	case r.status == http.StatusNotFound:
		v.ErrorKind = cmp(r.code, "not_found")
	case r.status == http.StatusRequestEntityTooLarge:
		v.ErrorKind = cmp(r.code, "body_too_large")
	default:
		v.ErrorKind = cmp(r.code, "invalid_request")
	}
	return v
}

// gatewayQueuedTooLong is the gateway_error of a task its runner stopped
// after it waited GatewayQueueMax in the gateway's queue (WP-2101): the
// gateway is backed up, which is busy, so a chain with no local fallback
// left is tried again later rather than failed.
const gatewayQueuedTooLong = "queued_too_long"

// GatewayStalled is the gateway_error of a task stopped after staying in
// running past its GatewayRunMax bound without finishing (WP-2743): the
// gateway is stuck in cooldown/retry loops or a stalled sandbox, so Waypoint
// cancels the remote task, records an outage-backed timeout, and fails over
// to the next audit model slot.
const GatewayStalled = "gateway_stalled"

// gatewayServerError is the gateway_error of a task that failed at the
// gateway's providers (an upstream 5xx, every model cooling down). Its
// outcome is model, as the chain's next model may do, but it is an outage.
const gatewayServerError = "server"

// GatewayQueueMax is the queue timeout enforced on every gateway audit job
// (both server-sent and runner default) so no task sits queued at the gateway
// for hours (WP-2101, WP-2362, Audit #4380.22).
const GatewayQueueMax = 20 * time.Minute

// Running-state wall-clock caps enforced on gateway audit jobs once a task
// enters status="running" (WP-2743):
//   - GatewayRunMax (30m): default cap for gateway/audit and named models.
//   - GatewayFreeRunMax (25m): tighter cap for gateway/free tasks.
//   - GatewayFootprintRunMax (25m) / gatewayFootprintFreeRunMax (20m): tighter
//     caps for lightweight AuditFootprint scope checks.
//   - checkGatewayRunMax (15m): cap for AuditCheck mark verification (with
//     the queue cap, under 30m checkPatience; claim, clone and upload time
//     count against checkPatience too, so it can still end the check first).
//   - gatewayTaskRunSlack (2m): buffer added to OpenLLMs timeout_seconds so
//     the runner's GatewayRunMax watchdog cancels cleanly and records
//     GatewayStalled first while still bounding orphaned tasks if a runner dies.
const (
	GatewayRunMax              = 30 * time.Minute
	GatewayFreeRunMax          = 25 * time.Minute
	GatewayFootprintRunMax     = 25 * time.Minute
	gatewayFootprintFreeRunMax = 20 * time.Minute
	checkGatewayRunMax         = 15 * time.Minute
	gatewayTaskRunSlack        = 2 * time.Minute
	// Runner-shared gateway phase bounds so the outer job ceiling
	// (gatewayAuditTimeout) and the runner's admit/upload/resend bounds
	// stay in sync.
	GatewayAdmitWait           = 10 * time.Minute
	GatewayRunnerUploadTimeout = 12 * time.Minute
	GatewayResends             = 2
)

// isGatewayTerminalStatus reports whether status is a final gateway task state.
// Any other status (including "", "queued", "running", "cancelling", or a
// newer gateway's non-terminal status such as "paused") is treated as
// non-terminal so remote cancellation never skips an uncancelled remote task.
func isGatewayTerminalStatus(status string) bool {
	return status == GatewayTaskSucceeded || status == GatewayTaskFailed || status == GatewayTaskCancelled
}

// isGatewayRunnerDoneStatus reports whether the runner is no longer polling
// this gateway task because the task either reached a terminal status or the
// runner already requested cancellation via CancelGatewayTask.
func isGatewayRunnerDoneStatus(status string) bool {
	return isGatewayTerminalStatus(status) || status == gatewayTaskCancelling
}

const (
	// gatewayTerminalPanelGrace bounds how long a running gateway audit job
	// with a local helper panel may remain running after its gateway task
	// ended (cancelled, cancelling, or failed) while hx.finish() waits for the
	// panel and second reads. Strictly exceeds the runner's hard panel+read
	// ceiling (helperPanelBudgetMax 25m + helperReadBudget 15m = 40m) so a
	// healthy panel is never killed early (c11719).
	gatewayTerminalPanelGrace = 45 * time.Minute

	// gatewayTerminalJoinGrace bounds how long a running gateway audit job
	// with helpers (panel and/or verify) may remain running after its gateway
	// task succeeded while hx.join() runs panel rest, verify (9m30s), and
	// combine (3m) (40m + 12m30s = 52m30s, plus slack).
	gatewayTerminalJoinGrace = 60 * time.Minute

	// gatewayTerminalFailedGrace bounds how long a running gateway audit job
	// without a helper panel may remain running after a failed gateway task
	// before silent-poll recovery, covering an interrupted resend's worst-case
	// admit wait plus upload (GatewayAdmitWait 10m + GatewayRunnerUploadTimeout
	// 12m = 22m, plus slack).
	gatewayTerminalFailedGrace = 30 * time.Minute
)

func gatewayPostTaskGrace(status string, hasHelperPanel, hasHelperPost bool) time.Duration {
	switch status {
	case GatewayTaskSucceeded:
		if hasHelperPost {
			return gatewayTerminalJoinGrace
		}
	case GatewayTaskFailed:
		if hasHelperPanel {
			return gatewayTerminalPanelGrace
		}
		return gatewayTerminalFailedGrace
	case GatewayTaskCancelled, gatewayTaskCancelling:
		if hasHelperPanel {
			return gatewayTerminalPanelGrace
		}
	}
	return 0
}

func gatewayAuditRunMax(purpose, model string) time.Duration {
	switch purpose {
	case AuditCheck:
		return checkGatewayRunMax
	case AuditFootprint:
		if model == gatewayFreeModel {
			return gatewayFootprintFreeRunMax
		}
		return GatewayFootprintRunMax
	}
	if model == gatewayFreeModel {
		return GatewayFreeRunMax
	}
	return GatewayRunMax
}

func gatewayQueueMaxForJob(queueMaxSecs int64) time.Duration {
	if queueMaxSecs > 0 {
		return time.Duration(queueMaxSecs) * time.Second
	}
	return GatewayQueueMax
}

func gatewayRunMaxForJob(runMaxSecs int64) time.Duration {
	if runMaxSecs > 0 {
		return time.Duration(runMaxSecs) * time.Second
	}
	return GatewayRunMax
}

func gatewayTaskRunCap(runMaxSecs int64) int {
	if runMaxSecs <= 0 || runMaxSecs >= gatewayTaskRunMax {
		return gatewayTaskRunMax
	}
	return min(gatewayTaskRunMax, int(runMaxSecs)+int(gatewayTaskRunSlack/time.Second))
}

// gatewayOutcome sorts a gateway audit's failure by the kind its runner
// reported, as auditFailureKind sorts a CLI's by its words: spent (the
// gateway's allowance), busy (the chain may try it again later), unreadable
// (an answer not in the findings form), timeout, or model (another model
// may do). Never error: nothing here says the audit itself can't be done.
func gatewayOutcome(kind string) string {
	switch kind {
	case "quota":
		return "spent"
	case "rate_limit", "blocked", "unavailable", "queue_full", "unreachable", "interrupted", "intake_timeout", gatewayQueuedTooLong:
		return "busy"
	case "invalid_output":
		return "unreadable"
	case "timeout", "too_late", GatewayStalled:
		return "timeout"
	}
	return "model"
}

// gatewayAnswered and gatewayAnsweredEmpty are gateway_tasks.answered: the
// task's answer is its audit's findings, and (empty) it raised none at all,
// before any severity floor or cap, so the sweep reports it as no_findings.
const (
	gatewayAnswered      = 1
	gatewayAnsweredEmpty = 2
)

// gatewayAuditAnswered records that a job's task gave its audit's findings
// (so the sweep below reports on it), raised being how many the answer
// had, and answers the audit's model name: gateway/ and the model that
// ran it.
func (s *Service) gatewayAuditAnswered(ctx context.Context, jobID int64, asked AgentModel, raised int) string {
	var id, served string
	err := s.db.R.QueryRowContext(ctx, `SELECT task_id, served_by FROM gateway_tasks WHERE job_id = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`, jobID).Scan(&id, &served)
	if err != nil {
		return auditModelName(asked)
	}
	answered := gatewayAnswered
	if raised == 0 {
		answered = gatewayAnsweredEmpty
	}
	if _, err := s.db.W.ExecContext(ctx, `UPDATE gateway_tasks SET answered = ? WHERE task_id = ?`, answered, id); err != nil {
		s.log.WarnContext(ctx, "gateway audit: record the answer", "task", id, "err", err)
	}
	if served == "" {
		return auditModelName(asked)
	}
	return GatewayCLI + "/" + served
}

// reportAuditFeedback sends the gateway a report for each task whose
// audit's findings were marked since its last report (or that never had
// one): fixed or confirmed held up, rejected did not. A task whose answer
// raised nothing is reported once, as no_findings (WP-1230). The same
// rules as the review requests' reports (ReportReviewFeedback), which
// calls it.
func (s *Service) reportAuditFeedback(ctx context.Context, fl feedbackLLM, p *AIProvider) {
	now := s.now()
	rows, err := s.db.R.QueryContext(ctx, `
		SELECT g.task_id, g.created_at, g.tries, g.verified, g.false_positives, g.reported_at IS NOT NULL,
			COALESCE(SUM(CASE WHEN f.state IN ('fixed', 'confirmed') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN f.state = 'rejected' THEN 1 ELSE 0 END), 0),
			g.answered = ? AND count(f.id) = 0
		FROM gateway_tasks g
		LEFT JOIN code_audit_findings f ON f.audit_id = g.audit_id
			AND (f.origin_audit_id IS NULL OR f.origin_audit_id = g.audit_id)
		WHERE g.answered IN (?, ?) AND g.report_feedback = 1 AND g.created_at >= ? AND g.next_try_at <= ?
		GROUP BY g.task_id
		ORDER BY g.created_at`, gatewayAnsweredEmpty, gatewayAnswered, gatewayAnsweredEmpty, now.Add(-feedbackWindow).UnixMilli(), now.UnixMilli())
	if err != nil {
		s.log.WarnContext(ctx, "audit feedback: read the findings", "err", err)
		return
	}
	var due []reviewFeedbackDue
	for rows.Next() {
		var d reviewFeedbackDue
		if err := rows.Scan(&d.id, &d.createdAt, &d.tries, &d.sentVerified, &d.sentFP, &d.everReported, &d.verified, &d.falsePos, &d.noFindings); err != nil {
			rows.Close()
			s.log.WarnContext(ctx, "audit feedback: read the findings", "err", err)
			return
		}
		if !feedbackDue(d) {
			continue
		}
		if due = append(due, d); len(due) == feedbackBatch {
			break
		}
	}
	rows.Close()
	if rows.Err() != nil {
		return
	}
	s.sendFeedback(ctx, fl, p, due, gatewayTaskReports)
}

var gatewayTaskReports = feedbackStore{
	took:   `UPDATE gateway_tasks SET verified = ?, false_positives = ?, reported_at = ?, tries = 0, next_try_at = 0, error = '' WHERE task_id = ?`,
	failed: `UPDATE gateway_tasks SET tries = tries + 1, next_try_at = ?, error = ? WHERE task_id = ?`,
}

// gatewayJobHealth tracks recent gateway reachability for one running job.
type gatewayJobHealth struct {
	taskID        string
	unreachableAt time.Time
	lastErrorAt   time.Time
	lastError     string
	windowErrs    []time.Time
	lastReachable time.Time
}

// gatewayHealth tracks gateway poll/create unreachability and HTTP 429/503
// backpressure in memory so claims, status views, and health checks react
// promptly without extra schema or polling overhead (WP-2362).
type gatewayHealth struct {
	mu                  sync.Mutex
	jobs                map[int64]*gatewayJobHealth
	globalErrs          []time.Time
	lastGlobalErr       string
	lastGlobalWarnAt    time.Time
	backpressureUntil   time.Time
	backpressureKind    string
	backpressureErr     string
	backpressurePending bool
}

func pruneTimes(ts []time.Time, cutoff time.Time) []time.Time {
	n := 0
	for _, t := range ts {
		if !t.Before(cutoff) {
			ts[n] = t
			n++
		}
	}
	return ts[:n]
}

func (h *gatewayHealth) pruneJobsLocked(now time.Time) {
	if len(h.jobs) <= 32 {
		return
	}
	cutoff := now.Add(-2 * time.Hour)
	for id, j := range h.jobs {
		latest := j.lastErrorAt
		if j.lastReachable.After(latest) {
			latest = j.lastReachable
		}
		if latest.Before(cutoff) {
			delete(h.jobs, id)
		}
	}
}

func (h *gatewayHealth) notePollUnreachable(now time.Time, jobID int64, taskID, errMsg string) (warnNow bool, windowCount int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	cutoff := now.Add(-gatewayHealthWindow)
	h.globalErrs = append(pruneTimes(h.globalErrs, cutoff), now)
	h.lastGlobalErr = errMsg
	if h.jobs == nil {
		h.jobs = map[int64]*gatewayJobHealth{}
	}
	j := h.jobs[jobID]
	if j == nil {
		j = &gatewayJobHealth{}
		h.jobs[jobID] = j
	}
	j.taskID = taskID
	if j.unreachableAt.IsZero() {
		j.unreachableAt = now
	}
	j.lastErrorAt = now
	j.lastError = errMsg
	j.windowErrs = append(pruneTimes(j.windowErrs, cutoff), now)
	h.pruneJobsLocked(now)
	windowCount = len(h.globalErrs)
	if windowCount >= gatewayWarnErrThreshold && (h.lastGlobalWarnAt.IsZero() || now.Sub(h.lastGlobalWarnAt) >= gatewayWarnCooldown) {
		h.lastGlobalWarnAt = now
		warnNow = true
	}
	return warnNow, windowCount
}

func (h *gatewayHealth) notePollReachable(now time.Time, jobID int64, taskID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if j := h.jobs[jobID]; j != nil {
		j.taskID = taskID
		j.unreachableAt = time.Time{}
		j.lastReachable = now
	}
}

func (h *gatewayHealth) noteCreateRefused(now time.Time, kind, errMsg string, retryAfter time.Duration) (warnNow bool, windowCount int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if kind == "unavailable" || kind == "unreachable" {
		cutoff := now.Add(-gatewayHealthWindow)
		h.globalErrs = append(pruneTimes(h.globalErrs, cutoff), now)
		h.lastGlobalErr = errMsg
		windowCount = len(h.globalErrs)
		if windowCount >= gatewayWarnErrThreshold && (h.lastGlobalWarnAt.IsZero() || now.Sub(h.lastGlobalWarnAt) >= gatewayWarnCooldown) {
			h.lastGlobalWarnAt = now
			warnNow = true
		}
	}
	switch kind {
	case "rate_limit", "queue_full", "unavailable", "blocked", "unreachable":
		if retryAfter > 0 {
			until := now.Add(min(retryAfter, gatewayBackpressureMax))
			if until.After(h.backpressureUntil) {
				h.backpressureUntil = until
				h.backpressureKind = kind
				h.backpressureErr = errMsg
				h.backpressurePending = true
			}
		}
	}
	return warnNow, windowCount
}

func (h *gatewayHealth) noteCreateAdmitted(now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.backpressureUntil = time.Time{}
	h.backpressureKind = ""
	h.backpressureErr = ""
	h.backpressurePending = false
}

func (h *gatewayHealth) clearJob(jobID int64) {
	h.mu.Lock()
	delete(h.jobs, jobID)
	h.mu.Unlock()
}

func (h *gatewayHealth) backpressure(now time.Time) (until time.Time, kind, errMsg string, active bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if now.Before(h.backpressureUntil) {
		return h.backpressureUntil, h.backpressureKind, h.backpressureErr, true
	}
	return time.Time{}, "", "", false
}

func (h *gatewayHealth) takeExpiredBackpressure(now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.backpressurePending && !now.Before(h.backpressureUntil) {
		h.backpressurePending = false
		h.backpressureUntil = time.Time{}
		h.backpressureKind = ""
		h.backpressureErr = ""
		return true
	}
	return false
}

func (h *gatewayHealth) jobUnreachable(now time.Time, jobID int64) (since time.Time, errMsg string, windowCount int, active bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	j := h.jobs[jobID]
	if j == nil {
		return time.Time{}, "", 0, false
	}
	cutoff := now.Add(-gatewayHealthWindow)
	j.windowErrs = pruneTimes(j.windowErrs, cutoff)
	windowCount = len(j.windowErrs)
	if !j.unreachableAt.IsZero() {
		return j.unreachableAt, j.lastError, windowCount, true
	}
	if windowCount >= gatewayJobFlapThreshold && now.Sub(j.lastErrorAt) < 2*time.Minute {
		return j.windowErrs[0], j.lastError, windowCount, true
	}
	return time.Time{}, "", windowCount, false
}

func (h *gatewayHealth) globalSummary(now time.Time) (windowCount int, lastErr string, bpUntil time.Time, bpKind string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	cutoff := now.Add(-gatewayHealthWindow)
	h.globalErrs = pruneTimes(h.globalErrs, cutoff)
	windowCount = len(h.globalErrs)
	lastErr = h.lastGlobalErr
	if now.Before(h.backpressureUntil) {
		bpUntil = h.backpressureUntil
		bpKind = h.backpressureKind
	}
	return windowCount, lastErr, bpUntil, bpKind
}

// gatewaySlotStats summarizes live gateway audit slot occupancy and capacity.
// active counts jobs actually executing (or freshly claimed/uploading);
// queuedAtGateway and unreachable jobs are separated so wedged tasks cannot
// cause head-of-line blocking under the active limit (WP-2362).
type gatewaySlotStats struct {
	limit             int
	maxTotal          int
	active            int
	queuedAtGateway   int
	unreachable       int
	total             int
	backpressure      bool
	backpressureUntil time.Time
	backpressureKind  string
}

// effectiveLimit returns the active concurrency limit, defaulting to
// GatewayTasksInFlight when unset (Audit #4380.23).
func (st gatewaySlotStats) effectiveLimit() int {
	if st.limit > 0 {
		return st.limit
	}
	return GatewayTasksInFlight
}

// gatewayFull reports whether runners should stop claiming new gateway audits.
// Unreachable jobs are excluded from the maxTotal safety cap so
// wedged zombies never block new claims while active capacity is free (Audit #4380.1).
func (st gatewaySlotStats) gatewayFull() bool {
	return st.backpressure || st.active >= st.effectiveLimit() || (st.active+st.queuedAtGateway) >= st.maxTotal
}

// prepFull reports whether runners should hold surplus prep trials so audits
// keep prepAgentReserve active places.
func (st gatewaySlotStats) prepFull() bool {
	return st.gatewayFull() || st.active >= st.effectiveLimit()-prepAgentReserve
}

type gatewayJobClass int

const (
	gwJobActive gatewayJobClass = iota
	gwJobQueued
	gwJobRunningStalled
	gwJobFinishing
	gwJobUnreachable
	gwJobSilentPoll
	gwJobNoTask
)

type gatewayJobClassification struct {
	class        gatewayJobClass
	dur          time.Duration
	queueMax     time.Duration
	runMax       time.Duration
	recoverAfter time.Duration
	unreachErr   string
	unreachCount int
}

// gatewayJobSnapshot is the per-job state read by gatewaySlotState,
// isQueuedOrUnreachableGatewayAudit, and inspectGatewayAudits for canonical
// classification by classifyGatewayJob.
type gatewayJobSnapshot struct {
	jobID          int64
	startedAt      int64
	taskID         string
	status         string
	createdAt      int64
	runningAt      int64
	polledAt       int64
	queueMaxSecs   int64
	runMaxSecs     int64
	hasHelperPanel bool
	hasHelperPost  bool
}

// gatewayJobInputColsSQL extracts the per-job gateway watchdog and helper
// flags from runner_jobs j.input so every caller of classifyGatewayJob reads
// the exact same fields without loading the full prompt JSON into memory.
const gatewayJobInputColsSQL = `
	CASE WHEN json_valid(j.input) THEN coalesce(CAST(json_extract(j.input, '$.gateway_queue_max') AS INTEGER), 0) ELSE 0 END,
	CASE WHEN json_valid(j.input) THEN coalesce(CAST(json_extract(j.input, '$.gateway_run_max') AS INTEGER), 0) ELSE 0 END,
	CASE WHEN json_valid(j.input) AND json_type(j.input, '$.helpers.panel') = 'array' AND json_array_length(j.input, '$.helpers.panel') > 0 THEN 1 ELSE 0 END,
	CASE WHEN json_valid(j.input) AND (
		(json_type(j.input, '$.helpers.panel') = 'array' AND json_array_length(j.input, '$.helpers.panel') > 0)
		OR json_extract(j.input, '$.helpers.verify') = 1
	) THEN 1 ELSE 0 END`

// classifyGatewayJob is the single canonical classification of a running
// gateway audit job shared by gatewaySlotState, isQueuedOrUnreachableGatewayAudit,
// and inspectGatewayAudits so thresholds, ordering, and guards never drift
// (Audit #4380.21, WP-2743).
func (s *Service) classifyGatewayJob(now time.Time, snap gatewayJobSnapshot) gatewayJobClassification {
	nowMS := now.UnixMilli()
	// Phase 2: once the gateway task has ended (succeeded, failed, cancelled)
	// or the runner called CancelGatewayTask (cancelling), the runner is no
	// longer polling OpenLLMs and no longer holds an active gateway slot.
	// Protect legitimate local post-task work (hx.finish() for helper panels,
	// hx.join() for verify/combine, or interrupted resends on failed tasks)
	// while still recovering genuinely stranded runners past their grace
	// window (c11702, c11719).
	if snap.taskID != "" && isGatewayRunnerDoneStatus(snap.status) {
		lastAt := snap.polledAt
		if lastAt <= 0 {
			lastAt = snap.createdAt
		}
		if lastAt > 0 {
			grace := gatewayPostTaskGrace(snap.status, snap.hasHelperPanel, snap.hasHelperPost)
			silentAfter := max(gatewayPollStaleAfter, grace)
			recoverAfter := silentAfter + (gatewayServerSilentPollRecover - gatewayPollStaleAfter)
			if staleDur := time.Duration(nowMS-lastAt) * time.Millisecond; staleDur >= silentAfter {
				return gatewayJobClassification{
					class:        gwJobSilentPoll,
					dur:          staleDur,
					recoverAfter: recoverAfter,
				}
			}
		}
		return gatewayJobClassification{class: gwJobFinishing}
	}
	// Phase 1: the gateway task is active/polling (or not yet created).
	// One failed poll marks a job unreachable until its next good poll, and
	// a short Waypoint or gateway blip fails every job's poll at once while
	// their tasks keep running. Only a sustained outage (gatewayPollStaleAfter)
	// or repeated errors (gatewayJobFlapThreshold) makes a job unreachable, for
	// every caller: the slot gate, sibling cancellation and the doctor (4423.1).
	if since, errMsg, n, unreach := s.gwHealth.jobUnreachable(now, snap.jobID); unreach &&
		(now.Sub(since) >= gatewayPollStaleAfter || n >= gatewayJobFlapThreshold) {
		return gatewayJobClassification{
			class:        gwJobUnreachable,
			dur:          now.Sub(since),
			unreachErr:   errMsg,
			unreachCount: n,
		}
	}
	if snap.taskID != "" && snap.polledAt > 0 {
		if staleDur := time.Duration(nowMS-snap.polledAt) * time.Millisecond; staleDur >= gatewayPollStaleAfter {
			return gatewayJobClassification{
				class:        gwJobSilentPoll,
				dur:          staleDur,
				recoverAfter: gatewayServerSilentPollRecover,
			}
		}
	}
	// Once a task has entered running (runningAt > 0), keep it in the running
	// lifecycle across running, running->queued retries/flaps, and unrecognized
	// non-terminal statuses like "paused": measure strictly from runningAt
	// against runMax so queue time is never mixed with running time and a brief
	// running->queued flap never triggers queued_too_long recovery (c11757,
	// c11875).
	if snap.runningAt > 0 {
		runDur := time.Duration(nowMS-snap.runningAt) * time.Millisecond
		runMax := gatewayRunMaxForJob(snap.runMaxSecs)
		if runDur >= runMax {
			return gatewayJobClassification{class: gwJobRunningStalled, dur: runDur, runMax: runMax}
		}
		return gatewayJobClassification{class: gwJobActive}
	}
	if snap.status == "queued" {
		var qDur time.Duration
		if snap.createdAt > 0 {
			qDur = time.Duration(nowMS-snap.createdAt) * time.Millisecond
		}
		return gatewayJobClassification{class: gwJobQueued, dur: qDur, queueMax: gatewayQueueMaxForJob(snap.queueMaxSecs)}
	}
	if snap.status == "running" {
		// Pre-migration row with running_at=0 before its next 10s poll stamps
		// running_at=now (silent non-polling rows are already caught above by
		// gwJobSilentPoll). Never charge unknown prior queue wait as run time.
		return gatewayJobClassification{class: gwJobActive}
	}
	if snap.taskID != "" {
		// Unrecognized or empty non-terminal gateway status (e.g. "paused",
		// mapped to GatewayTaskUnknown for the runner while stored raw in
		// gateway_tasks) on a task that never entered running: bound by
		// max(runMax, queueMax) from created_at so it cannot hang until the
		// 4h10m job deadline (Audit #5892.2).
		if snap.createdAt > 0 {
			dur := time.Duration(nowMS-snap.createdAt) * time.Millisecond
			limit := max(gatewayRunMaxForJob(snap.runMaxSecs), gatewayQueueMaxForJob(snap.queueMaxSecs))
			if dur >= limit {
				return gatewayJobClassification{class: gwJobRunningStalled, dur: dur, runMax: limit}
			}
		}
	}
	if snap.taskID == "" && snap.startedAt > 0 {
		noTaskRecover := gatewayServerNoTaskRecover
		if snap.hasHelperPanel {
			noTaskRecover = max(noTaskRecover, gatewayTerminalPanelGrace+15*time.Minute)
		}
		if noTaskDur := time.Duration(nowMS-snap.startedAt) * time.Millisecond; noTaskDur >= noTaskRecover {
			return gatewayJobClassification{class: gwJobNoTask, dur: noTaskDur}
		}
	}
	return gatewayJobClassification{class: gwJobActive}
}

// gatewayTaskLimit returns the active gateway concurrency limit from the cached
// /key response (clamped to [1, gatewayTasksInFlightCeiling]), falling back to
// GatewayTasksInFlight when unreported. Never blocks runner polls on network
// I/O; triggers an async refresh when the cache is cold or stale (WP-2005, WP-2362).
func (s *Service) gatewayTaskLimit(ctx context.Context) int {
	if _, ok := s.LLM.(taskLimitsLLM); !ok {
		return GatewayTasksInFlight
	}
	if _, ok := s.LLM.(gatewayTaskLLM); !ok {
		return GatewayTasksInFlight
	}
	pid := s.gatewayWith(ctx, GatewayTasks)
	if pid == 0 {
		return GatewayTasksInFlight
	}
	limit := GatewayTasksInFlight
	needRefresh := true
	if v, ok := s.gatewayLimits.Load(pid); ok {
		c := v.(cachedGatewayLimits)
		if c.lim.TasksInFlight > 0 {
			limit = min(c.lim.TasksInFlight, gatewayTasksInFlightCeiling)
		}
		ttl := gatewayLimitsTTL
		if c.failed {
			ttl = gatewayLimitsRetry
		}
		if s.now().Sub(c.at) <= ttl {
			needRefresh = false
		}
	}
	if needRefresh && s.gatewayLimitsRefreshing.CompareAndSwap(false, true) {
		bg := context.WithoutCancel(ctx)
		s.goBG(func() {
			defer s.gatewayLimitsRefreshing.Store(false)
			s.GatewayTaskLimits(bg)
		})
	}
	return limit
}

// gatewaySlotState classifies all running gateway audit runner jobs into
// active execution slots vs queued-at-gateway and unreachable tasks
// alongside the dynamic gateway limit and backpressure state (WP-2005, WP-2362).
func (s *Service) gatewaySlotState(ctx context.Context) (gatewaySlotStats, error) {
	now := s.now()
	limit := s.gatewayTaskLimit(ctx)
	st := gatewaySlotStats{
		limit:    limit,
		maxTotal: max(GatewayLaneSlots, limit*2),
	}
	if until, kind, _, bp := s.gwHealth.backpressure(now); bp {
		st.backpressure = true
		st.backpressureUntil = until
		st.backpressureKind = kind
	}
	// #nosec G202 -- gatewayJobInputColsSQL is a fixed SQL constant.
	rows, err := s.db.R.QueryContext(ctx, `SELECT j.id, coalesce(j.started_at, j.created_at),
		coalesce(gt.task_id, ''), coalesce(gt.status, ''),
		coalesce(gt.created_at, 0), coalesce(gt.running_at, 0), coalesce(gt.polled_at, 0),`+gatewayJobInputColsSQL+`
		FROM runner_jobs j
		LEFT JOIN gateway_tasks gt ON gt.rowid = (
			SELECT g2.rowid FROM gateway_tasks g2
			WHERE g2.job_id = j.id
			ORDER BY g2.created_at DESC, g2.rowid DESC
			LIMIT 1
		)
		WHERE j.state = 'running' AND j.kind = ? AND j.cli = ?`, JobAudit, GatewayCLI)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var snap gatewayJobSnapshot
		var hasPanel, hasPost int
		if err := rows.Scan(&snap.jobID, &snap.startedAt, &snap.taskID, &snap.status, &snap.createdAt, &snap.runningAt, &snap.polledAt, &snap.queueMaxSecs, &snap.runMaxSecs, &hasPanel, &hasPost); err != nil {
			return st, err
		}
		snap.hasHelperPanel = hasPanel != 0
		snap.hasHelperPost = hasPost != 0
		st.total++
		switch s.classifyGatewayJob(now, snap).class {
		case gwJobUnreachable, gwJobSilentPoll, gwJobNoTask:
			st.unreachable++
		case gwJobQueued:
			st.queuedAtGateway++
		case gwJobFinishing:
			// Remote task already ended or runner requested cancel; it no
			// longer occupies an active OpenLLMs concurrency slot.
		default:
			st.active++
		}
	}
	return st, rows.Err()
}

// isGatewayAuditActive reports whether audit a's current chain slot targets the
// LLM gateway (Audit #4380.3).
func isGatewayAuditActive(a *CodeAudit) bool {
	if a == nil {
		return false
	}
	if a.Slot >= 0 && a.Slot < len(a.chain) {
		return a.chain[a.Slot].CLI == GatewayCLI
	}
	if a.Model != "" {
		cli, _, _ := strings.Cut(a.Model, "/")
		return cli == GatewayCLI
	}
	return false
}

// isQueuedOrUnreachableGatewayAudit reports whether gateway audit a has not
// started executing yet (Waypoint-queued or gateway-queued) or is currently
// unreachable at the gateway, so a winning sibling reviewer can cancel
// it immediately instead of leaving it hogging a slot (WP-2362, Audit #4380.3).
func (s *Service) isQueuedOrUnreachableGatewayAudit(ctx context.Context, a *CodeAudit) bool {
	if !isGatewayAuditActive(a) {
		return false
	}
	if a.Status == AuditQueued || a.JobState == "queued" {
		return true
	}
	if a.JobID == nil || *a.JobID == 0 {
		return false
	}
	snap := gatewayJobSnapshot{jobID: *a.JobID}
	var hasPanel, hasPost int
	// #nosec G202 -- gatewayJobInputColsSQL is a fixed SQL constant.
	_ = s.db.R.QueryRowContext(ctx, `SELECT coalesce(j.started_at, j.created_at),`+gatewayJobInputColsSQL+`
		FROM runner_jobs j WHERE j.id = ?`, snap.jobID).
		Scan(&snap.startedAt, &snap.queueMaxSecs, &snap.runMaxSecs, &hasPanel, &hasPost)
	snap.hasHelperPanel = hasPanel != 0
	snap.hasHelperPost = hasPost != 0
	_ = s.db.R.QueryRowContext(ctx, `SELECT task_id, status, created_at, running_at, polled_at FROM gateway_tasks
		WHERE job_id = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`, snap.jobID).
		Scan(&snap.taskID, &snap.status, &snap.createdAt, &snap.runningAt, &snap.polledAt)
	cls := s.classifyGatewayJob(s.now(), snap).class
	// Leave running jobs with no gateway task row yet (gwJobNoTask) or already
	// finishing local post-task work (gwJobFinishing) alone here:
	// sibling-cancellation targets tasks known to be queued, unreachable, or
	// stalled past GatewayRunMax at the gateway (CheckAudits independently
	// recovers 45m no-task zombies and stranded post-task jobs).
	return cls != gwJobActive && cls != gwJobNoTask && cls != gwJobFinishing
}

// cancelGatewayTaskForJob best-effort cancels the latest unfinished gateway
// task of jobID asynchronously so cancelling or recovering a wedged job frees
// the remote OpenLLMs slot even if the runner is slow, restarting, or offline.
func (s *Service) cancelGatewayTaskForJob(ctx context.Context, jobID int64) {
	if jobID == 0 {
		return
	}
	var taskID, status string
	err := s.db.R.QueryRowContext(ctx, `SELECT task_id, status FROM gateway_tasks
		WHERE job_id = ? ORDER BY created_at DESC, rowid DESC LIMIT 1`, jobID).Scan(&taskID, &status)
	if err != nil || taskID == "" || isGatewayTerminalStatus(status) {
		return
	}
	tl, p, why := s.gatewayTasksLLM(ctx)
	if why != "" {
		return
	}
	bg := context.WithoutCancel(ctx)
	s.goBG(func() {
		cctx, cancel := context.WithTimeout(bg, gatewayCallTimeout)
		defer cancel()
		if err := tl.CancelTask(cctx, p, taskID); err != nil {
			s.log.Info("gateway audit: cancel remote task", "job", jobID, "task", taskID, "err", err)
		} else if _, uerr := s.db.W.ExecContext(bg,
			`UPDATE gateway_tasks SET status = ? WHERE task_id = ? AND status NOT IN (?, ?, ?)`,
			GatewayTaskCancelled, taskID, GatewayTaskSucceeded, GatewayTaskFailed, GatewayTaskCancelled); uerr != nil {
			s.log.WarnContext(bg, "gateway audit: record remote task cancellation", "task", taskID, "err", uerr)
		}
	})
}
