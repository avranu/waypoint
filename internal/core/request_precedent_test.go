package core

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core/precedent"
)

func TestOpenDuplicateQuestionDedupAndForce(t *testing.T) {
	r := newReqEnv(t)
	iss, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{Project: r.p.Key, Title: "Squash migrations"})
	if err != nil {
		t.Fatal(err)
	}

	first, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Issue:     iss.Key,
		Title:     "Should we squash the database migrations before shipping?",
		Questions: []Question{{Question: "Should we squash the database migrations before shipping?"}},
	})
	if err != nil || !created {
		t.Fatalf("first create: created=%v err=%v", created, err)
	}

	// Near-duplicate open question (framing-only difference) returns existing request and records open_dedup event.
	dup, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss.Key,
		Title:          "Squash database migrations before shipping?",
		Questions:      []Question{{Question: "Squash database migrations before shipping?"}},
		CheckPrecedent: true,
	})
	if err != nil {
		t.Fatalf("dup create err: %v", err)
	}
	if created || dup.ID != first.ID {
		t.Fatalf("expected dedup to %d, got id=%d created=%v", first.ID, dup.ID, created)
	}

	// Force: true bypasses open dedup and creates a distinct request.
	forced, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss.Key,
		Title:          "Squash database migrations before shipping?",
		Questions:      []Question{{Question: "Squash database migrations before shipping?"}},
		CheckPrecedent: true,
		Force:          true,
	})
	if err != nil || !created || forced.ID == first.ID {
		t.Fatalf("force create: id=%d first=%d created=%v err=%v", forced.ID, first.ID, created, err)
	}

	// Conflicting PR numbers must NOT dedup.
	pr680, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Merge PR #680?",
		Questions:      []Question{{Question: "Merge PR #680?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created {
		t.Fatalf("pr680: created=%v err=%v", created, err)
	}
	pr681, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Merge PR #681?",
		Questions:      []Question{{Question: "Merge PR #681?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || pr681.ID == pr680.ID {
		t.Fatalf("pr681 should not dedup against pr680: id=%d created=%v err=%v", pr681.ID, created, err)
	}

	// Conflicting numeric items must NOT dedup.
	d0, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Decision item 0",
		Questions:      []Question{{Question: "Decision item 0"}},
		CheckPrecedent: true,
	})
	if err != nil || !created {
		t.Fatalf("d0: created=%v err=%v", created, err)
	}
	d1, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Decision item 1",
		Questions:      []Question{{Question: "Decision item 1"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || d1.ID == d0.ID {
		t.Fatalf("d1 should not dedup against d0: id=%d created=%v err=%v", d1.ID, created, err)
	}

	// 5087.4: Real project keys like SQL-10 vs SQL-11 must NOT dedup.
	sql10, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Close SQL-10?",
		Questions:      []Question{{Question: "Close SQL-10?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created {
		t.Fatalf("sql10: created=%v err=%v", created, err)
	}
	sql11, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Close SQL-11?",
		Questions:      []Question{{Question: "Close SQL-11?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || sql11.ID == sql10.ID {
		t.Fatalf("SQL-11 should not dedup against SQL-10: id=%d created=%v err=%v", sql11.ID, created, err)
	}

	// Verify open_dedup event was recorded.
	var dedupCount int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM request_precedent_events WHERE kind = 'open_dedup'`).Scan(&dedupCount); err != nil {
		t.Fatal(err)
	}
	if dedupCount != 1 {
		t.Fatalf("open_dedup event count = %d, want 1", dedupCount)
	}

	// Identical question filed on two DIFFERENT issues must create two distinct requests.
	iss2, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{Project: r.p.Key, Title: "Second migration task"})
	if err != nil {
		t.Fatal(err)
	}
	distinctIss, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss2.Key,
		Title:          "Should we squash the database migrations before shipping?",
		Questions:      []Question{{Question: "Should we squash the database migrations before shipping?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || distinctIss.ID == first.ID {
		t.Fatalf("distinct issue should not dedup: id=%d first=%d created=%v err=%v", distinctIss.ID, first.ID, created, err)
	}

	// Identical question filed by a DIFFERENT user in the same project must NOT dedup.
	cara := r.user("cara", false)
	if err := r.s.SetMember(r.ctx, r.admin, r.p.Key, "cara", "editor"); err != nil {
		t.Fatal(err)
	}
	caraAgent := agentActor(cara, "anthropic/claude-code")
	caraReq, created, err := r.s.CreateRequest(r.ctx, caraAgent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss.Key,
		Title:          "Should we squash the database migrations before shipping?",
		Questions:      []Question{{Question: "Should we squash the database migrations before shipping?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || caraReq.ID == first.ID {
		t.Fatalf("distinct user should not dedup: id=%d first=%d created=%v err=%v", caraReq.ID, first.ID, created, err)
	}

	// Shared --title with distinct questions must NOT dedup.
	revPR780, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Review decision",
		Questions:      []Question{{Question: "Should we merge PR #780?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created {
		t.Fatalf("revPR780: created=%v err=%v", created, err)
	}
	revPR781, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Review decision",
		Questions:      []Question{{Question: "Should we merge PR #781?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || revPR781.ID == revPR780.ID {
		t.Fatalf("shared title + conflicting PR must not dedup: id=%d prev=%d created=%v err=%v", revPR781.ID, revPR780.ID, created, err)
	}
	revRedis, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Review decision",
		Questions:      []Question{{Question: "Should we use Redis?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created {
		t.Fatalf("revRedis: created=%v err=%v", created, err)
	}
	revPostgres, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Review decision",
		Questions:      []Question{{Question: "Should we use Postgres?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || revPostgres.ID == revRedis.ID {
		t.Fatalf("shared title + distinct question must not dedup: id=%d prev=%d created=%v err=%v", revPostgres.ID, revRedis.ID, created, err)
	}

	// Distinct follow-up questions on the same issue must NOT dedup.
	redisSess, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss.Key,
		Title:          "Enable Redis cache for sessions?",
		Questions:      []Question{{Question: "Enable Redis cache for sessions?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created {
		t.Fatalf("redisSess: created=%v err=%v", created, err)
	}
	redisCook, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss.Key,
		Title:          "Enable Redis cache for cookies?",
		Questions:      []Question{{Question: "Enable Redis cache for cookies?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || redisCook.ID == redisSess.ID {
		t.Fatalf("same-issue follow-up (cookies vs sessions) should not dedup: id=%d prev=%d created=%v err=%v", redisCook.ID, redisSess.ID, created, err)
	}

	// Longer follow-up adding a qualifier ("to production") on the same issue must NOT collapse into open request.
	prodFollowup, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss.Key,
		Title:          "Should we squash the database migrations before shipping to production?",
		Questions:      []Question{{Question: "Should we squash the database migrations before shipping to production?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || prodFollowup.ID == first.ID {
		t.Fatalf("longer follow-up adding 'to production' should not dedup: id=%d first=%d created=%v err=%v", prodFollowup.ID, first.ID, created, err)
	}

	// Snoozed open questions must NOT absorb duplicate asks.
	snoozeOrig, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss.Key,
		Title:          "Should we rotate API signing keys weekly?",
		Questions:      []Question{{Question: "Should we rotate API signing keys weekly?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created {
		t.Fatalf("snoozeOrig: created=%v err=%v", created, err)
	}
	until := time.Now().Add(2 * time.Hour)
	if _, err := r.s.SnoozeRequest(r.ctx, r.ana, snoozeOrig.Ref, &until); err != nil {
		t.Fatalf("SnoozeRequest: %v", err)
	}
	openPage, err := r.s.ListRequests(r.ctx, r.ana, RequestQuery{Project: r.p.Key, State: "open"})
	if err != nil {
		t.Fatal(err)
	}
	for _, req := range openPage.Requests {
		if req.ID == snoozeOrig.ID {
			t.Fatalf("snoozed request %s still visible in state=open", snoozeOrig.Ref)
		}
	}
	afterSnooze, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss.Key,
		Title:          "Should we rotate API signing keys weekly?",
		Questions:      []Question{{Question: "Should we rotate API signing keys weekly?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || afterSnooze.ID == snoozeOrig.ID {
		t.Fatalf("snoozed open request absorbed duplicate ask: id=%d snoozed=%d created=%v err=%v", afterSnooze.ID, snoozeOrig.ID, created, err)
	}

	// Identical short question without --issue SHOULD dedup.
	wal1, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Use WAL?",
		Questions:      []Question{{Question: "Use WAL?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created {
		t.Fatalf("wal1: created=%v err=%v", created, err)
	}
	wal2, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Use WAL?",
		Questions:      []Question{{Question: "Use WAL?"}},
		CheckPrecedent: true,
	})
	if err != nil || created || wal2.ID != wal1.ID {
		t.Fatalf("identical short unscoped question should dedup: id=%d prev=%d created=%v err=%v", wal2.ID, wal1.ID, created, err)
	}

	// Open dedup must NOT match an issue-less open request to an issue-scoped question.
	unscopedQ, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Should we keep legacy webhook signing headers?",
		Questions:      []Question{{Question: "Should we keep legacy webhook signing headers?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created {
		t.Fatalf("unscopedQ: created=%v err=%v", created, err)
	}
	scopedQ, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss.Key,
		Title:          "Should we keep legacy webhook signing headers?",
		Questions:      []Question{{Question: "Should we keep legacy webhook signing headers?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || scopedQ.ID == unscopedQ.ID {
		t.Fatalf("issue-scoped question should not dedup against unscoped open request: id=%d prev=%d created=%v err=%v", scopedQ.ID, unscopedQ.ID, created, err)
	}

	// Internal Go callers leaving CheckPrecedent: false (e.g. fan-outs, babysitters) are NEVER deduped.
	internalDup, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Title:     "Use WAL?",
		Questions: []Question{{Question: "Use WAL?"}},
	})
	if err != nil || !created || internalDup.ID == wal1.ID {
		t.Fatalf("CheckPrecedent: false should bypass open dedup: id=%d wal1=%d created=%v err=%v", internalDup.ID, wal1.ID, created, err)
	}

	// Verify session_id was stamped on request_precedent_events for agent session writes.
	var stamped int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM request_precedent_events WHERE kind = 'open_dedup' AND session_id = ?`, r.session).Scan(&stamped); err != nil {
		t.Fatal(err)
	}
	if stamped < 1 {
		t.Fatalf("expected session_id=%d stamped on open_dedup events, got %d", r.session, stamped)
	}
}

func TestLookupPrecedentAndVisibility(t *testing.T) {
	r := newReqEnv(t)
	iss, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{Project: r.p.Key, Title: "Configure SQLite WAL storage"})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Answered question on the issue.
	qReq := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Issue:     iss.Key,
		Title:     "Which database engine for local storage?",
		Questions: []Question{{Question: "Which database engine for local storage?"}},
	})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, qReq.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: "Use SQLite in WAL mode with forward-only migrations."}},
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Approved decision note.
	dKind := "decision"
	dTitle := "SQLite WAL mode for local storage"
	dBody := "# Context\nWe need embedded persistence.\n\n## Decision\nAlways use SQLite with WAL mode for local storage."
	dProj := r.p.Key
	if _, err := r.s.CreateDesign(r.ctx, r.ana, DesignInput{
		Project: &dProj,
		Kind:    &dKind,
		Title:   &dTitle,
		Body:    &dBody,
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Glossary entry.
	gTerm := "SQLite"
	gDef := "Embedded relational database engine used for local storage and FTS5 search."
	if _, err := r.s.CreateGlossary(r.ctx, r.ana, GlossaryInput{
		Project:    &dProj,
		Term:       &gTerm,
		Definition: &gDef,
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Unrelated answered request (should not match).
	other := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Title:     "Rotate staging TLS certificates?",
		Questions: []Question{{Question: "Rotate staging TLS certificates?"}},
	})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, other.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: "Yes, rotate via cert-manager."}},
	}); err != nil {
		t.Fatal(err)
	}

	res, err := r.s.LookupPrecedent(r.ctx, r.agent, PrecedentLookupInput{
		Project:     r.p.Key,
		Issue:       iss.Key,
		Title:       "What database engine should we use for local storage?",
		RecordCheck: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.OpenDuplicate != nil {
		t.Fatalf("unexpected open duplicate: %+v", res.OpenDuplicate)
	}
	if len(res.Hits) == 0 || len(res.Hits) > 3 {
		t.Fatalf("got %d hits, want 1..3: %+v", len(res.Hits), res.Hits)
	}
	if len(res.HintText) == 0 || len(res.HintText) > precedent.DefaultMaxHintChars {
		t.Fatalf("HintText len = %d, want 1..%d:\n%s", len(res.HintText), precedent.DefaultMaxHintChars, res.HintText)
	}
	if res.Hits[0].Kind != precedent.KindAnsweredRequest || res.Hits[0].Ref != qReq.Ref {
		t.Errorf("expected answered_request %s, got %+v", qReq.Ref, res.Hits)
	}
	for _, h := range res.Hits {
		if h.Ref == other.Ref {
			t.Fatalf("unrelated request leaked into hits: %+v", h)
		}
	}

	// Decision precedent matches when asking directly about the decision title.
	decRes, err := r.s.LookupPrecedent(r.ctx, r.agent, PrecedentLookupInput{
		Project: r.p.Key,
		Title:   "Should we use SQLite WAL mode for local storage?",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(decRes.Hits) == 0 || decRes.Hits[0].Kind != precedent.KindDecision {
		t.Fatalf("expected decision hit for decision topic query, got %+v", decRes.Hits)
	}

	// Verify precedent_hit telemetry was recorded.
	var hitEvents int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM request_precedent_events WHERE kind = 'precedent_hit'`).Scan(&hitEvents); err != nil {
		t.Fatal(err)
	}
	if hitEvents != 1 {
		t.Fatalf("precedent_hit count = %d, want 1", hitEvents)
	}

	// Unrelated query should return zero hits (even on the same issue that has an answered request).
	unrelated, err := r.s.LookupPrecedent(r.ctx, r.agent, PrecedentLookupInput{
		Project: r.p.Key,
		Issue:   iss.Key,
		Title:   "Should we paint the bikeshed chartreuse?",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(unrelated.Hits) != 0 {
		t.Fatalf("unrelated query on same issue got %+v, want 0 hits", unrelated.Hits)
	}

	// 5040.1 / 5087.3: Ordinary implementation questions mentioning a glossary term or its definition words must NOT deflect.
	gTermWAL := "WAL mode"
	gDefWAL := "SQLite write-ahead logging for concurrent readers and writers."
	if _, err := r.s.CreateGlossary(r.ctx, r.ana, GlossaryInput{
		Project:    &dProj,
		Term:       &gTermWAL,
		Definition: &gDefWAL,
	}); err != nil {
		t.Fatal(err)
	}
	for _, qTitle := range []string{
		"What SQLite pragma should we set for busy timeout?",
		"Should we use WAL mode for concurrent writers?",
	} {
		pragmaRes, err := r.s.LookupPrecedent(r.ctx, r.agent, PrecedentLookupInput{
			Project: r.p.Key,
			Title:   qTitle,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(pragmaRes.Hits) != 0 {
			t.Fatalf("glossary/decision deflected ordinary question %q: %+v", qTitle, pragmaRes.Hits)
		}
	}

	// CreateRequest with CheckPrecedent enforces answered-precedent deflection unless Force: true.
	var perr *PrecedentMatchError
	if _, _, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss.Key,
		Title:          "What database engine should we use for local storage?",
		Questions:      []Question{{Question: "What database engine should we use for local storage?"}},
		CheckPrecedent: true,
	}); !errors.As(err, &perr) || !errors.Is(err, ErrConflict) || len(perr.Hits) == 0 {
		t.Fatalf("CreateRequest with answered precedent: err=%v, want *PrecedentMatchError", err)
	}
	// 5087.1: Same title with Body details that change/narrow the question must NOT deflect.
	bodyNarrow, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss.Key,
		Title:          "Which database engine for local storage?",
		Body:           "for unit tests only",
		Questions:      []Question{{Question: "Which database engine for local storage?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || bodyNarrow.ID == 0 {
		t.Fatalf("5087.1: body details should prevent deflection: req=%+v created=%v err=%v", bodyNarrow, created, err)
	}
	// c10651: Same title on a DIFFERENT issue must NOT deflect.
	otherIss, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{Project: r.p.Key, Title: "Separate storage task"})
	if err != nil {
		t.Fatal(err)
	}
	otherIssReq, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          otherIss.Key,
		Title:          "Which database engine for local storage?",
		Questions:      []Question{{Question: "Which database engine for local storage?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || otherIssReq.ID == 0 {
		t.Fatalf("c10651: different issue should not deflect: req=%+v created=%v err=%v", otherIssReq, created, err)
	}
	// 5087.2: Approved decision must NOT deflect narrower follow-up repeating its title or body mentioning it.
	dCacheTitle := "Cache eviction strategy"
	dCacheBody := "## Decision\nUse LRU with a 5m TTL."
	if _, err := r.s.CreateDesign(r.ctx, r.ana, DesignInput{
		Project: &dProj,
		Kind:    &dKind,
		Title:   &dCacheTitle,
		Body:    &dCacheBody,
	}); err != nil {
		t.Fatal(err)
	}
	for _, in := range []RequestInput{
		{
			Kind:           RequestQuestion,
			Project:        r.p.Key,
			Issue:          iss.Key,
			Title:          "Which cache eviction strategy should we use in tests?",
			Questions:      []Question{{Question: "Which cache eviction strategy should we use in tests?"}},
			CheckPrecedent: true,
		},
		{
			Kind:           RequestQuestion,
			Project:        r.p.Key,
			Issue:          iss.Key,
			Title:          "Can we ship?",
			Body:           "Follows cache eviction strategy.",
			Questions:      []Question{{Question: "Can we ship?"}},
			CheckPrecedent: true,
		},
	} {
		req, created, err := r.s.CreateRequest(r.ctx, r.agent, in)
		if err != nil || !created || req.ID == 0 {
			t.Fatalf("5087.2: decision falsely deflected %q (body=%q): req=%+v created=%v err=%v", in.Title, in.Body, req, created, err)
		}
	}

	forcedAfterAns, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss.Key,
		Title:          "What database engine should we use for local storage?",
		Questions:      []Question{{Question: "What database engine should we use for local storage?"}},
		CheckPrecedent: true,
		Force:          true,
	})
	if err != nil || !created || forcedAfterAns.ID == 0 {
		t.Fatalf("CreateRequest Force: true after answered precedent: req=%+v created=%v err=%v", forcedAfterAns, created, err)
	}

	// Internal callers with CheckPrecedent: false (e.g. fan-outs) are never deflected even on exact match.
	internalAfterAns, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Issue:     iss.Key,
		Title:     "Which database engine for local storage?",
		Questions: []Question{{Question: "Which database engine for local storage?"}},
	})
	if err != nil || !created || internalAfterAns.ID == 0 {
		t.Fatalf("CheckPrecedent: false should not deflect: req=%+v created=%v err=%v", internalAfterAns, created, err)
	}

	// Distinct follow-ups (swapped content word or longer follow-up containing old title) must NOT deflect.
	cacheQ := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Issue:     iss.Key,
		Title:     "Which cache eviction strategy should we use?",
		Questions: []Question{{Question: "Which cache eviction strategy should we use?"}},
	})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, cacheQ.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: "Use LRU with a 5m TTL."}},
	}); err != nil {
		t.Fatal(err)
	}
	invReq, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss.Key,
		Title:          "Which cache invalidation strategy should we use?",
		Questions:      []Question{{Question: "Which cache invalidation strategy should we use?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || invReq.ID == 0 {
		t.Fatalf("swapped content word follow-up (invalidation vs eviction) should file cleanly: req=%+v created=%v err=%v", invReq, created, err)
	}
	testsFollowup, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Issue:          iss.Key,
		Title:          "Which database engine for local storage in tests?",
		Questions:      []Question{{Question: "Which database engine for local storage in tests?"}},
		CheckPrecedent: true,
	})
	if err != nil || !created || testsFollowup.ID == 0 {
		t.Fatalf("longer follow-up adding 'in tests' should file cleanly: req=%+v created=%v err=%v", testsFollowup, created, err)
	}

	// Stopword-only questions on an issue with answered requests must NOT deflect.
	for _, stopTitle := range []string{"What should we do?", "Can we?"} {
		stopReq, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:           RequestQuestion,
			Project:        r.p.Key,
			Issue:          iss.Key,
			Title:          stopTitle,
			Questions:      []Question{{Question: stopTitle}},
			CheckPrecedent: true,
		})
		if err != nil || !created || stopReq.ID == 0 {
			t.Fatalf("stopword-only question %q should not deflect: req=%+v created=%v err=%v", stopTitle, stopReq, created, err)
		}
	}

	// Visibility check: outsider (not a member of r.p) must get forbidden/notfound on private project,
	// and global lookup without project must not leak r.p's requests or decisions.
	outsider := r.user("charlie", false)
	if _, err := r.s.LookupPrecedent(r.ctx, outsider, PrecedentLookupInput{
		Project: r.p.Key,
		Title:   "Which database engine for local storage?",
	}); err == nil {
		t.Fatalf("outsider should not be allowed to query private project")
	}
	outRes, err := r.s.LookupPrecedent(r.ctx, outsider, PrecedentLookupInput{
		Title: "Which database engine for local storage?",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(outRes.Hits) != 0 {
		t.Fatalf("outsider saw private project precedent: %+v", outRes.Hits)
	}

	// Token with PermRequestsRead only (no PermDesignRead / PermGlossaryRead) gets answered requests
	// but ZERO decision or glossary hits.
	reqReadOnly := *r.agent
	reqReadOnly.Permissions = PermissionSet{PermRequestsRead: true, PermIssuesRead: true}
	reqOnlyRes, err := r.s.LookupPrecedent(r.ctx, &reqReadOnly, PrecedentLookupInput{
		Project: r.p.Key,
		Issue:   iss.Key,
		Title:   "What database engine should we use for local storage?",
	})
	if err != nil {
		t.Fatalf("PermRequestsRead-only LookupPrecedent: %v", err)
	}
	if len(reqOnlyRes.Hits) == 0 {
		t.Fatalf("expected answered_request hit for PermRequestsRead-only token")
	}
	for _, h := range reqOnlyRes.Hits {
		if h.Kind == precedent.KindDecision || h.Kind == precedent.KindGlossary {
			t.Fatalf("PermRequestsRead-only token leaked %s hit: %+v", h.Kind, h)
		}
	}
}

func TestRelevantAnsweredRequests(t *testing.T) {
	r := newReqEnv(t)
	parent, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{Project: r.p.Key, Title: "Auth redesign"})
	if err != nil {
		t.Fatal(err)
	}
	child, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{Project: r.p.Key, Parent: parent.Key, Title: "Session cookie policy"})
	if err != nil {
		t.Fatal(err)
	}

	pReq := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Issue:     parent.Key,
		Title:     "Should session cookies use SameSite=Lax?",
		Questions: []Question{{Question: "Should session cookies use SameSite=Lax?"}},
	})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, pReq.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: "Yes, use SameSite=Lax and HttpOnly."}},
	}); err != nil {
		t.Fatal(err)
	}

	// UndeliveredOnly returns the undelivered decided request.
	undel, err := r.s.RelevantAnsweredRequests(r.ctx, r.agent, RelevantAnsweredQuery{UndeliveredOnly: true, Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(undel) != 1 || undel[0].Ref != pReq.Ref {
		t.Fatalf("undelivered = %+v, want [%s]", undel, pReq.Ref)
	}

	// Issue-scoped query on child finds parent issue's answered request.
	rel, err := r.s.RelevantAnsweredRequests(r.ctx, r.agent, RelevantAnsweredQuery{Issue: child.Key, Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(rel) != 1 || rel[0].Ref != pReq.Ref {
		t.Fatalf("relevant for child = %+v, want [%s]", rel, pReq.Ref)
	}

	// Issue-only LookupPrecedent with empty title/question and AnsweredOnly: true also finds parent issue's answered request.
	issueOnlyRes, err := r.s.LookupPrecedent(r.ctx, r.agent, PrecedentLookupInput{
		Issue:        child.Key,
		AnsweredOnly: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(issueOnlyRes.Hits) != 1 || issueOnlyRes.Hits[0].Ref != pReq.Ref {
		t.Fatalf("issue-only LookupPrecedent = %+v, want [%s]", issueOnlyRes.Hits, pReq.Ref)
	}

	// Read-only actor with RecordCheck: true must NOT write telemetry.
	ro := *r.agent
	ro.ReadOnly = true
	if _, err := r.s.LookupPrecedent(r.ctx, &ro, PrecedentLookupInput{
		Issue:       child.Key,
		RecordCheck: true,
	}); err != nil {
		t.Fatalf("read-only LookupPrecedent: %v", err)
	}
	// PermRequestsRead-only token with RecordCheck: true gets hits cleanly but writes 0 telemetry rows.
	readOnlyPerm := *r.agent
	readOnlyPerm.Permissions = PermissionSet{PermRequestsRead: true, PermIssuesRead: true}
	roPermRes, err := r.s.LookupPrecedent(r.ctx, &readOnlyPerm, PrecedentLookupInput{
		Issue:        child.Key,
		AnsweredOnly: true,
		RecordCheck:  true,
	})
	if err != nil {
		t.Fatalf("PermRequestsRead-only LookupPrecedent: %v", err)
	}
	if len(roPermRes.Hits) != 1 || roPermRes.Hits[0].Ref != pReq.Ref {
		t.Fatalf("PermRequestsRead-only LookupPrecedent hits = %+v, want [%s]", roPermRes.Hits, pReq.Ref)
	}
	var roEvents int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM request_precedent_events WHERE kind = 'precedent_hit'`).Scan(&roEvents); err != nil {
		t.Fatal(err)
	}
	if roEvents != 0 {
		t.Fatalf("read-only/PermRequestsRead-only LookupPrecedent wrote %d precedent_hit events, want 0", roEvents)
	}

	// Project-scoped token calling RelevantAnsweredRequests(UndeliveredOnly: true) must NOT see other projects or personal requests.
	p2 := r.project(r.admin, "Beta", "kanban")
	if err := r.s.SetMember(r.ctx, r.admin, p2.Key, "ana", "editor"); err != nil {
		t.Fatal(err)
	}
	p2Req := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   p2.Key,
		Title:     "Beta secret question?",
		Questions: []Question{{Question: "Beta secret question?"}},
	})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, p2Req.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: "Beta secret answer."}},
	}); err != nil {
		t.Fatal(err)
	}
	meReq := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   "me",
		Title:     "Personal private question?",
		Questions: []Question{{Question: "Personal private question?"}},
	})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, meReq.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: "Personal secret answer."}},
	}); err != nil {
		t.Fatal(err)
	}
	scoped := *r.agent
	scoped.Scope = map[int64]int{r.p.ID: RoleEditor}
	scopedUndel, err := r.s.RelevantAnsweredRequests(r.ctx, &scoped, RelevantAnsweredQuery{UndeliveredOnly: true, Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range scopedUndel {
		if it.Ref == p2Req.Ref || it.Ref == meReq.Ref {
			t.Fatalf("project-scoped token leaked out-of-scope undelivered request %s: %+v", it.Ref, scopedUndel)
		}
	}
	if len(scopedUndel) != 1 || scopedUndel[0].Ref != pReq.Ref {
		t.Fatalf("project-scoped undelivered = %+v, want only [%s]", scopedUndel, pReq.Ref)
	}
}

func TestAutoClosedAndNotAQuestionExcludedFromPrecedentAndPromote(t *testing.T) {
	r := newReqEnv(t)
	iss, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{Project: r.p.Key, Title: "Deployment pipeline timeout"})
	if err != nil {
		t.Fatal(err)
	}

	autoClosed := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Issue:     iss.Key,
		Title:     "Increase deployment pipeline timeout to 30m?",
		Questions: []Question{{Question: "Increase deployment pipeline timeout to 30m?"}},
	})
	if _, err := r.s.db.W.Exec(`UPDATE requests SET state = ?, decision = ?, note = ?, decided_at = ? WHERE id = ?`,
		RequestDismissed, closedByWatch, "Closed automatically: PR #42 merged", r.s.nowMS(), autoClosed.ID); err != nil {
		t.Fatal(err)
	}

	notQ := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Issue:     iss.Key,
		Title:     "Deployment pipeline timeout status check?",
		Questions: []Question{{Question: "Deployment pipeline timeout status check?"}},
	})
	if _, err := r.s.db.W.Exec(`UPDATE requests SET state = ?, decision = ?, note = ?, decided_at = ? WHERE id = ?`,
		RequestDismissed, "dismiss", notAQuestion, r.s.nowMS(), notQ.ID); err != nil {
		t.Fatal(err)
	}

	// Neither should appear in LookupPrecedent or RelevantAnsweredRequests.
	res, err := r.s.LookupPrecedent(r.ctx, r.agent, PrecedentLookupInput{
		Project: r.p.Key,
		Issue:   iss.Key,
		Title:   "Increase deployment pipeline timeout to 30m?",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Hits) != 0 {
		t.Fatalf("auto-closed/notAQuestion leaked into LookupPrecedent: %+v", res.Hits)
	}
	rel, err := r.s.RelevantAnsweredRequests(r.ctx, r.agent, RelevantAnsweredQuery{Issue: iss.Key, Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(rel) != 0 {
		t.Fatalf("auto-closed/notAQuestion leaked into RelevantAnsweredRequests: %+v", rel)
	}

	// Neither may be promoted.
	if _, err := r.s.PromoteRequest(r.ctx, r.ana, autoClosed.Ref, PromoteRequestInput{To: "decision"}); !IsInvalid(err) {
		t.Fatalf("promoting auto-closed request: err=%v, want invalid", err)
	}
	if _, err := r.s.PromoteRequest(r.ctx, r.ana, notQ.Ref, PromoteRequestInput{To: "decision"}); !IsInvalid(err) {
		t.Fatalf("promoting notAQuestion dismissed request: err=%v, want invalid", err)
	}
}

func TestRequestLinkResolutionRespectsPersonalScopeAndVisibility(t *testing.T) {
	r := newReqEnv(t)
	iss, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{Project: r.p.Key, Title: "Link target resolution"})
	if err != nil {
		t.Fatal(err)
	}
	projReq := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Title:     "Project R-1 question",
		Questions: []Question{{Question: "Project R-1 question"}},
	})
	meReq := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   "me",
		Title:     "Personal me:R-1 question",
		Questions: []Question{{Question: "Personal me:R-1 question"}},
	})

	// Linking from a project issue to "request:me:R-1" must resolve to meReq (NOT projReq).
	link, err := r.s.AddItemLink(r.ctx, r.ana, LinkInput{
		From: LinkEnd{Type: KIssue, ID: iss.ID},
		To:   LinkEnd{Ref: "request:" + meReq.Ref},
		Rel:  "relates",
	})
	if err != nil {
		t.Fatalf("link request:me:R-1: %v", err)
	}
	if link.Item.ID != meReq.ID || link.Item.Key != meReq.Ref || link.Item.ID == projReq.ID {
		t.Fatalf("request:me:R-1 resolved to %+v, want %s (id=%d)", link.Item, meReq.Ref, meReq.ID)
	}

	// An invisible project's R-1 must not collide with bare R-1 for another user.
	secretProj := r.project(r.admin, "Secret", "kanban")
	if _, _, err := r.s.CreateRequest(r.ctx, r.admin, RequestInput{
		Kind:      RequestQuestion,
		Project:   secretProj.Key,
		Title:     "Secret R-1",
		Questions: []Question{{Question: "Secret R-1"}},
	}); err != nil {
		t.Fatal(err)
	}
	cara := r.user("cara_link", false)
	caraProj := r.project(r.admin, "Cara", "kanban")
	if err := r.s.SetMember(r.ctx, r.admin, caraProj.Key, "cara_link", "editor"); err != nil {
		t.Fatal(err)
	}
	caraReq, _, err := r.s.CreateRequest(r.ctx, cara, RequestInput{
		Kind:      RequestQuestion,
		Project:   caraProj.Key,
		Title:     "Cara R-1",
		Questions: []Question{{Question: "Cara R-1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	links, err := r.s.ItemLinks(r.ctx, cara, LinkEnd{Type: KRequest, Ref: "R-1"})
	if err != nil {
		t.Fatalf("cara ItemLinks(R-1) collided with invisible project: %v", err)
	}
	if len(links) != 0 {
		t.Fatalf("expected 0 links on %s, got %+v", caraReq.Ref, links)
	}

	// KInstruction with non-positive id must be rejected.
	if _, err := r.s.ItemLinks(r.ctx, r.ana, LinkEnd{Type: KInstruction, Ref: "0"}); !IsInvalid(err) {
		t.Fatalf("instruction 0: err=%v, want invalid", err)
	}
	if _, err := r.s.ItemLinks(r.ctx, r.ana, LinkEnd{Type: KInstruction, Ref: "-5"}); !IsInvalid(err) {
		t.Fatalf("instruction -5: err=%v, want invalid", err)
	}
}

func TestPromoteRequest(t *testing.T) {
	r := newReqEnv(t)
	openReq := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Title:     "Still open question?",
		Questions: []Question{{Question: "Still open question?"}},
	})
	// Open requests cannot be promoted.
	if _, err := r.s.PromoteRequest(r.ctx, r.ana, openReq.Ref, PromoteRequestInput{To: "decision"}); !IsInvalid(err) {
		t.Fatalf("promoting open request: err=%v, want invalid", err)
	}

	// Answer the request and promote to decision, glossary, and instruction.
	if _, err := r.s.DecideRequest(r.ctx, r.ana, openReq.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: "Use forward-only SQL migrations numbered sequentially."}},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Decision
	decRes, err := r.s.PromoteRequest(r.ctx, r.ana, openReq.Ref, PromoteRequestInput{
		To:    "decision",
		Title: "Forward-only SQL migrations",
	})
	if err != nil {
		t.Fatalf("promote decision: %v", err)
	}
	if decRes.TargetType != KDesign || decRes.TargetCode == "" || !decRes.Approved || decRes.LinkID == 0 {
		t.Fatalf("unexpected decision promote result: %+v", decRes)
	}

	// Verify bidirectional ItemLinks (from decision and from request).
	decLinks, err := r.s.ItemLinks(r.ctx, r.ana, LinkEnd{Type: KDesign, ID: decRes.TargetID})
	if err != nil {
		t.Fatal(err)
	}
	if len(decLinks) != 1 || decLinks[0].Item.Type != KRequest || decLinks[0].Item.Key != openReq.Ref {
		t.Fatalf("decision links = %+v, want link to %s", decLinks, openReq.Ref)
	}
	reqLinks, err := r.s.ItemLinks(r.ctx, r.ana, LinkEnd{Type: KRequest, ID: openReq.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(reqLinks) != 1 || reqLinks[0].Item.Type != KDesign || reqLinks[0].Item.ID != decRes.TargetID {
		t.Fatalf("request links = %+v, want link from decision %d", reqLinks, decRes.TargetID)
	}

	// 2. Glossary
	glRes, err := r.s.PromoteRequest(r.ctx, r.ana, openReq.Ref, PromoteRequestInput{
		To:      "glossary",
		Term:    "ForwardMigration",
		Aliases: []string{"Forward-only migration"},
	})
	if err != nil {
		t.Fatalf("promote glossary: %v", err)
	}
	if glRes.TargetType != KGlossary || glRes.TargetTitle != "ForwardMigration" || glRes.LinkID == 0 {
		t.Fatalf("unexpected glossary promote result: %+v", glRes)
	}

	// 3. Instruction
	inRes, err := r.s.PromoteRequest(r.ctx, r.ana, openReq.Ref, PromoteRequestInput{
		To:    "instruction",
		Title: "Always write forward-only migrations",
		Scope: "main",
	})
	if err != nil {
		t.Fatalf("promote instruction: %v", err)
	}
	if inRes.TargetType != KInstruction || !inRes.Approved || inRes.LinkID == 0 {
		t.Fatalf("unexpected instruction promote result: %+v", inRes)
	}

	// Request should now have all 3 inbound knowledge links.
	reqLinks, err = r.s.ItemLinks(r.ctx, r.ana, LinkEnd{Type: KRequest, Ref: openReq.Ref})
	if err != nil {
		t.Fatal(err)
	}
	if len(reqLinks) != 3 {
		t.Fatalf("request links count = %d, want 3: %+v", len(reqLinks), reqLinks)
	}

	// Viewer (bob) cannot promote ana's request.
	if _, err := r.s.PromoteRequest(r.ctx, r.bob, openReq.Ref, PromoteRequestInput{To: "decision"}); err == nil {
		t.Fatalf("viewer bob should not be allowed to promote ana's request")
	}

	// Token missing PermDesignWrite cannot promote to decision.
	restricted := *r.ana
	restricted.Permissions = PermissionSet{PermRequestsRead: true, PermLinksWrite: true}
	if _, err := r.s.PromoteRequest(r.ctx, &restricted, openReq.Ref, PromoteRequestInput{To: "decision"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("restricted token promote: err=%v, want ErrForbidden", err)
	}

	// Project-scoped token must NOT be able to promote an out-of-scope personal me:R-N request,
	// AND must NOT create any design note in the target project before failing.
	meReq := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   "me",
		Title:     "Personal secret preference?",
		Questions: []Question{{Question: "Personal secret preference?"}},
	})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, meReq.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: "Secret personal answer."}},
	}); err != nil {
		t.Fatal(err)
	}
	beforeNotes, err := r.s.ListDesign(r.ctx, r.ana, DesignQuery{Project: r.p.Key, Own: true})
	if err != nil {
		t.Fatal(err)
	}
	scoped := *r.ana
	scoped.Scope = map[int64]int{r.p.ID: RoleEditor}
	if _, err := r.s.PromoteRequest(r.ctx, &scoped, meReq.Ref, PromoteRequestInput{
		To:      "decision",
		Project: r.p.Key,
		Title:   "Leaked personal preference",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("project-scoped promote of %s: err=%v, want ErrNotFound", meReq.Ref, err)
	}
	afterNotes, err := r.s.ListDesign(r.ctx, r.ana, DesignQuery{Project: r.p.Key, Own: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(afterNotes) != len(beforeNotes) {
		t.Fatalf("project-scoped promote created %d design note(s) despite failing", len(afterNotes)-len(beforeNotes))
	}

	// 5040.8: Non-admin promoting personal me:R-N without -p:
	// - Without any session/issue project context, fails with a clear invalid error directing to -p PROJECT.
	if _, err := r.s.PromoteRequest(r.ctx, r.ana, meReq.Ref, PromoteRequestInput{To: "decision"}); !IsInvalid(err) || !strings.Contains(err.Error(), "-p PROJECT") {
		t.Fatalf("non-admin personal promote without project: err=%v, want invalid mentioning -p PROJECT", err)
	}
	// - With an active session in r.p (where ana is editor), inherits r.p and succeeds.
	anaWithSess := *r.ana
	anaWithSess.Session = r.session
	promFromSess, err := r.s.PromoteRequest(r.ctx, &anaWithSess, meReq.Ref, PromoteRequestInput{To: "decision", Title: "Personal preference promoted via session"})
	if err != nil || promFromSess.TargetType != KDesign {
		t.Fatalf("non-admin personal promote via session project: res=%+v err=%v", promFromSess, err)
	}
}

func TestRequestReportMetricsAndAutonomyRate(t *testing.T) {
	r := newReqEnv(t)
	now := r.s.nowMS()

	// Find done status for r.p.
	var doneStatusID int64
	if err := r.s.db.R.QueryRow(`SELECT id FROM statuses WHERE project_id = ? AND category = 'done' LIMIT 1`, r.p.ID).Scan(&doneStatusID); err != nil {
		t.Fatal(err)
	}

	// Create 4 completed tasks:
	// - t1: autonomous (0 escalations)
	// - t2: autonomous (only a withdrawn request -> does not count as escalation)
	// - t3: escalated via direct issue_id request
	// - t4: escalated via session_id request filed during t4's agent_run (with issue_id NULL)
	makeDone := func(title string) *IssueDetail {
		t.Helper()
		iss, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{Project: r.p.Key, Title: title})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.s.db.W.Exec(`UPDATE issues SET status_id = ?, resolved_at = ? WHERE id = ?`, doneStatusID, now-1000, iss.ID); err != nil {
			t.Fatal(err)
		}
		return iss
	}
	_ = makeDone("Autonomous task 1")
	t2 := makeDone("Autonomous task 2 with withdrawn request")
	t3 := makeDone("Escalated task 3 direct")
	t4 := makeDone("Escalated task 4 via run session")

	// t2 withdrawn request
	wReq := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Issue:     t2.Key,
		Title:     "Withdrawn question on t2?",
		Questions: []Question{{Question: "Withdrawn question on t2?"}},
	})
	if _, err := r.s.WithdrawRequest(r.ctx, r.agent, wReq.Ref, "figured it out"); err != nil {
		t.Fatal(err)
	}

	// t3 direct answered request (with 600s latency) + promoted to decision
	dReq := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Issue:     t3.Key,
		Title:     "Should t3 use batch inserts?",
		Questions: []Question{{Question: "Should t3 use batch inserts?"}},
	})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, dReq.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: "Yes, batch 100 rows at a time."}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.db.W.Exec(`UPDATE requests SET created_at = ?, decided_at = ? WHERE id = ?`,
		now-int64(20*time.Minute/time.Millisecond), now-int64(10*time.Minute/time.Millisecond), dReq.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.PromoteRequest(r.ctx, r.ana, dReq.Ref, PromoteRequestInput{To: "decision"}); err != nil {
		t.Fatal(err)
	}

	// t4 in-run session escalation (issue_id NULL, created during agent_run)
	runStart := now - int64(3*time.Hour/time.Millisecond)
	runEnd := now - int64(1*time.Hour/time.Millisecond)
	if _, err := r.s.db.W.Exec(`INSERT INTO agent_runs(issue_id, agent, user_id, session_id, started_at, ended_at, outcome) VALUES (?,?,?,?,?,?,?)`,
		t4.ID, "claude-code", r.ana.ID(), r.session, runStart, runEnd, "done"); err != nil {
		t.Fatal(err)
	}
	openOld := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Title:     "Need credentials for t4 integration test?",
		Questions: []Question{{Question: "Need credentials for t4 integration test?"}},
	})
	if _, err := r.s.db.W.Exec(`UPDATE requests SET created_at = ? WHERE id = ?`, runStart+60_000, openOld.ID); err != nil {
		t.Fatal(err)
	}

	// Trigger one open_dedup and one precedent_hit
	if _, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Need credentials for t4 integration test?",
		Questions:      []Question{{Question: "Need credentials for t4 integration test?"}},
		CheckPrecedent: true,
	}); err != nil || created {
		t.Fatalf("expected open dedup: created=%v err=%v", created, err)
	}
	if _, err := r.s.LookupPrecedent(r.ctx, r.agent, PrecedentLookupInput{
		Project:     r.p.Key,
		Issue:       t3.Key,
		Title:       "Should t3 use batch inserts?",
		RecordCheck: true,
	}); err != nil {
		t.Fatal(err)
	}

	rep, err := r.s.RequestReport(r.ctx, r.ana, RequestsReportQuery{Project: r.p.Key, Days: 30})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total != 3 {
		t.Fatalf("rep.Total = %d, want 3", rep.Total)
	}
	if rep.Backlog.Open != 1 {
		t.Fatalf("rep.Backlog.Open = %d, want 1", rep.Backlog.Open)
	}
	if rep.Latency.Decided != 1 || rep.Latency.MedianSeconds < 590 || rep.Latency.MedianSeconds > 610 {
		t.Fatalf("rep.Latency = %+v, want decided=1 median~600s", rep.Latency)
	}
	if rep.Deflection.OpenDedupHits != 1 || rep.Deflection.PrecedentHits != 1 || rep.Deflection.TotalDeflections != 2 || rep.Deflection.PromotedCount != 1 {
		t.Fatalf("rep.Deflection = %+v, want open_dedup=1 precedent=1 total=2 promoted=1", rep.Deflection)
	}
	if rep.Autonomy.CompletedTasks != 4 || rep.Autonomy.AutonomousTasks != 2 || rep.Autonomy.EscalatedTasks != 2 || rep.Autonomy.AutonomyRatePct != 50.0 {
		t.Fatalf("rep.Autonomy = %+v, want 2/4 = 50.0%%", rep.Autonomy)
	}
	if !strings.EqualFold(rep.Project, r.p.Key) {
		t.Fatalf("rep.Project = %q, want %q", rep.Project, r.p.Key)
	}

	// 5083.4: Viewer (bob) querying -p PROJECT (or without -p) must NOT see ana's deflection events
	// or escalations, AND must NOT count completed tasks from projects where bob lacks RoleEditor
	// (otherwise unseen escalations would falsely inflate AutonomyRatePct to 100%).
	bobRep, err := r.s.RequestReport(r.ctx, r.bob, RequestsReportQuery{Project: r.p.Key, Days: 30})
	if err != nil {
		t.Fatal(err)
	}
	if bobRep.Deflection.OpenDedupHits != 0 || bobRep.Deflection.PrecedentHits != 0 || bobRep.Deflection.TotalDeflections != 0 {
		t.Fatalf("viewer bob saw ana's deflection events: %+v", bobRep.Deflection)
	}
	if bobRep.Autonomy.CompletedTasks != 0 || bobRep.Autonomy.AutonomousTasks != 0 || bobRep.Autonomy.EscalatedTasks != 0 || bobRep.Autonomy.TotalEscalations != 0 || bobRep.Autonomy.AutonomyRatePct != 0 {
		t.Fatalf("viewer bob got inflated/leaked autonomy stats for -p %s: %+v, want all zeros", r.p.Key, bobRep.Autonomy)
	}
	bobAllRep, err := r.s.RequestReport(r.ctx, r.bob, RequestsReportQuery{Days: 30})
	if err != nil {
		t.Fatal(err)
	}
	if bobAllRep.Autonomy.CompletedTasks != 0 || bobAllRep.Autonomy.AutonomyRatePct != 0 {
		t.Fatalf("viewer bob without -p counted viewer-only project tasks in autonomy: %+v", bobAllRep.Autonomy)
	}

	// 5040.10: Manual AddItemLink from a request to a file, issue, design note, glossary, or instruction
	// must NOT increment PromotedCount (only explicit PromoteRequest calls count).
	if _, err := r.s.AddItemLink(r.ctx, r.ana, LinkInput{
		From: LinkEnd{Type: KRequest, ID: openOld.ID},
		To:   LinkEnd{Type: KFile, Ref: "internal/core/requests.go"},
		Rel:  "relates",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.AddItemLink(r.ctx, r.ana, LinkInput{
		From: LinkEnd{Type: KRequest, ID: openOld.ID},
		To:   LinkEnd{Type: KIssue, ID: t4.ID},
		Rel:  "relates",
	}); err != nil {
		t.Fatal(err)
	}
	dKind := "decision"
	dTitle := "Existing unrelated decision"
	dBody := "## Decision\nExisting policy."
	dProj := r.p.Key
	existingDec, err := r.s.CreateDesign(r.ctx, r.ana, DesignInput{Project: &dProj, Kind: &dKind, Title: &dTitle, Body: &dBody})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.AddItemLink(r.ctx, r.ana, LinkInput{
		From: LinkEnd{Type: KRequest, ID: openOld.ID},
		To:   LinkEnd{Type: KDesign, ID: existingDec.ID},
		Rel:  "relates",
	}); err != nil {
		t.Fatal(err)
	}
	repAfterNonPromo, err := r.s.RequestReport(r.ctx, r.ana, RequestsReportQuery{Project: r.p.Key, Days: 30})
	if err != nil {
		t.Fatal(err)
	}
	if repAfterNonPromo.Deflection.PromotedCount != 1 {
		t.Fatalf("manual links (including request->design) inflated PromotedCount to %d, want 1", repAfterNonPromo.Deflection.PromotedCount)
	}
}

func TestCreateRequestFailsClosedOnPrecedentLookupError(t *testing.T) {
	// 5083.6: CreateRequest must fail closed (return error, not create a request)
	// when LookupPrecedent fails due to a DB/FTS error.
	r := newReqEnv(t)
	ans := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Title:     "Which retry backoff cap should we use?",
		Questions: []Question{{Question: "Which retry backoff cap should we use?"}},
	})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, ans.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: "Cap exponential backoff at 30 seconds."}},
	}); err != nil {
		t.Fatal(err)
	}

	// Break design_search FTS table so LookupPrecedent fails during ListDesign.
	if _, err := r.s.db.W.Exec(`DROP TABLE design_search`); err != nil {
		t.Fatal(err)
	}

	var beforeCount int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM requests`).Scan(&beforeCount); err != nil {
		t.Fatal(err)
	}

	req, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
		Kind:           RequestQuestion,
		Project:        r.p.Key,
		Title:          "Which retry backoff cap should we use?",
		Questions:      []Question{{Question: "Which retry backoff cap should we use?"}},
		CheckPrecedent: true,
	})
	var perr *PrecedentMatchError
	if err == nil || errors.As(err, &perr) || created || req != nil {
		t.Fatalf("CreateRequest with broken precedent lookup: req=%+v created=%v err=%v, want non-deflection lookup error and no request created", req, created, err)
	}

	var afterCount int
	if err := r.s.db.R.QueryRow(`SELECT count(*) FROM requests`).Scan(&afterCount); err != nil {
		t.Fatal(err)
	}
	if afterCount != beforeCount {
		t.Fatalf("request count grew from %d to %d despite LookupPrecedent failure", beforeCount, afterCount)
	}
}

func TestPromoteRequestIsAtomicOnLinkOrTelemetryFailure(t *testing.T) {
	// 5083.7: If linking or telemetry fails inside PromoteRequest, the entire
	// promotion must roll back so no orphaned decision, glossary term, instruction,
	// or knowledge_links row is left behind.
	r := newReqEnv(t)
	iss, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{Project: r.p.Key, Title: "Atomic promotion"})
	if err != nil {
		t.Fatal(err)
	}
	qReq := r.ask(RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Issue:     iss.Key,
		Title:     "Use structured JSON logging?",
		Questions: []Question{{Question: "Use structured JSON logging?"}},
	})
	if _, err := r.s.DecideRequest(r.ctx, r.ana, qReq.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: "Yes, use slog JSON handler in production."}},
	}); err != nil {
		t.Fatal(err)
	}

	countRows := func(table string) int {
		t.Helper()
		var n int
		if err := r.s.db.R.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// 1. Force knowledge_links insert for request targets to fail.
	if _, err := r.s.db.W.Exec(`CREATE TRIGGER fail_req_link BEFORE INSERT ON knowledge_links
		WHEN NEW.to_type = 'request'
		BEGIN SELECT RAISE(ABORT, 'injected link failure'); END;`); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"decision", "glossary", "instruction"} {
		if _, err := r.s.PromoteRequest(r.ctx, r.ana, qReq.Ref, PromoteRequestInput{To: to}); err == nil {
			t.Fatalf("PromoteRequest(to=%s) succeeded despite injected knowledge_links failure", to)
		}
	}
	if got := countRows("design_notes"); got != 0 {
		t.Fatalf("orphaned design_notes rows = %d, want 0", got)
	}
	if got := countRows("glossary"); got != 0 {
		t.Fatalf("orphaned glossary rows = %d, want 0", got)
	}
	if got := countRows("agent_instructions"); got != 0 {
		t.Fatalf("orphaned agent_instructions rows = %d, want 0", got)
	}
	if got := countRows("knowledge_links"); got != 0 {
		t.Fatalf("orphaned knowledge_links rows = %d, want 0", got)
	}
	if _, err := r.s.db.W.Exec(`DROP TRIGGER fail_req_link`); err != nil {
		t.Fatal(err)
	}

	// 2. Force request_precedent_events promoted insert to fail -> must roll back item AND link.
	if _, err := r.s.db.W.Exec(`CREATE TRIGGER fail_promo_event BEFORE INSERT ON request_precedent_events
		WHEN NEW.kind = 'promoted'
		BEGIN SELECT RAISE(ABORT, 'injected telemetry failure'); END;`); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.PromoteRequest(r.ctx, r.ana, qReq.Ref, PromoteRequestInput{To: "decision"}); err == nil {
		t.Fatalf("PromoteRequest(to=decision) succeeded despite injected telemetry failure")
	}
	if got := countRows("design_notes"); got != 0 {
		t.Fatalf("orphaned design_notes after telemetry failure = %d, want 0", got)
	}
	if got := countRows("knowledge_links"); got != 0 {
		t.Fatalf("orphaned knowledge_links after telemetry failure = %d, want 0", got)
	}
	if _, err := r.s.db.W.Exec(`DROP TRIGGER fail_promo_event`); err != nil {
		t.Fatal(err)
	}

	// 3. Once failures clear, retrying promote succeeds cleanly with exactly 1 note and 2 links (issue + request).
	prom, err := r.s.PromoteRequest(r.ctx, r.ana, qReq.Ref, PromoteRequestInput{To: "decision"})
	if err != nil || prom.TargetID == 0 || prom.LinkID == 0 {
		t.Fatalf("retry PromoteRequest failed: prom=%+v err=%v", prom, err)
	}
	if got := countRows("design_notes"); got != 1 {
		t.Fatalf("design_notes count after retry = %d, want 1", got)
	}
}

func TestAudit5094PrecedentDeflectionRegressions(t *testing.T) {
	t.Run("5094.1 long title over 200 runes deflects after answered", func(t *testing.T) {
		r := newReqEnv(t)
		longQ := "Should the background worker retry webhook deliveries with exponential backoff capped at five minutes when the downstream endpoint returns HTTP 503 during planned maintenance windows, or should it immediately park the delivery until the maintenance window ends?"
		if len([]rune(longQ)) <= maxRequestTitle {
			t.Fatalf("test setup: len=%d must exceed maxRequestTitle=%d", len([]rune(longQ)), maxRequestTitle)
		}
		first := r.ask(RequestInput{
			Kind:      RequestQuestion,
			Project:   r.p.Key,
			Title:     longQ,
			Questions: []Question{{Question: longQ}},
		})
		if _, err := r.s.DecideRequest(r.ctx, r.ana, first.Ref, RequestDecision{
			Decision: "answer",
			Answers:  []Answer{{Text: "Use exponential backoff capped at five minutes."}},
		}); err != nil {
			t.Fatal(err)
		}

		// Re-asking the exact same >200-rune question must deflect with PrecedentMatchError.
		req, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:           RequestQuestion,
			Project:        r.p.Key,
			Title:          longQ,
			Questions:      []Question{{Question: longQ}},
			CheckPrecedent: true,
		})
		var perr *PrecedentMatchError
		if !errors.As(err, &perr) || created || req != nil {
			t.Fatalf("long-title re-ask: req=%+v created=%v err=%v, want PrecedentMatchError", req, created, err)
		}
		if len(perr.Hits) == 0 || perr.Hits[0].Ref != first.Ref {
			t.Fatalf("hits = %+v, want %s", perr.Hits, first.Ref)
		}
	})

	t.Run("5094.2 parent project decision and glossary deflect child project ask", func(t *testing.T) {
		r := newReqEnv(t)
		child, err := r.s.CreateProject(r.ctx, r.ana, ProjectInput{
			Key:    str("SUB"),
			Name:   str("Sub Project"),
			Parent: Some(r.p.Key),
		})
		if err != nil {
			t.Fatal(err)
		}
		dKind, dTitle, dBody, dProj := "decision", "Use WAL journal mode for SQLite?", "## Decision\nAlways enable WAL.", r.p.Key
		dec, err := r.s.CreateDesign(r.ctx, r.ana, DesignInput{
			Project: &dProj, Kind: &dKind, Title: &dTitle, Body: &dBody,
		})
		if err != nil {
			t.Fatal(err)
		}
		gTerm, gDef := "Retry Budget", "Maximum retries allowed per minute."
		if _, err := r.s.CreateGlossary(r.ctx, r.ana, GlossaryInput{
			Project: &dProj, Term: &gTerm, Definition: &gDef,
		}); err != nil {
			t.Fatal(err)
		}

		resDec, err := r.s.LookupPrecedent(r.ctx, r.agent, PrecedentLookupInput{
			Project: child.Key,
			Title:   "Use WAL journal mode for SQLite?",
		})
		if err != nil || len(resDec.Hits) == 0 || resDec.Hits[0].Kind != precedent.KindDecision || resDec.Hits[0].Ref != dec.Code {
			t.Fatalf("child lookup for parent decision = %+v, %v; want decision %s", resDec, err, dec.Code)
		}
		resGloss, err := r.s.LookupPrecedent(r.ctx, r.agent, PrecedentLookupInput{
			Project: child.Key,
			Title:   "What is Retry Budget?",
		})
		if err != nil || len(resGloss.Hits) == 0 || resGloss.Hits[0].Kind != precedent.KindGlossary {
			t.Fatalf("child lookup for parent glossary = %+v, %v; want glossary hit", resGloss, err)
		}
	})

	t.Run("5094.3 glossary alias deflects definitional question", func(t *testing.T) {
		r := newReqEnv(t)
		proj := r.p.Key
		term, def := "WAL mode", "Write-Ahead Logging journal mode for concurrent SQLite readers."
		aliases := []string{"WAL"}
		if _, err := r.s.CreateGlossary(r.ctx, r.ana, GlossaryInput{
			Project: &proj, Term: &term, Aliases: &aliases, Definition: &def,
		}); err != nil {
			t.Fatal(err)
		}

		req, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:           RequestQuestion,
			Project:        r.p.Key,
			Title:          "What is WAL?",
			Questions:      []Question{{Question: "What is WAL?"}},
			CheckPrecedent: true,
		})
		var perr *PrecedentMatchError
		if !errors.As(err, &perr) || created || req != nil {
			t.Fatalf("alias ask: req=%+v created=%v err=%v, want PrecedentMatchError", req, created, err)
		}
		if len(perr.Hits) == 0 || perr.Hits[0].Kind != precedent.KindGlossary || perr.Hits[0].Title != term {
			t.Fatalf("hits = %+v, want glossary %q", perr.Hits, term)
		}
	})

	t.Run("5094.4 exact decision found even with more than 20 FTS hits", func(t *testing.T) {
		r := newReqEnv(t)
		proj := r.p.Key
		kind := "decision"
		for i := range 25 {
			title := fmt.Sprintf("Cache policy variant %02d", i)
			body := "cache cache cache cache eviction strategy for subsystem"
			if _, err := r.s.CreateDesign(r.ctx, r.ana, DesignInput{
				Project: &proj, Kind: &kind, Title: &title, Body: &body,
			}); err != nil {
				t.Fatal(err)
			}
		}
		targetTitle := "Cache TTL for session tokens"
		targetBody := "Use 15 minutes."
		target, err := r.s.CreateDesign(r.ctx, r.ana, DesignInput{
			Project: &proj, Kind: &kind, Title: &targetTitle, Body: &targetBody,
		})
		if err != nil {
			t.Fatal(err)
		}

		req, created, err := r.s.CreateRequest(r.ctx, r.agent, RequestInput{
			Kind:           RequestQuestion,
			Project:        r.p.Key,
			Title:          "Cache TTL for session tokens?",
			Questions:      []Question{{Question: "Cache TTL for session tokens?"}},
			CheckPrecedent: true,
		})
		var perr *PrecedentMatchError
		if !errors.As(err, &perr) || created || req != nil {
			t.Fatalf("exact decision beyond 20 FTS hits: req=%+v created=%v err=%v, want PrecedentMatchError", req, created, err)
		}
		if len(perr.Hits) == 0 || perr.Hits[0].Ref != target.Code {
			t.Fatalf("hits = %+v, want %s", perr.Hits, target.Code)
		}
	})
}

func TestPrecedentHidesDraftIssueKey(t *testing.T) {
	r := newReqEnv(t)
	draftIss, err := r.s.CreateIssue(r.ctx, r.ana, IssueInput{
		Project: r.p.Key,
		Title:   "Secret draft migration plan",
		Draft:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	qReq, created, err := r.s.CreateRequest(r.ctx, r.ana, RequestInput{
		Kind:      RequestQuestion,
		Project:   r.p.Key,
		Issue:     draftIss.Key,
		Title:     "Should billing webhooks retry with exponential backoff?",
		Questions: []Question{{Question: "Should billing webhooks retry with exponential backoff?"}},
	})
	if err != nil || !created {
		t.Fatalf("create request: created=%v err=%v", created, err)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, qReq.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: "Yes, use exponential backoff up to 5 attempts."}},
	}); err != nil {
		t.Fatal(err)
	}

	// Agent actors hide drafts: precedent lookup, relevant answered requests, and
	// formatted Related requests must omit the linked draft issue key.
	agentRes, err := r.s.LookupPrecedent(r.ctx, r.agent, PrecedentLookupInput{
		Project:      r.p.Key,
		Title:        "Should billing webhooks retry with exponential backoff?",
		AnsweredOnly: true,
	})
	if err != nil {
		t.Fatalf("agent LookupPrecedent: %v", err)
	}
	if len(agentRes.Hits) == 0 {
		t.Fatalf("expected answered precedent hit for agent, got none")
	}
	for _, h := range agentRes.Hits {
		if h.IssueKey != "" {
			t.Fatalf("agent precedent hit leaked draft issue key %q (draft=%s): %+v", h.IssueKey, draftIss.Key, h)
		}
	}

	rel, err := r.s.RelevantAnsweredRequests(r.ctx, r.agent, RelevantAnsweredQuery{
		Project: r.p.Key,
		Title:   "Should billing webhooks retry with exponential backoff?",
	})
	if err != nil {
		t.Fatalf("agent RelevantAnsweredRequests: %v", err)
	}
	if len(rel) == 0 {
		t.Fatalf("expected relevant answered request for agent, got none")
	}
	for _, it := range rel {
		if it.IssueKey != "" {
			t.Fatalf("agent RelevantAnsweredRequests leaked draft issue key %q: %+v", it.IssueKey, it)
		}
	}
	if block := FormatAnsweredBlockForProject("Related requests:", r.p.Key, rel, 3, 500); strings.Contains(block, draftIss.Key) {
		t.Fatalf("Related requests block leaked draft issue key %s:\n%s", draftIss.Key, block)
	}

	// Human actors see drafts and continue to get the linked issue key.
	humanRes, err := r.s.LookupPrecedent(r.ctx, r.ana, PrecedentLookupInput{
		Project:      r.p.Key,
		Title:        "Should billing webhooks retry with exponential backoff?",
		AnsweredOnly: true,
	})
	if err != nil || len(humanRes.Hits) == 0 {
		t.Fatalf("human LookupPrecedent = %+v, %v", humanRes, err)
	}
	if humanRes.Hits[0].IssueKey != draftIss.Key {
		t.Fatalf("human precedent hit IssueKey = %q, want %q", humanRes.Hits[0].IssueKey, draftIss.Key)
	}

	// Personal request linked to a draft issue: PromoteRequest must not leak the
	// draft issue's project key to an agent actor when no project is specified.
	persReq, created, err := r.s.CreateRequest(r.ctx, r.ana, RequestInput{
		Kind:      RequestQuestion,
		Title:     "Personal question linked to draft",
		Questions: []Question{{Question: "Personal question linked to draft?"}},
	})
	if err != nil || !created {
		t.Fatalf("create personal request: created=%v err=%v", created, err)
	}
	if _, err := r.s.db.W.ExecContext(r.ctx, `UPDATE requests SET issue_id = ? WHERE id = ?`, draftIss.ID, persReq.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := r.s.DecideRequest(r.ctx, r.ana, persReq.Ref, RequestDecision{
		Decision: "answer",
		Answers:  []Answer{{Text: "Use HMAC-SHA256."}},
	}); err != nil {
		t.Fatal(err)
	}
	sessionlessAgent := agentActor(r.ana, "anthropic/claude-code")
	if _, err := r.s.PromoteRequest(r.ctx, sessionlessAgent, persReq.Ref, PromoteRequestInput{To: "decision"}); err == nil {
		t.Fatalf("agent PromoteRequest without -p silently inherited draft issue project %s", r.p.Key)
	}
}
