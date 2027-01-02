//go:build !windows

package hostmanifest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunDoctorRealExecAndBoundedBuffer(t *testing.T) {
	dir := t.TempDir()

	// 1. Valid executable script emitting realistic sysadmin-doctor JSON.
	goodScript := filepath.Join(dir, "sysadmin-doctor")
	body := "#!/bin/sh\ncat <<'EOF'\n" + realisticDoctorJSON + "\nEOF\n"
	if err := os.WriteFile(goodScript, []byte(body), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	if !isTrustedExecutable(goodScript) {
		t.Fatalf("expected %s to be trusted executable", goodScript)
	}
	nonExec := filepath.Join(dir, "not-exec")
	if err := os.WriteFile(nonExec, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	worldWritable := filepath.Join(dir, "world-writable")
	if err := os.WriteFile(worldWritable, []byte("#!/bin/sh\n"), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	if err := os.Chmod(worldWritable, 0o777); err != nil { // #nosec G302 -- test world-writable rejection
		t.Fatal(err)
	}
	if isTrustedExecutable(nonExec) || isTrustedExecutable(dir) || isTrustedExecutable(worldWritable) {
		t.Fatal("non-executable, directory, or world-writable file must fail isTrustedExecutable")
	}
	symlinkBin := filepath.Join(dir, "symlink-doctor")
	if err := os.Symlink(goodScript, symlinkBin); err != nil {
		t.Fatal(err)
	}
	if isTrustedExecutable(symlinkBin) {
		t.Fatal("symlink must fail isTrustedExecutable")
	}
	if isTrustedSystemExecutable(goodScript) || isTrustedSystemExecutable(symlinkBin) {
		t.Fatal("binary outside system prefixes must fail isTrustedSystemExecutable")
	}

	// Untrusted env/PATH overrides and user-writable ~/.local/bin must NEVER
	// redirect findDoctor (Audit #7583.1 / #7635.1).
	localBinDir := filepath.Join(dir, ".local", "bin")
	if err := os.MkdirAll(localBinDir, 0o700); err != nil {
		t.Fatal(err)
	}
	localDoctor := filepath.Join(localBinDir, "sysadmin-doctor")
	if err := os.WriteFile(localDoctor, []byte(body), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	found := findDoctor(CollectOpts{
		HomeDir: dir,
		Getenv: func(k string) string {
			if k == "WP_SYSADMIN_DOCTOR" {
				return goodScript
			}
			return ""
		},
		LookPath: func(string) (string, error) { return goodScript, nil },
	})
	if found == goodScript || found == localDoctor || strings.Contains(found, ".local/bin") {
		t.Fatalf("findDoctor must ignore WP_SYSADMIN_DOCTOR, PATH, and ~/.local/bin, got %q", found)
	}

	doc, src, err := Collect(context.Background(), CollectOpts{
		DoctorPath: goodScript,
		Getenv:     func(string) string { return "" },
	})
	if err != nil || src != SourceDoctor || doc == nil || doc.HostManifest.Hostname != "buildbox" {
		t.Fatalf("real exec Collect failed: doc=%v src=%q err=%v", doc, src, err)
	}

	// 2. Oversized stdout (>1 MiB) triggers boundedBuffer overflow and degrades to fallback.
	bigScript := filepath.Join(dir, "big-doctor")
	bigBody := "#!/bin/sh\ndd if=/dev/zero bs=1024 count=1100 2>/dev/null | tr '\\0' 'x'\n"
	if err := os.WriteFile(bigScript, []byte(bigBody), 0o700); err != nil { // #nosec G306 -- test executable
		t.Fatal(err)
	}
	if _, rerr := runDoctor(context.Background(), bigScript, nil); !errors.Is(rerr, errDocumentTooLarge) {
		t.Fatalf("expected errDocumentTooLarge on >1MiB output, got %v", rerr)
	}
	doc2, src2, err := Collect(context.Background(), CollectOpts{
		DoctorPath: bigScript,
		Getenv:     func(string) string { return "" },
	})
	if err != nil || src2 != SourceFallback || doc2 == nil {
		t.Fatalf("overflowing doctor should degrade to fallback: doc=%v src=%q err=%v", doc2, src2, err)
	}
}
