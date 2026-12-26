package scout

import (
	"encoding/json"
	"time"
)

// Verdict values for leaf scouts and verifier passes.
const (
	VerdictClean      = "CLEAN"
	VerdictFinding    = "FINDING"
	VerdictUnverified = "UNVERIFIED"

	VerifyConfirmed    = "CONFIRMED"
	VerifyContested    = "CONTESTED"
	VerifyInconclusive = "INCONCLUSIVE"
)

// QuoteCheck status values produced by deterministic evidence verification.
const (
	QuoteVerified       = "verified"
	QuoteGeneric        = "quote_generic"
	QuoteMismatch       = "quote_mismatch"
	QuoteLineOutOfRange = "line_out_of_range"
	QuoteEmpty          = "empty_quote"
	QuoteMissingFile    = "missing_file"
	QuotePathEscape     = "path_escape"
	QuoteFileTooLarge   = "file_too_large"
)

// Diff-scope tags applied to verified evidence citations.
const (
	DiffInHunk        = "in_diff_hunk"
	DiffInTouchedFile = "in_touched_file"
	DiffPreExisting   = "pre_existing"
	DiffUnknown       = "unknown"
)

// Slice / verifier execution status values.
const (
	StatusOK            = "ok"
	StatusTimeout       = "timeout"
	StatusRateLimited   = "rate_limited"
	StatusBudgetSkipped = "budget_skipped"
	StatusSchemaError   = "schema_error"
	StatusError         = "error"
	StatusCanceled      = "canceled"
	// StatusSetupError: the CLI or provider can't be used as set up (signed
	// out, no key, bad config, missing program); no call to it will work.
	StatusSetupError = "setup_error"
)

// Manifest describes a batch of read-only scout slices.
type Manifest struct {
	Goal     string        `json:"goal,omitempty"`
	Brief    string        `json:"brief,omitempty"`
	Base     string        `json:"base,omitempty"`
	Models   []string      `json:"models,omitempty"`
	Fallback string        `json:"fallback,omitempty"`
	Verify   *VerifyConfig `json:"verify,omitempty"`
	Dedup    *DedupConfig  `json:"dedup,omitempty"`
	Slices   []Slice       `json:"slices"`
}

// Slice is one bounded read-only investigation task.
type Slice struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind,omitempty"` // probe (default), verify-claims, explore
	Question   string   `json:"question,omitempty"`
	Prompt     string   `json:"prompt,omitempty"`
	Paths      []string `json:"paths,omitempty"`
	FocusPaths []string `json:"focus_paths,omitempty"`
	Models     []string `json:"models,omitempty"`
	Context    string   `json:"context,omitempty"`
}

// VerifyConfig configures optional Stage 3 anti-sycophancy verification.
type VerifyConfig struct {
	Enabled bool   `json:"enabled"`
	Model   string `json:"model,omitempty"`
}

// DedupConfig configures optional Stage 4 exact-partition deduplication.
type DedupConfig struct {
	Enabled   bool   `json:"enabled"`
	NoDedup   bool   `json:"no_dedup,omitempty"`
	Model     string `json:"model,omitempty"`
	Threshold int    `json:"threshold,omitempty"`
}

// ModelSpec identifies a CLI driver, model name, and optional routing metadata.
type ModelSpec struct {
	Raw            string `json:"raw"`
	CLI            string `json:"cli"`
	Model          string `json:"model"`
	Effort         string `json:"effort,omitempty"`
	GatewayWeakest string `json:"gateway_weakest,omitempty"`
	GatewayPaid    string `json:"gateway_paid,omitempty"`
}

// Canonical returns a stable "<cli>/<model>" identifier.
func (m ModelSpec) Canonical() string {
	if m.CLI == "" {
		return m.Model
	}
	return m.CLI + "/" + m.Model
}

