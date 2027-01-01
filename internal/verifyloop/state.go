package verifyloop

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const StateSchemaVersion = 2

const (
	BucketPending        = "pending"
	BucketDeferred       = "deferred"
	BucketClosedExternal = "closed_external"
)

// StateFilePath returns <stateDir>/state.json.
func StateFilePath(stateDir string) string {
	return filepath.Join(stateDir, "state.json")
}

// HeartbeatFilePath returns <stateDir>/heartbeat.json.
func HeartbeatFilePath(stateDir string) string {
	return filepath.Join(stateDir, "heartbeat.json")
}

// LockFilePath returns <stateDir>/state.lock.
func LockFilePath(stateDir string) string {
	return filepath.Join(stateDir, "state.lock")
}

type lockInfo struct {
	PID       int    `json:"pid"`
	StartedAt string `json:"startedAt"`
}

// AcquireStateLock acquires a PID-checked exclusive lock in stateDir.
// Dead-PID or >5s stale-corrupt locks are reclaimed under a serialized
// state.lock.reclaim file so two reclaimers can never steal a newly created lock.
// Handles transient reclaim contention with brief backoff (fixes #13222).
func AcquireStateLock(stateDir string) (func(), error) {
	if err := os.MkdirAll(stateDir, 0o750); err != nil {
		return nil, err
	}
	file := LockFilePath(stateDir)
	reclaimFile := file + ".reclaim"

	holdsLockErr := func(pid int, startedAt string) error {
		return fmt.Errorf("another verify-loop process (pid=%d, started=%s) holds lock %s", pid, startedAt, file)
	}
	freshEmptyLockErr := func(age time.Duration) error {
		return fmt.Errorf(
			"another verify-loop process holds lock %s (unknown holder pid (inspected by pid=%d), fresh/empty lock startup race, age=%dms)",
			file, os.Getpid(), age.Milliseconds(),
		)
	}

	type incumbent struct {
		pid       int
		startedAt string
		corrupt   bool
		modTime   time.Time
		hasStat   bool
	}
	inspectIncumbent := func() *incumbent {
		raw, err := os.ReadFile(file) // #nosec G304 -- our own state lock file
		if err != nil {
			return nil
		}
		st, err := os.Stat(file)
		if err != nil {
			return nil
		}
		inc := &incumbent{modTime: st.ModTime(), hasStat: true}
		var parsed lockInfo
		if err := json.Unmarshal(raw, &parsed); err != nil || parsed.PID <= 1 {
			inc.corrupt = true
		} else {
			inc.pid = parsed.PID
			inc.startedAt = parsed.StartedAt
		}
		return inc
	}

	liveness := processLiveness

	reclaimStaleLock := func() (bool, error) {
		var rf *os.File
		for rAttempt := 0; rAttempt < 5 && rf == nil; rAttempt++ {
			f, err := os.OpenFile(reclaimFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- sibling reclaim lock
			if err == nil {
				rf = f
				break
			}
			if !errors.Is(err, os.ErrExist) {
				return false, err
			}
			rStat, statErr := os.Stat(reclaimFile)
			if statErr != nil {
				continue
			}
			if time.Since(rStat.ModTime()) > 10*time.Second {
				_ = os.Remove(reclaimFile)
				continue
			}
			time.Sleep(25 * time.Millisecond)
		}
		if rf == nil {
			return false, nil
		}
		defer func() {
			_ = rf.Close()
			_ = os.Remove(reclaimFile)
		}()

		inc := inspectIncumbent()
		if inc == nil {
			return true, nil
		}
		if !inc.corrupt && inc.pid > 1 {
			state, err := liveness(inc.pid)
			if err != nil {
				return false, err
			}
			if state == "live" {
				return false, holdsLockErr(inc.pid, inc.startedAt)
			}
			_ = os.Remove(file)
			return true, nil
		}
		age := time.Duration(1<<62 - 1)
		if inc.hasStat {
			age = time.Since(inc.modTime)
		}
		if age < 5*time.Second {
			return false, freshEmptyLockErr(age)
		}
		_ = os.Remove(file)
		return true, nil
	}

	for attempt := 0; attempt < 5; attempt++ {
		f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- our own state lock file
		if err != nil {
			if !errors.Is(err, os.ErrExist) {
				return nil, err
			}
			inc := inspectIncumbent()
			if inc == nil {
				continue
			}
			if !inc.corrupt && inc.pid > 1 {
				st, lerr := liveness(inc.pid)
				if lerr != nil {
					return nil, lerr
				}
				if st == "live" {
					return nil, holdsLockErr(inc.pid, inc.startedAt)
				}
				if reclaimed, rerr := reclaimStaleLock(); rerr != nil {
					return nil, rerr
				} else if !reclaimed {
					time.Sleep(25 * time.Millisecond)
				}
				continue
			}
			age := time.Duration(1<<62 - 1)
			if inc.hasStat {
				age = time.Since(inc.modTime)
			}
			if age < 5*time.Second {
				return nil, freshEmptyLockErr(age)
			}
			if reclaimed, rerr := reclaimStaleLock(); rerr != nil {
				return nil, rerr
			} else if !reclaimed {
				time.Sleep(25 * time.Millisecond)
			}
			continue
		}

		payload, _ := json.Marshal(lockInfo{
			PID:       os.Getpid(),
			StartedAt: time.Now().UTC().Format(time.RFC3339Nano),
		})
		_, writeErr := f.Write(append(payload, '\n'))
		closeErr := f.Close()
		if writeErr != nil {
			_ = os.Remove(file)
			return nil, writeErr
		}
		if closeErr != nil {
			_ = os.Remove(file)
			return nil, closeErr
		}

		myPID := os.Getpid()
		unlock := func() {
			raw, err := os.ReadFile(file) // #nosec G304 -- our own state lock file
			if err != nil {
				return
			}
			var cur lockInfo
			if json.Unmarshal(raw, &cur) == nil && cur.PID == myPID {
				_ = os.Remove(file)
			}
		}
		return unlock, nil
	}
	return nil, fmt.Errorf("another verify-loop process holds lock %s (could not acquire after 5 attempts)", file)
}

// Heartbeat tracks the live running worker in heartbeat.json.
type Heartbeat struct {
	ItemKey       string `json:"itemKey,omitempty"`
	PID           int    `json:"pid,omitempty"`
	ContainerName string `json:"containerName,omitempty"`
	Model         string `json:"model,omitempty"`
	Title         string `json:"title,omitempty"`
	LogPath       string `json:"logPath,omitempty"`
	StartedAt     string `json:"startedAt,omitempty"`
	LastOutputAt  string `json:"lastOutputAt,omitempty"`
}

// CompactItem stores only lightweight metadata in state.json (never huge request bodies).
type CompactItem struct {
	ID        any    `json:"id"`
	Key       string `json:"key"`
	Project   string `json:"project"`
	Kind      string `json:"kind"`
	Title     string `json:"title"`
	URL       string `json:"url"`
	CreatedAt string `json:"createdAt"`
	UpdatedAt string `json:"updatedAt"`
}

// AttemptRecord captures one stage attempt or round-reset archival record.
type AttemptRecord struct {
	Round           int                     `json:"round"`
	StageID         string                  `json:"stageId,omitempty"`
	Reason          string                  `json:"reason,omitempty"`
	PrevBucket      string                  `json:"prevBucket,omitempty"`
	OK              *bool                   `json:"ok,omitempty"`
	Verdict         string                  `json:"verdict,omitempty"`
	Confidence      string                  `json:"confidence,omitempty"`
	OriginalVerdict string                  `json:"originalVerdict,omitempty"`
	Downgraded      bool                    `json:"downgraded,omitempty"`
	RuleID          string                  `json:"ruleId,omitempty"`
	Model           string                  `json:"model,omitempty"`
	DurationMs      int64                   `json:"durationMs,omitempty"`
	Error           string                  `json:"error,omitempty"`
	Usage           any                     `json:"usage,omitempty"`
	Stages          map[string]*StageResult `json:"stages,omitempty"`
	Meta            map[string]any          `json:"meta,omitempty"`
	At              string                  `json:"at"`
}

// ItemRecord holds all persistent triage state for one item in state.json.
type ItemRecord struct {
	ID            any                     `json:"id"`
	Key           string                  `json:"key"`
	Project       string                  `json:"project"`
	Kind          string                  `json:"kind"`
	Title         string                  `json:"title"`
	URL           string                  `json:"url"`
	CreatedAt     string                  `json:"createdAt"`
	SourceVersion string                  `json:"sourceVersion"`
	Raw           CompactItem             `json:"raw"`
	Bucket        string                  `json:"bucket"`
	Round         int                     `json:"round"`
	RetryCount    int                     `json:"retryCount"`
	StageRetries  map[string]int          `json:"stageRetries"`
	Stage0        map[string]any          `json:"stage0"`
	Stages        map[string]*StageResult `json:"stages"`
	Attempts      []AttemptRecord         `json:"attempts"`
	Meta          map[string]any          `json:"meta"`
	FinalReason   string                  `json:"finalReason"`
	AppliedAt     string                  `json:"appliedAt,omitempty"`
	ApplyError    string                  `json:"applyError"`
	UpdatedAt     string                  `json:"updatedAt"`

	// Legacy v1 fields accepted on LoadState migration only.
	LegacyStage1               *StageResult `json:"stage1,omitempty"`
	LegacyStage2               *StageResult `json:"stage2,omitempty"`
	LegacyStage3               *StageResult `json:"stage3,omitempty"`
	LegacyDismissMessage       string       `json:"dismissMessage,omitempty"`
	LegacyRewriteNotes         string       `json:"rewriteNotes,omitempty"`
	LegacySuggestedAgentAction string       `json:"suggestedAgentAction,omitempty"`
}

// State is the root schema persisted to state.json.
type State struct {
	Version     int                    `json:"version"`
	Adapter     string                 `json:"adapter"`
	Status      string                 `json:"status"` // idle | running | completed | paused_rate_limit | error
	OuterPass   int                    `json:"outerPass"`
	StartedAt   string                 `json:"startedAt,omitempty"`
	UpdatedAt   string                 `json:"updatedAt"`
	CompletedAt string                 `json:"completedAt,omitempty"`
	Heartbeat   *Heartbeat             `json:"heartbeat"`
	Items       map[string]*ItemRecord `json:"items"`
	Order       []string               `json:"order"`
}

// CreateInitialState builds a fresh empty v2 State for adapterName.
func CreateInitialState(adapterName string) *State {
	return &State{
		Version:   StateSchemaVersion,
		Adapter:   adapterName,
		Status:    "idle",
		OuterPass: 0,
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Items:     map[string]*ItemRecord{},
		Order:     []string{},
	}
}

// LoadState reads and validates state.json (migrating v1 records cleanly).
func LoadState(stateDir, adapterName string) (*State, error) {
	file := StateFilePath(stateDir)
	raw, err := os.ReadFile(file) // #nosec G304 -- reading our own state file
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return CreateInitialState(adapterName), nil
		}
		return nil, fmt.Errorf("corrupt state file %s: %w", file, err)
	}
	var parsed State
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("corrupt state file %s: %w", file, err)
	}
	if parsed.Items == nil || parsed.Order == nil {
		return nil, fmt.Errorf("invalid state schema in %s", file)
	}
	if parsed.Version < StateSchemaVersion {
		for _, rec := range parsed.Items {
			if rec == nil {
				continue
			}
			if rec.Stages == nil {
				rec.Stages = map[string]*StageResult{}
				if rec.LegacyStage1 != nil {
					rec.Stages["stage1"] = rec.LegacyStage1
				}
				if rec.LegacyStage2 != nil {
					rec.Stages["stage2"] = rec.LegacyStage2
				}
				if rec.LegacyStage3 != nil {
					rec.Stages["stage3"] = rec.LegacyStage3
				}
			}
			rec.LegacyStage1, rec.LegacyStage2, rec.LegacyStage3 = nil, nil, nil
			if rec.Meta == nil {
				rec.Meta = map[string]any{}
			}
			if rec.LegacyDismissMessage != "" {
				rec.Meta["dismissMessage"] = rec.LegacyDismissMessage
				rec.LegacyDismissMessage = ""
			}
			if rec.LegacyRewriteNotes != "" {
				rec.Meta["rewriteNotes"] = rec.LegacyRewriteNotes
				rec.LegacyRewriteNotes = ""
			}
			if rec.LegacySuggestedAgentAction != "" {
				rec.Meta["suggestedAgentAction"] = rec.LegacySuggestedAgentAction
				rec.LegacySuggestedAgentAction = ""
			}
			if rec.Attempts == nil {
				rec.Attempts = []AttemptRecord{}
			}
			if rec.StageRetries == nil {
				rec.StageRetries = map[string]int{}
			}
			if rec.Round <= 0 {
				rec.Round = 1
			}
		}
		parsed.Version = StateSchemaVersion
	}
	for _, rec := range parsed.Items {
		if rec == nil {
			continue
		}
		if rec.Stages == nil {
			rec.Stages = map[string]*StageResult{}
		}
		if rec.Meta == nil {
			rec.Meta = map[string]any{}
		}
		if rec.StageRetries == nil {
			rec.StageRetries = map[string]int{}
		}
		if rec.Attempts == nil {
			rec.Attempts = []AttemptRecord{}
		}
		if rec.Round <= 0 {
			rec.Round = 1
		}
	}
	return &parsed, nil
}

