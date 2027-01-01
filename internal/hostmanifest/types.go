package hostmanifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	SchemaVersion uint32 = 1

	// DefaultBackgroundDevServer is the fleet-standard Linux command template
	// (SYSA-ADR1 Phase 1.1e) for launching detached background dev servers that
	// survive shell/tool exit without leaking arbitrary environment variables:
	//   --user                    run in the caller's systemd user manager
	//   -d                        detach immediately once started
	//   -E PATH                   pass only PATH (never secret env vars)
	//   --expand-environment=no   avoid systemd %/$ specifier expansion on args
	//   -- <cmd>                  command and arguments to execute
	DefaultBackgroundDevServer = "systemd-run --user -d -E PATH --expand-environment=no -- <cmd>"
	DefaultTargetCPUBaseline   = "x86-64-v2"

	SourceDoctor   = "sysadmin-doctor"
	SourceFallback = "wp-fallback"

	MaxRenderedBytes = 1200
	MaxDocumentBytes = 64 << 10

	maxRawDocumentBytes = 1 << 20

	maxMounts      = 32
	maxCacheDirs   = 32
	maxTools       = 128
	maxDetected    = 32
	maxPorts       = 64
	maxBrowserBins = 16
	maxGPUs        = 16
	maxEnvVarNames = 256
)

var (
	errEmptyDocument    = errors.New("hostmanifest: empty document")
	errDocumentTooLarge = errors.New("hostmanifest: document exceeds 1 MiB limit")
	errEmptyHostname    = errors.New("hostmanifest: empty hostname")
)

type Document struct {
	SchemaVersion uint32   `json:"schema_version"`
	Tool          string   `json:"tool"`
	Version       string   `json:"version"`
	CollectedAt   uint64   `json:"collected_at"`
	Redacted      bool     `json:"redacted"`
	HostManifest  Manifest `json:"host_manifest"`
}

type Manifest struct {
	Hostname    string                    `json:"hostname"`
	Role        string                    `json:"role"`
	Tier        string                    `json:"tier"`
	OS          OSInfo                    `json:"os"`
	Hardware    HardwareInfo              `json:"hardware"`
	Mounts      []MountCapability         `json:"mounts"`
	CacheDirs   []CacheDirInfo            `json:"cache_dirs"`
	Tools       map[string]ToolCapability `json:"tools"`
	Services    ServiceCapabilities       `json:"services"`
	Browser     BrowserCapability         `json:"browser"`
	Conventions HostConventions           `json:"conventions"`
	EnvVarNames []string                  `json:"env_var_names"`
}

type OSInfo struct {
	Name           string `json:"name"`
	Version        string `json:"version"`
	ID             string `json:"id"`
	Kernel         string `json:"kernel"`
	IsTrueNAS      bool   `json:"is_truenas"`
	Virtualization string `json:"virtualization"`
}

type HardwareInfo struct {
	Arch              string   `json:"arch"`
	CPUModel          string   `json:"cpu_model"`
	CPUCores          int      `json:"cpu_cores"`
	X86_64Level       *string  `json:"x86_64_level"`
	MemTotalBytes     uint64   `json:"mem_total_bytes"`
	MemAvailableBytes uint64   `json:"mem_available_bytes"`
	SwapTotalBytes    uint64   `json:"swap_total_bytes"`
	SwapFreeBytes     uint64   `json:"swap_free_bytes"`
	GPUs              []string `json:"gpus"`
}

type MountCapability struct {
	Path              string   `json:"path"`
	FSType            string   `json:"fstype"`
	Options           []string `json:"options"`
	TotalBytes        uint64   `json:"total_bytes"`
	AvailBytes        uint64   `json:"avail_bytes"`
	UsedPercent       float64  `json:"used_percent"`
	InodesTotal       uint64   `json:"inodes_total"`
	InodesAvail       uint64   `json:"inodes_avail"`
	InodesUsedPercent float64  `json:"inodes_used_percent"`
	FastStorage       bool     `json:"fast_storage"`
	ReflinkCapable    bool     `json:"reflink_capable"`
}

