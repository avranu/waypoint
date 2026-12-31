//go:build linux

package hostmanifest

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

var fastMountPaths = map[string]bool{
	"/mnt/Vodun":       true,
	"/mnt/gaunab-data": true,
}

func collectPlatform(doc *Document, opts CollectOpts) {
	m := &doc.HostManifest

	readOSRelease(&m.OS)
	if data, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		m.OS.Kernel = strings.TrimSpace(string(data))
	}
	m.OS.Virtualization = detectVirtualization()

	readCPUInfo(&m.Hardware)
	readMemInfo(&m.Hardware)

	m.Mounts = readLinuxMounts()

	caches := homeCacheDirs(opts.HomeDir)
	for _, extra := range []struct {
		name string
		path string
	}{
		{"vodun-pnpm-store", "/mnt/Vodun/.pnpm-store"},
		{"vodun-agents", "/mnt/Vodun/agents"},
		{"vodun-claude", "/mnt/Vodun/claude"},
		{"gaunab-data", "/mnt/gaunab-data"},
	} {
		cd := inspectCacheDir(extra.name, extra.path)
		if cd.Exists {
			caches = append(caches, cd)
		}
	}
	m.CacheDirs = caches

	m.Tools = probeTools(opts.LookPath)

	m.Services.DockerSocket = hasDockerSocket(opts.Getenv)
	m.Services.SystemdUser = hasSystemdUserSocket(opts.Getenv)

	m.Conventions.BackgroundDevServer = DefaultBackgroundDevServer
	if m.Hardware.Arch == "x86_64" {
		m.Conventions.TargetCPUBaseline = DefaultTargetCPUBaseline
	}
}

func readOSRelease(info *OSInfo) {
	f, err := os.Open("/etc/os-release")
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	var name, prettyName, version, versionID, id string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		switch k {
		case "PRETTY_NAME":
			prettyName = v
		case "NAME":
			name = v
		case "VERSION_ID":
			versionID = v
		case "VERSION":
			version = v
		case "ID":
			id = v
		}
	}

	if name != "" {
		info.Name = name
	} else if prettyName != "" {
		info.Name = prettyName
	}
	if version != "" {
		info.Version = version
	} else if versionID != "" {
		info.Version = versionID
	}
	info.ID = id

	lowerID := strings.ToLower(info.ID)
	lowerName := strings.ToLower(info.Name)
	info.IsTrueNAS = strings.Contains(lowerID, "truenas") || strings.Contains(lowerName, "truenas")
}

func readCPUInfo(hw *HardwareInfo) {
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	var model string
	var flagsLine string
	var processors int

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for sc.Scan() {
		line := sc.Text()
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "processor":
			processors++
		case "model name":
			if model == "" && v != "" {
				model = v
			}
		case "flags":
			if flagsLine == "" && v != "" {
				flagsLine = v
			}
		}
	}

	if model != "" {
		hw.CPUModel = model
	}
	if processors > 0 {
		hw.CPUCores = processors
	}
	if hw.Arch == "x86_64" && flagsLine != "" {
		if lvl := detectX86_64Level(flagsLine); lvl != "" {
			hw.X86_64Level = &lvl
		}
	}
}

func detectX86_64Level(flagsLine string) string {
	flags := make(map[string]bool, 128)
	for _, f := range strings.Fields(flagsLine) {
		flags[f] = true
	}
	hasAll := func(req ...string) bool {
		for _, r := range req {
			if !flags[r] {
				return false
			}
		}
		return true
	}

	v1 := hasAll("cmov", "cx8", "fpu", "fxsr", "mmx", "syscall", "sse", "sse2")
	if !v1 {
		return ""
	}
	v2 := hasAll("cx16", "lahf_lm", "popcnt", "sse4_1", "sse4_2", "ssse3") &&
		(flags["pni"] || flags["sse3"])
	if !v2 {
		return "x86-64-v1"
	}
	v3 := hasAll("avx", "avx2", "bmi1", "bmi2", "f16c", "fma", "movbe", "xsave") &&
		(flags["abm"] || flags["lzcnt"])
	if !v3 {
		return "x86-64-v2"
	}
	v4 := hasAll("avx512f", "avx512bw", "avx512cd", "avx512dq", "avx512vl")
	if !v4 {
		return "x86-64-v3"
	}
	return "x86-64-v4"
}

