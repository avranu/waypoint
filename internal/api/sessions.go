package api

import (
	"net/http"
	"strings"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// Agent sessions (WP-D16): which agents are working where, filled by the
// CLI's hooks.
func (s *Server) sessionRoutes(mux *http.ServeMux) {
	a := s.authed
	mux.HandleFunc("GET /api/v1/sessions", a(s.listAgentSessions))
	mux.HandleFunc("POST /api/v1/sessions/hook", a(s.sessionHook))
	mux.HandleFunc("POST /api/v1/sessions/hook/await", a(s.sessionHookAwait))
	mux.HandleFunc("POST /api/v1/sessions/hook/ship-news", a(s.sessionShipNews))
	mux.HandleFunc("POST /api/v1/sessions/typed-start", a(s.sessionTypedStart))
	mux.HandleFunc("GET /api/v1/sessions/typed-prompts", a(s.sessionTypedPrompts))
	mux.HandleFunc("GET /api/v1/sessions/pause", a(s.sessionPause))
	mux.HandleFunc("POST /api/v1/sessions/pulse", a(s.sessionPulse))
	mux.HandleFunc("POST /api/v1/sessions/heartbeat", a(s.sessionHeartbeat))
	mux.HandleFunc("GET /api/v1/sessions/current", a(s.currentAgentSession))
	mux.HandleFunc("GET /api/v1/sessions/state", a(s.getSessionState))
	mux.HandleFunc("POST /api/v1/sessions/state", a(s.saveSessionState))
	mux.HandleFunc("POST /api/v1/sessions/outstanding", a(s.sessionOutstanding))
	mux.HandleFunc("POST /api/v1/sessions/outstanding/told", a(s.sessionOutstandingTold))
	mux.HandleFunc("POST /api/v1/sessions/bundle", a(s.sessionBundle))
	mux.HandleFunc("POST /api/v1/sessions/bundle/ack", a(s.sessionBundleAck))
	mux.HandleFunc("GET /api/v1/sessions/{id}", a(s.getAgentSession))
	mux.HandleFunc("GET /api/v1/sessions/{id}/follow-up", a(s.getFollowUp))
	mux.HandleFunc("PUT /api/v1/sessions/{id}/follow-up", a(s.saveFollowUp))
	mux.HandleFunc("DELETE /api/v1/sessions/{id}/follow-up", a(s.clearFollowUp))
	mux.HandleFunc("POST /api/v1/sessions/{id}/follow-up/run", a(s.runFollowUp))
}

func (s *Server) listAgentSessions(w http.ResponseWriter, r *http.Request) (any, error) {
	v := r.URL.Query()
	return s.svc.ListAgentSessions(r.Context(), actorFrom(r), core.AgentSessionQuery{
		User: v.Get("user"), Machine: v.Get("machine"), Repo: v.Get("repo"), Branch: v.Get("branch"), Project: v.Get("project"),
		State: v.Get("state"), Agent: v.Get("agent"), Limit: queryInt(r, "limit", 50), Offset: queryInt(r, "offset", 0),
	})
}

func (s *Server) getAgentSession(w http.ResponseWriter, r *http.Request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	return s.svc.GetAgentSession(r.Context(), actorFrom(r), id)
}

// currentAgentSession finds one of your own sessions by the CLI's session id
// (cli_id, and machine), else by the X-Waypoint-Session header.
func (s *Server) currentAgentSession(w http.ResponseWriter, r *http.Request) (any, error) {
	v := r.URL.Query()
	return s.svc.CurrentAgentSession(r.Context(), actorFrom(r), v.Get("cli_id"), v.Get("machine"))
}

// getSessionState returns a deterministic, zero-LLM handoff snapshot for a
// task or the calling session without mutating server state (WP-2522).
func (s *Server) getSessionState(w http.ResponseWriter, r *http.Request) (any, error) {
	v := r.URL.Query()
	var co *core.HandoffCheckout
	hasStatus := v.Has("file_count") || v.Has("unpushed") || v.Has("file")
	if v.Get("repo") != "" || v.Get("branch") != "" || v.Get("worktree") != "" || v.Get("head") != "" || v.Get("tree") != "" || hasStatus {
		co = &core.HandoffCheckout{
			Repo:      v.Get("repo"),
			Branch:    v.Get("branch"),
			Worktree:  v.Get("worktree"),
			HeadSHA:   v.Get("head"),
			TreeHash:  v.Get("tree"),
			Files:     v["file"],
			FileCount: queryInt(r, "file_count", 0),
			Unpushed:  queryInt(r, "unpushed", 0),
			HasStatus: hasStatus,
		}
	}
	st, err := s.svc.GetSessionHandoff(r.Context(), actorFrom(r), v.Get("key"), co, queryInt(r, "max_chars", 0))
	if err != nil {
		return nil, err
	}
	if wantsText(r) {
		return textResponse(st.CompactText + "\n"), nil
	}
	return st, nil
}

// saveSessionState captures and persists an on-demand deterministic handoff
// snapshot for a task or the calling session (WP-2522).
func (s *Server) saveSessionState(w http.ResponseWriter, r *http.Request) (any, error) {
	var in core.SessionHandoffInput
	if err := decodeOptional(r, &in); err != nil {
		return nil, err
	}
	st, err := s.svc.SaveSessionHandoff(r.Context(), actorFrom(r), in)
	if err != nil {
		return nil, err
	}
	if wantsText(r) {
		return textResponse(st.CompactText + "\n"), nil
	}
	return st, nil
}

// sessionOutstanding is the work the calling session can do while it waits on
// something slow (WP-1571): the PostToolUse hook asks for it. Clients that send
// {"with_messages":true} also receive bundled session_messages (WP-1869);
// {"findings_only":true} omits decisions and messages when a parallel hook
// already claimed the session's bundle.
func (s *Server) sessionOutstanding(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		WithMessages bool `json:"with_messages"`
		FindingsOnly bool `json:"findings_only"`
		Room         int  `json:"room"`
	}
	if err := decodeOptional(r, &in); err != nil {
		return nil, err
	}
	via := core.OutstandingAtWait
	switch {
	case in.FindingsOnly:
		via = core.OutstandingAtWaitFindings
	case in.WithMessages:
		via = core.OutstandingAtWaitBundled
	}
	return s.svc.SessionOutstandingWithRoom(r.Context(), actorFrom(r), via, in.Room)
}