type CacheDirInfo struct {
	Name         string `json:"name"`
	Path         string `json:"path"`
	ResolvedPath string `json:"resolved_path,omitempty"`
	Exists       bool   `json:"exists"`
}

type ToolCapability struct {
	Available       bool   `json:"available"`
	Path            string `json:"path,omitempty"`
	OnNonIntSSHPath bool   `json:"on_nonint_ssh_path"`
}

type ServiceCapabilities struct {
	DockerSocket        bool     `json:"docker_socket"`
	TmuxServer          bool     `json:"tmux_server"`
	SystemdUser         bool     `json:"systemd_user"`
	ListeningLocalPorts []uint16 `json:"listening_local_ports"`
	Detected            []string `json:"detected"`
}

type BrowserCapability struct {
	Healthy        bool            `json:"healthy"`
	DevShmBytes    *uint64         `json:"dev_shm_bytes,omitempty"`
	PortalOverride bool            `json:"portal_override"`
	Binaries       []BrowserBinary `json:"binaries"`
}

type BrowserBinary struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type HostConventions struct {
	BackgroundDevServer string `json:"background_dev_server"`
	TargetCPUBaseline   string `json:"target_cpu_baseline"`
}

// ParseDocument validates, decodes, and sanitizes a JSON document produced by
// sysadmin-doctor --manifest --json.
func ParseDocument(raw []byte) (*Document, error) {
	if len(raw) > maxRawDocumentBytes {
		return nil, errDocumentTooLarge
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errEmptyDocument
	}

	var doc Document
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("hostmanifest: decode json: %w", err)
	}
	if doc.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("hostmanifest: unsupported schema_version %d (want %d)", doc.SchemaVersion, SchemaVersion)
	}

	doc.Sanitize()
	if doc.HostManifest.Hostname == "" {
		return nil, errEmptyHostname
	}
	return &doc, nil
}

