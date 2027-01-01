package prfleet

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// GitExecFunc is a testable seam for running git commands.
type GitExecFunc func(ctx context.Context, repoPath string, args ...string) (stdout, stderr string, exitCode int, err error)

func defaultGitExec(ctx context.Context, repoPath string, args ...string) (string, string, int, error) {
	fullArgs := append([]string{"-C", repoPath}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...) // #nosec G204 -- read-only git plumbing with structured args
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err == nil {
		return outBuf.String(), errBuf.String(), 0, nil
	}
	code := 1
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	}
	return outBuf.String(), errBuf.String(), code, err
}

type gitResult struct {
	ok     bool
	stdout string
	stderr string
	status int
}

func runGit(repoPath string, args []string, timeout time.Duration, execFn GitExecFunc) gitResult {
	if execFn == nil {
		execFn = defaultGitExec
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	stdout, stderr, code, err := execFn(ctx, repoPath, args...)
	if err == nil && code == 0 {
		return gitResult{ok: true, stdout: stdout, stderr: stderr, status: 0}
	}
	if stderr == "" && err != nil {
		stderr = err.Error()
	}
	return gitResult{ok: false, stdout: stdout, stderr: stderr, status: code}
}

var (
	lockfileRe           = regexp.MustCompile(`(?i)(?:^|/)(?:package-lock\.json|pnpm-lock\.yaml|yarn\.lock|bun\.lockb?|go\.sum|Cargo\.lock|poetry\.lock|uv\.lock)$`)
	mergesAfterRe        = regexp.MustCompile(`(?i)(?:merges?\s+after|stacked\s+on|behind\s+(?:unsettled\s+)?parent)\s+#(\d+)`)
	crossRepoMergesAfter = regexp.MustCompile(`(?i)merges?\s+after\s+([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+#\d+|a\s+pull\s+request\s+in\s+another\s+project)`)
	mergeConflictInRe    = regexp.MustCompile(`(?i)Merge conflict in\s+(.+)$`)
	conflictGenericInRe  = regexp.MustCompile(`(?i)CONFLICT\s*\([^)]*\):\s*.*?\s+in\s+(.+)$`)
	hex40Re              = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)
	lsRemoteHeadRe       = regexp.MustCompile(`^[0-9a-fA-F]+\trefs/heads/(.+)$`)
	usageErrPrefixRe     = regexp.MustCompile(`(?i)^(?:usage:|git:\s|unknown option\b)`)
	cmdFailedPrefixRe    = regexp.MustCompile(`(?i)^Command failed:`)
)

// ParseMergeTreeResult parses `git merge-tree --write-tree --name-only` output.
// Rejects usage/error output and only treats stdout path lines as conflict files
// when stdout starts with a 40-hex tree OID header (Audit #7603.14).
func ParseMergeTreeResult(ok bool, status int, stdout, stderr string) MergeTreeResult {
	if ok {
		return MergeTreeResult{Status: "clean", ConflictFiles: []string{}}
	}
	var stdoutLines []string
	for _, l := range strings.Split(stdout, "\n") {
		if t := strings.TrimSpace(l); t != "" {
			stdoutLines = append(stdoutLines, t)
		}
	}
	var stderrLines []string
	for _, l := range strings.Split(stderr, "\n") {
		t := strings.TrimSpace(l)
		if t != "" && !cmdFailedPrefixRe.MatchString(t) {
			stderrLines = append(stderrLines, t)
		}
	}
	lines := make([]string, 0, len(stdoutLines)+len(stderrLines))
	lines = append(lines, stdoutLines...)
	lines = append(lines, stderrLines...)

	usageLine := ""
	for _, l := range lines {
		if usageErrPrefixRe.MatchString(l) {
			usageLine = l
			break
		}
	}
	if status == 129 || usageLine != "" {
		msg := usageLine
		if msg == "" && len(lines) > 0 {
			msg = lines[0]
		}
		if msg == "" {
			msg = "git merge-tree usage error"
		}
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return MergeTreeResult{Status: "unknown", ConflictFiles: []string{}, Error: msg}
	}

	seen := map[string]bool{}
	var files []string
	addFile := func(f string) {
		f = strings.TrimSpace(f)
		if f != "" && !seen[f] {
			seen[f] = true
			files = append(files, f)
		}
	}
	hasConflictLine := false
	for _, line := range lines {
		if strings.Contains(strings.ToUpper(line), "CONFLICT") {
			hasConflictLine = true
		}
		if m := mergeConflictInRe.FindStringSubmatch(line); m != nil {
			addFile(m[1])
		} else if m := conflictGenericInRe.FindStringSubmatch(line); m != nil {
			addFile(m[1])
		}
	}
	hasTreeHeader := len(stdoutLines) > 0 && hex40Re.MatchString(stdoutLines[0])
	if hasTreeHeader {
		for _, line := range stdoutLines[1:] {
			if !hex40Re.MatchString(line) &&
				!strings.HasPrefix(line, "CONFLICT") &&
				!strings.HasPrefix(line, "Auto-merging") &&
				!strings.HasPrefix(line, "fatal:") &&
				!strings.HasPrefix(line, "error:") &&
				!strings.HasPrefix(line, "hint:") &&
				!cmdFailedPrefixRe.MatchString(line) {
				addFile(line)
			}
		}
	}
	if len(files) > 0 || hasConflictLine {
		if len(files) > 30 {
			files = files[:30]
		}
		if files == nil {
			files = []string{}
		}
		return MergeTreeResult{Status: "conflict", ConflictFiles: files}
	}
	errSlice := lines
	if len(errSlice) > 3 {
		errSlice = errSlice[:3]
	}
	errStr := strings.Join(errSlice, " | ")
	if len(errStr) > 200 {
		errStr = errStr[:200]
	}
	return MergeTreeResult{Status: "unknown", ConflictFiles: []string{}, Error: errStr}
}