func writeJSONAtomic(file string, v any) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := fmt.Sprintf("%s.tmp.%d.%d", file, os.Getpid(), time.Now().UnixNano())
	if err := os.WriteFile(tmp, b, 0o600); err != nil { // #nosec G304 -- atomic temp file in stateDir
		return err
	}
	return os.Rename(tmp, file)
}

// SaveStateAtomic atomically writes state.json via temp-file + rename.
func SaveStateAtomic(stateDir string, state *State) error {
	state.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	return writeJSONAtomic(StateFilePath(stateDir), state)
}

// SaveHeartbeatAtomic atomically writes heartbeat.json via temp-file + rename.
func SaveHeartbeatAtomic(stateDir string, hb *Heartbeat) error {
	return writeJSONAtomic(HeartbeatFilePath(stateDir), hb)
}

// LoadHeartbeat reads heartbeat.json if present and valid.
func LoadHeartbeat(stateDir string) *Heartbeat {
	raw, err := os.ReadFile(HeartbeatFilePath(stateDir)) // #nosec G304 -- reading our own heartbeat file
	if err != nil {
		return nil
	}
	var hb Heartbeat
	if err := json.Unmarshal(raw, &hb); err != nil {
		return nil
	}
	if hb.ItemKey == "" && hb.PID == 0 && hb.Model == "" {
		return nil
	}
	return &hb
}

