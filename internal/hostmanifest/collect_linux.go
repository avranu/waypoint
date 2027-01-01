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

// localMountFSTypes are local block/filesystem types safe for fallback Statfs
// probing (explicitly excluding network filesystems like NFS/CIFS/SSHFS and
// NTFS/FUSE so a hung network mount never blocks hook fallback).
var localMountFSTypes = map[string]bool{
	"ext4":  true,
	"xfs":   true,
	"btrfs": true,
	"zfs":   true,
	"f2fs":  true,
}

func isDiscoverableDataMount(mp string) bool {
	for _, prefix := range []string{"/mnt/", "/srv/", "/data/"} {
		if rest, ok := strings.CutPrefix(mp, prefix); ok && rest != "" && !strings.Contains(rest, "/") {
			return true
		}
	}
	return false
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
	for _, mt := range m.Mounts {
		if mt.Path == "/" || !mt.FastStorage {
			continue
		}
		for _, sub := range []string{".pnpm-store", "agents"} {
			cd := inspectCacheDir(filepath.Base(mt.Path)+"-"+strings.TrimPrefix(sub, "."), filepath.Join(mt.Path, sub))
			if cd.Exists {
				caches = append(caches, cd)
			}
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
		source  string
		path    string
		fstype  string
		options []string
	}
	// Keep the last entry per path so a real filesystem shadows rootfs on "/".
	byPath := make(map[string]rawMount, 4)
	var order []string

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 {
			continue
		}
		mp := unescapeMountPath(fields[1])
		if mp != "/" && !isDiscoverableDataMount(mp) {
			continue
		}
		fstype := strings.ToLower(fields[2])
		if !localMountFSTypes[fstype] || isExcludedFSType(fstype) {
			continue
		}
		if _, seen := byPath[mp]; !seen {
			order = append(order, mp)
		}
		byPath[mp] = rawMount{
			source:  fields[0],
			path:    mp,
			fstype:  fields[2],
			options: strings.Split(fields[3], ","),
		}
	}

	out := make([]MountCapability, 0, len(byPath))
	for _, p := range order {
		rm := byPath[p]
		var st syscall.Statfs_t
		if err := syscall.Statfs(rm.path, &st); err != nil || st.Bsize <= 0 {
			continue
		}
		bsize := uint64(st.Bsize)
		blocks := uint64(st.Blocks) //nolint:unconvert // Statfs_t fields are uint32 on 32-bit Linux (386/arm)
		bfree := uint64(st.Bfree)   //nolint:unconvert // Statfs_t fields are uint32 on 32-bit Linux (386/arm)
		bavail := uint64(st.Bavail) //nolint:unconvert // Statfs_t fields are uint32 on 32-bit Linux (386/arm)
		files := uint64(st.Files)   //nolint:unconvert // Statfs_t fields are uint32 on 32-bit Linux (386/arm)
		ffree := uint64(st.Ffree)   //nolint:unconvert // Statfs_t fields are uint32 on 32-bit Linux (386/arm)

		total := blocks * bsize
		avail := bavail * bsize
		var usedPct float64
		if blocks >= bfree {
			used := blocks - bfree
			denom := used + bavail
			if denom > 0 {
				usedPct = float64(used) * 100 / float64(denom)
				if usedPct > 100 {
					usedPct = 100
				}
			}
		}
		var inodesUsedPct float64
		if files > 0 && files >= ffree {
			inodesUsedPct = float64(files-ffree) * 100 / float64(files)
		}
		lowerFS := strings.ToLower(rm.fstype)
		out = append(out, MountCapability{
			Path:              rm.path,
			FSType:            rm.fstype,
			Options:           rm.options,
			TotalBytes:        total,
			AvailBytes:        avail,
			UsedPercent:       usedPct,
			InodesTotal:       files,
			InodesAvail:       ffree,
			InodesUsedPercent: inodesUsedPct,
			FastStorage:       isNonRotationalDevice(rm.source) || (isDiscoverableDataMount(rm.path) && (lowerFS == "xfs" || lowerFS == "btrfs")),
			ReflinkCapable:    lowerFS == "xfs" || lowerFS == "btrfs",
		})
	}
	return out
}

func isNonRotationalDevice(source string) bool {
	if !strings.HasPrefix(source, "/dev/") {
		return false
	}
	base := filepath.Base(source)
	// Strip partition suffixes (nvme0n1p1 -> nvme0n1, sda1 -> sda, vda1 -> vda).
	if strings.HasPrefix(base, "nvme") {
		if idx := strings.LastIndexByte(base, 'p'); idx > 0 {
			base = base[:idx]
		}
	} else {
		base = strings.TrimRight(base, "0123456789")
	}
	if base == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join("/sys/block", base, "queue", "rotational")) // #nosec G304 -- /sys/block lookup for mounted block device
	return err == nil && strings.TrimSpace(string(data)) == "0"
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
