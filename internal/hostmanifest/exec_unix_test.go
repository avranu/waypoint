//go:build !windows

package hostmanifest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	if !isExecutableFile(goodScript) {
		t.Fatalf("expected %s to be executable", goodScript)
	}
	nonExec := filepath.Join(dir, "not-exec")
	if err := os.WriteFile(nonExec, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if isExecutableFile(nonExec) || isExecutableFile(dir) {
		t.Fatal("non-executable file or directory should fail isExecutableFile")
	}

	found := findDoctor(CollectOpts{
		Getenv: func(k string) string {
			if k == "WP_SYSADMIN_DOCTOR" {
				return goodScript
			}
			return ""
		},
		LookPath: func(string) (string, error) { return "", errors.New("not on path") },
	})
	if found != goodScript {
		t.Fatalf("findDoctor = %q, want %q", found, goodScript)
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
