package scout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// DefaultMaxBundles is the retention cap for saved scout bundles.
	DefaultMaxBundles = 50
)

// DefaultStoreDir returns the default scout bundle cache root, honoring
// WP_SCOUT_DIR when set.
func DefaultStoreDir() (string, error) {
	if env := strings.TrimSpace(os.Getenv("WP_SCOUT_DIR")); env != "" {
		return env, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("resolve user cache dir: %w", err)
	}
	return filepath.Join(base, "waypoint", "scouts"), nil
}

// Store persists and loads scout evidence bundles on disk.
type Store struct {
	Root       string
	MaxBundles int
}

// NewStore returns a Store rooted at root with default retention.
func NewStore(root string) *Store {
	return &Store{Root: root, MaxBundles: DefaultMaxBundles}
}

// CreateBundleDir atomically allocates a unique bundle directory with 0700
// permissions and returns its bundle ID and absolute directory path.
func (s *Store) CreateBundleDir(now time.Time) (id, dir string, err error) {
	if strings.TrimSpace(s.Root) == "" {
		return "", "", errors.New("store root is empty")
	}
	if err := os.MkdirAll(s.Root, 0o700); err != nil {
		return "", "", err
	}
	stamp := now.UTC().Format("20060102-150405")
	dir, err = os.MkdirTemp(s.Root, stamp+"-")
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(filepath.Join(dir, "slices"), 0o700); err != nil {
		return "", "", err
	}
	return filepath.Base(dir), dir, nil
}

// SliceFilename builds a collision-free filename for a slice result.
func SliceFilename(idx int, sliceID, modelSpec string) string {
	var b strings.Builder
	for _, r := range sliceID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		if b.Len() >= 48 {
			break
		}
	}
	safe := b.String()
	if safe == "" {
		safe = "slice"
	}
	sum := sha256.Sum256([]byte(sliceID + "\x00" + modelSpec))
	return fmt.Sprintf("%03d-%s-%x.json", idx, safe, sum[:4])
}

// SaveSlice atomically writes one finished slice result under bundleDir/slices/.
func (s *Store) SaveSlice(bundleDir string, idx int, sr SliceResult) error {
	if bundleDir == "" {
		return errors.New("bundle dir is empty")
	}
	slicesDir := filepath.Join(bundleDir, "slices")
	if err := os.MkdirAll(slicesDir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(sr, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	path := filepath.Join(slicesDir, SliceFilename(idx, sr.SliceID, sr.Model))
	return writeFileAtomic(path, data, 0o600)
}

// SaveInitialBundle atomically writes an initial partial bundle.json before
// workers start so even a SIGKILL leaves the bundle discoverable by List and
// recoverable by LoadBundle from slices/*.json.
func (s *Store) SaveInitialBundle(bundleDir string, b *Bundle) error {
	if bundleDir == "" || b == nil {
		return errors.New("bundle dir and bundle are required")
	}
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return writeFileAtomic(filepath.Join(bundleDir, "bundle.json"), raw, 0o600)
}

// SaveBundle atomically writes bundle.json and report.md, then prunes old
// bundles for the same repo beyond MaxBundles (best-effort).
func (s *Store) SaveBundle(bundleDir string, b *Bundle) error {
	if bundleDir == "" || b == nil {
		return errors.New("bundle dir and bundle are required")
	}
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := writeFileAtomic(filepath.Join(bundleDir, "bundle.json"), raw, 0o600); err != nil {
		return err
	}
	report := RenderMarkdown(b)
	if err := writeFileAtomic(filepath.Join(bundleDir, "report.md"), []byte(report), 0o600); err != nil {
		return err
	}
	keepID := b.Meta.ID
	if keepID == "" {
		keepID = filepath.Base(bundleDir)
	}
	s.Prune(keepID, b.Meta.RepoSlug)
	return nil
}

// LoadBundle loads bundle.json for the given bundle ID. If the bundle is
// marked Partial with no compiled Slices (e.g. after a hard kill mid-run),
// saved slice files from slices/*.json are hydrated into b.Slices.
func (s *Store) LoadBundle(id string) (*Bundle, error) {
	dir, err := s.bundleDir(id)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, "bundle.json")) // #nosec G304 -- bundleDir validates id stays inside s.Root
	if err != nil {
		return nil, err
	}
	var b Bundle
	if err := json.Unmarshal(data, &b); err != nil {
		return nil, fmt.Errorf("parse bundle %q: %w", id, err)
	}
	if b.Meta.Partial && len(b.Slices) == 0 {
		s.hydrateSlices(dir, &b)
	}
	return &b, nil
}