// sessionOutstandingTold: the wait hook has given the decisions, findings, and
// bundled messages it was sent, so they are marked told.
func (s *Server) sessionOutstandingTold(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Requests []int64  `json:"requests"`
		Findings []string `json:"findings"`
		Messages []int64  `json:"messages"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if err := s.svc.SessionFindingsNamed(r.Context(), actorFrom(r), in.Findings); err != nil {
		return nil, err
	}
	// SessionBundleAck marks both decided requests and bundled session_messages
	// delivered under one ownership-checked transaction (shared with /bundle/ack).
	return nil, s.svc.SessionBundleAck(r.Context(), actorFrom(r), in.Requests, in.Messages)
}

// sessionBundle returns pending decided requests and unheld Waypoint news for
// the calling session so active-session hooks can bundle them into tool or
// pre-invocation context instead of re-prompting at Stop (WP-1869).
func (s *Server) sessionBundle(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Room int `json:"room"`
	}
	if err := decodeOptional(r, &in); err != nil {
		return nil, err
	}
	return s.svc.SessionBundleWithRoom(r.Context(), actorFrom(r), in.Room)
}

// sessionBundleAck marks the bundled decisions and messages as delivered once
// the hook has emitted them to the agent.
func (s *Server) sessionBundleAck(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Requests []int64 `json:"requests"`
		Messages []int64 `json:"messages"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return nil, s.svc.SessionBundleAck(r.Context(), actorFrom(r), in.Requests, in.Messages)
}

