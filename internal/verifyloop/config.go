// Package verifyloop implements the adapter-agnostic, local-first autonomous
// verification, audit, and UAT loop engine (WP-3100, WP-3121, WP-3126).
package verifyloop

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	DefaultHardTimeout        = 45 * time.Minute // egregious-stall backstop
	DefaultStepTimeout        = 35 * time.Minute // per-attempt default
	DefaultStallProbeIdle     = 10 * time.Minute
	DefaultLongRunProbe       = 15 * time.Minute
	DefaultStallProbeInterval = 5 * time.Minute
	DefaultForceLLMStallAfter = 25 * time.Minute
	DefaultDashboardPort      = 21580
	DefaultDashboardHost      = "127.0.0.1"
	DefaultMaxStageRetries    = 2
	DefaultMaxOuterPasses     = 3
)

// ModelSpec defines an LLM runner role with free/local and opt-in paid fallback chains.
type ModelSpec struct {
	Runner        string   `json:"runner"`
	Model         string   `json:"model"`
	FreeFallbacks []string `json:"freeFallbacks,omitempty"`
	PaidFallbacks []string `json:"paidFallbacks,omitempty"`
	Label         string   `json:"label,omitempty"`
}

// DefaultModels returns a fresh copy of the default zero-frontier-quota model specs.
func DefaultModels() map[string]ModelSpec {
	return map[string]ModelSpec{
		"investigator": {
			Runner: "opencode",
			Model:  "basalt-eshu/qwen4-35b-a3b-abliterated",
			Label:  "Qwen4 35B-A3B (Basalt eshu)",
		},
		"reviewer": {
			Runner: "opencode",
			Model:  "basalt-eshu/qwen4-35b-a3b-abliterated",
			Label:  "Qwen4 35B-A3B Adversarial Reviewer (Basalt eshu)",
		},
		"crossVerifier": {
			Runner:        "opencode",
			Model:         "opencode/deepseek-v4.1-flash-free",
			FreeFallbacks: []string{"opencode/muse-ember-1.1-free"},
			PaidFallbacks: []string{
				"opencode-go/deepseek-v4.1-flash",
				"opencode-go/muse-ember-1.1",
			},
			Label: "DeepSeek V4.1 Flash 1214 Free (Cross-Family Verifier)",
		},
		"stallInvestigator": {
			Runner:        "opencode",
			Model:         "opencode/deepseek-v4.1-flash-free",
			FreeFallbacks: []string{"basalt-eshu/qwen4-35b-a3b-abliterated"},
			Label:         "Stall Investigator (Free/Local)",
		},
	}
}

// Timeouts holds all worker and stall-investigator timeout thresholds.
type Timeouts struct {
	HardTimeout        time.Duration
	StepTimeout        time.Duration
	StallProbeIdle     time.Duration
	LongRunProbe       time.Duration
	StallProbeInterval time.Duration
	ForceLLMStallAfter time.Duration
}

// AdapterOpts holds adapter-scoped CLI and runtime options.
type AdapterOpts struct {
	Repos          []string       `json:"repos,omitempty"`
	Project        string         `json:"project,omitempty"`
	AllRepos       bool           `json:"allRepos,omitempty"`
	NoFetch        bool           `json:"noFetch,omitempty"`
	Deep           bool           `json:"deep,omitempty"`
	Fresh          bool           `json:"fresh,omitempty"`
	IncludeCwdRepo *bool          `json:"-"`
	ExtraRepoDirs  []string       `json:"-"`
	Extra          map[string]any `json:"extra,omitempty"`
}

// Config is the resolved immutable-style configuration for a verify-loop run.
type Config struct {
	Adapter               string
	AdapterOpts           AdapterOpts
	StateDir              string
	RubricExtensionsFile  string
	WorkspaceAccess       string
	HostHome              string
	ProjectsRoot          string
	OpenCodeBin           string
	WPBin                 string
	DockerBin             string
	DockerImage           string
	DockerMemory          string
	DockerCPUs            string
	SandboxMode           string
	NetworkMode           string // "" = per-model default (bridge for cloud, host for local basalt-*)
	LocalModelNetworkMode string
	AllowUnsafeHost       bool
	AllowGoFallback       bool
	DryRun                bool
	Limit                 int
	Concurrency           int
	DashboardPort         int
	DashboardHost         string
	MaxStageRetries       int
	MaxOuterPasses        int
	Timeouts              Timeouts
	Models                map[string]ModelSpec

	// Test/runtime hooks (not persisted).
	Env        []string
	HTTPClient *http.Client
}