func inferDefaultBranchFromPulls(pulls []PullSummary) string {
	headRefs := map[string]bool{}
	for _, p := range pulls {
		if h := strings.TrimSpace(p.HeadRef); h != "" {
			headRefs[h] = true
		}
	}
	counts := map[string]int{}
	for _, p := range pulls {
		b := strings.TrimSpace(p.BaseRef)
		if b == "" || headRefs[b] {
			continue
		}
		counts[b]++
	}
	if len(counts) == 0 {
		return "main"
	}
	bestName := ""
	bestCount := -1
	for name, cnt := range counts {
		if cnt > bestCount || (cnt == bestCount && name < bestName) {
			bestName = name
			bestCount = cnt
		}
	}
	return bestName
}

func resolveDefaultBranch(repoPath string, pulls []PullSummary, execFn GitExecFunc) string {
	sym := runGit(repoPath, []string{"symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"}, 0, execFn)
	if sym.ok && strings.TrimSpace(sym.stdout) != "" {
		return strings.TrimPrefix(strings.TrimSpace(sym.stdout), "origin/")
	}
	inferred := inferDefaultBranchFromPulls(pulls)
	seen := map[string]bool{}
	for _, cand := range []string{inferred, "main", "master"} {
		if cand == "" || seen[cand] {
			continue
		}
		seen[cand] = true
		if runGit(repoPath, []string{"rev-parse", "--verify", "--quiet", "refs/remotes/origin/" + cand}, 0, execFn).ok {
			return cand
		}
	}
	if inferred != "" {
		return inferred
	}
	return "main"
}

type prGitRefInfo struct {
	ref               string
	resolvedSHA       string
	refAvailable      bool
	refMatchesHeadSHA bool
}

func resolvePRGitRef(repoPath string, pr PullSummary, execFn GitExecFunc) prGitRefInfo {
	headRef := strings.TrimSpace(pr.HeadRef)
	headSHA := strings.TrimSpace(pr.HeadSHA)
	if headRef != "" {
		r := runGit(repoPath, []string{"rev-parse", "--verify", "--quiet", "refs/remotes/origin/" + headRef + "^{commit}"}, 0, execFn)
		if r.ok && strings.TrimSpace(r.stdout) != "" {
			resolved := strings.TrimSpace(r.stdout)
			matches := headSHA == "" || shaMatches(resolved, headSHA)
			return prGitRefInfo{
				ref:               "origin/" + headRef,
				resolvedSHA:       resolved,
				refAvailable:      true,
				refMatchesHeadSHA: matches,
			}
		}
	}
	if headSHA != "" {
		r := runGit(repoPath, []string{"rev-parse", "--verify", "--quiet", headSHA + "^{commit}"}, 0, execFn)
		if r.ok && strings.TrimSpace(r.stdout) != "" {
			resolved := strings.TrimSpace(r.stdout)
			return prGitRefInfo{
				ref:               resolved,
				resolvedSHA:       resolved,
				refAvailable:      true,
				refMatchesHeadSHA: true,
			}
		}
	}
	return prGitRefInfo{}
}

