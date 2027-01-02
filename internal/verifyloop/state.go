package verifyloop

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// StateFilePath returns the path to state.json inside stateDir.
func StateFilePath(stateDir string) string {
	return filepath.Join(stateDir, "state.json")
}

// HeartbeatFilePath returns the path to heartbeat.json inside stateDir.
func HeartbeatFilePath(stateDir string) string {
	return filepath.Join(stateDir, "heartbeat.json")
}

// LockFilePath returns the path to state.lock inside stateDir.
func LockFilePath(stateDir string) string {
	return filepath.Join(stateDir, "state.lock")
}

// HostLogDirPath returns the host-only log directory that is NEVER mounted into
// sandboxed containers (7680.1).
func HostLogDirPath(stateDir string) string {
	return filepath.Join(stateDir, "host-logs")
}

// ItemStepDir returns the per-item artifact directory inside stateDir/items/.
func ItemStepDir(stateDir, itemID string) string {
	return filepath.Join(stateDir, "items", sanitizePathSegment(itemID))
}

func sanitizePathSegment(raw string) string {
	var b strings.Builder
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '.' || c == '-'
		if ok {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	s := strings.Trim(b.String(), ".")
	if s == "" {
		return "item"
	}
	return s
}

// NewInitialState constructs an empty initialized LoopState for adapterName.
func NewInitialState(adapterName string) *LoopState {
	return &LoopState{
		Version:   StateSchemaVersion,
		Adapter:   adapterName,
		Status:    LoopStatusIdle,
		OuterPass: 0,
		UpdatedAt: time.Now().UTC(),
		Order:     []string{},
		Items:     map[string]*ItemRecord{},
	}
}

// LoadState reads and validates state.json from stateDir, returning a fresh
// initial state when the file does not exist yet.
func LoadState(stateDir, adapterName string) (*LoopState, error) {
	file := StateFilePath(stateDir)
	// #nosec G304 -- reads persisted state.json from configured stateDir
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return NewInitialState(adapterName), nil
		}
		return nil, fmt.Errorf("read state %s: %w", file, err)
	}
	var st LoopState
	if err := json.Unmarshal(data, &st); err != nil {
		return nil, fmt.Errorf("corrupt state file %s: %w", file, err)
	}
	if st.Items == nil {
		st.Items = map[string]*ItemRecord{}
	}
	if st.Order == nil {
		st.Order = []string{}
	}
	if st.Version == 0 {
		st.Version = StateSchemaVersion
	}
	if st.Adapter == "" {
		st.Adapter = adapterName
	}
	return &st, nil
}

// writeFileAtomic writes data to a temp file in the same directory, fsyncs, and
// atomically renames it over targetPath.
func writeFileAtomic(targetPath string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := func() error {
		if remErr := os.Remove(tmpPath); remErr != nil && !errors.Is(remErr, fs.ErrNotExist) {
			return remErr
		}
		return nil
	}

	if _, err := tmp.Write(data); err != nil {
		closeErr := tmp.Close()
		cleanErr := cleanup()
		return fmt.Errorf("write temp file %s: %w (close=%v, remove=%v)", tmpPath, err, closeErr, cleanErr)
	}
	if err := tmp.Chmod(perm); err != nil {
		closeErr := tmp.Close()
		cleanErr := cleanup()
		return fmt.Errorf("chmod temp file %s: %w (close=%v, remove=%v)", tmpPath, err, closeErr, cleanErr)
	}
	if err := tmp.Sync(); err != nil {
		closeErr := tmp.Close()
		cleanErr := cleanup()
		return fmt.Errorf("sync temp file %s: %w (close=%v, remove=%v)", tmpPath, err, closeErr, cleanErr)
	}
	if err := tmp.Close(); err != nil {
		cleanErr := cleanup()
		return fmt.Errorf("close temp file %s: %w (remove=%v)", tmpPath, err, cleanErr)
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		cleanErr := cleanup()
		return fmt.Errorf("rename %s -> %s: %w (remove=%v)", tmpPath, targetPath, err, cleanErr)
	}
	return nil
}