// sessionHook takes the events an agent's CLI hooks report, one call for a
// batch (events that couldn't be sent earlier come first).
func (s *Server) sessionHook(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Events []core.HookEvent `json:"events"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	// Delivery targets arrive via HTTP headers (WP-2361) so newer wp binaries
	// don't send unknown JSON fields to older servers. Only apply them to the
	// current hook process's session (the last event in the batch) so replayed
	// outbox events from other sessions never inherit this process's target.
	hdrT3 := strings.TrimSpace(r.Header.Get("X-Waypoint-T3-Thread"))
	hdrPane := strings.TrimSpace(r.Header.Get("X-Waypoint-Tmux-Pane"))
	hdrInstrDelivered := strings.TrimSpace(r.Header.Get("X-Waypoint-Runner-Instructions-Delivered")) == "1"
	if len(in.Events) > 0 && (hdrT3 != "" || hdrPane != "") {
		curSID := in.Events[len(in.Events)-1].SessionID
		for i := range in.Events {
			if in.Events[i].SessionID != curSID {
				continue
			}
			if in.Events[i].T3ThreadID == "" && hdrT3 != "" {
				in.Events[i].T3ThreadID = hdrT3
			}
			if in.Events[i].TmuxPane == "" && hdrPane != "" {
				in.Events[i].TmuxPane = hdrPane
			}
		}
	}
	if len(in.Events) > 0 && hdrInstrDelivered {
		in.Events[len(in.Events)-1].InstructionsDelivered = true
	}
	return s.svc.SessionHook(r.Context(), actorFrom(r), in.Events)
}

// sessionTypedStart: the text a session is about to be started with, noted
// before the session exists so its first prompt is known as Waypoint's
// (WP-1370).
func (s *Server) sessionTypedStart(w http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Text string `json:"text"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return nil, s.svc.RecordTypedStart(r.Context(), actorFrom(r), in.Text)
}

// sessionTypedPrompts: the digests of the texts Waypoint has typed into the
// session (?cli=ID) that no prompt has used yet, for a hook that sends no
// prompt text to match locally (WP-1370).
func (s *Server) sessionTypedPrompts(w http.ResponseWriter, r *http.Request) (any, error) {
	return s.svc.PendingTypedPrompts(r.Context(), actorFrom(r), r.URL.Query().Get("cli"))
}

// sessionPause is the pause winding the caller's sessions down, or null:
// the hooks pull it to a local file (WP-146).
func (s *Server) sessionPause(w http.ResponseWriter, r *http.Request) (any, error) {
	return s.svc.SessionPause(r.Context(), actorFrom(r))
}

// sessionPulse: a machine's hooks report their sessions' spend and the
// quota guard's trips, and get the pause and the guard back (WP-932).
func (s *Server) sessionPulse(w http.ResponseWriter, r *http.Request) (any, error) {
	var in core.PulseInput
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.SessionPulse(r.Context(), actorFrom(r), in)
}

// sessionHeartbeat records an explicit liveness heartbeat from a running CLI
// session (e.g. while `wp test` or `wp slot run` waits for a local slot or
// runs tests; WP-2458).
func (s *Server) sessionHeartbeat(w http.ResponseWriter, r *http.Request) (any, error) {
	a := actorFrom(r)
	if a == nil || a.User == nil || a.User.ID == 0 {
		return nil, core.ErrUnauthorized
	}
	if !a.IsAgent() || a.RunnerJob != 0 {
		return nil, core.ErrForbidden
	}
	var in struct {
		Branch string `json:"branch"`
		Repo   string `json:"repo"`
	}
	if err := decodeOptional(r, &in); err != nil {
		return nil, err
	}
	branch := strings.TrimSpace(in.Branch)
	if branch == "" {
		branch = strings.TrimSpace(r.Header.Get("X-Waypoint-Branch"))
	}
	repo := strings.TrimSpace(in.Repo)
	if repo == "" {
		repo = strings.TrimSpace(r.Header.Get("X-Waypoint-Repo"))
	}
	sid := strings.TrimSpace(r.Header.Get("X-Waypoint-Session"))
	machine := strings.TrimSpace(r.Header.Get("X-Waypoint-Machine"))
	cliName := strings.TrimSpace(r.Header.Get("X-Waypoint-Session-CLI"))
	if a.Session == 0 && cliName != "" && !strings.EqualFold(cliName, "claude") && sid != "" {
		a.Session = s.svc.EnsureCLISessionWithContext(r.Context(), a, core.CLISessionContext{
			CLIID:    sid,
			Machine:  machine,
			CLI:      cliName,
			Cwd:      strings.TrimSpace(r.Header.Get("X-Waypoint-Cwd")),
			Model:    strings.TrimSpace(r.Header.Get("X-Waypoint-Model")),
			Effort:   strings.TrimSpace(r.Header.Get("X-Waypoint-Effort")),
			T3Thread: strings.TrimSpace(r.Header.Get("X-Waypoint-T3-Thread")),
			TmuxPane: strings.TrimSpace(r.Header.Get("X-Waypoint-Tmux-Pane")),
			Branch:   branch,
			Repo:     repo,
		})
		if a.Session != 0 {
			return map[string]any{"ok": true, "session": a.Session}, nil
		}
	}
	if err := s.svc.HeartbeatSession(r.Context(), a, sid, machine, branch, repo); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "session": a.Session}, nil
}