// ResetStateDirForFreshRun removes prior state, reports, apply-actions.sh,
// worker logs/pids, and items/ under state.lock (fixes #13267).
func ResetStateDirForFreshRun(stateDir string) error {
	if stateDir == "" {
		return nil
	}
	unlock, err := AcquireStateLock(stateDir)
	if err != nil {
		return err
	}
	defer unlock()
	for _, name := range []string{
		"state.json",
		"heartbeat.json",
		"verify-summary.json",
		"fleet-summary.json",
		"fleet-snapshot.json",
		"REPORT.md",
		"apply-actions.sh",
		"worker.log",
		"worker.pid",
	} {
		_ = os.Remove(filepath.Join(stateDir, name))
	}
	_ = os.RemoveAll(filepath.Join(stateDir, "items"))
	return nil
}

// CompactListedItem strips large payloads from ListedItem before persisting in state.json.
func CompactListedItem(it ListedItem) CompactItem {
	return CompactItem{
		ID:        it.ID,
		Key:       it.Key,
		Project:   it.Project,
		Kind:      it.Kind,
		Title:     it.Title,
		URL:       it.URL,
		CreatedAt: it.CreatedAt,
		UpdatedAt: it.UpdatedAt,
	}
}

// ResetItemForNewRound archives the prior round into rec.Attempts and resets all
// per-round fields (stages, meta, retries, appliedAt, and optionally stage0).
func ResetItemForNewRound(rec *ItemRecord, reason string, resetStage0 bool) {
	if rec == nil {
		return
	}
	if rec.Round <= 0 {
		rec.Round = 1
	}
	if reason == "" {
		reason = "reset_for_new_round"
	}
	rec.Attempts = append(rec.Attempts, AttemptRecord{
		Round:      rec.Round,
		Reason:     reason,
		PrevBucket: rec.Bucket,
		Stages:     rec.Stages,
		Meta:       rec.Meta,
		At:         time.Now().UTC().Format(time.RFC3339Nano),
	})
	rec.Round++
	rec.Stages = map[string]*StageResult{}
	rec.Meta = map[string]any{}
	rec.StageRetries = map[string]int{}
	rec.RetryCount = 0
	rec.FinalReason = ""
	rec.ApplyError = ""
	// Clear appliedAt so a reopened/reappearing item can be freshly applied (Audit #7580.2).
	rec.AppliedAt = ""
	if resetStage0 {
		rec.Stage0 = nil
	}
	rec.Bucket = BucketPending
	rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
}

