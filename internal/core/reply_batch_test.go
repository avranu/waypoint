package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type batchMockForge struct {
	ForgeClient
	threads      []ReviewThread
	batchCalls   int
	replyCalls   int
	resolveCalls int
	resolvedIDs  []string
	resolveErr   error
	postedBodies []string
	threadsErr   error
}

func (m *batchMockForge) ReviewThreads(context.Context, *Forge, string, int) ([]ReviewThread, error) {
	return m.threads, m.threadsErr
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
func (m *batchMockForge) ResolveThread(_ context.Context, _ *Forge, _ string, _ *ForgePR, th ReviewThread) error {
	m.resolveCalls++
	if m.resolveErr != nil {
		return m.resolveErr
	}
	m.resolvedIDs = append(m.resolvedIDs, th.ID)
	return nil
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
	ids, err := cl.ReplyToThreads(context.Background(), f, "robin/app", pr, replies)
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
	re.s.Wait()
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
		{ID: "c2", Author: "waypoint-bot", Body: "Fixed in `2222222`.\n<!-- waypoint-reply -->", SHA: "1111111aaaa"},
	}}}
	re.s.closeFindingThreads(re.ctx, pr, []findingThreadClose{{finding: fnd, msg: "Fixed in `2222222`.", resolve: false}})
	if len(mf.postedBodies) != 1 {
		t.Errorf("expected no duplicate reply on thread that already has waypoint-reply, got %d total", len(mf.postedBodies))
	}

	// A distinct dismissal note IS still posted even when an earlier waypoint-reply exists.
	re.s.closeFindingThreads(re.ctx, pr, []findingThreadClose{{finding: fnd, msg: "Dismissed in Waypoint by robin: false positive.", resolve: false}})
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
				{ID: "r0", Author: "waypoint-bot", Body: "Fixed in `2222222`.\n<!-- waypoint-reply -->", SHA: "1111111aaaa"},
			}},
			{ID: "t2", Path: "app/login.go", Line: 11, Comments: []ThreadComment{{ID: "ct2", Author: "waypoint", Body: "claim", SHA: "1111111aaaa"}}},
			{ID: "t3", Path: "app/login.go", Line: 12, Comments: []ThreadComment{{ID: "ct3", Author: "waypoint", Body: "claim", SHA: "1111111aaaa"}}},
		},
	}
	re.s.Wait()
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

