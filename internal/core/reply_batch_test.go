package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type batchMockForge struct {
	ForgeClient
	threads      []ReviewThread
	batchCalls   int
	replyCalls   int
	postedBodies []string
}

func (m *batchMockForge) ReviewThreads(context.Context, *Forge, string, int) ([]ReviewThread, error) {
	return m.threads, nil
}
func (m *batchMockForge) ReplyToThread(_ context.Context, _ *Forge, _ string, _ *ForgePR, _ ReviewThread, body string) (string, error) {
	m.replyCalls++
	m.postedBodies = append(m.postedBodies, body)
	return "r1", nil
}
func (m *batchMockForge) ReplyToThreads(_ context.Context, _ *Forge, _ string, _ *ForgePR, replies []ThreadReply) ([]string, error) {
	m.batchCalls++
	ids := make([]string, len(replies))
	for i, r := range replies {
		m.postedBodies = append(m.postedBodies, r.Body)
		ids[i] = "br" + string(rune('1'+i))
	}
	return ids, nil
}
func (m *batchMockForge) ResolveThread(context.Context, *Forge, string, *ForgePR, ReviewThread) error {
	return ErrUnsupported
}
func (m *batchMockForge) UnresolveThread(context.Context, *Forge, string, *ForgePR, ReviewThread) error {
	return ErrUnsupported
}
func (m *batchMockForge) CommentReactions(context.Context, *Forge, string, int, string) ([]Reaction, error) {
	return nil, nil
}

