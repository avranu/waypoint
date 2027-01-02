package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestReviewConversationForPrioritizesChunkDismissals(t *testing.T) {
	base := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	var findings []*findingRow
	// Fill more than conversationMax (6000 chars) with old fixed findings on unrelated files.
	for i := range 45 {
		ln := i + 1
		findings = append(findings, &findingRow{
			BotFinding: BotFinding{
				ID:        int64(i + 1),
				Path:      fmt.Sprintf("internal/other/file_%02d.go", i),
				Line:      &ln,
				Severity:  "low",
				State:     FindingFixed,
				Claim:     strings.Repeat("unrelated older fixed finding wording ", 5),
				CreatedAt: base.Add(time.Duration(i) * time.Minute),
			},
		})
	}
	targetLine := 703
	findings = append(findings, &findingRow{
		BotFinding: BotFinding{
			ID:        999,
			Path:      "internal/core/quota_guard.go",
			Line:      &targetLine,
			Severity:  "high",
			State:     FindingDismissed,
			Claim:     "weekEvenAt passes from=0 to quotaEven which treats 0 as week start.",
			CreatedAt: base.Add(2 * time.Hour),
		},
	})

	// Without chunk scoping, an old-first cap would have cut off finding 999;
	// with chunk scoping, quota_guard.go's dismissed finding is prioritized first.
	threads := []ReviewThread{{
		ID:   "th-chunk",
		Path: "internal/core/quota_guard.go",
		Line: 710,
		Comments: []ThreadComment{{
			ID:     "c-ext",
			Author: "alice",
			Body:   "Please keep weekEvenAt aligned with quotaEven's zero-origin rule.",
		}},
	}}
	conv := reviewConversationFor(findings, threads, []fileDiff{{path: "internal/core/quota_guard.go"}}, posters{})
	if !strings.Contains(conv, "weekEvenAt passes from=0") {
		t.Fatalf("expected chunk file's dismissed finding in conversation, got:\n%s", conv)
	}
	if !strings.Contains(conv, "Please keep weekEvenAt aligned") {
		t.Fatalf("expected chunk file's open thread before unrelated-file findings, got:\n%s", conv)
	}
	if idx := strings.Index(conv, "quota_guard.go"); idx < 0 || idx > 200 {
		t.Errorf("expected chunk finding near start of conversation (idx=%d)", idx)
	}
}

func TestDropRepeatedLineProximityDedup(t *testing.T) {
	re := newReviewEnv(t)
	re.llm.answers[museModel] = `{"findings":[{"file":"app/login.go","line":5,"severity":"medium","claim":"weekEvenAt now starts the even pace from 0 when the week has no allowance reset, passing 0 to quotaEven so pace comes out from Unix epoch.","suggestion":"","evidence":""}]}`
	run := re.review(t)
	if len(run.Findings) != 1 {
		t.Fatalf("expected 1 finding, got %d", len(run.Findings))
	}
	var prID int64
	if err := re.s.db.R.QueryRow(`SELECT pr_id FROM bot_runs WHERE id = ?`, run.ID).Scan(&prID); err != nil {
		t.Fatal(err)
	}
	if _, err := re.s.db.W.Exec(`UPDATE bot_findings SET state = ? WHERE id = ?`, FindingDismissed, run.Findings[0].ID); err != nil {
		t.Fatal(err)
	}

	// Slightly reworded claim on a nearby line (3, within +/-5 lines) should be dropped as repeated.
	reworded := []Finding{{
		File:     "app/login.go",
		Line:     3,
		Severity: "high",
		Claim:    "For weeks without a reset, weekEvenAt passes from=0 into quotaEven so guardPhase computes the pace from 1970 and hides breaches.",
	}}
	kept, rep, err := re.s.dropRepeated(re.ctx, prID, reworded, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep != 1 || len(kept) != 0 {
		t.Errorf("reworded nearby repeat was not dropped: kept=%d repeated=%d", len(kept), rep)
	}

	// The same rewording past the line window is a finding of its own: only
	// the window lets the overlap drop it (2384.33).
	far := []Finding{reworded[0]}
	far[0].Line = 5 + repeatDedupLines + 1
	kept, rep, err = re.s.dropRepeated(re.ctx, prID, far, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep != 0 || len(kept) != 1 {
		t.Errorf("reworded finding %d lines away was dropped: kept=%d repeated=%d", repeatDedupLines+1, len(kept), rep)
	}

	// A distinct critical finding within 5 lines sharing only generic stopwords
	// like "check" must NOT be suppressed by an unrelated nearby finding.
	distinctNearby := []Finding{{
		File:     "app/login.go",
		Line:     7,
		Severity: "critical",
		Claim:    "Missing authorization check lets any user delete accounts.",
	}}
	kept, rep, err = re.s.dropRepeated(re.ctx, prID, distinctNearby, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep != 0 || len(kept) != 1 {
		t.Errorf("distinct critical nearby finding should NOT be dropped: kept=%d repeated=%d", len(kept), rep)
	}

	// An unrelated claim far away in the same file is still kept.
	unrelated := []Finding{{
		File:     "app/login.go",
		Line:     120,
		Severity: "high",
		Claim:    "Nil pointer dereference when reading daily totals from SQLite.",
	}}
	kept, rep, err = re.s.dropRepeated(re.ctx, prID, unrelated, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep != 0 || len(kept) != 1 {
		t.Errorf("unrelated finding should be kept: kept=%d repeated=%d", len(kept), rep)
	}
}