func (s *Store) hydrateSlices(bundleDir string, b *Bundle) {
	slicesDir := filepath.Join(bundleDir, "slices")
	entries, err := os.ReadDir(slicesDir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		names = append(names, e.Name())
	}
	sort.Strings(names)
	hasUsage := b.Meta.TotalUsage != (TokenUsage{})
	for _, name := range names {
		raw, rerr := os.ReadFile(filepath.Join(slicesDir, name)) // #nosec G304 -- name comes from ReadDir of slicesDir
		if rerr != nil {
			continue
		}
		var sr SliceResult
		if json.Unmarshal(raw, &sr) != nil {
			continue
		}
		b.Slices = append(b.Slices, sr)
		if !hasUsage {
			b.Meta.TotalUsage.Add(sr.Usage)
		}
	}
}

// LoadReport reads report.md for the given bundle ID, falling back to
// rendering from bundle.json if report.md is absent.
func (s *Store) LoadReport(id string) (string, error) {
	dir, err := s.bundleDir(id)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(dir, "report.md")) // #nosec G304 -- bundleDir validates id stays inside s.Root
	if err == nil {
		return string(data), nil
	}
	b, berr := s.LoadBundle(id)
	if berr != nil {
		return "", berr
	}
	return RenderMarkdown(b), nil
}

// List returns saved bundle metadata sorted newest-first, optionally filtered
// to repoSlug unless all is true.
func (s *Store) List(repoSlug string, all bool, limit int) ([]BundleMeta, error) {
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var metas []BundleMeta
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		b, err := s.LoadBundle(e.Name())
		if err != nil {
			continue
		}
		if !all && repoSlug != "" && b.Meta.RepoSlug != repoSlug {
			continue
		}
		metas = append(metas, b.Meta)
	}
	sort.Slice(metas, func(i, j int) bool {
		if !metas[i].CreatedAt.Equal(metas[j].CreatedAt) {
			return metas[i].CreatedAt.After(metas[j].CreatedAt)
		}
		return metas[i].ID > metas[j].ID
	})
	if limit > 0 && len(metas) > limit {
		metas = metas[:limit]
	}
	return metas, nil
}

// Prune removes the oldest bundle directories for repoSlug beyond MaxBundles,
// preserving keepID. Only directories containing a readable bundle.json whose
// Meta.RepoSlug matches repoSlug are ever considered; non-bundle directories
// and other repositories' bundles are never touched.
// inFlightGrace protects partial bundles of runs that may still be running;
// older partials are treated as crashed and prunable.
const inFlightGrace = 12 * time.Hour

func (s *Store) Prune(keepID, repoSlug string) {
	maxKeep := s.MaxBundles
	if maxKeep <= 0 {
		maxKeep = DefaultMaxBundles
	}
	entries, err := os.ReadDir(s.Root)
	if err != nil {
		return
	}
	type bundleItem struct {
		dirName   string
		bundleID  string
		createdAt time.Time
		inFlight  bool
	}
	var items []bundleItem
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dirName := e.Name()
		raw, rerr := os.ReadFile(filepath.Join(s.Root, dirName, "bundle.json")) // #nosec G304 -- dirName comes from ReadDir(s.Root)
		if rerr != nil {
			continue
		}
		var header struct {
			Meta BundleMeta `json:"meta"`
		}
		if json.Unmarshal(raw, &header) != nil {
			continue
		}
		if header.Meta.RepoSlug != repoSlug {
			continue
		}
		items = append(items, bundleItem{
			dirName:   dirName,
			bundleID:  header.Meta.ID,
			createdAt: header.Meta.CreatedAt,
			inFlight:  header.Meta.Partial && time.Since(header.Meta.CreatedAt) < inFlightGrace,
		})
	}
	if len(items) <= maxKeep {
		return
	}
	sort.Slice(items, func(i, j int) bool {
		if !items[i].createdAt.Equal(items[j].createdAt) {
			return items[i].createdAt.After(items[j].createdAt)
		}
		return items[i].dirName > items[j].dirName
	})
	for _, it := range items[maxKeep:] {
		if it.inFlight || it.dirName == keepID || (it.bundleID != "" && it.bundleID == keepID) {
			continue
		}
		_ = os.RemoveAll(filepath.Join(s.Root, it.dirName))
	}
}

