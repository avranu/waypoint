package decide

import "slices"

// MaxQuestionsPerCall is how many questions one request to a decision model
// carries, when a backend doesn't say otherwise.
const MaxQuestionsPerCall = 64

// ChunkQuestions splits qs into requests of at most maxPerChunk questions
// (MaxQuestionsPerCall when maxPerChunk <= 0), in sorted key order so the
// same questions always split the same way. When groupFn is set, keys with
// the same non-empty group stay in one chunk. A group bigger than maxPerChunk
// gets a chunk to itself rather than being cut.
func ChunkQuestions(qs map[string]Question, maxPerChunk int, groupFn func(key string) string) []map[string]Question {
	if len(qs) == 0 {
		return nil
	}
	if maxPerChunk <= 0 {
		maxPerChunk = MaxQuestionsPerCall
	}
	keys := make([]string, 0, len(qs))
	for k := range qs {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	// units are keys that must travel together, in order of their first key.
	var units [][]string
	at := map[string]int{}
	for _, k := range keys {
		g := ""
		if groupFn != nil {
			g = groupFn(k)
		}
		if g == "" {
			units = append(units, []string{k})
			continue
		}
		if i, ok := at[g]; ok {
			units[i] = append(units[i], k)
			continue
		}
		at[g] = len(units)
		units = append(units, []string{k})
	}

	var out []map[string]Question
	cur := map[string]Question{}
	for _, u := range units {
		if len(cur) > 0 && len(cur)+len(u) > maxPerChunk {
			out = append(out, cur)
			cur = map[string]Question{}
		}
		for _, k := range u {
			cur[k] = qs[k]
		}
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}
