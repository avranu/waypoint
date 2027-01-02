package verifyloop

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	StateSchemaVersion   = 3
	DefaultMaxRounds     = 50
	HardMaxRounds        = 150
	DefaultDashboardHost = "127.0.0.1"
	DefaultDashboardPort = 21580

	StatusPending        = "pending"
	StatusDeferred       = "deferred"
	StatusClosedExternal = "closed_external"

	LoopStatusIdle            = "idle"
	LoopStatusRunning         = "running"
	LoopStatusCompleted       = "completed"
	LoopStatusPausedRateLimit = "paused_rate_limit"
	LoopStatusCanceled        = "canceled"
	LoopStatusError           = "error"
)

// Confidence is the structured confidence level reported by a stage (high|medium|low).
type Confidence string

const (
	ConfidenceHigh   Confidence = "high"
	ConfidenceMedium Confidence = "medium"
	ConfidenceLow    Confidence = "low"
)

func ParseConfidence(s string) (Confidence, bool) {
	switch Confidence(strings.ToLower(strings.TrimSpace(s))) {
	case ConfidenceHigh:
		return ConfidenceHigh, true
	case ConfidenceMedium:
		return ConfidenceMedium, true
	case ConfidenceLow:
		return ConfidenceLow, true
	default:
		return "", false
	}
}

func (c Confidence) Valid() bool {
	_, ok := ParseConfidence(string(c))
	return ok
}

type SandboxMode string

const (
	SandboxDocker SandboxMode = "docker"
	SandboxHost   SandboxMode = "host"
)

func ValidateSandboxMode(s string) (SandboxMode, error) {
	switch SandboxMode(strings.ToLower(strings.TrimSpace(s))) {
	case SandboxDocker:
		return SandboxDocker, nil
	case SandboxHost:
		return SandboxHost, nil
	default:
		return "", fmt.Errorf("invalid sandbox mode %q: expected docker|host", s)
	}
}

type WorkspaceAccess string

const (
	AccessNone WorkspaceAccess = "none"
	AccessRO   WorkspaceAccess = "ro"
	AccessRW   WorkspaceAccess = "rw"
)

func ValidateWorkspaceAccess(s string) (WorkspaceAccess, error) {
	switch WorkspaceAccess(strings.ToLower(strings.TrimSpace(s))) {
	case AccessNone:
		return AccessNone, nil
	case AccessRO:
		return AccessRO, nil
	case AccessRW:
		return AccessRW, nil
	default:
		return "", fmt.Errorf("invalid workspace access %q: expected none|ro|rw", s)
	}
}

type NetworkMode string

const (
	NetworkNone   NetworkMode = "none"
	NetworkBridge NetworkMode = "bridge"
	NetworkHost   NetworkMode = "host"
)

func ValidateNetworkMode(s string) (NetworkMode, error) {
	switch NetworkMode(strings.ToLower(strings.TrimSpace(s))) {
	case NetworkNone:
		return NetworkNone, nil
	case NetworkBridge:
		return NetworkBridge, nil
	case NetworkHost:
		return NetworkHost, nil
	default:
		return "", fmt.Errorf("invalid network mode %q: expected none|bridge|host", s)
	}
}

type StageKind string

const (
	StageKindLLM     StageKind = "llm"
	StageKindCommand StageKind = "command"
)