// ConfigOptions provides optional overrides to BuildConfig.
type ConfigOptions struct {
	Adapter               string
	AdapterOpts           AdapterOpts
	StateDir              string
	StateDirSlug          string
	RubricExtensionsFile  string
	WorkspaceAccess       string
	HostHome              string
	ProjectsRoot          string
	OpenCodeBin           string
	WPBin                 string
	DockerBin             string
	DockerImage           string
	DockerMemory          string
	DockerCPUs            string
	SandboxMode           string
	NetworkMode           string
	LocalModelNetworkMode string
	AllowUnsafeHost       bool
	AllowGoFallback       bool
	DryRun                *bool
	Limit                 int
	Concurrency           int
	DashboardPort         int
	DashboardHost         string
	MaxStageRetries       *int
	MaxOuterPasses        *int
	Timeouts              Timeouts
	Models                map[string]ModelSpec
	Env                   []string
	HTTPClient            *http.Client
}

// ResolveBin returns the first existing fallback path, or name if none exist.
func ResolveBin(name string, fallbacks []string) string {
	for _, cand := range fallbacks {
		if cand == "" {
			continue
		}
		if _, err := os.Stat(cand); err == nil { // #nosec G703 -- trusted binary lookup paths
			return cand
		}
	}
	return name
}

// DefaultStateDir computes the default persistent state directory for an adapter
// and optional adapter-computed scope slug.
func DefaultStateDir(hostHome, adapterName, slug string) string {
	base := filepath.Join(hostHome, ".cache", "wp-verify-loop", adapterName)
	if slug != "" {
		return filepath.Join(base, slug)
	}
	return base
}

