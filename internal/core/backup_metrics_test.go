package core

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func gatheredGauge(t *testing.T, metricName, kind string) (float64, bool) {
	t.Helper()
	fams, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, f := range fams {
		if f.GetName() != metricName {
			continue
		}
		for _, m := range f.GetMetric() {
			for _, lp := range m.GetLabel() {
				if lp.GetName() == "kind" && lp.GetValue() == kind {
					return m.GetGauge().GetValue(), true
				}
			}
		}
	}
	return 0, false
}

func TestDailyBackupPrunesPreDeployAndUpdatesMetrics(t *testing.T) {
	e := newEnv(t)
	dir := filepath.Join(t.TempDir(), "backups")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	e.s.cfg.BackupDir = dir
	e.s.cfg.BackupKeep = 14
	now := e.s.now().UTC()
	todayFile := "waypoint-" + now.Format(dateLayout) + ".db"

	writeFile := func(name string, size int, mt time.Time) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, bytes.Repeat([]byte("a"), size), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	// Pre-create today's daily backup so dailyBackup hits its early-return path
	// and still prunes old pre-deploy copies.
	writeFile(todayFile, 512, now)
	writeFile("manual.db", 64, now)
	for i, ver := range []string{"v0.1.0", "v0.1.1", "v0.1.2", "v0.1.3", "v0.1.4"} {
		writeFile("pre-deploy-"+ver+".db", 200, now.Add(-time.Duration(5-i)*time.Hour))
	}

	if err := e.s.dailyBackup(e.ctx); err != nil {
		t.Fatalf("dailyBackup: %v", err)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, ent := range entries {
		names = append(names, ent.Name())
	}
	slices.Sort(names)
	want := []string{
		"manual.db",
		"pre-deploy-v0.1.2.db",
		"pre-deploy-v0.1.3.db",
		"pre-deploy-v0.1.4.db",
		todayFile,
	}
	if !slices.Equal(names, want) {
		t.Errorf("files after dailyBackup = %v, want %v", names, want)
	}

	// Metrics reflect the post-prune directory state by kind.
	checks := []struct {
		metric, kind string
		want         float64
	}{
		{"waypoint_backup_files", "daily", 1},
		{"waypoint_backup_bytes", "daily", 512},
		{"waypoint_backup_files", "pre_deploy", 3},
		{"waypoint_backup_bytes", "pre_deploy", 600},
		{"waypoint_backup_files", "other", 1},
		{"waypoint_backup_bytes", "other", 64},
	}
	for _, c := range checks {
		got, ok := gatheredGauge(t, c.metric, c.kind)
		if !ok || got != c.want {
			t.Errorf("%s{kind=%q} = %v (found=%v), want %v", c.metric, c.kind, got, ok, c.want)
		}
	}
}