func TestForgejoReplyToThreadsBatchesIntoOneReview(t *testing.T) {
	var reviewPosts atomic.Int32
	var totalComments atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reviews"):
			reviewPosts.Add(1)
			var body struct {
				CommitID string           `json:"commit_id"`
				Event    string           `json:"event"`
				Comments []map[string]any `json:"comments"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode review post: %v", err)
			}
			totalComments.Add(int32(len(body.Comments)))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":77}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/reviews/77/comments"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"id":501},{"id":502},{"id":503}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cl := &httpForgeClient{http: srv.Client()}
	f := &Forge{Kind: "forgejo", BaseURL: srv.URL}
	pr := &ForgePR{Number: 646, HeadSHA: "abc1234"}
	replies := []ThreadReply{
		{Thread: ReviewThread{ID: "1", Path: "a.go", Line: 10, Comments: []ThreadComment{{ID: "1", SHA: "abc1234"}}}, Body: "Fixed in `abc`.\n<!-- waypoint-reply -->"},
		{Thread: ReviewThread{ID: "2", Path: "b.go", Line: 20, Comments: []ThreadComment{{ID: "2", SHA: "abc1234"}}}, Body: "Fixed in `abc`.\n<!-- waypoint-reply -->"},
		{Thread: ReviewThread{ID: "3", Path: "c.go", Line: 30, Comments: []ThreadComment{{ID: "3", SHA: "abc1234"}}}, Body: "Fixed in `abc`.\n<!-- waypoint-reply -->"},
	}
	ids, err := cl.ReplyToThreads(context.Background(), f, "jess/waypoint", pr, replies)
	if err != nil {
		t.Fatalf("ReplyToThreads: %v", err)
	}
	if reviewPosts.Load() != 1 {
		t.Errorf("expected 1 batched Forgejo review POST, got %d", reviewPosts.Load())
	}
	if totalComments.Load() != 3 {
		t.Errorf("expected 3 comments in the review, got %d", totalComments.Load())
	}
	if len(ids) != 3 || ids[0] != "501" || ids[1] != "502" || ids[2] != "503" {
		t.Errorf("ids = %v, want [501 502 503]", ids)
	}
}

func TestCloseFindingThreadsSkipsDuplicateAndMarksReplied(t *testing.T) {
	re := newReviewEnv(t)
	re.llm.answers[museModel] = `{"findings":[{"file":"app/login.go","line":5,"severity":"medium","claim":"Nil check inverted.","suggestion":"","evidence":""}]}`
	run := re.review(t)
	if len(run.Findings) != 1 {
		t.Fatalf("expected 1 finding, got %d", len(run.Findings))
	}
	fndID := run.Findings[0].ID
	var prID int64
	if err := re.s.db.R.QueryRow(`SELECT pr_id FROM bot_runs WHERE id = ?`, run.ID).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	pr, err := re.s.prByID(re.ctx, re.s.db.R, prID)
	if err != nil {
		t.Fatal(err)
	}
	// Seed thread and linked review_comment row.
	if _, err := re.s.db.W.Exec(`UPDATE bot_findings SET thread_id = 't1', comment_id = 'c1' WHERE id = ?`, fndID); err != nil {
		t.Fatal(err)
	}
	if _, err := re.s.db.W.Exec(`INSERT INTO review_comments(pr_id, kind, ext_id, thread_id, finding_id, author, bot, path, line, sha, body, created_at, updated_at, seen_at)
		VALUES (?, 'inline', 'c1', 't1', ?, 'waypoint', 1, 'app/login.go', 5, '1111111aaaa', 'Nil check inverted.', 1, 1, 1)`, prID, fndID); err != nil {
		t.Fatal(err)
	}
	fnd, err := re.s.findingByID(re.ctx, re.s.db.R, fndID)
	if err != nil {
		t.Fatal(err)
	}

	mf := &batchMockForge{
		ForgeClient: re.s.Forges,
		threads:     []ReviewThread{{ID: "t1", Path: "app/login.go", Line: 5, Comments: []ThreadComment{{ID: "c1", Author: "waypoint", Body: "Nil check inverted.", SHA: "1111111aaaa"}}}},
	}
	re.s.Forges = mf

	// First closeFindingThreads posts via ReplyToThreads and marks linked review_comments.reply_id.
	re.s.closeFindingThreads(re.ctx, pr, []findingThreadClose{{finding: fnd, msg: "Fixed in `2222222`.", resolve: false}})
	if mf.batchCalls != 1 || len(mf.postedBodies) != 1 {
		t.Fatalf("expected 1 batched reply, got batchCalls=%d posted=%d", mf.batchCalls, len(mf.postedBodies))
	}

	var replyID string
	if err := re.s.db.R.QueryRow(`SELECT reply_id FROM review_comments WHERE finding_id = ?`, fndID).Scan(&replyID); err != nil {
		t.Fatal(err)
	}
	if replyID == "" {
		t.Errorf("closeFindingThreads did not mark linked review_comments.reply_id")
	}

	// Second call when thread already has a waypoint-reply posts nothing additional.
	mf.threads = []ReviewThread{{ID: "t1", Path: "app/login.go", Line: 5, Comments: []ThreadComment{
		{ID: "c1", Author: "waypoint", Body: "Nil check inverted.", SHA: "1111111aaaa"},
		{ID: "c2", Author: "waypoint", Body: "Fixed in `2222222`.\n<!-- waypoint-reply -->", SHA: "1111111aaaa"},
	}}}
	re.s.closeFindingThreads(re.ctx, pr, []findingThreadClose{{finding: fnd, msg: "Fixed in `2222222`.", resolve: false}})
	if len(mf.postedBodies) != 1 {
		t.Errorf("expected no duplicate reply on thread that already has waypoint-reply, got %d total", len(mf.postedBodies))
	}

	// A distinct dismissal note IS still posted even when an earlier waypoint-reply exists.
	re.s.closeFindingThreads(re.ctx, pr, []findingThreadClose{{finding: fnd, msg: "Dismissed in Waypoint by jess: false positive.", resolve: false}})
	if len(mf.postedBodies) != 2 || !strings.Contains(mf.postedBodies[1], "Dismissed in Waypoint") {
		t.Errorf("expected dismissal note to still be posted, got %v", mf.postedBodies)
	}

	// An outdated thread (Line == 0) falls back to ReplyToThread instead of being silently dropped.
	mf.threads = []ReviewThread{{ID: "t1", Path: "app/login.go", Line: 0, Comments: []ThreadComment{
		{ID: "c1", Author: "waypoint", Body: "Nil check inverted.", SHA: "1111111aaaa"},
	}}}
	if _, err := re.s.db.W.Exec(`UPDATE review_comments SET reply_id = '' WHERE finding_id = ?`, fndID); err != nil {
		t.Fatal(err)
	}
	re.s.closeFindingThreads(re.ctx, pr, []findingThreadClose{{finding: fnd, msg: "Fixed in `3333333`.", resolve: false}})
	if mf.replyCalls != 1 {
		t.Errorf("expected outdated thread (Line==0) to fall back to ReplyToThread, got replyCalls=%d", mf.replyCalls)
	}
}

func TestAnswerVerifiedBatchSkipsExistingAndBatchesNew(t *testing.T) {
	re := newReviewEnv(t)
	re.llm.answers[museModel] = `{"findings":[{"file":"app/login.go","line":5,"severity":"medium","claim":"Nil check inverted.","suggestion":"","evidence":""}]}`
	run := re.review(t)
	var prID int64
	if err := re.s.db.R.QueryRow(`SELECT pr_id FROM bot_runs WHERE id = ?`, run.ID).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	pr, err := re.s.prByID(re.ctx, re.s.db.R, prID)
	if err != nil {
		t.Fatal(err)
	}
	// Seed three verified review comments: t1 already has a waypoint-reply, t2 & t3 need one.
	for i, tid := range []string{"t1", "t2", "t3"} {
		if _, err := re.s.db.W.Exec(`INSERT INTO review_comments(pr_id, kind, ext_id, thread_id, author, bot, path, line, sha, body, verdict, created_at, updated_at, seen_at)
			VALUES (?, 'inline', ?, ?, 'waypoint', 1, 'app/login.go', ?, '1111111aaaa', 'claim', ?, 1, 1, 1)`,
			prID, "c"+tid, tid, 10+i, VerdictVerified); err != nil {
			t.Fatal(err)
		}
	}
	list, err := re.s.reviewComments(re.ctx, re.s.db.R, prID)
	if err != nil {
		t.Fatal(err)
	}
	mf := &batchMockForge{
		ForgeClient: re.s.Forges,
		threads: []ReviewThread{
			{ID: "t1", Path: "app/login.go", Line: 10, Comments: []ThreadComment{
				{ID: "ct1", Author: "waypoint", Body: "claim", SHA: "1111111aaaa"},
				{ID: "r0", Author: "waypoint", Body: "Fixed in `2222222`.\n<!-- waypoint-reply -->", SHA: "1111111aaaa"},
			}},
			{ID: "t2", Path: "app/login.go", Line: 11, Comments: []ThreadComment{{ID: "ct2", Author: "waypoint", Body: "claim", SHA: "1111111aaaa"}}},
			{ID: "t3", Path: "app/login.go", Line: 12, Comments: []ThreadComment{{ID: "ct3", Author: "waypoint", Body: "claim", SHA: "1111111aaaa"}}},
		},
	}
	re.s.Forges = mf

	re.s.answerVerifiedBatch(re.ctx, pr, list)
	if mf.batchCalls != 1 {
		t.Errorf("expected 1 batched ReplyToThreads call for t2+t3, got %d", mf.batchCalls)
	}
	if len(mf.postedBodies) != 2 {
		t.Errorf("expected 2 replies (skipping t1 which already has waypoint-reply), got %d", len(mf.postedBodies))
	}
	if mf.replyCalls != 0 {
		t.Errorf("expected 0 unbatched ReplyToThread calls, got %d", mf.replyCalls)
	}
}
