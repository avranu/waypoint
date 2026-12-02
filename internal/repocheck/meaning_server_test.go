package repocheck

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"git.jmann.me/claude/waypoint/internal/core/meaning"
)

// deploy/meaning/test_server.py tests deploy/meaning/server.py using stdlib
// only (no torch); running it here gates server.py in both wp test and CI.
func TestMeaningServerPythonUnitTests(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("no python3")
	}
	dir, err := filepath.Abs("../../deploy/meaning")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("python3", "-m", "unittest", "-v", "test_server")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("meaning server python tests failed: %v\n%s", err, out)
	}
}

// Keep the Go meaning client's batch sizes aligned with deploy/meaning/server.py's
// forward-pass batch sizes and within its MAX_ITEMS limit.
func TestMeaningClientBatchMatchesServer(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/meaning/server.py")
	if err != nil {
		t.Fatal(err)
	}
	readConst := func(name string) int {
		re := regexp.MustCompile(`(?m)^` + name + `\s*=\s*(\d+)\b`)
		m := re.FindSubmatch(raw)
		if m == nil {
			t.Fatalf("deploy/meaning/server.py has no %s constant", name)
		}
		v, err := strconv.Atoi(string(m[1]))
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		return v
	}
	maxItems := readConst("MAX_ITEMS")
	batch := readConst("BATCH")
	nliBatch := readConst("NLI_BATCH")

	if meaning.Batch > maxItems || meaning.NLIBatch > maxItems {
		t.Fatalf("client batches (%d, %d) exceed server MAX_ITEMS (%d)", meaning.Batch, meaning.NLIBatch, maxItems)
	}
	if meaning.Batch != batch {
		t.Errorf("meaning.Batch = %d, server BATCH = %d", meaning.Batch, batch)
	}
	if meaning.NLIBatch != nliBatch {
		t.Errorf("meaning.NLIBatch = %d, server NLI_BATCH = %d", meaning.NLIBatch, nliBatch)
	}
}
