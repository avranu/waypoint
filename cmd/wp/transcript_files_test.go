package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
)

// gzipFile replaces path by path+".gz", as whatever compresses a day-old
// transcript does, keeping the modification time.
func gzipFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(path)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(raw)
	_ = zw.Close()
	if err := os.WriteFile(path+".gz", buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(path+".gz", fi.ModTime(), fi.ModTime())
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	return path + ".gz"
}

func gzipAll(t *testing.T, dir string) {
	t.Helper()
	var all []string
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".jsonl") {
			all = append(all, p)
		}
		return nil
	})
	for _, p := range all {
		gzipFile(t, p)
	}
}

// A gzip stream read at offsets, forward, back a little and from the start,
// gives what the plain bytes give.
func TestGzReaderAtMatchesPlain(t *testing.T) {
	var raw bytes.Buffer
	for i := range 40000 {
		raw.WriteString(userLine(strings.Repeat("x", i%50)))
		raw.WriteByte('\n')
	}
	p := filepath.Join(t.TempDir(), "a.jsonl")
	if err := os.WriteFile(p, raw.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	gzipFile(t, p)
	h, err := openTranscriptFile(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = h.Close() }()
	if !h.Gz || h.Size != int64(raw.Len()) {
		t.Fatalf("handle: gz %v size %d, want %d", h.Gz, h.Size, raw.Len())
	}
	for _, c := range []struct{ off, n int }{{0, 256}, {1000, 64}, {3 << 19, 5000}, {1 << 20, 1 << 19}, {100, 64}, {raw.Len() - 100, 100}, {500000, 70000}} {
		b := make([]byte, c.n)
		n, err := h.ReadAt(b, int64(c.off))
		if n != c.n || (err != nil && err != io.EOF) || !bytes.Equal(b, raw.Bytes()[c.off:c.off+c.n]) {
			t.Errorf("ReadAt(%d,%d): n %d err %v", c.off, c.n, n, err)
		}
	}
	b := make([]byte, 50)
	if n, err := h.ReadAt(b, int64(raw.Len()-20)); n != 20 || err != io.EOF {
		t.Errorf("at the end: %d %v", n, err)
	}
	all, err := io.ReadAll(h.Reader())
	if err != nil || !bytes.Equal(all, raw.Bytes()) {
		t.Errorf("whole read: %v, %d bytes", err, len(all))
	}
}

// The .jsonl wins when both exist; a missing .jsonl falls back to the .gz.
func TestTranscriptPrefersPlain(t *testing.T) {
	dir := emptyDir(t)
	p := putTranscript(t, dir, "s", userLine("plain"))
	gz := gzipFile(t, p)
	if err := os.WriteFile(p, []byte(userLine("live")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := openTranscriptFile(p)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(h.Reader())
	_ = h.Close()
	if h.Gz || !strings.Contains(string(b), "live") {
		t.Errorf("both exist: gz %v %q", h.Gz, b)
	}
	_ = os.Remove(p)
	if ti, err := statTranscript(p); err != nil || !ti.Gz || ti.Real != gz {
		t.Errorf("only the .gz: %+v %v", ti, err)
	}
	files, _ := discoverTranscripts(dir, 0, nil)
	if len(files) != 1 || files[0].Path != p {
		t.Errorf("discover: %+v", files)
	}
}

// The readers give the same calls and cost from X.jsonl and from X.jsonl.gz:
// usage sync, `wp report usage`, and the subagent files (plain, gz, a workflow's).
func TestCompressedTranscriptsReadAsPlain(t *testing.T) {
	plain, packed := fixtureDir(t), fixtureDir(t)
	gzipAll(t, packed)

	from, to := time.Unix(0, 0), time.Now().Add(24*time.Hour)
	scan := func(dir string) string {
		files, err := discoverTranscripts(dir, 0, nil)
		if err != nil || len(files) < 2 {
			t.Fatalf("discover %s: %v %d files", dir, err, len(files))
		}
		sc := scanWhere(files, from, to, nil)
		if len(sc.unreadable) != 0 {
			t.Fatalf("unreadable: %v", sc.unreadable)
		}
		b, _ := json.Marshal(sc.report(20))
		return strings.ReplaceAll(string(b), dir, "DIR")
	}
	if a, b := scan(plain), scan(packed); a != b || len(a) < 100 {
		t.Errorf("wp report usage differs:\n%s\nvs\n%s", a, b)
	}

	main := filepath.Join("projects", "-work-app", "sess1.jsonl")
	pp := parseMain(t, plain, usageFileState{})
	f := usageFile{Path: filepath.Join(packed, main), Session: "sess1", Kind: "main", Main: true}
	gp, err := readUsageFile(f, usageFileState{}, func(string) string { return "owner/app" }, false)
	if err != nil {
		t.Fatal(err)
	}
	pj, _ := json.Marshal(pp.Chunk)
	gj, _ := json.Marshal(gp.Chunk)
	if gp.To != pp.To || gp.State.Size != pp.State.Size || gp.State.FP != pp.State.FP || pp.Chunk.rows() == 0 || string(pj) != string(gj) {
		t.Errorf("record usage differs: plain to %d rows %d; gz to %d rows %d\n%s\n%s", pp.To, pp.Chunk.rows(), gp.To, gp.Chunk.rows(), pj, gj)
	}
}

// A transcript compressed after the archive had part of it resumes where it
// was, is not counted as a deletion, and sends only the rest.
func TestArchiveResumesAfterCompression(t *testing.T) {
	e, _ := tappedEnv(t)
	me := e.login()
	dir := emptyDir(t)
	p := putTranscript(t, dir, "s1", userLine("one"), userLine("two"))
	res := archiveSync(t, e, dir)
	if res.Archive.Pieces != 1 {
		t.Fatalf("first: %+v", res.Archive)
	}
	first, _ := loadArchiveState(e.dir)
	off := first.Files[p].Off
	if off == 0 {
		t.Fatalf("state: %+v", first.Files[p])
	}
	appendTo(t, p, userLine("three")+"\n")
	gzipFile(t, p)

	res = archiveSync(t, e, dir)
	want := int64(len(userLine("three")) + 1)
	if res.ArchiveError != "" || res.Archive.Pieces != 1 || res.Archive.RawBytes != want || len(res.Archive.Dropped) != 0 {
		t.Fatalf("after compression: %+v err %q", res.Archive, res.ArchiveError)
	}
	whole := userLine("one") + "\n" + userLine("two") + "\n" + userLine("three") + "\n"
	if got := archived(t, e, me, "s1", "main"); got != whole {
		t.Errorf("archive: %q", got)
	}
	st, _ := loadArchiveState(e.dir)
	s := st.Files[p]
	if s == nil || s.Off != int64(len(whole)) || s.Gen != 0 || s.ZSize == 0 || len(st.Files) != 1 || len(st.DroppedFiles) != 0 || st.Dropped["deleted_unsent"] != 0 {
		t.Errorf("state: %+v dropped %v %v", s, st.Dropped, st.DroppedFiles)
	}
	// complete and compressed: skipped, no piece, nothing pending
	res = archiveSync(t, e, dir)
	if res.Archive.Pieces != 0 || res.Archive.PendingBytes != 0 || res.Archive.Files != 0 || len(res.Archive.Dropped) != 0 {
		t.Errorf("again: %+v", res.Archive)
	}
}

// A transcript compressed after it was fully archived is the same file, not a
// deletion, and is not sent again.
func TestArchiveCompressionOfCompleteFileIsNotDeletion(t *testing.T) {
	e, _ := tappedEnv(t)
	e.login()
	dir := emptyDir(t)
	p := putTranscript(t, dir, "s1", userLine("one"))
	archiveSync(t, e, dir)
	gzipFile(t, p)
	res := archiveSync(t, e, dir)
	if res.Archive.Pieces != 0 || len(res.Archive.Dropped) != 0 || res.Archive.PendingBytes != 0 {
		t.Errorf("after compression: %+v", res.Archive)
	}
	if st, _ := loadArchiveState(e.dir); st.Files[p] == nil {
		t.Errorf("the state entry was dropped: %+v", st.Files)
	}
}

// A compressed transcript the archive never saw uploads from the start, a
// subagent's and a workflow's too.
func TestArchiveUploadsNeverSeenCompressedTranscript(t *testing.T) {
	e, _ := tappedEnv(t)
	me := e.login()
	dir := emptyDir(t)
	p := putTranscript(t, dir, "s1", userLine("one"), userLine("two"))
	gzipFile(t, p)
	sub := filepath.Join(dir, "projects", "-work-app", "s1", "subagents", "workflows", "w", "agent-a.jsonl")
	if err := os.MkdirAll(filepath.Dir(sub), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sub, []byte(userLine("sub")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gzipFile(t, sub)

	res := archiveSync(t, e, dir)
	if res.ArchiveError != "" || res.Archive.Pieces != 2 || res.Archive.Files != 2 || len(res.Archive.Dropped) != 0 {
		t.Fatalf("pass: %+v err %q", res.Archive, res.ArchiveError)
	}
	if got := archived(t, e, me, "s1", "main"); got != userLine("one")+"\n"+userLine("two")+"\n" {
		t.Errorf("main: %q", got)
	}
	if got := archived(t, e, me, "s1", "subagents/workflows/w/agent-a.jsonl"); got != userLine("sub")+"\n" {
		t.Errorf("workflow agent: %q", got)
	}
	// losing the state resends nothing: the server answers where its copy ends
	_ = os.Remove(filepath.Join(e.dir, archiveStateFile))
	if res = archiveSync(t, e, dir); res.Archive.Pieces != 0 || res.ArchiveError != "" {
		t.Errorf("after losing state: %+v %q", res.Archive, res.ArchiveError)
	}
}

// A file deleted with bytes never sent is counted, and named in the state.
func TestArchiveNamesDeletedUnsentFile(t *testing.T) {
	e, tap := tappedEnv(t)
	e.login()
	dir := emptyDir(t)
	gone := putTranscript(t, dir, "gone", userLine("never sent"))
	tap.onPiece = func(_ int, w http.ResponseWriter, _ *http.Request) bool {
		answerError(w, 500, "boom")
		return true
	}
	archiveSync(t, e, dir)
	_ = os.Remove(gone)
	res := archiveSync(t, e, dir)
	if res.Archive.Dropped["deleted_unsent"] != 1 {
		t.Fatalf("dropped: %v", res.Archive.Dropped)
	}
	st, _ := loadArchiveState(e.dir)
	if len(st.DroppedFiles) != 1 {
		t.Fatalf("named: %+v", st.DroppedFiles)
	}
	d := st.DroppedFiles[0]
	if d.Reason != "deleted_unsent" || d.Path != gone || d.Session != "gone" || d.Size != int64(len(userLine("never sent"))+1) || d.Off != 0 || d.At == 0 {
		t.Errorf("named: %+v", d)
	}
}

func TestArchiveDroppedFilesAreBounded(t *testing.T) {
	a := &archiver{st: archiveState{}}
	for i := range archiveDroppedKeep + 7 {
		a.nameDrop("deleted_unsent", filepath.Join("/p", strings.Repeat("x", i)+".jsonl"), "s", 1, 0)
	}
	if n := len(a.st.DroppedFiles); n != archiveDroppedKeep || !strings.HasSuffix(a.st.DroppedFiles[n-1].Path, strings.Repeat("x", archiveDroppedKeep+6)+".jsonl") {
		t.Errorf("%d kept, last %q", n, a.st.DroppedFiles[n-1].Path)
	}
}

func TestUsageMachinesTextNamesDroppedFiles(t *testing.T) {
	zero := int64(0)
	out := usageMachinesText([]core.UsageMachine{{Name: "box", Transcripts: &core.UsageTranscripts{
		Dropped:      map[string]int64{"deleted_unsent": 1},
		DroppedFiles: []core.TranscriptDroppedFile{{Reason: "deleted_unsent", Path: "/h/.claude/projects/p/abc.jsonl", Session: "abc", Size: 2048, Off: 1024, At: time.Now().UnixMilli()}},
		Cut:          &zero,
	}}})
	for _, want := range []string{"Files dropped on box", "deleted_unsent", "abc", "/h/.claude/projects/p/abc.jsonl"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
}

// gzipMembers writes path+".gz" as one gzip member per part.
func gzipMembers(t *testing.T, path string, parts ...string) string {
	t.Helper()
	var buf bytes.Buffer
	for _, part := range parts {
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write([]byte(part))
		_ = zw.Close()
	}
	if err := os.WriteFile(path+".gz", buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path + ".gz"
}

// A gzip file of several members does not end where its trailer says (the
// last member's size): it is refused and named, not sent short, and the next
// pass does not decompress it again.
func TestArchiveRefusesMultiMemberGzip(t *testing.T) {
	e, _ := tappedEnv(t)
	e.login()
	dir := emptyDir(t)
	p := putTranscript(t, dir, "s1", userLine("one"))
	_ = os.Remove(p)
	gzipMembers(t, p, userLine("one")+"\n", userLine("two")+"\n", userLine("three")+"\n")
	res := archiveSync(t, e, dir)
	if res.Archive.Pieces != 0 || res.Archive.Dropped["unreadable_file"] != 1 || res.Archive.PendingBytes != 0 {
		t.Fatalf("first pass: %+v err %q", res.Archive, res.ArchiveError)
	}
	for range 2 {
		if res = archiveSync(t, e, dir); res.Archive.Pieces != 0 || len(res.Archive.Dropped) != 0 || res.Archive.PendingBytes != 0 {
			t.Fatalf("later pass: %+v err %q", res.Archive, res.ArchiveError)
		}
	}
	st, _ := loadArchiveState(e.dir)
	if len(st.DroppedFiles) != 1 || st.DroppedFiles[0].Reason != "unreadable_file" || st.DroppedFiles[0].Path != p || st.Dropped["unreadable_file"] != 1 {
		t.Errorf("named: %+v counted %v", st.DroppedFiles, st.Dropped)
	}
	if h, err := openTranscriptFile(p); err != nil {
		t.Fatal(err)
	} else {
		err := h.verify()
		_ = h.Close()
		if err == nil || !strings.Contains(err.Error(), "several gzip members") {
			t.Errorf("verify: %v", err)
		}
	}
}

// A gzip file cut short is not a clean end: it is named as unreadable, once,
// and nothing of it is sent; later passes do not decompress it again, until
// the file changes.
func TestArchiveNamesTruncatedGzip(t *testing.T) {
	e, _ := tappedEnv(t)
	me := e.login()
	dir := emptyDir(t)
	p := putTranscript(t, dir, "s1", userLine("one"), userLine("two"), userLine("three"))
	gz := gzipFile(t, p)
	raw, _ := os.ReadFile(gz)
	if err := os.WriteFile(gz, raw[:len(raw)-12], 0o600); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		res, want := archiveSync(t, e, dir), int64(0)
		if i == 0 {
			want = 1
		}
		if res.Archive.Pieces != 0 || res.Archive.Dropped["unreadable_file"] != want || res.Archive.PendingBytes != 0 {
			t.Fatalf("pass %d: %+v err %q", i, res.Archive, res.ArchiveError)
		}
	}
	st, _ := loadArchiveState(e.dir)
	if len(st.DroppedFiles) != 1 || st.DroppedFiles[0].Reason != "unreadable_file" || st.DroppedFiles[0].Path != p {
		t.Errorf("named: %+v", st.DroppedFiles)
	}
	// a whole file put in its place is read and sent
	if err := os.WriteFile(gz, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if res := archiveSync(t, e, dir); res.Archive.Pieces != 1 || len(res.Archive.Dropped) != 0 {
		t.Fatalf("whole again: %+v err %q", res.Archive, res.ArchiveError)
	}
	if got := archived(t, e, me, "s1", "main"); got != userLine("one")+"\n"+userLine("two")+"\n"+userLine("three")+"\n" {
		t.Errorf("archived %q", got)
	}
}

// A compressed transcript sent over several passes resumes where it stopped:
// its size is the same each pass, so it is never taken for a rewritten file.
func TestArchiveResumesCompressedTranscriptAcrossPasses(t *testing.T) {
	e := newEnv(t)
	me := e.login()
	t.Setenv("WAYPOINT_MACHINE", "testbox")
	dir := emptyDir(t)
	lowerVar(t, &archivePieceSize, 1024)
	lowerVar(t, &archiveMaxPieces, 2)
	lines := manyLines("p", 40)
	gzipFile(t, putTranscript(t, dir, "many", lines...))
	res := archiveSync(t, e, dir)
	if res.Archive.Pieces != 2 || res.Archive.PendingBytes == 0 {
		t.Fatalf("first pass: %+v", res.Archive)
	}
	for i := 0; i < 20 && res.Archive.PendingBytes > 0; i++ {
		if res = archiveSync(t, e, dir); res.Archive.Rewritten != 0 || len(res.Archive.Dropped) != 0 {
			t.Fatalf("pass %d: %+v", i, res.Archive)
		}
	}
	st, _ := loadArchiveState(e.dir)
	for p, s := range st.Files {
		if s.Gen != 0 || s.Off != s.Size || s.ZSize == 0 {
			t.Errorf("%s: %+v", p, s)
		}
	}
	if got := archived(t, e, me, "many", "main"); got != strings.Join(lines, "\n")+"\n" {
		t.Errorf("archived %d bytes", len(got))
	}
}

// A drop that repeats every pass does not push out the name of a one-off.
func TestArchiveRepeatedDropKeepsOtherNames(t *testing.T) {
	a := &archiver{st: archiveState{}}
	a.nameDrop("deleted_unsent", "/p/gone.jsonl", "gone", 10, 4)
	for i := range 3 * archiveDroppedKeep {
		a.nameDrop("unreadable_file", "/p/stuck.jsonl", "stuck", int64(i), 0)
	}
	if n := len(a.st.DroppedFiles); n != 2 || a.st.DroppedFiles[0].Reason != "deleted_unsent" || a.st.DroppedFiles[1].Size != int64(3*archiveDroppedKeep-1) {
		t.Errorf("named: %+v", a.st.DroppedFiles)
	}
}

// The names of out-of-sync, refused and unreadable files reach the state with
// their reason.
func TestNameDropFillsEveryField(t *testing.T) {
	a := &archiver{st: archiveState{}}
	for _, r := range []string{"refused", "out_of_sync", "unreadable_file"} {
		a.nameDrop(r, "/p/abc.jsonl", "", 9, 3)
	}
	for i, r := range []string{"refused", "out_of_sync", "unreadable_file"} {
		d := a.st.DroppedFiles[i]
		if d.Reason != r || d.Session != "abc" || d.Size != 9 || d.Off != 3 || d.At == 0 {
			t.Errorf("%s: %+v", r, d)
		}
	}
}

// A symlink named X.jsonl.gz is not a transcript, as a symlink X.jsonl is not:
// it is neither sized through its target nor sent.
func TestArchiveIgnoresSymlinkedGzip(t *testing.T) {
	e, _ := tappedEnv(t)
	e.login()
	dir := emptyDir(t)
	p := putTranscript(t, dir, "real", userLine("one"))
	gz := gzipFile(t, p)
	link := filepath.Join(filepath.Dir(p), "linked.jsonl.gz")
	if err := os.Symlink(gz, link); err != nil {
		t.Fatal(err)
	}
	res := archiveSync(t, e, dir)
	if len(res.Archive.Dropped) != 0 || res.Archive.Files != 1 || res.Archive.Pieces != 1 {
		t.Errorf("pass: %+v err %q", res.Archive, res.ArchiveError)
	}
}

// X.jsonl and X.jsonl.gz together are one transcript through discovery and
// the archive.
func TestBothFormsAreOneTranscript(t *testing.T) {
	e, _ := tappedEnv(t)
	me := e.login()
	dir := emptyDir(t)
	p := putTranscript(t, dir, "s1", userLine("one"))
	if err := os.MkdirAll(filepath.Join(filepath.Dir(p), "s1", "subagents"), 0o700); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(filepath.Dir(p), "s1", "subagents", "agent-a.jsonl")
	if err := os.WriteFile(sub, []byte(userLine("sub")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{p, sub} {
		raw, _ := os.ReadFile(f)
		gzipMembers(t, f, string(raw))
	}
	files, err := discoverTranscripts(dir, 0, nil)
	if err != nil || len(files) != 2 {
		t.Fatalf("discover: %+v %v", files, err)
	}
	if got := subagentFiles(filepath.Join(filepath.Dir(p), "s1", "subagents")); len(got) != 1 {
		t.Errorf("subagents: %v", got)
	}
	res := archiveSync(t, e, dir)
	if res.Archive.Files != 2 || len(res.Archive.Dropped) != 0 {
		t.Errorf("pass: %+v", res.Archive)
	}
	if got := archived(t, e, me, "s1", "main"); got != userLine("one")+"\n" {
		t.Errorf("main: %q", got)
	}
}

// Workers of usageSync each open and size compressed transcripts at once (run
// with -race).
func TestCompressedTranscriptsReadConcurrently(t *testing.T) {
	dir := emptyDir(t)
	var paths []string
	for i := range 6 {
		p := putTranscript(t, dir, "s"+strings.Repeat("x", i), userLine("a"), userLine("b"), userLine("c"))
		gzipFile(t, p)
		paths = append(paths, p)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for range 4 {
		for _, p := range paths {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ti, err := statTranscript(p)
				if err != nil || !ti.Gz {
					errs <- err
					return
				}
				h, err := openTranscriptFile(p)
				if err != nil {
					errs <- err
					return
				}
				defer func() { _ = h.Close() }()
				if b, err := io.ReadAll(h.Reader()); err != nil || int64(len(b)) != ti.Size {
					errs <- fmt.Errorf("%s: read %d of %d bytes: %w", p, len(b), ti.Size, err)
				}
			}()
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("concurrent read: %v", err)
	}
}

// wp burn finds a session whose transcript is compressed, and its subagents.
func TestBurnReadsCompressedTranscript(t *testing.T) {
	dir := emptyDir(t)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	p := putTranscript(t, dir, "burnme", userLine("one"))
	gzipFile(t, p)
	if got := transcriptOfSession("burnme"); got != p {
		t.Errorf("transcriptOfSession = %q, want %q", got, p)
	}
	tree := &burnTree{Offsets: map[string]int64{}}
	if !tree.behind([]burnFile{{path: p, id: "main"}}) {
		t.Error("a compressed transcript with unread bytes is not behind")
	}
}

// The usage parser and the burn reader refuse a multi-member gzip transcript:
// its trailer gives only the last member's size, so reading it would stop
// short or disagree with every size compared against an offset.
func TestUsageAndBurnRefuseMultiMemberGzip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	gzipMembers(t, path, userLine("one")+"\n", userLine("two")+"\n", userLine("three")+"\n")
	if _, err := readUsageFile(usageFile{Path: path, Session: "s1", Main: true}, usageFileState{}, nil, false); err == nil {
		t.Error("usage read a multi-member gzip")
	}
	tree := newBurnTree()
	files := []burnFile{{path: path, id: "main"}}
	if !tree.update(files, burnFallbackPrices) { // a change: the refusal is to be saved
		t.Error("the refusal is not a change to the tree")
	}
	if tree.Offsets["main"] != 0 || len(tree.Agents) != 0 || tree.behind(files) || tree.update(files, burnFallbackPrices) {
		t.Errorf("burn read a multi-member gzip to %d, or reads it again", tree.Offsets["main"])
	}
}

// A compressed transcript larger than a hook's budget is read over several
// hooks, each from where the last stopped, and is then settled: behind says
// no, and a further update reads nothing and keeps the offset.
func TestBurnCatchesUpOnCompressedTranscriptOverHooks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	var b strings.Builder
	for i := range 200 {
		fmt.Fprintf(&b, `{"type":"assistant","message":{"id":"m%d","model":"claude-opus-4-5","usage":{"input_tokens":10,"output_tokens":5}}}`+"\n", i)
	}
	gzipMembers(t, path, b.String())
	size := int64(b.Len())
	lowerVar(t, &burnHookBudget, 2048)
	files := []burnFile{{path: path, id: "main"}}
	tree := newBurnTree()
	hooks := 0
	for ; hooks < 100 && tree.behind(files); hooks++ {
		tree.bounded, tree.budget = true, burnHookBudget
		if !tree.update(files, burnFallbackPrices) {
			t.Fatalf("hook %d read nothing at %d of %d", hooks, tree.Offsets["main"], size)
		}
	}
	if hooks < 2 || tree.Offsets["main"] != size || len(tree.Seen) != 200 {
		t.Fatalf("after %d hooks: offset %d of %d, %d messages", hooks, tree.Offsets["main"], size, len(tree.Seen))
	}
	tree.bounded, tree.budget = true, burnHookBudget
	if tree.update(files, burnFallbackPrices) || tree.Offsets["main"] != size {
		t.Errorf("a settled file was read again: offset %d", tree.Offsets["main"])
	}
}

// refusedGzips are the ways a .jsonl.gz can be one verify refuses, each
// written at path+".gz".
var refusedGzips = map[string]func(t *testing.T, path string){
	"several members": func(t *testing.T, path string) {
		gzipMembers(t, path, userLine("one")+"\n"+userLine("two")+"\n", userLine("three")+"\n")
	},
	"cut short": func(t *testing.T, path string) {
		gz := gzipMembers(t, path, userLine("one")+"\n"+userLine("two")+"\n")
		raw, _ := os.ReadFile(gz)
		if err := os.WriteFile(gz, raw[:len(raw)-12], 0o600); err != nil {
			t.Fatal(err)
		}
	},
	"a trailer of zeros": func(t *testing.T, path string) {
		gz := gzipMembers(t, path, userLine("one")+"\n"+userLine("two")+"\n")
		raw, _ := os.ReadFile(gz)
		copy(raw[len(raw)-4:], []byte{0, 0, 0, 0})
		if err := os.WriteFile(gz, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	},
	"too short for gzip": func(t *testing.T, path string) {
		if err := os.WriteFile(path+".gz", []byte{0x1f, 0x8b, 8}, 0o600); err != nil {
			t.Fatal(err)
		}
	},
}

// The archiver names each kind of refused file, once, and nothing of it waits.
func TestArchiveNamesEveryRefusedGzipOnce(t *testing.T) {
	for name, write := range refusedGzips {
		t.Run(name, func(t *testing.T) {
			e, _ := tappedEnv(t)
			e.login()
			dir := emptyDir(t)
			p := filepath.Join(dir, "projects", "-work-app", "bad.jsonl")
			write(t, p)
			for i, want := range []int64{1, 0, 0} {
				res := archiveSync(t, e, dir)
				if res.Archive.Dropped["unreadable_file"] != want || res.Archive.Pieces != 0 || res.Archive.PendingBytes != 0 || res.Archive.PendingFiles != 0 {
					t.Errorf("pass %d: %+v err %q", i, res.Archive, res.ArchiveError)
				}
			}
			st, _ := loadArchiveState(e.dir)
			if len(st.DroppedFiles) != 1 || st.DroppedFiles[0].Path != p || st.DroppedFiles[0].Reason != "unreadable_file" {
				t.Errorf("named: %+v", st.DroppedFiles)
			}
		})
	}
}

// The usage sync counts a refused file once, does not look at it again while
// it stays the same, and reads a whole one put in its place.
func TestUsageSyncRemembersRefusedGzip(t *testing.T) {
	for name, write := range refusedGzips {
		t.Run(name, func(t *testing.T) {
			e, _ := tappedEnv(t)
			e.login()
			dir := emptyDir(t)
			p := filepath.Join(dir, "projects", "-work-app", "bad.jsonl")
			write(t, p)
			for i, want := range []int64{1, 0, 0} {
				if res := archiveSync(t, e, dir); res.Unknown["(unreadable file)"] != want || res.FilesRead != 0 {
					t.Errorf("pass %d: unknown %v, %d read", i, res.Unknown, res.FilesRead)
				}
			}
			var st usageState
			if err := readJSON(filepath.Join(e.dir, usageStateFile), &st); err != nil {
				t.Fatal(err)
			}
			if old := outdatedTranscripts(dir, &st, nil); len(old) != 0 {
				t.Errorf("a refused file is read again for new kinds of row: %+v", old)
			}
			gzipMembers(t, p, userLine("one")+"\n"+userLine("two")+"\n"+userLine("three")+"\n"+userLine("four")+"\n")
			if res := archiveSync(t, e, dir); res.FilesRead != 1 || len(res.Unknown) != 0 {
				t.Errorf("whole again: %d read, unknown %v", res.FilesRead, res.Unknown)
			}
		})
	}
}

// A subagent's .jsonl.gz that has nothing more to give (refused, or whole but
// without a last line end) does not leave the tree behind: the hook goes on
// to the alert, the budget and the guard, and does not read the file again.
func TestBurnHookGoesOnBesideFinishedGzip(t *testing.T) {
	finished := map[string]func(t *testing.T, path string){
		"no last line end": func(t *testing.T, path string) { gzipMembers(t, path, userLine("one")+"\n"+userLine("two")) },
	}
	for name, write := range refusedGzips {
		finished[name] = write
	}
	for name, write := range finished {
		t.Run(name, func(t *testing.T) {
			main, t0 := burnFixture(t)
			bad := filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents", "agent-bad.jsonl")
			write(t, bad)
			c := &cli{dir: t.TempDir()}
			appendBurn(t, main, burnLine("big1", opus, t0.Add(5*time.Minute), 0, 1_200_000, 0, 0, 0))
			if got := burnRun(t, c, "s", main, t0.Add(6*time.Minute)); !strings.Contains(got, "Unusual spend") {
				t.Fatalf("the alert is not said: %q", got)
			}
			var st burnState
			if err := readJSON(c.burnPath("s"), &st); err != nil {
				t.Fatal(err)
			}
			if files := burnFiles(main); st.Tree.behind(files) || st.Tree.update(files, nil) {
				t.Error("the saved tree reads the finished file again")
			}
			// a whole file put in its place is read
			gzipMembers(t, bad, burnLine("late1", sonnet, t0.Add(5*time.Minute), 10, 10, 0, 0, 0)+burnLine("late2", sonnet, t0.Add(5*time.Minute), 10, 10, 0, 0, 0))
			if files := burnFiles(main); !st.Tree.behind(files) || !st.Tree.update(files, nil) || !st.Tree.Seen["late2"] || st.Tree.behind(files) {
				t.Errorf("whole again: not read: %+v", st.Tree.Offsets)
			}
		})
	}
}

// A file that could not be read off the disk is not one refused for good.
func TestDiskErrorIsNotARefusal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	gzipMembers(t, path, userLine("one")+"\n")
	h, err := openTranscriptFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = h.Close()
	var m gzMark
	if err := h.verify(); err == nil || m.refuse(err) {
		t.Errorf("verify of a closed file: %v, mark %+v", err, m)
	}
}

// Reading a file's old part again for a new kind of row does not mark a
// compressed one as read to its end: what came after is still to be read.
func TestUsageRereadLeavesRestOfCompressedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s1.jsonl")
	f := usageFile{Path: path, Session: "s1", Kind: "main", Main: true}
	first := userLine("one") + "\n"
	if err := os.WriteFile(path, []byte(first+strings.Repeat(userLine("x")+"\n", 20)), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := readUsageFile(f, usageFileState{}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	st, whole := p.State, p.State.Off
	st.Off, st.RV = int64(len(first))+int64(len(userLine("x"))+1)*10, 0
	gzipFile(t, path)
	if p, err = readUsageFile(f, st, nil, false); err != nil || !p.RiskyOnly || p.State.Off != st.Off || p.State.settled(f) {
		t.Fatalf("read again: %v to %d, settled %v", err, p.State.Off, p.State.settled(f))
	}
	if p, err = readUsageFile(f, p.State, nil, false); err != nil || p.State.Off != whole || !p.State.settled(f) {
		t.Errorf("the rest: %v to %d of %d, settled %v", err, p.State.Off, whole, p.State.settled(f))
	}
}