// Finding is a structured defect or observation reported by a stage.
type Finding struct {
	ID       string `json:"id,omitempty"`
	Severity string `json:"severity,omitempty"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Message  string `json:"message"`
	Evidence string `json:"evidence,omitempty"`
}

// StageEnvelope is the fail-closed output contract for an LLM stage.
// Unknown top-level adapter keys are captured verbatim in Extra.
type StageEnvelope struct {
	Final             bool            `json:"final"`
	Verdict           string          `json:"verdict"`
	Confidence        Confidence      `json:"confidence"`
	Summary           string          `json:"summary"`
	Findings          []Finding       `json:"findings,omitempty"`
	Evidence          []string        `json:"evidence,omitempty"`
	UnmetExpectations []string        `json:"unmet_expectations,omitempty"`
	OriginalVerdict   string          `json:"original_verdict,omitempty"`
	Downgraded        bool            `json:"downgraded_from_low_confidence,omitempty"`
	Extra             json.RawMessage `json:"extra,omitempty"`
}

type structuredEvidenceRef struct {
	Source      string `json:"source"`
	Ref         string `json:"ref"`
	Path        string `json:"path"`
	Detail      string `json:"detail"`
	Quote       string `json:"quote"`
	Fact        string `json:"fact"`
	QuoteOrFact string `json:"quote_or_fact"`
}

func (e *StageEnvelope) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return fmt.Errorf("stage envelope must be a JSON object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return fmt.Errorf("decode stage envelope: %w", err)
	}

	var out StageEnvelope
	extra := make(map[string]json.RawMessage)
	for k, raw := range fields {
		isNull := string(bytes.TrimSpace(raw)) == "null"
		switch k {
		case "final":
			if err := json.Unmarshal(raw, &out.Final); err != nil {
				return fmt.Errorf("decode final: %w", err)
			}
		case "verdict":
			if err := json.Unmarshal(raw, &out.Verdict); err != nil {
				return fmt.Errorf("decode verdict: %w", err)
			}
		case "confidence":
			var c string
			if err := json.Unmarshal(raw, &c); err != nil {
				return fmt.Errorf("decode confidence: %w", err)
			}
			out.Confidence = Confidence(strings.ToLower(strings.TrimSpace(c)))
		case "summary":
			if err := json.Unmarshal(raw, &out.Summary); err != nil {
				return fmt.Errorf("decode summary: %w", err)
			}
		case "findings":
			if !isNull {
				if err := json.Unmarshal(raw, &out.Findings); err != nil {
					return fmt.Errorf("decode findings: %w", err)
				}
			}
		case "evidence":
			if !isNull {
				ev, err := decodeEvidenceField(raw)
				if err != nil {
					return fmt.Errorf("decode evidence: %w", err)
				}
				out.Evidence = ev
			}
		case "unmet_expectations":
			if !isNull {
				if err := json.Unmarshal(raw, &out.UnmetExpectations); err != nil {
					return fmt.Errorf("decode unmet_expectations: %w", err)
				}
			}
		case "original_verdict":
			if err := json.Unmarshal(raw, &out.OriginalVerdict); err != nil {
				return fmt.Errorf("decode original_verdict: %w", err)
			}
		case "downgraded_from_low_confidence":
			if err := json.Unmarshal(raw, &out.Downgraded); err != nil {
				return fmt.Errorf("decode downgraded_from_low_confidence: %w", err)
			}
		case "extra":
			if !isNull {
				out.Extra = append(json.RawMessage(nil), raw...)
			}
		default:
			extra[k] = raw
		}
	}
	if len(extra) > 0 && len(out.Extra) == 0 {
		b, err := json.Marshal(extra)
		if err != nil {
			return fmt.Errorf("marshal extra envelope fields: %w", err)
		}
		out.Extra = b
	}
	*e = out
	return nil
}

func decodeEvidenceField(raw json.RawMessage) ([]string, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("evidence must be an array: %w", err)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		t := bytes.TrimSpace(item)
		if len(t) == 0 {
			continue
		}
		switch t[0] {
		case '"':
			var s string
			if err := json.Unmarshal(t, &s); err != nil {
				return nil, err
			}
			out = append(out, strings.TrimSpace(s))
		case '{':
			var ref structuredEvidenceRef
			if err := json.Unmarshal(t, &ref); err != nil {
				return nil, err
			}
			src := firstNonEmpty(ref.Source, ref.Ref, ref.Path)
			det := firstNonEmpty(ref.Detail, ref.Quote, ref.Fact, ref.QuoteOrFact)
			if src == "" && det == "" {
				return nil, fmt.Errorf("evidence object requires source and detail")
			}
			if src != "" && det != "" {
				out = append(out, src+": "+det)
			} else {
				out = append(out, firstNonEmpty(src, det))
			}
		default:
			return nil, fmt.Errorf("unsupported evidence entry type")
		}
	}
	return out, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// StageResult records one stage execution outcome.
type StageResult struct {
	OK             bool           `json:"ok"`
	Envelope       *StageEnvelope `json:"envelope,omitempty"`
	Model          string         `json:"model,omitempty"`
	ExitCode       int            `json:"exit_code,omitempty"`
	DurationMs     int64          `json:"duration_ms,omitempty"`
	Source         string         `json:"source,omitempty"`
	Recovered      bool           `json:"recovered,omitempty"`
	TimedOut       bool           `json:"timed_out,omitempty"`
	TimeoutReason  string         `json:"timeout_reason,omitempty"`
	RateLimited    bool           `json:"rate_limited,omitempty"`
	RateLimitMatch string         `json:"rate_limit_match,omitempty"`
	Transient      bool           `json:"transient,omitempty"`
	InfraError     bool           `json:"infra_error,omitempty"`
	Error          string         `json:"error,omitempty"`
	LogPath        string         `json:"log_path,omitempty"`
	OutputTail     string         `json:"output_tail,omitempty"`
	UpdatedAt      time.Time      `json:"updated_at,omitempty"`
}

// AttemptRecord is an immutable audit trail entry for one stage attempt.
type AttemptRecord struct {
	Round           int        `json:"round"`
	StageID         string     `json:"stage_id"`
	OK              bool       `json:"ok"`
	Verdict         string     `json:"verdict,omitempty"`
	Confidence      Confidence `json:"confidence,omitempty"`
	OriginalVerdict string     `json:"original_verdict,omitempty"`
	Downgraded      bool       `json:"downgraded,omitempty"`
	Model           string     `json:"model,omitempty"`
	DurationMs      int64      `json:"duration_ms,omitempty"`
	Error           string     `json:"error,omitempty"`
	At              time.Time  `json:"at"`
}

// Stage0Info holds deterministic Stage 0 metadata.
type Stage0Info struct {
	ShortCircuit  bool      `json:"short_circuit,omitempty"`
	Status        string    `json:"status,omitempty"`
	FinalVerdict  string    `json:"final_verdict,omitempty"`
	FinalReason   string    `json:"final_reason,omitempty"`
	RuleID        string    `json:"rule_id,omitempty"`
	WritableRepos []string  `json:"writable_repos,omitempty"`
	ReadOnlyRepos []string  `json:"read_only_repos,omitempty"`
	CollectedAt   time.Time `json:"collected_at,omitempty"`
}

// ItemRecord tracks one item's full lifecycle across rounds and stages.
type ItemRecord struct {
	ID            string                 `json:"id"`
	Key           string                 `json:"key,omitempty"`
	Title         string                 `json:"title,omitempty"`
	Kind          string                 `json:"kind,omitempty"`
	URL           string                 `json:"url,omitempty"`
	Status        string                 `json:"status"`
	SourceVersion string                 `json:"source_version,omitempty"`
	Stage0Raw     json.RawMessage        `json:"stage0_raw,omitempty"`
	Stage0Info    *Stage0Info            `json:"stage0_info,omitempty"`
	Rounds        int                    `json:"rounds"`
	StageRetries  map[string]int         `json:"stage_retries,omitempty"`
	Stages        map[string]StageResult `json:"stages,omitempty"`
	Attempts      []AttemptRecord        `json:"attempts,omitempty"`
	LastDiffHash  string                 `json:"last_diff_hash,omitempty"`
	RepeatCount   int                    `json:"repeat_count,omitempty"`
	FinalVerdict  string                 `json:"final_verdict,omitempty"`
	FinalReason   string                 `json:"final_reason,omitempty"`
	AppliedAt     *time.Time             `json:"applied_at,omitempty"`
	ApplyError    string                 `json:"apply_error,omitempty"`
	AdapterMeta   json.RawMessage        `json:"adapter_meta,omitempty"`
	UpdatedAt     time.Time              `json:"updated_at"`
}

// Heartbeat tracks live progress of the active worker.
type Heartbeat struct {
	ItemID        string    `json:"item_id"`
	StageID       string    `json:"stage_id,omitempty"`
	PID           int       `json:"pid,omitempty"`
	ContainerName string    `json:"container_name,omitempty"`
	Model         string    `json:"model,omitempty"`
	Title         string    `json:"title,omitempty"`
	LogPath       string    `json:"log_path,omitempty"`
	StartedAt     time.Time `json:"started_at"`
	LastOutputAt  time.Time `json:"last_output_at"`
}

// LoopState is the root persisted state in state.json.
type LoopState struct {
	Version     int                    `json:"version"`
	Adapter     string                 `json:"adapter"`
	Status      string                 `json:"status"`
	OuterPass   int                    `json:"outer_pass"`
	StartedAt   *time.Time             `json:"started_at,omitempty"`
	UpdatedAt   time.Time              `json:"updated_at"`
	CompletedAt *time.Time             `json:"completed_at,omitempty"`
	Heartbeat   *Heartbeat             `json:"heartbeat,omitempty"`
	Order       []string               `json:"order"`
	Items       map[string]*ItemRecord `json:"items"`
}

// Summary is the aggregate status view served by reports and /api/status.
type Summary struct {
	Adapter        string         `json:"adapter"`
	Status         string         `json:"status"`
	OuterPass      int            `json:"outer_pass"`
	Total          int            `json:"total"`
	Done           int            `json:"done"`
	Counts         map[string]int `json:"counts"`
	Stage0RuleHits map[string]int `json:"stage0_rule_hits,omitempty"`
	UpdatedAt      time.Time      `json:"updated_at"`
	Heartbeat      *Heartbeat     `json:"heartbeat,omitempty"`
}

type ModelSpec struct {
	Runner        string   `json:"runner"`
	Model         string   `json:"model"`
	FreeFallbacks []string `json:"free_fallbacks,omitempty"`
	PaidFallbacks []string `json:"paid_fallbacks,omitempty"`
	Label         string   `json:"label,omitempty"`
}

type TimeoutConfig struct {
	HardTimeout        time.Duration
	StepTimeout        time.Duration
	StallProbeIdle     time.Duration
	LongRunProbe       time.Duration
	StallProbeInterval time.Duration
	ForceLLMStallAfter time.Duration
	HeartbeatInterval  time.Duration
	KillGrace          time.Duration
}

func DefaultTimeouts() TimeoutConfig {
	return TimeoutConfig{
		HardTimeout:        45 * time.Minute,
		StepTimeout:        35 * time.Minute,
		StallProbeIdle:     10 * time.Minute,
		LongRunProbe:       15 * time.Minute,
		StallProbeInterval: 5 * time.Minute,
		ForceLLMStallAfter: 25 * time.Minute,
		HeartbeatInterval:  15 * time.Second,
		KillGrace:          2 * time.Second,
	}
}

func DefaultModels() map[string]ModelSpec {
	return map[string]ModelSpec{
		"investigator":      {Runner: "opencode", Model: "basalt-eshu/qwen4-35b-a3b-abliterated", Label: "Qwen4 35B-A3B"},
		"reviewer":          {Runner: "opencode", Model: "basalt-eshu/qwen4-35b-a3b-abliterated", Label: "Qwen4 35B-A3B Reviewer"},
		"crossVerifier":     {Runner: "opencode", Model: "opencode/deepseek-v4.1-flash-free", FreeFallbacks: []string{"opencode/muse-ember-1.1-free"}, PaidFallbacks: []string{"opencode-go/deepseek-v4.1-flash", "opencode-go/muse-ember-1.1"}, Label: "Cross-Family Verifier"},
		"stallInvestigator": {Runner: "opencode", Model: "opencode/deepseek-v4.1-flash-free", FreeFallbacks: []string{"basalt-eshu/qwen4-35b-a3b-abliterated"}, Label: "Stall Investigator"},
	}
}

type Config struct {
	Adapter               string
	StateDir              string
	HostLogDir            string
	RepoDir               string
	RubricExtensionsFile  string
	WorkspaceAccess       WorkspaceAccess
	ReadOnly              bool
	Fresh                 bool
	HostHome              string
	OpenCodeBin           string
	DockerBin             string
	DockerImage           string
	DockerMemory          string
	DockerCPUs            string
	SandboxMode           SandboxMode
	NetworkMode           NetworkMode
	LocalModelNetworkMode NetworkMode
	AllowUnsafeHost       bool
	AllowGoFallback       bool
	DryRun                bool
	Limit                 int
	MaxRounds             int
	MaxStageRetries       int
	MaxOuterPasses        int
	DashboardHost         string
	DashboardPort         int
	Timeouts              TimeoutConfig
	Models                map[string]ModelSpec
}

func DefaultConfig(adapter, stateDir string) Config {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	if adapter == "" {
		adapter = "default"
	}
	if stateDir == "" && home != "" {
		stateDir = filepath.Join(home, ".cache", "wp-verify-loop", adapter)
	}
	if stateDir != "" {
		stateDir = filepath.Clean(stateDir)
	}
	return Config{
		Adapter:               adapter,
		StateDir:              stateDir,
		HostLogDir:            HostLogDirPath(stateDir),
		RubricExtensionsFile:  filepath.Join(stateDir, "rubric-extensions.md"),
		WorkspaceAccess:       AccessRO,
		HostHome:              home,
		OpenCodeBin:           resolveBinary("opencode", home),
		DockerBin:             "docker",
		DockerMemory:          "4g",
		DockerCPUs:            "2",
		SandboxMode:           SandboxDocker,
		LocalModelNetworkMode: NetworkHost,
		DryRun:                true,
		MaxRounds:             DefaultMaxRounds,
		MaxStageRetries:       2,
		MaxOuterPasses:        3,
		DashboardHost:         DefaultDashboardHost,
		DashboardPort:         DefaultDashboardPort,
		Timeouts:              DefaultTimeouts(),
		Models:                DefaultModels(),
	}
}

func (c *Config) Validate() error {
	if c.StateDir == "" {
		return fmt.Errorf("config requires non-empty StateDir")
	}
	c.StateDir = filepath.Clean(c.StateDir)
	if c.HostLogDir == "" {
		c.HostLogDir = HostLogDirPath(c.StateDir)
	} else {
		c.HostLogDir = filepath.Clean(c.HostLogDir)
	}
	defaultStr(&c.RubricExtensionsFile, filepath.Join(c.StateDir, "rubric-extensions.md"))
	if c.SandboxMode == "" {
		c.SandboxMode = SandboxDocker
	}
	if _, err := ValidateSandboxMode(string(c.SandboxMode)); err != nil {
		return err
	}
	if c.WorkspaceAccess == "" {
		c.WorkspaceAccess = AccessRO
	}
	if _, err := ValidateWorkspaceAccess(string(c.WorkspaceAccess)); err != nil {
		return err
	}
	if c.ReadOnly {
		c.WorkspaceAccess = AccessRO
	}
	if c.NetworkMode != "" {
		if _, err := ValidateNetworkMode(string(c.NetworkMode)); err != nil {
			return err
		}
	}
	if c.LocalModelNetworkMode == "" {
		c.LocalModelNetworkMode = NetworkHost
	}
	if _, err := ValidateNetworkMode(string(c.LocalModelNetworkMode)); err != nil {
		return err
	}
	if c.MaxRounds < 0 {
		return fmt.Errorf("max-rounds must be non-negative, got %d", c.MaxRounds)
	}
	if c.MaxRounds == 0 {
		c.MaxRounds = DefaultMaxRounds
	}
	if c.MaxRounds > HardMaxRounds {
		return fmt.Errorf("max-rounds %d exceeds hard maximum %d", c.MaxRounds, HardMaxRounds)
	}
	if c.MaxOuterPasses <= 0 {
		c.MaxOuterPasses = 1
	}
	if c.MaxStageRetries < 0 {
		return fmt.Errorf("max-stage-retries must be non-negative, got %d", c.MaxStageRetries)
	}
	defaultStr(&c.DockerBin, "docker")
	defaultStr(&c.DockerMemory, "4g")
	defaultStr(&c.DockerCPUs, "2")
	defaultStr(&c.DashboardHost, DefaultDashboardHost)
	if c.DashboardPort <= 0 {
		c.DashboardPort = DefaultDashboardPort
	}
	if c.Models == nil {
		c.Models = DefaultModels()
	}
	dt := DefaultTimeouts()
	defaultDur(&c.Timeouts.HardTimeout, dt.HardTimeout)
	defaultDur(&c.Timeouts.StepTimeout, dt.StepTimeout)
	defaultDur(&c.Timeouts.StallProbeIdle, dt.StallProbeIdle)
	defaultDur(&c.Timeouts.LongRunProbe, dt.LongRunProbe)
	defaultDur(&c.Timeouts.StallProbeInterval, dt.StallProbeInterval)
	defaultDur(&c.Timeouts.ForceLLMStallAfter, dt.ForceLLMStallAfter)
	defaultDur(&c.Timeouts.HeartbeatInterval, dt.HeartbeatInterval)
	defaultDur(&c.Timeouts.KillGrace, dt.KillGrace)
	return nil
}

func defaultStr(dst *string, val string) {
	if *dst == "" {
		*dst = val
	}
}

func defaultDur(dst *time.Duration, val time.Duration) {
	if *dst <= 0 {
		*dst = val
	}
}

func resolveBinary(name, hostHome string) string {
	var cands []string
	if hostHome != "" {
		cands = append(cands, filepath.Join(hostHome, ".bun", "bin", name), filepath.Join(hostHome, ".local", "bin", name))
	}
	cands = append(cands, filepath.Join("/usr/local/bin", name))
	for _, c := range cands {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c
		}
	}
	return name
}