// SaveStateAtomic persists state.json atomically via temp file + os.Rename.
func SaveStateAtomic(stateDir string, state *LoopState) error {
	if state == nil {
		return fmt.Errorf("save state: nil state")
	}
	state.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	data = append(data, '\n')
	return writeFileAtomic(StateFilePath(stateDir), data, 0o600)
}

// SaveHeartbeatAtomic persists heartbeat.json atomically via temp file + os.Rename.
func SaveHeartbeatAtomic(stateDir string, hb *Heartbeat) error {
	var data []byte
	var err error
	if hb == nil {
		data = []byte("null\n")
	} else {
		data, err = json.MarshalIndent(hb, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal heartbeat: %w", err)
		}
		data = append(data, '\n')
	}
	return writeFileAtomic(HeartbeatFilePath(stateDir), data, 0o600)
}

// LoadHeartbeat reads heartbeat.json from stateDir, returning (nil, nil) if absent or null.
func LoadHeartbeat(stateDir string) (*Heartbeat, error) {
	file := HeartbeatFilePath(stateDir)
	// #nosec G304 -- reads persisted heartbeat.json from configured stateDir
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read heartbeat %s: %w", file, err)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	var hb Heartbeat
	if err := json.Unmarshal(trimmed, &hb); err != nil {
		return nil, fmt.Errorf("corrupt heartbeat %s: %w", file, err)
	}
	return &hb, nil
}

// ResetStateForFreshRun removes prior state, heartbeat, summaries, reports,
// per-item directories, and apply-actions.sh while preserving state.lock.
// Callers MUST acquire StateLock before invoking ResetStateForFreshRun.
func ResetStateForFreshRun(stateDir string) error {
	if stateDir == "" {
		return fmt.Errorf("reset state: empty stateDir")
	}
	targets := []string{
		StateFilePath(stateDir),
		HeartbeatFilePath(stateDir),
		filepath.Join(stateDir, "verify-summary.json"),
		filepath.Join(stateDir, "REPORT.md"),
		filepath.Join(stateDir, "apply-actions.sh"),
		filepath.Join(stateDir, "items"),
	}
	for _, p := range targets {
		if err := os.RemoveAll(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("fresh reset remove %s: %w", p, err)
		}
	}
	return nil
}

// ResetItemForNewRound prepares an item for a fresh round budget (e.g. after
// outer-pass requeue or SourceVersion invalidation), clearing per-round stage
// results, retry counts, and repeat tracking while preserving attempt history.
// It resets Rounds to 0 so runItemRounds can increment Rounds as each round runs
// without double-incrementing or stranding items that already reached MaxRounds.
func ResetItemForNewRound(rec *ItemRecord, reason string, resetStage0 bool) {
	if rec == nil {
		return
	}
	rec.Rounds = 0
	rec.Stages = map[string]StageResult{}
	rec.StageRetries = map[string]int{}
	rec.LastDiffHash = ""
	rec.RepeatCount = 0
	rec.FinalVerdict = ""
	rec.FinalReason = ""
	rec.ApplyError = ""
	rec.AppliedAt = nil
	if resetStage0 {
		rec.Stage0Raw = nil
		rec.Stage0Info = nil
	}
	rec.Status = StatusPending
	rec.UpdatedAt = time.Now().UTC()
	if reason != "" {
		rec.Attempts = append(rec.Attempts, AttemptRecord{
			Round:   rec.Rounds,
			StageID: "reset",
			OK:      true,
			Verdict: reason,
			At:      rec.UpdatedAt,
		})
	}
}

// DiscoveredItem is a normalized item returned by Adapter.DiscoverItems.
type DiscoveredItem struct {
	ID            string          `json:"id"`
	Key           string          `json:"key,omitempty"`
	Title         string          `json:"title,omitempty"`
	Kind          string          `json:"kind,omitempty"`
	URL           string          `json:"url,omitempty"`
	SourceVersion string          `json:"source_version,omitempty"`
	Raw           json.RawMessage `json:"raw,omitempty"`
}

// UpsertOptions customizes how UpsertItems reconciles live items with persisted state.
type UpsertOptions struct {
	ExternalCloseStatus   string
	TerminalAppliedStatus string
}