// Sanitize enforces security and size invariants in place:
//   - strips control chars (< 0x20, 0x7f, \r, \n) and trims/collapses whitespace on all string fields
//   - keeps only valid POSIX env var names matching ^[A-Za-z_][A-Za-z0-9_]*$ (never values)
//   - drops ntfs, ntfs3, and fuseblk mounts
//   - sorts, deduplicates, and caps bounded slices and maps
func (d *Document) Sanitize() {
	if d == nil {
		return
	}

	d.Tool = sanitizeString(d.Tool)
	d.Version = sanitizeString(d.Version)

	m := &d.HostManifest
	m.Hostname = sanitizeString(m.Hostname)
	m.Role = sanitizeString(m.Role)
	m.Tier = sanitizeString(m.Tier)

	m.OS.Name = sanitizeString(m.OS.Name)
	m.OS.Version = sanitizeString(m.OS.Version)
	m.OS.ID = sanitizeString(m.OS.ID)
	m.OS.Kernel = sanitizeString(m.OS.Kernel)
	m.OS.Virtualization = sanitizeString(m.OS.Virtualization)

	m.Hardware.Arch = sanitizeString(m.Hardware.Arch)
	m.Hardware.CPUModel = sanitizeString(m.Hardware.CPUModel)
	if m.Hardware.CPUCores < 0 {
		m.Hardware.CPUCores = 0
	}
	if m.Hardware.X86_64Level != nil {
		lvl := sanitizeString(*m.Hardware.X86_64Level)
		if lvl == "" {
			m.Hardware.X86_64Level = nil
		} else {
			m.Hardware.X86_64Level = &lvl
		}
	}
	m.Hardware.GPUs = sanitizeSortedUniqueStrings(m.Hardware.GPUs, maxGPUs)

	if len(m.Mounts) > 0 {
		kept := make([]MountCapability, 0, min(len(m.Mounts), maxMounts))
		for _, mt := range m.Mounts {
			mt.Path = sanitizeString(mt.Path)
			mt.FSType = sanitizeString(mt.FSType)
			if mt.Path == "" || isExcludedFSType(mt.FSType) {
				continue
			}
			opts := make([]string, 0, len(mt.Options))
			for _, o := range mt.Options {
				if so := sanitizeString(o); so != "" {
					opts = append(opts, so)
				}
			}
			if len(opts) == 0 {
				mt.Options = nil
			} else {
				mt.Options = opts
			}
			kept = append(kept, mt)
		}
		if len(kept) > maxMounts {
			sort.SliceStable(kept, func(i, j int) bool {
				return mountPriority(kept[i]) < mountPriority(kept[j])
			})
			kept = kept[:maxMounts]
		}
		if len(kept) == 0 {
			m.Mounts = nil
		} else {
			m.Mounts = kept
		}
	}

	if len(m.CacheDirs) > 0 {
		kept := make([]CacheDirInfo, 0, min(len(m.CacheDirs), maxCacheDirs))
		for _, cd := range m.CacheDirs {
			cd.Name = sanitizeString(cd.Name)
			cd.Path = sanitizeString(cd.Path)
			cd.ResolvedPath = sanitizeString(cd.ResolvedPath)
			if cd.Path == "" {
				continue
			}
			kept = append(kept, cd)
			if len(kept) == maxCacheDirs {
				break
			}
		}
		if len(kept) == 0 {
			m.CacheDirs = nil
		} else {
			m.CacheDirs = kept
		}
	}

	if len(m.Tools) > 0 {
		cleaned := make(map[string]ToolCapability, min(len(m.Tools), maxTools))
		for k, v := range m.Tools {
			sk := sanitizeString(k)
			if sk == "" {
				continue
			}
			v.Path = sanitizeString(v.Path)
			if existing, exists := cleaned[sk]; exists {
				if existing.Available && !v.Available {
					continue
				}
				if existing.Available == v.Available && existing.Path != "" && v.Path == "" {
					continue
				}
			}
			cleaned[sk] = v
		}
		if len(cleaned) > maxTools {
			keys := make([]string, 0, len(cleaned))
			for k := range cleaned {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			capped := make(map[string]ToolCapability, maxTools)
			for _, k := range keys[:maxTools] {
				capped[k] = cleaned[k]
			}
			cleaned = capped
		}
		if len(cleaned) == 0 {
			m.Tools = nil
		} else {
			m.Tools = cleaned
		}
	}

	m.Services.Detected = sanitizeSortedUniqueStrings(m.Services.Detected, maxDetected)
	m.Services.ListeningLocalPorts = sortUniquePorts(m.Services.ListeningLocalPorts, maxPorts)
	m.Browser.Binaries = sanitizeBrowserBinaries(m.Browser.Binaries, maxBrowserBins)

	m.Conventions.BackgroundDevServer = sanitizeString(m.Conventions.BackgroundDevServer)
	m.Conventions.TargetCPUBaseline = sanitizeString(m.Conventions.TargetCPUBaseline)

	m.EnvVarNames = sanitizeEnvVarNames(m.EnvVarNames, maxEnvVarNames)
}

func (d *Document) clone() *Document {
	if d == nil {
		return nil
	}
	cp := *d
	m := &cp.HostManifest

	if m.Hardware.X86_64Level != nil {
		v := *m.Hardware.X86_64Level
		m.Hardware.X86_64Level = &v
	}
	if m.Hardware.GPUs != nil {
		m.Hardware.GPUs = append([]string(nil), m.Hardware.GPUs...)
	}
	if m.Mounts != nil {
		mounts := make([]MountCapability, len(m.Mounts))
		for i, mt := range m.Mounts {
			if mt.Options != nil {
				mt.Options = append([]string(nil), mt.Options...)
			}
			mounts[i] = mt
		}
		m.Mounts = mounts
	}
	if m.CacheDirs != nil {
		m.CacheDirs = append([]CacheDirInfo(nil), m.CacheDirs...)
	}
	if m.Tools != nil {
		tools := make(map[string]ToolCapability, len(m.Tools))
		for k, v := range m.Tools {
			tools[k] = v
		}
		m.Tools = tools
	}
	if m.Services.ListeningLocalPorts != nil {
		m.Services.ListeningLocalPorts = append([]uint16(nil), m.Services.ListeningLocalPorts...)
	}
	if m.Services.Detected != nil {
		m.Services.Detected = append([]string(nil), m.Services.Detected...)
	}
	if m.Browser.DevShmBytes != nil {
		v := *m.Browser.DevShmBytes
		m.Browser.DevShmBytes = &v
	}
	if m.Browser.Binaries != nil {
		m.Browser.Binaries = append([]BrowserBinary(nil), m.Browser.Binaries...)
	}
	if m.EnvVarNames != nil {
		m.EnvVarNames = append([]string(nil), m.EnvVarNames...)
	}
	return &cp
}

func isExcludedFSType(fs string) bool {
	switch strings.ToLower(strings.TrimSpace(fs)) {
	case "ntfs", "ntfs3", "fuseblk":
		return true
	default:
		return false
	}
}

func mountPriority(m MountCapability) int {
	switch {
	case m.FastStorage:
		return 0
	case m.Path == "/":
		return 1
	default:
		return 2
	}
}

// sanitizeString strips control characters (< 0x20, 0x7f) — turning ASCII
// whitespace control characters into spaces so adjacent lines do not merge —
// and trims/collapses all whitespace runs.
func sanitizeString(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	inSpace := true
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if r == utf8.RuneError && size == 1 {
			continue
		}
		if r < 0x20 || r == 0x7f {
			if r == '\r' || r == '\n' || r == '\t' || r == '\v' || r == '\f' {
				if !inSpace {
					b.WriteByte(' ')
					inSpace = true
				}
			}
			continue
		}
		if unicode.IsSpace(r) {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		b.WriteRune(r)
		inSpace = false
	}
	res := b.String()
	return strings.TrimSuffix(res, " ")
}

func sanitizeSortedUniqueStrings(in []string, limit int) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if ss := sanitizeString(s); ss != "" {
			out = append(out, ss)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	n := 0
	for _, s := range out {
		if n > 0 && out[n-1] == s {
			continue
		}
		out[n] = s
		n++
	}
	out = out[:n]
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func sortUniquePorts(in []uint16, limit int) []uint16 {
	if len(in) == 0 {
		return nil
	}
	out := append([]uint16(nil), in...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	n := 0
	for _, p := range out {
		if n > 0 && out[n-1] == p {
			continue
		}
		out[n] = p
		n++
	}
	out = out[:n]
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func sanitizeBrowserBinaries(in []BrowserBinary, limit int) []BrowserBinary {
	if len(in) == 0 {
		return nil
	}
	out := make([]BrowserBinary, 0, len(in))
	for _, bb := range in {
		bb.Name = sanitizeString(bb.Name)
		bb.Path = sanitizeString(bb.Path)
		if bb.Name == "" && bb.Path == "" {
			continue
		}
		out = append(out, bb)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Path < out[j].Path
	})
	n := 0
	for _, bb := range out {
		if n > 0 && out[n-1] == bb {
			continue
		}
		out[n] = bb
		n++
	}
	out = out[:n]
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func sanitizeEnvVarNames(in []string, limit int) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, name := range in {
		if isValidEnvVarName(name) {
			out = append(out, name)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	n := 0
	for _, name := range out {
		if n > 0 && out[n-1] == name {
			continue
		}
		out[n] = name
		n++
	}
	out = out[:n]
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func isValidEnvVarName(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter {
				return false
			}
		} else if !isLetter && !isDigit {
			return false
		}
	}
	return true
}
