package hostmanifest

import (
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	maxRenderedMounts      = 4
	maxRenderedCaches      = 8
	maxRenderedGPUs        = 2
	maxRenderedServices    = 8
	maxRenderedBrowserBins = 4
	diskWarnPercent        = 85.0
)

// Render formats doc as a token-efficient Markdown bullet block hard-capped at
// MaxRenderedBytes. It never mutates doc and never emits EnvVarNames or any
// environment variable value. Priority-aware budgeting preserves Host,
// Compute, Storage, Services, Browser, and Background dev servers ahead of
// long Tools/Caches lists so critical conventions are never tail-truncated.
func Render(doc *Document, homeDir string) string {
	if doc == nil {
		return ""
	}
	d := doc.clone()
	d.Sanitize()

	m := &d.HostManifest
	if m.Hostname == "" {
		return ""
	}

	header := "Host capabilities (auto-generated, fallback):"
	if d.Tool == SourceDoctor {
		header = "Host capabilities (auto-generated via sysadmin-doctor):"
	}

	hostLine := renderHostLine(m)
	computeLine := renderComputeLine(m)
	storageLine := renderStorageLine(m)
	cacheLine := renderCacheLine(m, homeDir)
	toolLine := renderToolsLine(d.Tool, m)
	svcLine := renderServicesLine(m)
	browserLine := renderBrowserLine(d.Tool, m)
	bgLine := renderBackgroundLine(m)

	// Compute the bytes required by the core lines (everything except Caches
	// and Tools) so verbose tool/cache lists are trimmed first to fit within
	// MaxRenderedBytes rather than cutting off Services/Browser/Background.
	coreLen := len(header)
	for _, l := range []string{hostLine, computeLine, storageLine, svcLine, browserLine, bgLine} {
		if l != "" {
			coreLen += 1 + len(l)
		}
	}

	rem := MaxRenderedBytes - coreLen
	if rem < 0 {
		rem = 0
	}
	fitOptional := func(line string, budget int) string {
		if line == "" || budget <= 0 {
			return ""
		}
		if len(line)+1 <= budget {
			return line
		}
		const minUseful = 24
		if budget-1 < minUseful {
			return ""
		}
		return truncateUTF8(line, budget-1)
	}

	// Give Caches up to half of remaining space (or all if Tools is empty),
	// then give Tools whatever remains.
	if cacheLine != "" && toolLine != "" {
		if len(cacheLine)+1+len(toolLine)+1 > rem {
			cacheBudget := rem / 2
			if len(cacheLine)+1 < cacheBudget {
				cacheBudget = len(cacheLine) + 1
			}
			cacheLine = fitOptional(cacheLine, cacheBudget)
			if cacheLine != "" {
				rem -= len(cacheLine) + 1
			}
			toolLine = fitOptional(toolLine, rem)
		}
	} else if cacheLine != "" {
		cacheLine = fitOptional(cacheLine, rem)
	} else if toolLine != "" {
		toolLine = fitOptional(toolLine, rem)
	}

	lines := make([]string, 0, 9)
	lines = append(lines, header)
	for _, l := range []string{hostLine, computeLine, storageLine, cacheLine, toolLine, svcLine, browserLine, bgLine} {
		if l != "" {
			lines = append(lines, l)
		}
	}

	return truncateUTF8(strings.Join(lines, "\n"), MaxRenderedBytes)
}

func renderHostLine(m *Manifest) string {
	var meta []string
	role := knownValue(m.Role)
	tier := knownValue(m.Tier)
	switch {
	case role != "" && tier != "" && !strings.EqualFold(role, tier):
		meta = append(meta, role+"/"+tier)
	case role != "":
		meta = append(meta, role)
	case tier != "":
		meta = append(meta, tier)
	}

	osLabel := m.OS.ID
	if osLabel == "" {
		osLabel = m.OS.Name
	}
	osArch := osLabel
	switch {
	case osArch != "" && m.Hardware.Arch != "":
		osArch += "/" + m.Hardware.Arch
	case m.Hardware.Arch != "":
		osArch = m.Hardware.Arch
	}
	if osArch != "" && m.OS.Virtualization != "" {
		osArch += " " + m.OS.Virtualization
	}
	if osArch != "" {
		meta = append(meta, osArch)
	}
	if m.OS.Name != "" && !strings.EqualFold(m.OS.Name, osLabel) {
		distro := m.OS.Name
		if m.OS.Version != "" && !strings.Contains(distro, m.OS.Version) {
			distro += " " + m.OS.Version
		}
		meta = append(meta, distro)
	} else if m.OS.Name != "" && m.OS.Version != "" && !strings.Contains(m.OS.Name, m.OS.Version) {
		meta = append(meta, m.OS.Name+" "+m.OS.Version)
	}
	if m.OS.IsTrueNAS {
		meta = append(meta, "TrueNAS")
	}

	if len(meta) == 0 {
		return "- Host: " + m.Hostname
	}
	return fmt.Sprintf("- Host: %s (%s)", m.Hostname, strings.Join(meta, ", "))
}

