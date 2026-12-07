package core

import (
	"context"
	"math"
	"slices"
)

// bodyRanked is one row whose relevance depends on a description that is
// costly to read. lo is its score with an empty body and hi the most the body
// can raise it to (searchquery.Plan.MaxBodyBonus put through the caller's
// score transform); score starts at lo and becomes exact once the body is read.
type bodyRanked struct {
	id      int64
	lo, hi  float64
	score   float64
	updated int64
	read    bool
}

// bodyReadBatch is how many descriptions resolveBodyScores reads per query.
const bodyReadBatch = 100

// resolveBodyScores reads descriptions only for the rows that can still land
// in the first k by score, so a text search over thousands of matches reads a
// handful of bodies instead of all of them (3073.1, 3084.2, 3091.3). It reads
// in batches, highest hi first; after each batch the k-th best known score T
// rises, and a row whose hi is below T can never reach the first k. When it
// returns, every row that can rank in the first k has its exact score, and
// every unread row scores below all of them, so sorting by score gives the
// exact first k. load reads bodies by id; exact turns a row and its body
// into its final score.
func resolveBodyScores(rows []bodyRanked, k int, load func(ids []int64) (map[int64]string, error), exact func(i int, body string) float64) error {
	if k <= 0 || len(rows) == 0 {
		return nil
	}
	for i := range rows {
		if !rows[i].read {
			rows[i].score = rows[i].lo
		}
	}
	order := make([]int, len(rows))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		switch {
		case rows[a].hi > rows[b].hi:
			return -1
		case rows[a].hi < rows[b].hi:
			return 1
		}
		return 0
	})
	known := make([]float64, len(rows))
	for {
		threshold := kthLargest(rows, known, k)
		var batch []int
		for _, i := range order {
			if rows[i].read || rows[i].hi < threshold {
				continue
			}
			batch = append(batch, i)
			if len(batch) == bodyReadBatch {
				break
			}
		}
		if len(batch) == 0 {
			return nil
		}
		ids := make([]int64, len(batch))
		for j, i := range batch {
			ids[j] = rows[i].id
		}
		bodies, err := load(ids)
		if err != nil {
			return err
		}
		for _, i := range batch {
			rows[i].score = exact(i, bodies[rows[i].id])
			rows[i].read = true
		}
	}
}

// kthLargest is the k-th largest current score (exact or lower bound), or
// -Inf when there are fewer than k rows, so every row must be read.
func kthLargest(rows []bodyRanked, buf []float64, k int) float64 {
	if len(rows) < k {
		return math.Inf(-1)
	}
	buf = buf[:len(rows)]
	for i := range rows {
		buf[i] = rows[i].score
	}
	slices.SortFunc(buf, func(a, b float64) int {
		switch {
		case a > b:
			return -1
		case a < b:
			return 1
		}
		return 0
	})
	return buf[k-1]
}

// issueDescriptions returns a loader of issue descriptions by id for
// resolveBodyScores.
func (s *Service) issueDescriptions(ctx context.Context) func([]int64) (map[int64]string, error) {
	return func(ids []int64) (map[int64]string, error) { return s.loadIssueDescriptions(ctx, ids) }
}

func (s *Service) loadIssueDescriptions(ctx context.Context, ids []int64) (map[int64]string, error) {
	out := make(map[int64]string, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	// #nosec G202 -- placeholders only
	rows, err := s.db.R.QueryContext(ctx, `SELECT id, description FROM issues WHERE id IN (`+placeholders(len(ids))+`)`, int64Args(ids)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var desc string
		if err := rows.Scan(&id, &desc); err != nil {
			return nil, err
		}
		out[id] = desc
	}
	return out, rows.Err()
}