func (s *Store) bundleDir(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return "", fmt.Errorf("invalid bundle id %q", id)
	}
	return filepath.Join(s.Root, id), nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// CheckBundle re-verifies all cited quotes in b against the current checkout
// and compares cited_file_hashes, HeadSHA, and DirtyHash to detect staleness.
func CheckBundle(ctx context.Context, b *Bundle) (*StalenessReport, error) {
	if b == nil {
		return nil, errors.New("bundle is nil")
	}
	root := b.Meta.RepoRoot
	rep := &StalenessReport{
		BundleID:        b.Meta.ID,
		BundleHeadSHA:   b.Meta.HeadSHA,
		BundleDirtyHash: b.Meta.DirtyHash,
	}

	cur := ComputeWorktreeState(ctx, root, b.Meta.BaseRef)
	rep.CurrentHeadSHA = cur.HeadSHA
	rep.CurrentDirtyHash = cur.DirtyHash
	if b.Meta.HeadSHA != cur.HeadSHA {
		rep.HeadChanged = true
	}
	if b.Meta.DirtyHash != cur.DirtyHash {
		rep.DirtyChanged = true
	}
	// A git checkout whose local changes could not be hashed, now or when the
	// bundle was made, cannot be shown unchanged.
	if cur.Unknown || (b.Meta.HeadSHA != "" && b.Meta.DirtyHash == "") {
		rep.WorktreeUnknown = true
	}

	paths := make([]string, 0, len(b.Meta.CitedFileHashes))
	for p := range b.Meta.CitedFileHashes {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	for _, rel := range paths {
		wantHash := b.Meta.CitedFileHashes[rel]
		target, err := withinRoot(root, rel)
		if err != nil {
			status := "missing"
			if errors.Is(err, errPathEscape) {
				status = "path_escape"
			}
			rep.ChangedFiles = append(rep.ChangedFiles, StaleFile{
				Path:       rel,
				BundleHash: wantHash,
				Status:     status,
			})
			continue
		}
		// A cited path now a FIFO would hang the check on a plain read.
		data, err := readRegularFile(target, 0)
		if err != nil {
			rep.ChangedFiles = append(rep.ChangedFiles, StaleFile{
				Path:       rel,
				BundleHash: wantHash,
				Status:     "missing",
			})
			continue
		}
		sum := sha256.Sum256(data)
		gotHash := hex.EncodeToString(sum[:])
		if gotHash != wantHash {
			rep.ChangedFiles = append(rep.ChangedFiles, StaleFile{
				Path:       rel,
				BundleHash: wantHash,
				Current:    gotHash,
				Status:     "changed",
			})
		}
	}

	recheck := func(source string, checks []QuoteCheck) {
		for _, prev := range checks {
			if prev.Status != QuoteVerified {
				continue
			}
			rep.ReverifiedQuotes++
			curQC := VerifyEvidence(root, prev.Evidence)
			if curQC.Status != QuoteVerified {
				rep.BrokenQuotes = append(rep.BrokenQuotes, StaleQuote{
					Source:    source,
					Check:     curQC,
					WasStatus: prev.Status,
				})
			}
		}
	}

	for _, sr := range b.Slices {
		recheck("slice:"+sr.SliceID+":checked", sr.CheckedChecks)
	}
	for _, cl := range b.Claims {
		recheck("claim:"+cl.ID, cl.Checks)
		if cl.Verify != nil {
			recheck("verify:"+cl.ID, cl.Verify.Checks)
		}
	}

	rep.Stale = rep.HeadChanged || rep.DirtyChanged || rep.WorktreeUnknown || len(rep.ChangedFiles) > 0 || len(rep.BrokenQuotes) > 0
	return rep, nil
}