// sessionHookAwait is a Stop hook waiting a few seconds for the message of a
// follow-up its stop set off (WP-D22).
func (s *Server) sessionHookAwait(w http.ResponseWriter, r *http.Request) (any, error) {
	waits(r)
	var in struct {
		SessionID string `json:"session_id"`
		Machine   string `json:"machine"`
		Wait      int    `json:"wait"` // seconds
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.AwaitMessage(r.Context(), actorFrom(r), in.SessionID, in.Machine, time.Duration(in.Wait)*time.Second)
}

// sessionShipNews holds a wp ship that was held for its task's review round
// until the round has something for the agent (WP-1669).
func (s *Server) sessionShipNews(w http.ResponseWriter, r *http.Request) (any, error) {
	waits(r)
	var in struct {
		SessionID string `json:"session_id"`
		Machine   string `json:"machine"`
		Task      string `json:"task"`
		Branch    string `json:"branch"`
		Wait      int    `json:"wait"` // seconds
		// PullID, with Head, makes it a wait for the checks of a pull request
		// the ship opened (WP-1878): a server without it answers as a wait for
		// the round, which is how wp ship tells.
		PullID int64  `json:"pull_id"`
		Head   string `json:"head"`
		// Ack: the messages of findings the client has; delivers them.
		Ack []int64 `json:"ack"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if len(in.Ack) > 0 {
		if err := s.svc.AckShipNewsFor(r.Context(), actorFrom(r), in.SessionID, in.Machine, in.Task, in.Branch, in.Ack); err != nil {
			return nil, err
		}
		return map[string]string{"outcome": "acked"}, nil
	}
	if in.PullID != 0 {
		return s.svc.AwaitShipChecksFor(r.Context(), actorFrom(r), in.SessionID, in.Machine, in.Task, in.Branch, in.PullID, in.Head, time.Duration(in.Wait)*time.Second)
	}
	return s.svc.AwaitShipNewsFor(r.Context(), actorFrom(r), in.SessionID, in.Machine, in.Task, in.Branch, time.Duration(in.Wait)*time.Second)
}

func (s *Server) getFollowUp(w http.ResponseWriter, r *http.Request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	return s.svc.GetFollowUp(r.Context(), actorFrom(r), id)
}

func (s *Server) saveFollowUp(w http.ResponseWriter, r *http.Request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	var in core.FollowUpInput
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.SaveFollowUp(r.Context(), actorFrom(r), id, in)
}

func (s *Server) clearFollowUp(w http.ResponseWriter, r *http.Request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	return nil, s.svc.ClearFollowUp(r.Context(), actorFrom(r), id)
}

func (s *Server) runFollowUp(w http.ResponseWriter, r *http.Request) (any, error) {
	id, err := pathID(r, "id")
	if err != nil {
		return nil, err
	}
	return s.svc.RunFollowUpNow(r.Context(), actorFrom(r), id)
}