func readMemInfo(hw *HardwareInfo) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		kb, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		b := kb * 1024
		switch fields[0] {
		case "MemTotal:":
			hw.MemTotalBytes = b
		case "MemAvailable:":
			hw.MemAvailableBytes = b
		case "SwapTotal:":
			hw.SwapTotalBytes = b
		case "SwapFree:":
			hw.SwapFreeBytes = b
		}
	}
}

func detectVirtualization() string {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return "container"
	}
	if data, err := os.ReadFile("/proc/self/cgroup"); err == nil {
		lower := bytes.ToLower(data)
		for _, tok := range [][]byte{
			[]byte("docker"),
			[]byte("containerd"),
			[]byte("kubepods"),
			[]byte("lxc"),
			[]byte("podman"),
		} {
			if bytes.Contains(lower, tok) {
				return "container"
			}
		}
	}
	if entries, err := os.ReadDir("/sys/bus/virtio/devices"); err == nil && len(entries) > 0 {
		return "kvm"
	}
	return "bare-metal"
}

func readLinuxMounts() []MountCapability {
	f, err := os.Open("/proc/mounts")
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()

	type rawMount struct {
		path    string
		fstype  string
		options []string
	}
	// Keep the last entry per path so a real filesystem shadows rootfs on "/".
	byPath := make(map[string]rawMount, 3)
	order := []string{"/mnt/Vodun", "/mnt/gaunab-data", "/"}

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 {
			continue
		}
		mp := unescapeMountPath(fields[1])
		if mp != "/" && !fastMountPaths[mp] {
			continue
		}
		fstype := fields[2]
		if isExcludedFSType(fstype) || fstype == "rootfs" {
			continue
		}
		byPath[mp] = rawMount{
			path:    mp,
			fstype:  fstype,
			options: strings.Split(fields[3], ","),
		}
	}

	out := make([]MountCapability, 0, len(byPath))
	for _, p := range order {
		rm, ok := byPath[p]
		if !ok {
			continue
		}
		var st syscall.Statfs_t
		if err := syscall.Statfs(rm.path, &st); err != nil || st.Bsize <= 0 {
			continue
		}
		bsize := uint64(st.Bsize)
		total := st.Blocks * bsize
		avail := st.Bavail * bsize
		var usedPct float64
		if st.Blocks >= st.Bfree {
			used := st.Blocks - st.Bfree
			denom := used + st.Bavail
			if denom > 0 {
				usedPct = float64(used) * 100 / float64(denom)
				if usedPct > 100 {
					usedPct = 100
				}
			}
		}
		var inodesUsedPct float64
		if st.Files > 0 && st.Files >= st.Ffree {
			inodesUsedPct = float64(st.Files-st.Ffree) * 100 / float64(st.Files)
		}
		lowerFS := strings.ToLower(rm.fstype)
		out = append(out, MountCapability{
			Path:              rm.path,
			FSType:            rm.fstype,
			Options:           rm.options,
			TotalBytes:        total,
			AvailBytes:        avail,
			UsedPercent:       usedPct,
			InodesTotal:       st.Files,
			InodesAvail:       st.Ffree,
			InodesUsedPercent: inodesUsedPct,
			FastStorage:       fastMountPaths[rm.path],
			ReflinkCapable:    lowerFS == "xfs" || lowerFS == "btrfs",
		})
	}
	return out
}

func unescapeMountPath(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	r := strings.NewReplacer(
		`\040`, " ",
		`\011`, "\t",
		`\012`, "\n",
		`\134`, `\`,
	)
	return r.Replace(s)
}

func hasDockerSocket(getenv func(string) string) bool {
	if host := strings.TrimSpace(getenv("DOCKER_HOST")); strings.HasPrefix(host, "unix://") {
		if isUnixSocket(strings.TrimPrefix(host, "unix://")) {
			return true
		}
	}
	return isUnixSocket("/var/run/docker.sock")
}

func hasSystemdUserSocket(getenv func(string) string) bool {
	if xdg := strings.TrimSpace(getenv("XDG_RUNTIME_DIR")); xdg != "" {
		return isUnixSocket(filepath.Join(xdg, "bus"))
	}
	return isUnixSocket(fmt.Sprintf("/run/user/%d/bus", os.Geteuid()))
}

func isUnixSocket(path string) bool {
	if path == "" {
		return false
	}
	fi, err := os.Stat(path)
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeSocket != 0
}