// Evidence is a line-anchored code quotation from a repository file.
type Evidence struct {
	Path      string `json:"path"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Quote     string `json:"quote"`
}

// CheckedItem is a verified inspection citation produced by a leaf scout.
type CheckedItem = Evidence

// LeafClaim is one claim reported by a leaf scout.
type LeafClaim struct {
	Statement string     `json:"statement"`
	Severity  *string    `json:"severity"`
	Scenario  *string    `json:"scenario"`
	Evidence  []Evidence `json:"evidence"`
}

// LeafOutput is the strict JSON output of a Stage 1 leaf scout.
type LeafOutput struct {
	Verdict    string        `json:"verdict"`
	Summary    string        `json:"summary"`
	Checked    []CheckedItem `json:"checked"`
	Claims     []LeafClaim   `json:"claims"`
	Leads      []string      `json:"leads"`
	NotChecked []string      `json:"not_checked"`
}

// QuoteCheck records the deterministic verification outcome of one Evidence item.
type QuoteCheck struct {
	Evidence     Evidence `json:"evidence"`
	Status       string   `json:"status"`
	Reason       string   `json:"reason,omitempty"`
	MatchedStart int      `json:"matched_start,omitempty"`
	MatchedEnd   int      `json:"matched_end,omitempty"`
	DiffScope    string   `json:"diff_scope,omitempty"`
	FileSHA256   string   `json:"file_sha256,omitempty"`
}

// TokenUsage tracks tokens and USD spend for a worker call or bundle.
type TokenUsage struct {
	Input     int64   `json:"input"`
	Output    int64   `json:"output"`
	CacheRead int64   `json:"cache_read,omitempty"`
	CostUSD   float64 `json:"cost_usd,omitempty"`
	Estimated bool    `json:"estimated,omitempty"`
	Unpriced  bool    `json:"unpriced,omitempty"`
	// Unmeasured: a call didn't report what it spent (it failed, timed out,
	// or its CLI's output carried no usage), so CostUSD leaves that spend out.
	Unmeasured bool `json:"unmeasured,omitempty"`
	// BudgetEstimateUSD is what --budget was charged for Unpriced and
	// Unmeasured spend, on top of CostUSD.
	BudgetEstimateUSD float64 `json:"budget_estimate_usd,omitempty"`
}

// Add accumulates another TokenUsage into u.
func (u *TokenUsage) Add(o TokenUsage) {
	u.Input += o.Input
	u.Output += o.Output
	u.CacheRead += o.CacheRead
	u.CostUSD += o.CostUSD
	u.BudgetEstimateUSD += o.BudgetEstimateUSD
	if o.Estimated {
		u.Estimated = true
	}
	if o.Unpriced {
		u.Unpriced = true
	}
	if o.Unmeasured {
		u.Unmeasured = true
	}
}

// SliceResult records one (slice, model) execution and its deterministic checks.
type SliceResult struct {
	SliceID          string       `json:"slice_id"`
	Kind             string       `json:"kind"`
	Question         string       `json:"question"`
	Paths            []string     `json:"paths,omitempty"`
	Model            string       `json:"model"`
	FallbackFrom     string       `json:"fallback_from,omitempty"`
	FallbackReason   string       `json:"fallback_reason,omitempty"`
	Status           string       `json:"status"`
	Error            string       `json:"error,omitempty"`
	OriginalVerdict  string       `json:"original_verdict,omitempty"`
	EffectiveVerdict string       `json:"effective_verdict,omitempty"`
	Flags            []string     `json:"flags,omitempty"`
	Output           *LeafOutput  `json:"output,omitempty"`
	RawText          string       `json:"raw_text,omitempty"`
	CheckedChecks    []QuoteCheck `json:"checked_checks,omitempty"`
	Usage            TokenUsage   `json:"usage"`
	ToolCalls        int          `json:"tool_calls,omitempty"`
	DurationMS       int64        `json:"duration_ms"`
	Repaired         bool         `json:"repaired,omitempty"`
}

// ClaimRecord is a compiled claim assigned a stable ID (C1..Ck) with
// deterministic evidence verification and optional Stage 3 verification.
type ClaimRecord struct {
	ID               string        `json:"id"`
	SliceIndex       int           `json:"slice_index,omitempty"`
	SliceID          string        `json:"slice_id"`
	SliceVerdict     string        `json:"slice_verdict,omitempty"`
	Model            string        `json:"model"`
	Statement        string        `json:"statement"`
	Severity         string        `json:"severity"`
	RawSeverity      *string       `json:"raw_severity,omitempty"`
	Scenario         string        `json:"scenario,omitempty"`
	Evidence         []Evidence    `json:"evidence"`
	Checks           []QuoteCheck  `json:"checks"`
	EvidenceVerified bool          `json:"evidence_verified"`
	DiffScope        string        `json:"diff_scope"`
	Verify           *VerifyResult `json:"verify,omitempty"`
}

// Conflict records a disagreement across models on the same slice or across
// slices inspecting overlapping lines.
type Conflict struct {
	Kind     string   `json:"kind"` // same_slice_disagreement | overlapping_lines_disagreement
	SliceIDs []string `json:"slice_ids"`
	Models   []string `json:"models"`
	Path     string   `json:"path,omitempty"`
	LineSpan string   `json:"line_span,omitempty"`
	Summary  string   `json:"summary"`
}

// VerifyOutput is the strict JSON output of a Stage 3 verifier call.
type VerifyOutput struct {
	Verdict  string     `json:"verdict"`
	Reason   string     `json:"reason"`
	Evidence []Evidence `json:"evidence"`
}

// VerifyResult records a Stage 3 verifier execution and deterministic checks
// on its counter-evidence.
type VerifyResult struct {
	ClaimID          string       `json:"claim_id"`
	Model            string       `json:"model"`
	FallbackFrom     string       `json:"fallback_from,omitempty"`
	FallbackReason   string       `json:"fallback_reason,omitempty"`
	Status           string       `json:"status"`
	Error            string       `json:"error,omitempty"`
	OriginalVerdict  string       `json:"original_verdict,omitempty"`
	EffectiveVerdict string       `json:"effective_verdict,omitempty"`
	Flags            []string     `json:"flags,omitempty"`
	Reason           string       `json:"reason,omitempty"`
	Evidence         []Evidence   `json:"evidence,omitempty"`
	Checks           []QuoteCheck `json:"checks,omitempty"`
	Usage            TokenUsage   `json:"usage"`
	DurationMS       int64        `json:"duration_ms"`
	Repaired         bool         `json:"repaired,omitempty"`
}

// DedupGroup is one group of related claims produced by Stage 4 deduplication
// and normalized in code to guarantee an exact partition.
type DedupGroup struct {
	Title    string   `json:"title"`
	ClaimIDs []string `json:"claim_ids"`
	Scenario string   `json:"scenario"`
	Note     *string  `json:"note"`
	Severity string   `json:"severity,omitempty"`
	Restored bool     `json:"restored,omitempty"`
}

// DedupOutput is the strict JSON output of a Stage 4 dedup call.
type DedupOutput struct {
	Groups []DedupGroup `json:"groups"`
}

// BundleMeta holds provenance, staleness fingerprints, and aggregate usage.
type BundleMeta struct {
	ID              string            `json:"id"`
	CreatedAt       time.Time         `json:"created_at"`
	RepoSlug        string            `json:"repo_slug"`
	RepoRoot        string            `json:"repo_root"`
	BaseRef         string            `json:"base_ref,omitempty"`
	MergeBaseSHA    string            `json:"merge_base_sha,omitempty"`
	ScopeKnown      bool              `json:"scope_known"`
	HeadSHA         string            `json:"head_sha,omitempty"`
	Dirty           bool              `json:"dirty"`
	DirtyHash       string            `json:"dirty_hash,omitempty"`
	ManifestHash    string            `json:"manifest_hash"`
	Models          []string          `json:"models"`
	Fallback        string            `json:"fallback,omitempty"`
	CitedFileHashes map[string]string `json:"cited_file_hashes,omitempty"`
	Partial         bool              `json:"partial,omitempty"`
	DurationMS      int64             `json:"duration_ms"`
	TotalUsage      TokenUsage        `json:"total_usage"`
	// CheckpointErrors lists per-slice checkpoint writes that failed; those
	// slices survive only in this bundle.json, not in slices/.
	CheckpointErrors []string `json:"checkpoint_errors,omitempty"`
}

// Bundle is the complete persisted evidence bundle for a `wp scout` run.
type Bundle struct {
	Meta        BundleMeta    `json:"meta"`
	Manifest    Manifest      `json:"manifest"`
	Slices      []SliceResult `json:"slices"`
	Claims      []ClaimRecord `json:"claims"`
	Conflicts   []Conflict    `json:"conflicts,omitempty"`
	DedupGroups []DedupGroup  `json:"dedup_groups,omitempty"`
	DedupModel  string        `json:"dedup_model,omitempty"`
	DedupError  string        `json:"dedup_error,omitempty"`
}

// StaleFile describes one cited file whose content or state changed since the
// bundle was created.
type StaleFile struct {
	Path       string `json:"path"`
	BundleHash string `json:"bundle_hash"`
	Current    string `json:"current_hash,omitempty"`
	Status     string `json:"status"` // changed | missing | path_escape
}

// StaleQuote describes one previously verified citation that no longer verifies.
type StaleQuote struct {
	Source    string     `json:"source"`
	Check     QuoteCheck `json:"check"`
	WasStatus string     `json:"was_status"`
}

// StalenessReport is the result of re-checking a saved bundle against disk.
type StalenessReport struct {
	BundleID         string       `json:"bundle_id"`
	Stale            bool         `json:"stale"`
	HeadChanged      bool         `json:"head_changed"`
	BundleHeadSHA    string       `json:"bundle_head_sha,omitempty"`
	CurrentHeadSHA   string       `json:"current_head_sha,omitempty"`
	DirtyChanged     bool         `json:"dirty_changed"`
	BundleDirtyHash  string       `json:"bundle_dirty_hash,omitempty"`
	CurrentDirtyHash string       `json:"current_dirty_hash,omitempty"`
	WorktreeUnknown  bool         `json:"worktree_unknown,omitempty"`
	ChangedFiles     []StaleFile  `json:"changed_files,omitempty"`
	ReverifiedQuotes int          `json:"reverified_quotes"`
	BrokenQuotes     []StaleQuote `json:"broken_quotes,omitempty"`
}

// Strict JSON Schemas (every object lists all properties in required and sets
// additionalProperties: false, matching internal/core/schema_strict_test.go).

const LeafSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["verdict", "summary", "checked", "claims", "leads", "not_checked"],
  "properties": {
    "verdict": {
      "type": "string",
      "enum": ["CLEAN", "FINDING", "UNVERIFIED"]
    },
    "summary": {
      "type": "string"
    },
    "checked": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["path", "start_line", "end_line", "quote"],
        "properties": {
          "path": {"type": "string"},
          "start_line": {"type": "integer"},
          "end_line": {"type": "integer"},
          "quote": {"type": "string"}
        }
      }
    },
    "claims": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["statement", "severity", "scenario", "evidence"],
        "properties": {
          "statement": {"type": "string"},
          "severity": {
            "type": ["string", "null"],
            "enum": ["critical", "high", "medium", "low", "info", null]
          },
          "scenario": {
            "type": ["string", "null"]
          },
          "evidence": {
            "type": "array",
            "items": {
              "type": "object",
              "additionalProperties": false,
              "required": ["path", "start_line", "end_line", "quote"],
              "properties": {
                "path": {"type": "string"},
                "start_line": {"type": "integer"},
                "end_line": {"type": "integer"},
                "quote": {"type": "string"}
              }
            }
          }
        }
      }
    },
    "leads": {
      "type": "array",
      "items": {"type": "string"}
    },
    "not_checked": {
      "type": "array",
      "items": {"type": "string"}
    }
  }
}`

const VerifySchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["verdict", "reason", "evidence"],
  "properties": {
    "verdict": {
      "type": "string",
      "enum": ["CONFIRMED", "CONTESTED", "INCONCLUSIVE"]
    },
    "reason": {
      "type": "string"
    },
    "evidence": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["path", "start_line", "end_line", "quote"],
        "properties": {
          "path": {"type": "string"},
          "start_line": {"type": "integer"},
          "end_line": {"type": "integer"},
          "quote": {"type": "string"}
        }
      }
    }
  }
}`

const DedupSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["groups"],
  "properties": {
    "groups": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["title", "claim_ids", "scenario", "note"],
        "properties": {
          "title": {"type": "string"},
          "claim_ids": {
            "type": "array",
            "items": {"type": "string"}
          },
          "scenario": {"type": "string"},
          "note": {"type": ["string", "null"]}
        }
      }
    }
  }
}`

// Schemas returns all JSON schemas sent to scout workers, keyed by stage name.
func Schemas() map[string]string {
	return map[string]string{
		"leaf":   LeafSchemaJSON,
		"verify": VerifySchemaJSON,
		"dedup":  DedupSchemaJSON,
	}
}

// CompactSchema strips whitespace from a JSON schema string so it can be
// passed cleanly as a CLI argument.
func CompactSchema(raw string) string {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return raw
	}
	b, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return string(b)
}