func shaMatches(a, b string) bool {
	sa := strings.ToLower(strings.TrimSpace(a))
	sb := strings.ToLower(strings.TrimSpace(b))
	if sa == "" || sb == "" {
		return false
	}
	return strings.HasPrefix(sa, sb) || strings.HasPrefix(sb, sa)
}

// GitPlumbingOptions configures CollectRepoGitPlumbing.
type GitPlumbingOptions struct {
	NoFetch                bool
	FetchTimeout           time.Duration
	MaxPairwiseMergeChecks int
	ExecFn                 GitExecFunc
}

// CollectRepoGitPlumbing runs strictly read-only git plumbing (plus optional
// origin ref fetch) to compute exact ahead/behind, merge-tree conflicts, changed
// files, empty-diff already-on-main proofs, git ancestry stacking, and pairwise
// sibling conflict matrices.
func CollectRepoGitPlumbing(repoPath string, pulls []PullSummary, opts GitPlumbingOptions) RepoGitPlumbing {
	if repoPath == "" {
		return RepoGitPlumbing{
			Available:        false,
			DefaultBranch:    inferDefaultBranchFromPulls(pulls),
			GitFetchError:    "Local repository checkout not found",
			ByPRNumber:       map[int]GitPREntry{},
			PairwiseOverlaps: []PairwiseOverlap{},
		}
	}
	if _, err := os.Stat(repoPath); err != nil {
		return RepoGitPlumbing{
			RepoPath:         repoPath,
			Available:        false,
			DefaultBranch:    inferDefaultBranchFromPulls(pulls),
			GitFetchError:    "Local repository checkout not found",
			ByPRNumber:       map[int]GitPREntry{},
			PairwiseOverlaps: []PairwiseOverlap{},
		}
	}

	fetchTimeout := opts.FetchTimeout
	if fetchTimeout <= 0 {
		fetchTimeout = 25 * time.Second
	}
	maxPairwise := opts.MaxPairwiseMergeChecks
	if maxPairwise <= 0 {
		maxPairwise = 60
	}
	execFn := opts.ExecFn

	defaultBranch := resolveDefaultBranch(repoPath, pulls, execFn)
	gitFetched := false
	gitFetchError := ""

	if !opts.NoFetch {
		refsToFetch := map[string]bool{defaultBranch: true}
		for _, pr := range pulls {
			if pr.BaseRef != "" {
				refsToFetch[pr.BaseRef] = true
			}
			if pr.HeadRef != "" {
				refsToFetch[pr.HeadRef] = true
			}
		}
		fallbackDefault := func() {
			t := fetchTimeout
			if t > 12*time.Second {
				t = 12 * time.Second
			}
			runGit(repoPath, []string{
				"fetch", "-q", "--no-tags", "origin",
				"+refs/heads/" + defaultBranch + ":refs/remotes/origin/" + defaultBranch,
			}, t, execFn)
		}
		lsRemote := runGit(repoPath, []string{"ls-remote", "--heads", "origin"}, fetchTimeout, execFn)
		if !lsRemote.ok {
			fallbackDefault()
			msg := strings.TrimSpace(lsRemote.stderr)
			if msg == "" {
				msg = strings.TrimSpace(lsRemote.stdout)
			}
			if msg == "" {
				msg = "git ls-remote failed"
			}
			if len(msg) > 220 {
				msg = msg[:220]
			}
			gitFetchError = msg
		} else {
			remoteHeads := map[string]bool{}
			for _, line := range strings.Split(lsRemote.stdout, "\n") {
				if m := lsRemoteHeadRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
					remoteHeads[m[1]] = true
				}
			}
			var refspecs []string
			for br := range refsToFetch {
				if remoteHeads[br] {
					refspecs = append(refspecs, "+refs/heads/"+br+":refs/remotes/origin/"+br)
				}
			}
			slices.Sort(refspecs)
			fetchFailed := false
			batchErr := ""
			for i := 0; i < len(refspecs); i += 80 {
				end := i + 80
				if end > len(refspecs) {
					end = len(refspecs)
				}
				args := append([]string{"fetch", "-q", "--no-tags", "origin"}, refspecs[i:end]...)
				fr := runGit(repoPath, args, fetchTimeout, execFn)
				if !fr.ok {
					fetchFailed = true
					msg := strings.TrimSpace(fr.stderr)
					if msg == "" {
						msg = strings.TrimSpace(fr.stdout)
					}
					if msg == "" {
						msg = "git fetch failed"
					}
					if len(msg) > 220 {
						msg = msg[:220]
					}
					batchErr = msg
					break
				}
			}
			if !fetchFailed {
				gitFetched = true
			} else {
				fallbackDefault()
				gitFetchError = batchErr
			}
		}
		defaultBranch = resolveDefaultBranch(repoPath, pulls, execFn)
	}

	defRef := "origin/" + defaultBranch
	defRev := runGit(repoPath, []string{"rev-parse", "--verify", "--quiet", defRef + "^{commit}"}, 0, execFn)
	originDefaultSHA := ""
	if defRev.ok {
		originDefaultSHA = strings.TrimSpace(defRev.stdout)
	}

	byPRNumber := make(map[int]GitPREntry, len(pulls))
	resolvedRefs := make(map[int]string, len(pulls))

	for _, pr := range pulls {
		num := pr.Number
		prRef := resolvePRGitRef(repoPath, pr, execFn)
		baseRef := pr.BaseRef
		if baseRef == "" {
			baseRef = defaultBranch
		}
		entry := GitPREntry{
			Number:             num,
			DefaultBranch:      defaultBranch,
			OriginDefaultSHA:   originDefaultSHA,
			BaseRef:            baseRef,
			HeadRef:            pr.HeadRef,
			ExpectedHeadSHA:    pr.HeadSHA,
			RefAvailable:       prRef.refAvailable,
			ResolvedSHA:        prRef.resolvedSHA,
			RefMatchesHeadSHA:  prRef.refMatchesHeadSHA,
			MergeDefault:       MergeTreeResult{Status: "unknown", ConflictFiles: []string{}},
			MergeBase:          MergeTreeResult{Status: "unknown", ConflictFiles: []string{}},
			ChangedFiles:       []string{},
			GitAncestryParents: []int{},
		}

		if prRef.refAvailable && originDefaultSHA != "" {
			resolvedRefs[num] = prRef.ref

			if ab := runGit(repoPath, []string{"rev-list", "--left-right", "--count", defRef + "..." + prRef.ref}, 0, execFn); ab.ok {
				parts := strings.Fields(ab.stdout)
				if len(parts) >= 2 {
					if b, err := strconv.Atoi(parts[0]); err == nil {
						entry.BehindDefault = &b
					}
					if a, err := strconv.Atoi(parts[1]); err == nil {
						entry.AheadDefault = &a
					}
				}
			}

			if entry.BehindDefault != nil && *entry.BehindDefault == 0 {
				entry.MergeDefault = MergeTreeResult{Status: "up_to_date", ConflictFiles: []string{}}
			} else {
				mt := runGit(repoPath, []string{"merge-tree", "--write-tree", "--name-only", defRef, prRef.ref}, 0, execFn)
				entry.MergeDefault = ParseMergeTreeResult(mt.ok, mt.status, mt.stdout, mt.stderr)
			}

			if diffNames := runGit(repoPath, []string{"diff", "--name-only", defRef + "..." + prRef.ref}, 0, execFn); diffNames.ok {
				var allFiles []string
				for _, l := range strings.Split(diffNames.stdout, "\n") {
					if t := strings.TrimSpace(l); t != "" {
						allFiles = append(allFiles, t)
					}
				}
				entry.ChangedFilesTotal = len(allFiles)
				if len(allFiles) > 200 {
					entry.ChangedFiles = allFiles[:200]
				} else {
					entry.ChangedFiles = allFiles
				}
				for _, f := range allFiles {
					if !lockfileRe.MatchString(f) {
						entry.NonLockChangedFiles = append(entry.NonLockChangedFiles, f)
					}
				}
			}

			// Detect zero net diff relative to origin/<default>.
			ahead := 0
			if entry.AheadDefault != nil {
				ahead = *entry.AheadDefault
			}
			if entry.RefMatchesHeadSHA && entry.ChangedFilesTotal == 0 {
				if entry.AheadDefault != nil && ahead == 0 {
					entry.EmptyDiffVsDefault = true
					entry.AllCommitsAlreadyOnDefault = true
				} else if ahead > 0 {
					if allCherryMerged(repoPath, defRef, prRef.ref, execFn) {
						entry.EmptyDiffVsDefault = true
						entry.AllCommitsAlreadyOnDefault = true
					}
				}
			} else if entry.RefMatchesHeadSHA && ahead > 0 && entry.MergeDefault.Status == "clean" {
				if allCherryMerged(repoPath, defRef, prRef.ref, execFn) {
					mtTree := runGit(repoPath, []string{"merge-tree", "--write-tree", defRef, prRef.ref}, 0, execFn)
					mainTree := runGit(repoPath, []string{"rev-parse", defRef + "^{tree}"}, 0, execFn)
					if mtTree.ok && mainTree.ok {
						firstMT, _, _ := strings.Cut(strings.TrimSpace(mtTree.stdout), "\n")
						if strings.TrimSpace(firstMT) == strings.TrimSpace(mainTree.stdout) {
							entry.EmptyDiffVsDefault = true
							entry.AllCommitsAlreadyOnDefault = true
						}
					}
				}
			}

			if pr.BaseRef != "" && pr.BaseRef != defaultBranch {
				baseRefTarget := "origin/" + pr.BaseRef
				if runGit(repoPath, []string{"rev-parse", "--verify", "--quiet", baseRefTarget + "^{commit}"}, 0, execFn).ok {
					if abBase := runGit(repoPath, []string{"rev-list", "--left-right", "--count", baseRefTarget + "..." + prRef.ref}, 0, execFn); abBase.ok {
						parts := strings.Fields(abBase.stdout)
						if len(parts) >= 2 {
							if b, err := strconv.Atoi(parts[0]); err == nil {
								entry.BehindBase = &b
							}
							if a, err := strconv.Atoi(parts[1]); err == nil {
								entry.AheadBase = &a
							}
						}
					}
					if entry.BehindBase != nil && *entry.BehindBase == 0 {
						entry.MergeBase = MergeTreeResult{Status: "up_to_date", ConflictFiles: []string{}}
					} else {
						mtBase := runGit(repoPath, []string{"merge-tree", "--write-tree", "--name-only", baseRefTarget, prRef.ref}, 0, execFn)
						entry.MergeBase = ParseMergeTreeResult(mtBase.ok, mtBase.status, mtBase.stdout, mtBase.stderr)
					}
				}
			}
		}

		byPRNumber[num] = entry
	}

	// Git ancestry stacking detection.
	var prNums []int
	for _, p := range pulls {
		if _, ok := resolvedRefs[p.Number]; ok {
			prNums = append(prNums, p.Number)
		}
	}
	for _, childNum := range prNums {
		childEntry := byPRNumber[childNum]
		childRef := resolvedRefs[childNum]
		if childEntry.AheadDefault == nil || *childEntry.AheadDefault <= 0 {
			continue
		}
		for _, candParentNum := range prNums {
			if candParentNum == childNum {
				continue
			}
			parentEntry := byPRNumber[candParentNum]
			parentRef := resolvedRefs[candParentNum]
			if parentEntry.AheadDefault == nil || *parentEntry.AheadDefault <= 0 {
				continue
			}
			if parentEntry.ResolvedSHA != "" && parentEntry.ResolvedSHA == childEntry.ResolvedSHA {
				continue
			}
			if *parentEntry.AheadDefault >= *childEntry.AheadDefault {
				continue
			}
			if runGit(repoPath, []string{"merge-base", "--is-ancestor", parentRef, childRef}, 0, execFn).ok {
				childEntry.GitAncestryParents = append(childEntry.GitAncestryParents, candParentNum)
			}
		}
		byPRNumber[childNum] = childEntry
	}

	// Pairwise shared-file overlap + merge-tree conflict detection (excluding stacked pairs).
	headRefByNum := make(map[int]string, len(pulls))
	baseRefByNum := make(map[int]string, len(pulls))
	for _, p := range pulls {
		headRefByNum[p.Number] = p.HeadRef
		baseRefByNum[p.Number] = p.BaseRef
	}
	isStackedPair := func(aNum, bNum int) bool {
		aEntry := byPRNumber[aNum]
		bEntry := byPRNumber[bNum]
		if slices.Contains(aEntry.GitAncestryParents, bNum) || slices.Contains(bEntry.GitAncestryParents, aNum) {
			return true
		}
		aHead := headRefByNum[aNum]
		bHead := headRefByNum[bNum]
		if aHead != "" && baseRefByNum[bNum] == aHead {
			return true
		}
		if bHead != "" && baseRefByNum[aNum] == bHead {
			return true
		}
		return false
	}

	pairwiseOverlaps := []PairwiseOverlap{}
	mergeChecksRun := 0
	for i := 0; i < len(prNums); i++ {
		aNum := prNums[i]
		aEntry := byPRNumber[aNum]
		if len(aEntry.NonLockChangedFiles) == 0 {
			continue
		}
		aSet := make(map[string]bool, len(aEntry.NonLockChangedFiles))
		for _, f := range aEntry.NonLockChangedFiles {
			aSet[f] = true
		}
		for j := i + 1; j < len(prNums); j++ {
			bNum := prNums[j]
			if isStackedPair(aNum, bNum) {
				continue
			}
			bEntry := byPRNumber[bNum]
			if len(bEntry.NonLockChangedFiles) == 0 {
				continue
			}
			var shared []string
			for _, f := range bEntry.NonLockChangedFiles {
				if aSet[f] {
					shared = append(shared, f)
				}
			}
			if len(shared) == 0 {
				continue
			}
			mergeStatus := "unchecked"
			conflictFiles := []string{}
			if mergeChecksRun < maxPairwise {
				mergeChecksRun++
				mt := runGit(repoPath, []string{"merge-tree", "--write-tree", "--name-only", resolvedRefs[aNum], resolvedRefs[bNum]}, 0, execFn)
				parsed := ParseMergeTreeResult(mt.ok, mt.status, mt.stdout, mt.stderr)
				mergeStatus = parsed.Status
				conflictFiles = parsed.ConflictFiles
			}
			sharedCap := shared
			if len(sharedCap) > 30 {
				sharedCap = sharedCap[:30]
			}
			low, high := aNum, bNum
			if low > high {
				low, high = high, low
			}
			pairwiseOverlaps = append(pairwiseOverlaps, PairwiseOverlap{
				Low:           low,
				High:          high,
				SharedFiles:   sharedCap,
				SharedCount:   len(shared),
				MergeStatus:   mergeStatus,
				ConflictFiles: conflictFiles,
			})
		}
	}

	return RepoGitPlumbing{
		RepoPath:         repoPath,
		Available:        true,
		DefaultBranch:    defaultBranch,
		OriginDefaultSHA: originDefaultSHA,
		GitFetched:       gitFetched,
		GitFetchError:    gitFetchError,
		ByPRNumber:       byPRNumber,
		PairwiseOverlaps: pairwiseOverlaps,
	}
}