// UpsertItems reconciles newly discovered items into state, invalidating stale
// Stage 0 and stage outputs whenever SourceVersion changes and marking vanished
// non-applied items as closed_external.
func UpsertItems(state *LoopState, listed []DiscoveredItem, opts UpsertOptions) {
	if state.Items == nil {
		state.Items = map[string]*ItemRecord{}
	}
	extClose := opts.ExternalCloseStatus
	if extClose == "" {
		extClose = StatusClosedExternal
	}
	now := time.Now().UTC()
	liveIDs := make(map[string]struct{}, len(listed))

	for _, item := range listed {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			id = strings.TrimSpace(item.Key)
		}
		if id == "" {
			continue
		}
		liveIDs[id] = struct{}{}
		existing, exists := state.Items[id]
		if !exists || existing == nil {
			key := item.Key
			if key == "" {
				key = id
			}
			state.Items[id] = &ItemRecord{
				ID:            id,
				Key:           key,
				Title:         item.Title,
				Kind:          item.Kind,
				URL:           item.URL,
				Status:        StatusPending,
				SourceVersion: item.SourceVersion,
				Rounds:        0,
				StageRetries:  map[string]int{},
				Stages:        map[string]StageResult{},
				UpdatedAt:     now,
			}
			if !slices.Contains(state.Order, id) {
				state.Order = append(state.Order, id)
			}
			continue
		}

		if item.Key != "" {
			existing.Key = item.Key
		}
		if item.Title != "" {
			existing.Title = item.Title
		}
		if item.Kind != "" {
			existing.Kind = item.Kind
		}
		if item.URL != "" {
			existing.URL = item.URL
		}
		if existing.Stages == nil {
			existing.Stages = map[string]StageResult{}
		}
		if existing.StageRetries == nil {
			existing.StageRetries = map[string]int{}
		}

		prevVer := existing.SourceVersion
		if existing.Status == extClose {
			ResetItemForNewRound(existing, "reappeared_after_external_close", true)
			if item.SourceVersion != "" {
				existing.SourceVersion = item.SourceVersion
			}
		} else if item.SourceVersion != "" && prevVer != "" && item.SourceVersion != prevVer &&
			(opts.TerminalAppliedStatus == "" || existing.Status != opts.TerminalAppliedStatus) {
			ResetItemForNewRound(existing, fmt.Sprintf("source_changed:%s->%s", prevVer, item.SourceVersion), true)
			existing.SourceVersion = item.SourceVersion
		} else if item.SourceVersion != "" && prevVer == "" {
			existing.SourceVersion = item.SourceVersion
		}
	}

	for _, id := range state.Order {
		rec := state.Items[id]
		if rec == nil {
			continue
		}
		if _, alive := liveIDs[id]; alive {
			continue
		}
		if rec.Status == extClose || (opts.TerminalAppliedStatus != "" && rec.Status == opts.TerminalAppliedStatus) {
			continue
		}
		rec.Status = extClose
		rec.FinalReason = "No longer present in live source (closed or snoozed externally)"
		rec.UpdatedAt = now
	}
}

// SummarizeState computes aggregate item counts and progress for reports/dashboard.
func SummarizeState(state *LoopState, knownStatuses, inProgressStatuses []string) Summary {
	if len(inProgressStatuses) == 0 {
		inProgressStatuses = []string{StatusPending, StatusDeferred}
	}
	counts := map[string]int{StatusPending: 0}
	for _, s := range knownStatuses {
		if s != "" {
			counts[s] = 0
		}
	}
	ruleHits := map[string]int{}
	for _, id := range state.Order {
		rec := state.Items[id]
		if rec == nil {
			continue
		}
		counts[rec.Status]++
		if rec.Stage0Info != nil && rec.Stage0Info.RuleID != "" {
			ruleHits[rec.Stage0Info.RuleID]++
		}
	}
	inProg := make(map[string]struct{}, len(inProgressStatuses))
	for _, s := range inProgressStatuses {
		inProg[s] = struct{}{}
	}
	remaining := 0
	for status, n := range counts {
		if _, ok := inProg[status]; ok {
			remaining += n
		}
	}
	total := len(state.Order)
	return Summary{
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