// When the thread can't be read, the replies recorded for the finding say
// what was posted: the same note isn't posted twice, a new fix still is
// (c7894, 2384.32), and each reply is in the comment's history (2384.22).
func TestCloseFindingThreadsUnreadThreadUsesRecordedReplies(t *testing.T) {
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
	mf := &batchMockForge{ForgeClient: re.s.Forges, threadsErr: errors.New("forge down")}
	re.s.Wait()
	re.s.Forges = mf

	close := func(msg string) {
		re.s.closeFindingThreads(re.ctx, pr, []findingThreadClose{{finding: fnd, msg: msg}})
	}
	close("Fixed in `2222222`.")
	close("Fixed in `2222222`.")
	if len(mf.postedBodies) != 1 {
		t.Fatalf("the same fix was answered %d times with the thread unread: %q", len(mf.postedBodies), mf.postedBodies)
	}
	close("Fixed in `3333333`.") // regressed and fixed again
	close("Dismissed in Waypoint by robin: false positive.")
	if len(mf.postedBodies) != 3 || !strings.Contains(mf.postedBodies[1], "3333333") || !strings.Contains(mf.postedBodies[2], "Dismissed") {
		t.Errorf("a new note was held back as a repeat: %q", mf.postedBodies)
	}
	var events int
	if err := re.s.db.R.QueryRow(`SELECT count(*) FROM review_comment_events e JOIN review_comments c ON c.id = e.comment_id
		WHERE c.finding_id = ? AND e.replied = 1`, fndID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 3 {
		t.Errorf("reply events = %d, want 3", events)
	}
}

// Forgejo batches replies by commit, skips a thread it can't place, keeps
// the other groups when one POST fails, finds each reply's id by its file,
// line and body, and says "posted" when the review's comments can't be read
// (2384.38, 2384.56).
func TestForgejoReplyToThreadsGroupsAndIDs(t *testing.T) {
	var mu sync.Mutex
	commits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reviews"):
			var body struct {
				CommitID string           `json:"commit_id"`
				Comments []map[string]any `json:"comments"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode review post: %v", err)
			}
			mu.Lock()
			commits[body.CommitID] += len(body.Comments)
			mu.Unlock()
			switch body.CommitID {
			case "aaa1111":
				_, _ = w.Write([]byte(`{"id":1}`))
			case "bbb2222":
				_, _ = w.Write([]byte(`{"id":2}`))
			case "ccc3333":
				w.WriteHeader(http.StatusInternalServerError)
			}
		case strings.HasSuffix(r.URL.Path, "/reviews/1/comments"):
			// Out of order, and one more than was posted: ids go by file, line and body.
			_, _ = w.Write([]byte(`[{"id":12,"path":"b.go","position":20,"body":"two"},{"id":99,"path":"z.go","position":1,"body":"other"},{"id":11,"path":"a.go","position":10,"body":"one\n"}]`))
		case strings.HasSuffix(r.URL.Path, "/reviews/2/comments"):
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	cl := &httpForgeClient{http: srv.Client()}
	f := &Forge{Kind: "forgejo", BaseURL: srv.URL}
	th := func(id, path string, line int, sha string) ReviewThread {
		return ReviewThread{ID: id, Path: path, Line: line, Comments: []ThreadComment{{ID: id, SHA: sha}}}
	}
	replies := []ThreadReply{
		{Thread: th("1", "a.go", 10, "aaa1111"), Body: "one"},
		{Thread: th("2", "c.go", 30, "bbb2222"), Body: "three"},
		{Thread: th("3", "b.go", 20, "aaa1111"), Body: "two"},
		{Thread: th("4", "d.go", 0, "aaa1111"), Body: "outdated"},
		{Thread: th("5", "e.go", 5, "ccc3333"), Body: "refused"},
	}
	ids, err := cl.ReplyToThreads(context.Background(), f, "robin/app", &ForgePR{Number: 9, HeadSHA: "head999"}, replies)
	if err == nil {
		t.Error("a refused group's error was lost")
	}
	want := []string{"11", "posted", "12", "", ""}
	if !slices.Equal(ids, want) {
		t.Errorf("ids = %q, want %q", ids, want)
	}
	if commits["aaa1111"] != 2 || commits["bbb2222"] != 1 || commits["ccc3333"] != 1 || len(commits) != 3 {
		t.Errorf("comments per commit = %v", commits)
	}
}

// GitHub has no batch review: each reply goes to its thread, and one that
// fails is left empty for the caller to retry.
func TestGitHubReplyToThreadsRepliesOneByOne(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/replies") {
			posts.Add(1)
			if strings.Contains(r.URL.Path, "/comments/2/") {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"id":701}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	cl := &httpForgeClient{http: srv.Client()}
	f := &Forge{Kind: "github", BaseURL: srv.URL}
	replies := []ThreadReply{
		{Thread: ReviewThread{ID: "t1", Path: "a.go", Line: 1, Comments: []ThreadComment{{ID: "1"}}}, Body: "one"},
		{Thread: ReviewThread{ID: "t2", Path: "b.go", Line: 2, Comments: []ThreadComment{{ID: "2"}}}, Body: "two"},
	}
	ids, err := cl.ReplyToThreads(context.Background(), f, "robin/app", &ForgePR{Number: 9, HeadSHA: "h"}, replies)
	if err == nil || posts.Load() != 2 || !slices.Equal(ids, []string{"701", ""}) {
		t.Errorf("ids = %q err = %v posts = %d", ids, err, posts.Load())
	}
}

// A reply in a finding's thread answers the comments in that thread only:
// another comment linked to the finding, in another thread, keeps waiting for
// its own answer and has no reply in its history (c7917).
func TestCloseFindingThreadsRecordsTheRepliedThreadOnly(t *testing.T) {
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
	if _, err := re.s.db.W.Exec(`UPDATE bot_findings SET thread_id = 't1', comment_id = 'c1' WHERE id = ?`, fndID); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{{"c1", "t1"}, {"c9", "t9"}} {
		if _, err := re.s.db.W.Exec(`INSERT INTO review_comments(pr_id, kind, ext_id, thread_id, finding_id, author, bot, path, line, sha, body, verdict, created_at, updated_at, seen_at)
			VALUES (?, 'inline', ?, ?, ?, 'waypoint', 1, 'app/login.go', 5, '1111111aaaa', 'Nil check inverted.', ?, 1, 1, 1)`, prID, c[0], c[1], fndID, VerdictVerified); err != nil {
			t.Fatal(err)
		}
	}
	fnd, err := re.s.findingByID(re.ctx, re.s.db.R, fndID)
	if err != nil {
		t.Fatal(err)
	}
	re.s.Wait()
	re.s.Forges = &batchMockForge{ForgeClient: re.s.Forges, threadsErr: errors.New("forge down")}
	re.s.closeFindingThreads(re.ctx, pr, []findingThreadClose{{finding: fnd, msg: "Fixed in `2222222`."}})
	for ext, want := range map[string]bool{"c1": true, "c9": false} {
		var replyID string
		var events int
		if err := re.s.db.R.QueryRow(`SELECT c.reply_id, (SELECT count(*) FROM review_comment_events e WHERE e.comment_id = c.id AND e.replied = 1)
			FROM review_comments c WHERE c.ext_id = ?`, ext).Scan(&replyID, &events); err != nil {
			t.Fatal(err)
		}
		if got := replyID != "" || events > 0; got != want {
			t.Errorf("%s: reply_id %q, %d reply events; answered = %v, want %v", ext, replyID, events, got, want)
		}
	}
}

func TestCloseFindingThreadsShortCircuitsOnUnsupported(t *testing.T) {
	re := newReviewEnv(t)
	re.llm.answers[museModel] = `{"findings":[
		{"file":"app/login.go","line":5,"severity":"medium","claim":"First issue.","suggestion":"","evidence":""},
		{"file":"app/login.go","line":6,"severity":"medium","claim":"Second issue.","suggestion":"","evidence":""},
		{"file":"app/login.go","line":7,"severity":"medium","claim":"Third issue.","suggestion":"","evidence":""}
	]}`
	run := re.review(t)
	if len(run.Findings) != 3 {
		t.Fatalf("expected 3 findings, got %d", len(run.Findings))
	}
	var prID int64
	if err := re.s.db.R.QueryRow(`SELECT pr_id FROM bot_runs WHERE id = ?`, run.ID).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	pr, err := re.s.prByID(re.ctx, re.s.db.R, prID)
	if err != nil {
		t.Fatal(err)
	}
	var items []findingThreadClose
	var threads []ReviewThread
	for i, f := range run.Findings {
		tid := "t" + string(rune('1'+i))
		if _, err := re.s.db.W.Exec(`UPDATE bot_findings SET thread_id = ?, comment_id = ?, state = 'dismissed' WHERE id = ?`, tid, tid, f.ID); err != nil {
			t.Fatal(err)
		}
		fnd, err := re.s.findingByID(re.ctx, re.s.db.R, f.ID)
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, findingThreadClose{finding: fnd, resolve: true})
		threads = append(threads, ReviewThread{ID: tid, Path: "app/login.go", Line: 5 + i, Comments: []ThreadComment{{ID: tid}}})
	}
	re.s.Wait()

	// Unsupported forge: breaks after the first ErrUnsupported instead of making 3 calls.
	unsupported := &batchMockForge{ForgeClient: re.s.Forges, threads: threads, resolveErr: ErrUnsupported}
	re.s.Forges = unsupported
	re.s.closeFindingThreads(re.ctx, pr, items)
	if unsupported.resolveCalls != 1 {
		t.Errorf("resolveCalls on ErrUnsupported = %d, want 1", unsupported.resolveCalls)
	}

	// Supported forge: resolves all 3 threads.
	supported := &batchMockForge{ForgeClient: re.s.Forges, threads: threads}
	re.s.Forges = supported
	re.s.closeFindingThreads(re.ctx, pr, items)
	if supported.resolveCalls != 3 || !slices.Equal(supported.resolvedIDs, []string{"t1", "t2", "t3"}) {
		t.Errorf("resolved on supported forge = %d (%v), want 3 ([t1 t2 t3])", supported.resolveCalls, supported.resolvedIDs)
	}
}

// The batched verdict replies leave out a comment whose finding was reopened
// since it was read: its verdict is refused, so nothing may say it was given.
func TestBatchVerdictRepliesSkipReopenedFinding(t *testing.T) {
	re := newReviewEnv(t)
	re.llm.answers[museModel] = `{"findings":[
		{"file":"app/login.go","line":5,"severity":"medium","claim":"First issue.","suggestion":"","evidence":""}
	]}`
	run := re.review(t)
	if len(run.Findings) != 1 {
		t.Fatalf("expected 1 finding, got %d", len(run.Findings))
	}
	re.s.Wait()
	var prID int64
	if err := re.s.db.R.QueryRow(`SELECT pr_id FROM bot_runs WHERE id = ?`, run.ID).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	pr, err := re.s.prByID(re.ctx, re.s.db.R, prID)
	if err != nil {
		t.Fatal(err)
	}
	type item = struct {
		pr     *PullRequest
		rc     *PRReviewComment
		to     string
		note   string
		fixSHA string
	}
	var items []item
	var threads []ReviewThread
	for i, id := range []string{"t1", "t2", "t3"} {
		rc := &PRReviewComment{Kind: "inline", Ref: "c" + id, id: int64(i + 1), threadID: id, extID: id}
		if id == "t1" { // read while dismissed; the finding is open now
			rc.FindingID, rc.findingState = run.Findings[0].ID, FindingDismissed
		}
		items = append(items, item{pr: pr, rc: rc, to: VerdictRejected, note: "not a bug " + id, fixSHA: pr.HeadSHA})
		threads = append(threads, ReviewThread{ID: id, Path: "app/login.go", Line: 5 + i, Comments: []ThreadComment{{ID: id}}})
	}
	forge := &batchMockForge{ForgeClient: re.s.Forges, threads: threads}
	re.s.Forges = forge
	replied := re.s.preBatchVerdictReplies(re.ctx, items)
	if len(replied) != 2 || replied[1] != "" || len(forge.postedBodies) != 2 {
		t.Fatalf("replied = %v, posted %q; want the two others only", replied, forge.postedBodies)
	}
	if slices.ContainsFunc(forge.postedBodies, func(b string) bool { return strings.Contains(b, "not a bug t1") }) {
		t.Errorf("a reply was posted for the reopened finding: %q", forge.postedBodies)
	}
}