// UpsertOptions configures UpsertItems reconciliation.
type UpsertOptions struct {
	ExternalCloseBucket   string
	TerminalAppliedBucket string
	GetSourceVersion      func(ListedItem) string
}

// UpsertItems reconciles freshly listed live items into state, invalidating stale
// items when sourceVersion changes or when closed_external items reappear, and
// marking vanished items closed_external.
func UpsertItems(state *State, listed []ListedItem, opts UpsertOptions) {
	extBucket := opts.ExternalCloseBucket
	if extBucket == "" {
		extBucket = BucketClosedExternal
	}
	getVer := opts.GetSourceVersion
	if getVer == nil {
		getVer = func(it ListedItem) string { return it.UpdatedAt }
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)

	liveKeys := make(map[string]bool, len(listed))
	for _, item := range listed {
		liveKeys[item.Key] = true
		sourceVersion := getVer(item)
		existing, ok := state.Items[item.Key]
		if !ok || existing == nil {
			state.Items[item.Key] = &ItemRecord{
				ID:            item.ID,
				Key:           item.Key,
				Project:       item.Project,
				Kind:          item.Kind,
				Title:         item.Title,
				URL:           item.URL,
				CreatedAt:     item.CreatedAt,
				SourceVersion: sourceVersion,
				Raw:           CompactListedItem(item),
				Bucket:        BucketPending,
				Round:         1,
				StageRetries:  map[string]int{},
				Stages:        map[string]*StageResult{},
				Attempts:      []AttemptRecord{},
				Meta:          map[string]any{},
				UpdatedAt:     now,
			}
			state.Order = append(state.Order, item.Key)
			continue
		}

		if item.ID != nil {
			existing.ID = item.ID
		}
		if item.Project != "" {
			existing.Project = item.Project
		}
		if item.Kind != "" {
			existing.Kind = item.Kind
		}
		if item.CreatedAt != "" {
			existing.CreatedAt = item.CreatedAt
		}
		if item.Title != "" {
			existing.Title = item.Title
		}
		if item.URL != "" {
			existing.URL = item.URL
		}
		existing.Raw = CompactListedItem(item)
		if existing.Stages == nil {
			existing.Stages = map[string]*StageResult{}
		}
		if existing.Meta == nil {
			existing.Meta = map[string]any{}
		}
		if existing.StageRetries == nil {
			existing.StageRetries = map[string]int{}
		}
		if existing.Attempts == nil {
			existing.Attempts = []AttemptRecord{}
		}
		if existing.Round <= 0 {
			existing.Round = 1
		}

		prevVersion := existing.SourceVersion
		if existing.Bucket == extBucket {
			ResetItemForNewRound(existing, "reappeared_after_external_close", true)
			if sourceVersion != "" {
				existing.SourceVersion = sourceVersion
			}
		} else if sourceVersion != "" && prevVersion != "" && sourceVersion != prevVersion && existing.Bucket != opts.TerminalAppliedBucket {
			ResetItemForNewRound(existing, fmt.Sprintf("source_changed:%s->%s", prevVersion, sourceVersion), true)
			existing.SourceVersion = sourceVersion
		} else if sourceVersion != "" && prevVersion == "" {
			existing.SourceVersion = sourceVersion
		}
	}

	for _, key := range state.Order {
		rec := state.Items[key]
		if rec == nil || liveKeys[key] {
			continue
		}
		if rec.Bucket == extBucket || (opts.TerminalAppliedBucket != "" && rec.Bucket == opts.TerminalAppliedBucket) {
			continue
		}
		rec.Bucket = extBucket
		rec.FinalReason = "No longer present in live source (closed or snoozed externally)"
		rec.UpdatedAt = now
	}
}