func allCherryMerged(repoPath, defRef, prRef string, execFn GitExecFunc) bool {
	cherry := runGit(repoPath, []string{"cherry", defRef, prRef}, 0, execFn)
	if !cherry.ok {
		return false
	}
	count := 0
	for _, line := range strings.Split(cherry.stdout, "\n") {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		count++
		if !strings.HasPrefix(t, "-") {
			return false
		}
	}
	return count > 0
}

// ExtractMergesAfter extracts same-repo parent PR numbers from merge_after,
// wait text, readiness reasons, and overlap decisions.
func ExtractMergesAfter(waitText string, readinessReasons []string, overlaps []PullOverlap, mergeAfter []MergeAfterRef, repo string) []int {
	parents := map[int]bool{}
	repoLower := strings.ToLower(strings.TrimSpace(repo))
	for _, ma := range mergeAfter {
		st := strings.ToLower(strings.TrimSpace(ma.State))
		if st == "merged" || st == "closed" {
			continue
		}
		maRepo := strings.ToLower(strings.TrimSpace(ma.Repo))
		if repoLower != "" && maRepo != "" && maRepo != repoLower {
			continue
		}
		if ma.Number > 0 {
			parents[ma.Number] = true
		}
	}
	texts := make([]string, 0, 1+len(readinessReasons))
	texts = append(texts, waitText)
	texts = append(texts, readinessReasons...)
	for _, t := range texts {
		for _, m := range mergesAfterRe.FindAllStringSubmatch(t, -1) {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				parents[n] = true
			}
		}
	}
	for _, ov := range overlaps {
		if (ov.Action == "stack" || ov.Action == "order") && ov.Decision != nil && ov.Decision.ParentPRNumber > 0 {
			parents[ov.Decision.ParentPRNumber] = true
		}
	}
	out := make([]int, 0, len(parents))
	for n := range parents {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// ExtractExternalMergesAfter extracts cross-repo parent PR references.
func ExtractExternalMergesAfter(waitText string, readinessReasons []string, mergeAfter []MergeAfterRef, repo string) []string {
	ext := map[string]bool{}
	repoLower := strings.ToLower(strings.TrimSpace(repo))
	for _, ma := range mergeAfter {
		st := strings.ToLower(strings.TrimSpace(ma.State))
		if st == "merged" || st == "closed" {
			continue
		}
		maRepo := strings.TrimSpace(ma.Repo)
		if repoLower != "" && maRepo != "" && strings.ToLower(maRepo) != repoLower && ma.Number > 0 {
			ext[maRepo+"#"+strconv.Itoa(ma.Number)] = true
		}
	}
	texts := make([]string, 0, 1+len(readinessReasons))
	texts = append(texts, waitText)
	texts = append(texts, readinessReasons...)
	for _, t := range texts {
		for _, m := range crossRepoMergesAfter.FindAllStringSubmatch(t, -1) {
			ref := strings.TrimSpace(m[1])
			if ref == "" {
				continue
			}
			if repoLower != "" && strings.HasPrefix(strings.ToLower(ref), repoLower+"#") {
				continue
			}
			ext[ref] = true
		}
	}
	out := make([]string, 0, len(ext))
	for s := range ext {
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

// BuildStackingAndOverlapGraph computes deterministic stacking DAGs and overlap
// clusters per repository.
func BuildStackingAndOverlapGraph(
	pulls []PullSummary,
	gitPlumbingByRepo map[string]RepoGitPlumbing,
	lineInfoByKey map[string]MergeLineInfo,
	overlapsByKey map[string][]PullOverlap,
) (map[string]StackInfo, map[string][]OverlapCluster) {
	byRepo := map[string][]PullSummary{}
	var repoOrder []string
	for _, p := range pulls {
		if _, ok := byRepo[p.Repo]; !ok {
			repoOrder = append(repoOrder, p.Repo)
		}
		byRepo[p.Repo] = append(byRepo[p.Repo], p)
	}

	stackByKey := map[string]StackInfo{}
	overlapClustersByRepo := map[string][]OverlapCluster{}

	for _, repo := range repoOrder {
		repoPulls := byRepo[repo]
		plumbing, hasPlumbing := gitPlumbingByRepo[strings.ToLower(repo)]
		defaultBranch := "main"
		if hasPlumbing && plumbing.DefaultBranch != "" {
			defaultBranch = plumbing.DefaultBranch
		}

		byHeadRef := map[string]int{}
		byNum := map[int]PullSummary{}
		for _, p := range repoPulls {
			byNum[p.Number] = p
			if p.HeadRef != "" {
				byHeadRef[p.HeadRef] = p.Number
			}
		}

		type parentNode struct {
			baseParent         *int
			mergesAfterParents []int
			gitAncestryParents []int
		}
		parentsMap := make(map[int]*parentNode, len(repoPulls))
		childrenMap := make(map[int]map[int]bool, len(repoPulls))
		for _, p := range repoPulls {
			parentsMap[p.Number] = &parentNode{}
			childrenMap[p.Number] = map[int]bool{}
		}

		for _, p := range repoPulls {
			num := p.Number
			key := repo + "#" + strconv.Itoa(num)
			info := parentsMap[num]

			if p.BaseRef != "" && p.BaseRef != defaultBranch {
				if parentNum, ok := byHeadRef[p.BaseRef]; ok && parentNum != num {
					pn := parentNum
					info.baseParent = &pn
				}
			}

			var lineWait string
			var lineReasons []string
			if li, ok := lineInfoByKey[key]; ok {
				lineWait = li.Wait
				lineReasons = li.ReadinessReasons
			}
			var ovs []PullOverlap
			if overlapsByKey != nil {
				ovs = overlapsByKey[key]
			}
			rawAfter := ExtractMergesAfter(lineWait, lineReasons, ovs, p.MergeAfter, repo)
			for _, n := range rawAfter {
				if n != num {
					if _, exists := byNum[n]; exists {
						info.mergesAfterParents = append(info.mergesAfterParents, n)
					}
				}
			}
			if hasPlumbing {
				if gitEntry, ok := plumbing.ByPRNumber[num]; ok {
					for _, n := range gitEntry.GitAncestryParents {
						if n != num {
							if _, exists := byNum[n]; exists {
								info.gitAncestryParents = append(info.gitAncestryParents, n)
							}
						}
					}
				}
			}

			allSet := map[int]bool{}
			if info.baseParent != nil {
				allSet[*info.baseParent] = true
			}
			for _, n := range info.mergesAfterParents {
				allSet[n] = true
			}
			for _, n := range info.gitAncestryParents {
				allSet[n] = true
			}
			for par := range allSet {
				if cm, ok := childrenMap[par]; ok {
					cm[num] = true
				}
			}
		}

		depthMemo := map[int]int{}
		var computeDepth func(num int, visiting map[int]bool) int
		computeDepth = func(num int, visiting map[int]bool) int {
			if d, ok := depthMemo[num]; ok {
				return d
			}
			if visiting[num] {
				return 1
			}
			visiting[num] = true
			info := parentsMap[num]
			p := byNum[num]
			var pars []int
			if info != nil {
				if info.baseParent != nil {
					pars = append(pars, *info.baseParent)
				}
				pars = append(pars, info.mergesAfterParents...)
				pars = append(pars, info.gitAncestryParents...)
			}
			d := 0
			if len(pars) > 0 {
				maxP := 0
				for _, par := range pars {
					if pd := computeDepth(par, visiting); pd > maxP {
						maxP = pd
					}
				}
				d = 1 + maxP
			} else if p.BaseRef != "" && p.BaseRef != defaultBranch {
				d = 1
			}
			delete(visiting, num)
			depthMemo[num] = d
			return d
		}

		for _, p := range repoPulls {
			num := p.Number
			key := repo + "#" + strconv.Itoa(num)
			info := parentsMap[num]
			allSet := map[int]bool{}
			if info.baseParent != nil {
				allSet[*info.baseParent] = true
			}
			for _, n := range info.mergesAfterParents {
				allSet[n] = true
			}
			for _, n := range info.gitAncestryParents {
				allSet[n] = true
			}
			allParents := make([]int, 0, len(allSet))
			for n := range allSet {
				allParents = append(allParents, n)
			}
			slices.Sort(allParents)

			blocksPRs := make([]int, 0, len(childrenMap[num]))
			for ch := range childrenMap[num] {
				blocksPRs = append(blocksPRs, ch)
			}
			slices.Sort(blocksPRs)

			baseRef := p.BaseRef
			if baseRef == "" {
				baseRef = defaultBranch
			}
			baseIsDefault := p.BaseRef == "" || p.BaseRef == defaultBranch
			maParents := info.mergesAfterParents
			if maParents == nil {
				maParents = []int{}
			}
			gitParents := info.gitAncestryParents
			if gitParents == nil {
				gitParents = []int{}
			}
			stackByKey[key] = StackInfo{
				DefaultBranch:      defaultBranch,
				BaseRef:            baseRef,
				BaseIsDefault:      baseIsDefault,
				BaseParent:         info.baseParent,
				MergesAfterParents: maParents,
				GitAncestryParents: gitParents,
				AllParents:         allParents,
				BlocksPRs:          blocksPRs,
				StackDepth:         computeDepth(num, map[int]bool{}),
				IsStacked:          !baseIsDefault || len(allParents) > 0,
			}
		}

		// Build overlap clusters via BFS over pairwise overlaps.
		adj := map[int][]int{}
		pairs := plumbing.PairwiseOverlaps
		for _, pair := range pairs {
			adj[pair.Low] = append(adj[pair.Low], pair.High)
			adj[pair.High] = append(adj[pair.High], pair.Low)
		}
		var nodes []int
		for n := range adj {
			nodes = append(nodes, n)
		}
		slices.Sort(nodes)
		visited := map[int]bool{}
		clusters := []OverlapCluster{}
		for _, start := range nodes {
			if visited[start] {
				continue
			}
			var comp []int
			q := []int{start}
			visited[start] = true
			for len(q) > 0 {
				cur := q[0]
				q = q[1:]
				comp = append(comp, cur)
				for _, nxt := range adj[cur] {
					if !visited[nxt] {
						visited[nxt] = true
						q = append(q, nxt)
					}
				}
			}
			slices.Sort(comp)
			compSet := make(map[int]bool, len(comp))
			for _, n := range comp {
				compSet[n] = true
			}
			var compPairs []PairwiseOverlap
			fileSeen := map[string]bool{}
			var sharedFiles []string
			conflictCount := 0
			uncheckedCount := 0
			for _, pair := range pairs {
				if compSet[pair.Low] && compSet[pair.High] {
					compPairs = append(compPairs, pair)
					for _, f := range pair.SharedFiles {
						if !fileSeen[f] {
							fileSeen[f] = true
							sharedFiles = append(sharedFiles, f)
						}
					}
					switch pair.MergeStatus {
					case "conflict":
						conflictCount++
					case "unchecked", "unknown":
						uncheckedCount++
					}
				}
			}
			if len(sharedFiles) > 25 {
				sharedFiles = sharedFiles[:25]
			}
			clusters = append(clusters, OverlapCluster{
				PRs:                comp,
				SharedFiles:        sharedFiles,
				PairCount:          len(compPairs),
				ConflictPairCount:  conflictCount,
				UncheckedPairCount: uncheckedCount,
				Pairs:              compPairs,
			})
		}
		overlapClustersByRepo[repo] = clusters
	}

	return stackByKey, overlapClustersByRepo
}