func renderComputeLine(m *Manifest) string {
	hw := &m.Hardware
	var parts []string

	if hw.CPUCores > 0 {
		cpu := fmt.Sprintf("%d vCPU", hw.CPUCores)
		var cpuMeta []string
		if hw.X86_64Level != nil && *hw.X86_64Level != "" {
			cpuMeta = append(cpuMeta, *hw.X86_64Level)
		}
		if m.Conventions.TargetCPUBaseline != "" {
			cpuMeta = append(cpuMeta, "build target: "+m.Conventions.TargetCPUBaseline)
		}
		if len(cpuMeta) > 0 {
			cpu += " (" + strings.Join(cpuMeta, ", ") + ")"
		}
		parts = append(parts, cpu)
	}
	if hw.MemTotalBytes > 0 {
		if hw.MemAvailableBytes > 0 {
			parts = append(parts, fmt.Sprintf("%s RAM (%s avail)", formatBytes(hw.MemTotalBytes), formatBytes(hw.MemAvailableBytes)))
		} else {
			parts = append(parts, fmt.Sprintf("%s RAM", formatBytes(hw.MemTotalBytes)))
		}
	}
	if len(hw.GPUs) > 0 {
		if len(hw.GPUs) > maxRenderedGPUs {
			parts = append(parts, fmt.Sprintf("GPU: %s (+%d more)", strings.Join(hw.GPUs[:maxRenderedGPUs], ", "), len(hw.GPUs)-maxRenderedGPUs))
		} else {
			parts = append(parts, "GPU: "+strings.Join(hw.GPUs, ", "))
		}
	}

	if len(parts) == 0 {
		return ""
	}
	return "- Compute: " + strings.Join(parts, ", ")
}

func renderStorageLine(m *Manifest) string {
	if len(m.Mounts) == 0 {
		return ""
	}
	mounts := append([]MountCapability(nil), m.Mounts...)
	sort.SliceStable(mounts, func(i, j int) bool {
		return mountPriority(mounts[i]) < mountPriority(mounts[j])
	})
	if len(mounts) > maxRenderedMounts {
		mounts = mounts[:maxRenderedMounts]
	}

	items := make([]string, 0, len(mounts))
	for _, mt := range mounts {
		var details []string
		if mt.FSType != "" {
			details = append(details, mt.FSType)
		}
		if mt.ReflinkCapable {
			details = append(details, "reflink")
		}
		if mt.TotalBytes > 0 {
			details = append(details, fmt.Sprintf("%s free / %s", formatBytes(mt.AvailBytes), formatBytes(mt.TotalBytes)))
		}
		if mt.UsedPercent >= diskWarnPercent {
			details = append(details, fmt.Sprintf("WARN %.0f%% used", mt.UsedPercent))
		}
		if mt.InodesUsedPercent >= diskWarnPercent {
			details = append(details, fmt.Sprintf("WARN %.0f%% inodes", mt.InodesUsedPercent))
		}
		if len(details) > 0 {
			items = append(items, fmt.Sprintf("%s (%s)", mt.Path, strings.Join(details, ", ")))
		} else {
			items = append(items, mt.Path)
		}
	}
	return "- Storage: " + strings.Join(items, "; ")
}

func renderCacheLine(m *Manifest, homeDir string) string {
	if len(m.CacheDirs) == 0 {
		return ""
	}
	seenTargets := make(map[string]bool, len(m.CacheDirs))
	items := make([]string, 0, maxRenderedCaches)
	for _, cd := range m.CacheDirs {
		if !cd.Exists {
			continue
		}
		target := cd.Path
		if cd.ResolvedPath != "" {
			target = cd.ResolvedPath
		}
		if seenTargets[cd.Path] || seenTargets[target] {
			continue
		}
		seenTargets[cd.Path] = true
		seenTargets[target] = true

		entry := shortenHome(cd.Path, homeDir)
		if cd.ResolvedPath != "" && cd.ResolvedPath != cd.Path {
			// Summarize symlinks by their kernel-reported mount point rather
			// than emitting arbitrary symlink target paths verbatim, preventing
			// prompt injection via user-writable ~/.cache/* symlinks.
			if mp := cacheMountPoint(cd.ResolvedPath, m.Mounts); mp != "" {
				cleanPath := filepath.ToSlash(filepath.Clean(cd.Path))
				if cleanPath != mp && !strings.HasPrefix(cleanPath, mp+"/") {
					entry += " (on " + mp + ")"
				}
			}
		}
		items = append(items, entry)
		if len(items) == maxRenderedCaches {
			break
		}
	}
	if len(items) == 0 {
		return ""
	}
	return "- Caches: " + strings.Join(items, ", ")
}

func cacheMountPoint(resolvedPath string, mounts []MountCapability) string {
	clean := filepath.ToSlash(filepath.Clean(resolvedPath))
	best := ""
	for _, mt := range mounts {
		mp := filepath.ToSlash(filepath.Clean(mt.Path))
		if mp == "" || mp == "/" || mp == "." {
			continue
		}
		if clean == mp || strings.HasPrefix(clean, mp+"/") {
			if len(mp) > len(best) {
				best = mp
			}
		}
	}
	return best
}