// StateSummary is the machine-readable progress JSON printed by --status and persisted to verify-summary.json.
type StateSummary struct {
	Adapter        string         `json:"adapter"`
	Status         string         `json:"status"`
	OuterPass      int            `json:"outerPass"`
	Total          int            `json:"total"`
	Done           int            `json:"done"`
	Counts         map[string]int `json:"counts"`
	Stage0RuleHits map[string]int `json:"stage0RuleHits"`
	UpdatedAt      string         `json:"updatedAt"`
	Heartbeat      *Heartbeat     `json:"heartbeat"`
}

// SummarizeState computes aggregate counts and Stage 0 rule hits from state.
func SummarizeState(state *State, knownBuckets, inProgressBuckets []string) StateSummary {
	if len(inProgressBuckets) == 0 {
		inProgressBuckets = []string{BucketPending, BucketDeferred}
	}
	counts := map[string]int{BucketPending: 0}
	for _, b := range knownBuckets {
		if b != "" {
			counts[b] = 0
		}
	}
	for _, key := range state.Order {
		item := state.Items[key]
		if item == nil {
			continue
		}
		counts[item.Bucket]++
	}
	inProgSet := make(map[string]bool, len(inProgressBuckets))
	for _, b := range inProgressBuckets {
		inProgSet[b] = true
	}
	remaining := 0
	for b, n := range counts {
		if inProgSet[b] {
			remaining += n
		}
	}
	ruleHits := map[string]int{}
	for _, key := range state.Order {
		item := state.Items[key]
		if item == nil || item.Stage0 == nil {
			continue
		}
		rid := AnyString(item.Stage0["ruleId"])
		if rid == "" {
			rid = AnyString(item.Stage0["rule_id"])
		}
		if rid != "" {
			ruleHits[rid]++
		}
	}
	total := len(state.Order)
	return StateSummary{
		Adapter:        state.Adapter,
		Status:         state.Status,
		OuterPass:      state.OuterPass,
		Total:          total,
		Done:           total - remaining,
		Counts:         counts,
		Stage0RuleHits: ruleHits,
		UpdatedAt:      state.UpdatedAt,
		Heartbeat:      state.Heartbeat,
	}
}