// BuildConfig builds a Config by merging defaults with opts.
func BuildConfig(opts ConfigOptions) Config {
	hostHome := opts.HostHome
	if hostHome == "" {
		if h, err := os.UserHomeDir(); err == nil && h != "" {
			hostHome = h
		} else {
			hostHome = os.TempDir()
		}
	}
	adapterName := opts.Adapter
	if adapterName == "" {
		adapterName = "waypoint-requests"
	}
	stateDir := opts.StateDir
	if stateDir == "" {
		stateDir = DefaultStateDir(hostHome, adapterName, opts.StateDirSlug)
	}
	rubricFile := opts.RubricExtensionsFile
	if rubricFile == "" {
		rubricFile = filepath.Join(stateDir, "rubric-extensions.md")
	}
	wsAccess := opts.WorkspaceAccess
	if wsAccess == "" {
		wsAccess = WorkspaceAccessRO
	}
	projectsRoot := opts.ProjectsRoot
	if projectsRoot == "" {
		projectsRoot = "/projects"
	}
	opencodeBin := opts.OpenCodeBin
	if opencodeBin == "" {
		opencodeBin = ResolveBin("opencode", []string{
			filepath.Join(hostHome, ".bun", "bin", "opencode"),
			filepath.Join(hostHome, ".local", "bin", "opencode"),
			"/usr/local/bin/opencode",
		})
	}
	wpBin := opts.WPBin
	if wpBin == "" {
		wpBin = ResolveBin("wp", []string{
			filepath.Join(hostHome, ".local", "bin", "wp"),
			"/usr/local/bin/wp",
		})
	}
	dockerBin := opts.DockerBin
	if dockerBin == "" {
		dockerBin = "docker"
	}
	dockerMem := opts.DockerMemory
	if dockerMem == "" {
		dockerMem = "4g"
	}
	dockerCPUs := opts.DockerCPUs
	if dockerCPUs == "" {
		dockerCPUs = "2"
	}
	sandboxMode := opts.SandboxMode
	if sandboxMode == "" {
		sandboxMode = SandboxModeDocker
	}
	localNet := opts.LocalModelNetworkMode
	if localNet == "" {
		localNet = "host"
	}
	dryRun := true
	if opts.DryRun != nil {
		dryRun = *opts.DryRun
	}
	limit := opts.Limit
	if limit < 0 {
		limit = 0
	}
	concurrency := opts.Concurrency
	if concurrency <= 0 {
		concurrency = 1
	} else if concurrency > 8 {
		concurrency = 8
	}
	dashPort := opts.DashboardPort
	if dashPort <= 0 {
		dashPort = DefaultDashboardPort
	}
	dashHost := opts.DashboardHost
	if dashHost == "" {
		dashHost = DefaultDashboardHost
	}
	maxRetries := DefaultMaxStageRetries
	if opts.MaxStageRetries != nil {
		maxRetries = *opts.MaxStageRetries
	}
	maxOuter := DefaultMaxOuterPasses
	if opts.MaxOuterPasses != nil {
		maxOuter = *opts.MaxOuterPasses
	}

	to := opts.Timeouts
	if to.HardTimeout <= 0 {
		to.HardTimeout = DefaultHardTimeout
	}
	if to.StepTimeout <= 0 {
		to.StepTimeout = DefaultStepTimeout
	}
	if to.StallProbeIdle <= 0 {
		to.StallProbeIdle = DefaultStallProbeIdle
	}
	if to.LongRunProbe <= 0 {
		to.LongRunProbe = DefaultLongRunProbe
	}
	if to.StallProbeInterval <= 0 {
		to.StallProbeInterval = DefaultStallProbeInterval
	}
	if to.ForceLLMStallAfter <= 0 {
		to.ForceLLMStallAfter = DefaultForceLLMStallAfter
	}

	models := DefaultModels()
	for role, override := range opts.Models {
		base, exists := models[role]
		if !exists {
			models[role] = cloneModelSpec(override)
			continue
		}
		if override.Runner != "" {
			base.Runner = override.Runner
		}
		if override.Model != "" {
			base.Model = override.Model
		}
		if override.FreeFallbacks != nil {
			base.FreeFallbacks = slices.Clone(override.FreeFallbacks)
		}
		if override.PaidFallbacks != nil {
			base.PaidFallbacks = slices.Clone(override.PaidFallbacks)
		}
		if override.Label != "" {
			base.Label = override.Label
		}
		models[role] = base
	}

	return Config{
		Adapter:               adapterName,
		AdapterOpts:           opts.AdapterOpts,
		StateDir:              stateDir,
		RubricExtensionsFile:  rubricFile,
		WorkspaceAccess:       wsAccess,
		HostHome:              hostHome,
		ProjectsRoot:          projectsRoot,
		OpenCodeBin:           opencodeBin,
		WPBin:                 wpBin,
		DockerBin:             dockerBin,
		DockerImage:           opts.DockerImage,
		DockerMemory:          dockerMem,
		DockerCPUs:            dockerCPUs,
		SandboxMode:           sandboxMode,
		NetworkMode:           opts.NetworkMode,
		LocalModelNetworkMode: localNet,
		AllowUnsafeHost:       opts.AllowUnsafeHost,
		AllowGoFallback:       opts.AllowGoFallback,
		DryRun:                dryRun,
		Limit:                 limit,
		Concurrency:           concurrency,
		DashboardPort:         dashPort,
		DashboardHost:         dashHost,
		MaxStageRetries:       maxRetries,
		MaxOuterPasses:        maxOuter,
		Timeouts:              to,
		Models:                models,
		Env:                   opts.Env,
		HTTPClient:            opts.HTTPClient,
	}
}

func cloneModelSpec(m ModelSpec) ModelSpec {
	return ModelSpec{
		Runner:        m.Runner,
		Model:         m.Model,
		FreeFallbacks: slices.Clone(m.FreeFallbacks),
		PaidFallbacks: slices.Clone(m.PaidFallbacks),
		Label:         m.Label,
	}
}