func renderToolsLine(toolSource string, m *Manifest) string {
	if len(m.Tools) == 0 {
		return ""
	}
	var avail []string
	var missingSSH []string
	for name, cap := range m.Tools {
		if !cap.Available {
			continue
		}
		avail = append(avail, name)
		if toolSource == SourceDoctor && !cap.OnNonIntSSHPath {
			missingSSH = append(missingSSH, name)
		}
	}
	if len(avail) == 0 {
		return ""
	}
	sort.Strings(avail)
	line := "- Tools: " + strings.Join(avail, ", ")
	if len(missingSSH) > 0 {
		sort.Strings(missingSSH)
		line += "; not on non-int SSH PATH: " + strings.Join(missingSSH, ", ")
	}
	return line
}

func renderServicesLine(m *Manifest) string {
	var flags []string
	if m.Services.DockerSocket {
		flags = append(flags, "docker-socket")
	}
	if m.Services.SystemdUser {
		flags = append(flags, "systemd-user")
	}
	if m.Services.TmuxServer {
		flags = append(flags, "tmux")
	}

	var parts []string
	if len(flags) > 0 {
		parts = append(parts, strings.Join(flags, ", "))
	}
	if len(m.Services.Detected) > 0 {
		if len(m.Services.Detected) > maxRenderedServices {
			parts = append(parts, fmt.Sprintf("detected: %s (+%d more)", strings.Join(m.Services.Detected[:maxRenderedServices], ", "), len(m.Services.Detected)-maxRenderedServices))
		} else {
			parts = append(parts, "detected: "+strings.Join(m.Services.Detected, ", "))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "- Services: " + strings.Join(parts, "; ")
}

func renderBrowserLine(toolSource string, m *Manifest) string {
	b := &m.Browser
	if toolSource != SourceDoctor && !b.Healthy && len(b.Binaries) == 0 && b.DevShmBytes == nil {
		return ""
	}
	status := "unhealthy"
	if b.Healthy {
		status = "healthy"
	}

	var details []string
	if len(b.Binaries) > 0 {
		seen := make(map[string]bool, len(b.Binaries))
		names := make([]string, 0, len(b.Binaries))
		for _, bb := range b.Binaries {
			name := bb.Name
			if name == "" {
				name = filepath.Base(bb.Path)
			}
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			names = append(names, name)
		}
		sort.Strings(names)
		if len(names) > maxRenderedBrowserBins {
			details = append(details, fmt.Sprintf("%s (+%d more)", strings.Join(names[:maxRenderedBrowserBins], "/"), len(names)-maxRenderedBrowserBins))
		} else if len(names) > 0 {
			details = append(details, strings.Join(names, "/"))
		}
	}
	if b.DevShmBytes != nil {
		details = append(details, "/dev/shm "+formatBytes(*b.DevShmBytes))
	}
	if b.PortalOverride {
		details = append(details, "portal fast-fail ok")
	} else {
		details = append(details, "portal fast-fail missing")
	}
	return fmt.Sprintf("- Browser: %s (%s)", status, strings.Join(details, ", "))
}

func renderBackgroundLine(m *Manifest) string {
	bg := m.Conventions.BackgroundDevServer
	if bg == "" {
		return ""
	}
	line := "- Background dev servers: " + bg
	if strings.Contains(bg, "systemd-run") && !m.Services.SystemdUser {
		line += " (systemd-user inactive)"
	}
	return line
}

func knownValue(s string) string {
	if s == "" || strings.EqualFold(s, "unknown") {
		return ""
	}
	return s
}

func shortenHome(p, homeDir string) string {
	if homeDir == "" {
		return p
	}
	h := filepath.Clean(homeDir)
	if h == "" || h == "/" || h == "." {
		return p
	}
	if p == h {
		return "~"
	}
	if strings.HasPrefix(p, h+"/") {
		return "~" + p[len(h):]
	}
	return p
}

func formatBytes(b uint64) string {
	const (
		kiB = 1 << 10
		miB = 1 << 20
		giB = 1 << 30
	)
	switch {
	case b >= giB:
		v := float64(b) / float64(giB)
		if v >= 10 {
			return fmt.Sprintf("%.0f GiB", math.Round(v))
		}
		return fmt.Sprintf("%.1f GiB", v)
	case b >= miB:
		v := float64(b) / float64(miB)
		if v >= 10 || math.Abs(v-math.Round(v)) < 0.05 {
			return fmt.Sprintf("%.0f MiB", math.Round(v))
		}
		return fmt.Sprintf("%.1f MiB", v)
	case b >= kiB:
		return fmt.Sprintf("%.0f KiB", math.Round(float64(b)/float64(kiB)))
	default:
		return fmt.Sprintf("%d B", b)
	}
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "…"
	limit := maxBytes - len(ellipsis)
	if limit <= 0 {
		return ""
	}
	if idx := strings.LastIndexByte(s[:limit], '\n'); idx > limit/2 {
		// Reserve space for "\n" + ellipsis when breaking at a line boundary.
		if idx+1+len(ellipsis) <= maxBytes {
			return s[:idx+1] + ellipsis
		}
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + ellipsis
}
