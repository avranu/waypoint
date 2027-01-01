package prfleet

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/verifyloop"
)

// listedPullPayload is carried in-memory on ListedItem.Payload (never persisted to state.json).
type listedPullPayload struct {
	Repo               string
	Number             int
	State              string
	Armed              bool
	Urgent             bool
	CI                 string
	BaseRef            string
	HeadRef            string
	HeadSHA            string
	Pushes             int
	CommentsTotal      int
	FindingsTotal      int
	ChangesRequested   int
	SupersededAt       string
	GitMergeStatus     string
	EmptyDiffVsDefault bool
	Priority           int
	Summary            PullSummary
}

// Adapter implements verifyloop.Adapter for PR fleet & merge-line assessment.
// All per-run caches live on the struct (guarded by mu) rather than package globals (WP-3123).
type Adapter struct {
	mu               sync.Mutex
	fleetSnapshot    *FleetSnapshot
	repoMap          map[string]string
	gitPlumbing      map[string]RepoGitPlumbing
	stackByKey       map[string]StackInfo
	openPRNumsByRepo map[string]map[int]bool
	lineInfoByKey    map[string]MergeLineInfo
	frontKeys        map[string]bool
	ciDoctorWorkKeys map[string]bool
}

// New creates a fresh pr-fleet Adapter instance.
func New() *Adapter {
	return &Adapter{
		gitPlumbing:      map[string]RepoGitPlumbing{},
		stackByKey:       map[string]StackInfo{},
		openPRNumsByRepo: map[string]map[int]bool{},
		lineInfoByKey:    map[string]MergeLineInfo{},
		frontKeys:        map[string]bool{},
		ciDoctorWorkKeys: map[string]bool{},
	}
}

func (a *Adapter) Name() string                { return "pr-fleet" }
func (a *Adapter) KnownBuckets() []string      { return AllBuckets }
func (a *Adapter) ExternalCloseBucket() string { return verifyloop.BucketClosedExternal }
func (a *Adapter) AppliedBucket() string       { return "" }
func (a *Adapter) EscalatedBucket() string     { return BucketEscalated }
func (a *Adapter) ResumeStageIDs() []string    { return []string{"stage3"} }
func (a *Adapter) StateDirSlug(opts verifyloop.AdapterOpts) string {
	return StateDirSlug(opts)
}

func (a *Adapter) InProgressBuckets() []string {
	return []string{
		verifyloop.BucketPending,
		verifyloop.BucketDeferred,
		BucketPendingCrossVerify,
	}
}

func (a *Adapter) BucketTones() map[string]string {
	return map[string]string{
		BucketVerifiedManualMerge:       "good",
		BucketHealthyMoving:             "good",
		BucketStackedWaitingParent:      "neutral",
		BucketNudgeVerified:             "info",
		BucketNeedsRearchitect:          "warn",
		BucketOverlapSuperseded:         "warn",
		BucketBlockedWaiting:            "neutral",
		BucketPendingCrossVerify:        "alert",
		BucketEscalated:                 "alert",
		verifyloop.BucketDeferred:       "alert",
		verifyloop.BucketPending:        "muted",
		verifyloop.BucketClosedExternal: "muted",
	}
}

func (a *Adapter) GetSourceVersion(item verifyloop.ListedItem) string {
	p, ok := item.Payload.(listedPullPayload)
	if !ok {
		return item.UpdatedAt
	}
	boolBit := func(b bool) string {
		if b {
			return "1"
		}
		return "0"
	}
	return strings.Join([]string{
		p.HeadSHA,
		p.State,
		boolBit(p.Armed),
		p.CI,
		p.BaseRef,
		strconv.Itoa(p.Pushes),
		strconv.Itoa(p.CommentsTotal),
		strconv.Itoa(p.FindingsTotal),
		strconv.Itoa(p.ChangesRequested),
		p.SupersededAt,
		boolBit(p.Urgent),
		p.GitMergeStatus,
		boolBit(p.EmptyDiffVsDefault),
		item.UpdatedAt,
	}, ":")
}

func (a *Adapter) SummarizeStage0ForDashboard(rec *verifyloop.ItemRecord) any {
	if rec == nil || rec.Stage0 == nil {
		return nil
	}
	s0 := rec.Stage0
	sc, _ := boolField(s0, "shortCircuit")
	elig := mapField(s0, "manualMergeEligibility")
	eligOK, _ := boolField(elig, "eligible")
	return map[string]any{
		"shortCircuit":        sc,
		"ruleId":              s0["ruleId"],
		"ciTier":              mapField(s0, "checks")["ciTier"],
		"eligibleManualMerge": eligOK,
		"hardBlockers":        verifyloop.AnyStringSlice(elig["hardBlockers"]),
		"impactScore":         intField(elig, "impactScore"),
		"gitMerge":            firstNonEmpty(verifyloop.AnyString(mapField(mapField(s0, "git"), "mergeDefault")["status"]), "unknown"),
		"stackedOn":           intSliceField(mapField(s0, "stack"), "allParents"),
		"blocksPRs":           intSliceField(mapField(s0, "stack"), "blocksPRs"),
	}
}

func (a *Adapter) ensureRepoMapLocked(cfg verifyloop.Config) map[string]string {
	if a.repoMap != nil {
		return a.repoMap
	}
	var extraDirs []string
	if cfg.AdapterOpts.IncludeCwdRepo == nil || *cfg.AdapterOpts.IncludeCwdRepo {
		if cwd, err := os.Getwd(); err == nil {
			extraDirs = append(extraDirs, cwd)
		}
	}
	extraDirs = append(extraDirs, cfg.AdapterOpts.ExtraRepoDirs...)
	a.repoMap = verifyloop.DiscoverAllLocalRepos(cfg.ProjectsRoot, extraDirs, nil)
	return a.repoMap
}

var mergesAfterNumInlineRe = regexp.MustCompile(`(?i)merges?\s+after\s+#\d+`)

// ListItems queries open pulls, fleet-level telemetry in parallel, runs read-only
// local git plumbing once per repo, writes fleet-snapshot.json, and returns
// priority-sorted items.
func (a *Adapter) ListItems(ctx context.Context, cfg verifyloop.Config) ([]verifyloop.ListedItem, error) {
	client, err := verifyloop.NewWPClient(cfg)
	if err != nil {
		return nil, err
	}
	opts := cfg.AdapterOpts
	var reposFilter []string
	for _, r := range opts.Repos {
		if t := strings.TrimSpace(r); t != "" {
			reposFilter = append(reposFilter, t)
		}
	}
	projectFilter := strings.TrimSpace(opts.Project)
	allRepos := opts.AllRepos

	var pulls []PullSummary
	if len(reposFilter) > 0 {
		seen := map[string]bool{}
		for _, repo := range reposFilter {
			var resp struct {
				Pulls []PullSummary `json:"pulls"`
			}
			if err := client.GetJSON(ctx, "/api/v1/pulls?state=open&repo="+url.QueryEscape(repo), &resp); err != nil {
				return nil, err
			}
			for _, p := range resp.Pulls {
				k := fmt.Sprintf("%s#%d", p.Repo, p.Number)
				if !seen[k] {
					seen[k] = true
					pulls = append(pulls, p)
				}
			}
		}
	} else {
		qs := url.Values{"state": {"open"}}
		if projectFilter != "" && !allRepos {
			qs.Set("project", projectFilter)
		}
		var resp struct {
			Pulls []PullSummary `json:"pulls"`
		}
		if err := client.GetJSON(ctx, "/api/v1/pulls?"+qs.Encode(), &resp); err != nil {
			return nil, err
		}
		pulls = append(pulls, resp.Pulls...)
	}

	singleRepo := ""
	if len(reposFilter) == 1 {
		singleRepo = reposFilter[0]
	}
	repoQs := ""
	if singleRepo != "" {
		repoQs = "?repo=" + url.QueryEscape(singleRepo)
	}

	var (
		doctorMap    map[string]any
		ciStatusMap  map[string]any
		ciLineMap    map[string]any
		roundsMap    map[string]any
		guardMap     map[string]any
		guardLiveMap map[string]any
		serverMap    map[string]any
		wg           sync.WaitGroup
	)
	fetchOpt := func(path string, target *map[string]any) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var m map[string]any
			if ok, _ := client.GetOptionalJSON(ctx, path, &m); ok {
				*target = m
			}
		}()
	}
	fetchOpt("/api/v1/ci/doctor"+repoQs, &doctorMap)
	fetchOpt("/api/v1/ci", &ciStatusMap)
	fetchOpt("/api/v1/ci/line"+repoQs, &ciLineMap)
	fetchOpt("/api/v1/babysit/rounds?days=7", &roundsMap)
	fetchOpt("/api/v1/usage/guard?days=2", &guardMap)
	fetchOpt("/api/v1/usage/guard/live?days=2", &guardLiveMap)
	fetchOpt("/api/v1/server/status", &serverMap)
	wg.Wait()

	lineInfoByKey := map[string]MergeLineInfo{}
	frontKeys := map[string]bool{}
	ciDoctorWorkKeys := map[string]bool{}
	mergeLines := []MergeLineSnap{}

	if cwList, ok := doctorMap["ci_work"].([]any); ok {
		for _, el := range cwList {
			if m, _ := el.(map[string]any); m != nil {
				r := verifyloop.AnyString(m["repo"])
				n := intField(m, "number")
				if r != "" && n > 0 {
					ciDoctorWorkKeys[fmt.Sprintf("%s#%d", r, n)] = true
				}
			}
		}
	}

	doctorLinesByRepo := map[string]map[string]any{}
	if dLines, ok := doctorMap["lines"].([]any); ok {
		for _, el := range dLines {
			if dl, _ := el.(map[string]any); dl != nil {
				r := verifyloop.AnyString(dl["repo"])
				b := firstNonEmpty(verifyloop.AnyString(dl["base"]), "main")
				if r != "" {
					doctorLinesByRepo[r+":"+b] = dl
				}
			}
		}
	}

	if cLines, ok := ciLineMap["lines"].([]any); ok {
		for _, el := range cLines {
			ln, _ := el.(map[string]any)
			if ln == nil {
				continue
			}
			repo := verifyloop.AnyString(ln["repo"])
			base := firstNonEmpty(verifyloop.AnyString(ln["base"]), "main")
			armedRaw, _ := ln["armed"].([]any)
			var armed []map[string]any
			for _, ael := range armedRaw {
				if am, _ := ael.(map[string]any); am != nil {
					armed = append(armed, am)
				}
			}
			dl := doctorLinesByRepo[repo+":"+base]
			stalled, _ := boolField(dl, "stalled")
			if !stalled {
				bn := mapField(doctorMap, "bottleneck")
				if verifyloop.AnyString(bn["repo"]) == repo && verifyloop.AnyString(bn["kind"]) == "stalled" {
					stalled = true
				}
			}
			doctorFrontNum := intField(mapField(dl, "front"), "number")
			var front map[string]any
			if doctorFrontNum > 0 {
				for _, am := range armed {
					if intField(am, "number") == doctorFrontNum {
						front = am
						break
					}
				}
			}
			if front == nil {
				for _, am := range armed {
					if q, _ := boolField(am, "queued"); q {
						front = am
						break
					}
				}
			}
			if front == nil {
				for _, am := range armed {
					if !mergesAfterNumInlineRe.MatchString(verifyloop.AnyString(am["wait"])) {
						front = am
						break
					}
				}
			}
			if front == nil && len(armed) > 0 {
				front = armed[0]
			}

			var frontNumPtr *int
			frontNum := doctorFrontNum
			if frontNum <= 0 && front != nil {
				frontNum = intField(front, "number")
			}
			if frontNum > 0 {
				fn := frontNum
				frontNumPtr = &fn
				if repo != "" {
					frontKeys[fmt.Sprintf("%s#%d", repo, frontNum)] = true
				}
			}

			mergeLines = append(mergeLines, MergeLineSnap{
				Repo:        repo,
				Base:        base,
				ArmedCount:  len(armed),
				FrontNumber: frontNumPtr,
				FrontState:  firstNonEmpty(verifyloop.AnyString(mapField(dl, "front")["state"]), verifyloop.AnyString(front["babysit"]), verifyloop.AnyString(front["state"])),
				FrontWait:   firstNonEmpty(verifyloop.AnyString(front["wait"]), verifyloop.AnyString(mapField(dl, "front")["wait"])),
				Stalled:     stalled,
				Merges6h:    optIntField(dl, "merges_6h"),
				Merges24h:   optIntField(dl, "merges_24h"),
				Merges7d:    optIntField(dl, "merges_7d"),
			})

			for idx, am := range armed {
				num := intField(am, "number")
				key := fmt.Sprintf("%s#%d", repo, num)
				isFront := idx == 0
				if frontNum > 0 {
					isFront = num == frontNum
				}
				pos := idx + 1
				if isFront {
					pos = 1
				}
				waitingBehind := len(armed) - idx - 1
				if isFront {
					waitingBehind = len(armed) - 1
				}
				if waitingBehind < 0 {
					waitingBehind = 0
				}
				queued, _ := boolField(am, "queued")
				ws := verifyloop.AnyString(am["wait_since"])
				lineInfoByKey[key] = MergeLineInfo{
					Position:      pos,
					TotalInLine:   len(armed),
					IsFrontOfLine: isFront,
					WaitingBehind: waitingBehind,
					LineStalled:   stalled,
					Babysit:       verifyloop.AnyString(am["babysit"]),
					Wait:          verifyloop.AnyString(am["wait"]),
					WaitSince:     ws,
					WaitAgeHours:  hoursSince(ws),
					Queued:        queued,
				}
			}
		}
	}

	var extraDirs []string
	if opts.IncludeCwdRepo == nil || *opts.IncludeCwdRepo {
		if cwd, err := os.Getwd(); err == nil {
			extraDirs = append(extraDirs, cwd)
		}
	}
	extraDirs = append(extraDirs, opts.ExtraRepoDirs...)
	repoMap := verifyloop.DiscoverAllLocalRepos(cfg.ProjectsRoot, extraDirs, nil)

	pullsByRepo := map[string][]PullSummary{}
	openPRNumsByRepo := map[string]map[int]bool{}
	for _, p := range pulls {
		pullsByRepo[p.Repo] = append(pullsByRepo[p.Repo], p)
		rl := strings.ToLower(p.Repo)
		if openPRNumsByRepo[rl] == nil {
			openPRNumsByRepo[rl] = map[int]bool{}
		}
		openPRNumsByRepo[rl][p.Number] = true
	}

	gitPlumbingByRepo := map[string]RepoGitPlumbing{}
	for repo, repoPulls := range pullsByRepo {
		localPath := repoMap[strings.ToLower(repo)]
		gitPlumbingByRepo[strings.ToLower(repo)] = CollectRepoGitPlumbing(localPath, repoPulls, GitPlumbingOptions{
			NoFetch: opts.NoFetch,
		})
	}

	stackByKey, overlapClustersByRepo := BuildStackingAndOverlapGraph(pulls, gitPlumbingByRepo, lineInfoByKey, nil)

	var ciDocSnap *CIDoctorSnap
	if doctorMap != nil {
		var warns []CIDoctorWarnSnap
		if findings, ok := doctorMap["findings"].([]any); ok {
			for _, el := range findings {
				f, _ := el.(map[string]any)
				if f == nil {
					continue
				}
				if strings.ToUpper(verifyloop.AnyString(f["level"])) == "INFO" {
					continue
				}
				warns = append(warns, CIDoctorWarnSnap{
					Level:   firstNonEmpty(verifyloop.AnyString(f["level"]), "WARN"),
					Summary: firstNonEmpty(verifyloop.AnyString(f["summary"]), verifyloop.AnyString(f["title"])),
					Detail:  cutStr(verifyloop.AnyString(f["detail"]), 240),
					Next:    verifyloop.AnyString(f["next"]),
				})
				if len(warns) >= 20 {
					break
				}
			}
		}
		if warns == nil {
			warns = []CIDoctorWarnSnap{}
		}
		ciDocSnap = &CIDoctorSnap{
			Verdict:    verifyloop.AnyString(doctorMap["verdict"]),
			Bottleneck: mapField(doctorMap, "bottleneck"),
			UrgentLane: doctorMap["urgent_lane"],
			Warnings:   warns,
		}
	}

	var runnerPoolSnap *RunnerPoolSnap
	if ciStatusMap != nil {
		hostsRaw, _ := ciStatusMap["hosts"].([]any)
		var hosts []HostPoolSnap
		busy, capacity := 0, 0
		for _, el := range hostsRaw {
			h, _ := el.(map[string]any)
			if h == nil {
				continue
			}
			r := intField(h, "running")
			capVal := intField(h, "capacity")
			busy += r
			capacity += capVal
			var diskGB *int64
			if df, ok := floatField(h, "disk_free"); ok && df > 0 {
				gb := int64(math.Round(df / 1e9))
				diskGB = &gb
			}
			labels := verifyloop.AnyStringSlice(h["labels"])
			if labels == nil {
				labels = []string{}
			}
			hosts = append(hosts, HostPoolSnap{
				Name:       verifyloop.AnyString(h["name"]),
				Running:    r,
				Capacity:   capVal,
				Load1:      h["load1"],
				DiskFreeGB: diskGB,
				Health:     firstNonEmpty(verifyloop.AnyString(h["health"]), "ok"),
				Labels:     labels,
			})
		}
		queuedCount, blockedCount := 0, 0
		if qJobs, ok := ciStatusMap["queued"].([]any); ok {
			for _, el := range qJobs {
				j, _ := el.(map[string]any)
				if strings.ToLower(verifyloop.AnyString(j["status"])) == "blocked" {
					blockedCount++
				} else {
					queuedCount++
				}
			}
		} else {
			queuedCount = intField(ciStatusMap, "queued")
			if queuedCount == 0 {
				queuedCount = intField(mapField(doctorMap, "pool"), "queued")
			}
			if bArr, ok := ciStatusMap["blocked"].([]any); ok {
				blockedCount = len(bArr)
			} else {
				blockedCount = intField(ciStatusMap, "blocked")
				if blockedCount == 0 {
					blockedCount = intField(mapField(doctorMap, "pool"), "blocked")
				}
			}
		}
		if hosts == nil {
			hosts = []HostPoolSnap{}
		}
		runnerPoolSnap = &RunnerPoolSnap{
			Busy:     busy,
			Capacity: capacity,
			Queued:   queuedCount,
			Blocked:  blockedCount,
			Hosts:    hosts,
		}
	}

	var babysitRoundsSnap *BabysitRoundsSnap
	if roundsMap != nil {
		cls := mapField(roundsMap, "class")
		days := intField(roundsMap, "days")
		if days == 0 {
			days = 7
		}
		babysitRoundsSnap = &BabysitRoundsSnap{
			Days:          days,
			Classed:       intField(roundsMap, "classed"),
			Merged:        intField(roundsMap, "merged"),
			NothingPushed: intField(cls, "nothing_pushed"),
			Repeat:        intField(cls, "repeat"),
			Caused:        intField(cls, "caused"),
			CIOrConflict:  intField(cls, "ci_or_conflict"),
			New:           intField(cls, "new"),
		}
	}

	var quotaGuardSnap *QuotaGuardSnap
	if guardMap != nil || guardLiveMap != nil {
		var latestCheck map[string]any
		if checks, ok := guardMap["checks"].([]any); ok && len(checks) > 0 {
			latestCheck, _ = checks[0].(map[string]any)
		} else if checks, ok := mapField(guardMap, "daily")["checks"].([]any); ok && len(checks) > 0 {
			latestCheck, _ = checks[0].(map[string]any)
		}
		liveHold := mapField(guardLiveMap, "hold")
		if liveHold == nil {
			liveHold = mapField(guardMap, "hold")
		}
		holdActive := false
		if liveHold != nil {
			act, _ := boolField(liveHold, "active")
			if act ||
				verifyloop.AnyString(liveHold["rule"]) != "" ||
				verifyloop.AnyString(liveHold["reason"]) != "" ||
				verifyloop.AnyString(liveHold["since"]) != "" {
				holdActive = true
			}
		}
		if !holdActive {
			if ha, _ := boolField(guardLiveMap, "hold_active"); ha {
				holdActive = true
			} else if ha, _ := boolField(guardMap, "hold_active"); ha {
				holdActive = true
			}
		}
		breach, _ := boolField(latestCheck, "breach")
		quotaGuardSnap = &QuotaGuardSnap{
			HoldActive:  holdActive,
			HoldRule:    verifyloop.AnyString(liveHold["rule"]),
			HoldReason:  firstNonEmpty(verifyloop.AnyString(liveHold["reason"]), verifyloop.AnyString(liveHold["why"])),
			WeekPercent: optFloatField(latestCheck, "week_percent"),
			WeekEven:    optFloatField(latestCheck, "week_even"),
			ResetsAt:    verifyloop.AnyString(latestCheck["resets_at"]),
			Breach:      breach,
		}
	}

	var serverSnap *ServerStatusSnap
	if serverMap != nil {
		stalled := []map[string]any{}
		if cols, ok := serverMap["collectors"].([]any); ok {
			for _, el := range cols {
				c, _ := el.(map[string]any)
				if c != nil {
					if st, _ := boolField(c, "stalled"); st {
						stalled = append(stalled, map[string]any{
							"name":         c["name"],
							"waiting":      c["waiting"],
							"stalledSince": c["stalled_since"],
						})
					}
				}
			}
		}
		probs, _ := serverMap["problems"].([]any)
		if len(probs) > 10 {
			probs = probs[:10]
		}
		if probs == nil {
			probs = []any{}
		}
		serverSnap = &ServerStatusSnap{
			Version:           verifyloop.AnyString(serverMap["version"]),
			StalledCollectors: stalled,
			Problems:          probs,
		}
	}

	if reposFilter == nil {
		reposFilter = []string{}
	}
	snap := &FleetSnapshot{
		CollectedAt: time.Now().UTC().Format(time.RFC3339Nano),
		Scope: map[string]any{
			"repos":    reposFilter,
			"project":  projectFilter,
			"allRepos": allRepos,
			"noFetch":  opts.NoFetch,
			"deep":     opts.Deep,
		},
		OpenPullCount:         len(pulls),
		CIDoctor:              ciDocSnap,
		MergeLines:            mergeLines,
		RunnerPool:            runnerPoolSnap,
		BabysitRounds:         babysitRoundsSnap,
		QuotaGuard:            quotaGuardSnap,
		ServerStatus:          serverSnap,
		OverlapClustersByRepo: overlapClustersByRepo,
	}

	a.mu.Lock()
	a.fleetSnapshot = snap
	a.repoMap = repoMap
	a.gitPlumbing = gitPlumbingByRepo
	a.stackByKey = stackByKey
	a.openPRNumsByRepo = openPRNumsByRepo
	a.lineInfoByKey = lineInfoByKey
	a.frontKeys = frontKeys
	a.ciDoctorWorkKeys = ciDoctorWorkKeys
	a.mu.Unlock()

	if cfg.StateDir != "" {
		_ = os.MkdirAll(cfg.StateDir, 0o750)
		if b, err := json.MarshalIndent(snap, "", "  "); err == nil {
			_ = os.WriteFile(filepath.Join(cfg.StateDir, "fleet-snapshot.json"), append(b, '\n'), 0o600)
		}
	}

	// Decorate and priority-sort items.
	type decoratedItem struct {
		item     verifyloop.ListedItem
		priority int
		number   int
	}
	decorated := make([]decoratedItem, 0, len(pulls))
	for _, p := range pulls {
		key := fmt.Sprintf("%s#%d", p.Repo, p.Number)
		var liPtr *MergeLineInfo
		if li, ok := lineInfoByKey[key]; ok {
			liCopy := li
			liPtr = &liCopy
		}
		commentsTotal := 0
		if p.Comments != nil {
			commentsTotal = p.Comments.Bots + p.Comments.People
		}
		findingsTotal := 0
		for _, n := range p.Findings {
			findingsTotal += n
		}
		plumb := gitPlumbingByRepo[strings.ToLower(p.Repo)]
		gitEntry := plumb.ByPRNumber[p.Number]
		prio := ComputeTriagePriority(p, PriorityContext{
			FrontPRKeys:      frontKeys,
			CIDoctorWorkKeys: ciDoctorWorkKeys,
			LineInfo:         liPtr,
			DefaultBranch:    plumb.DefaultBranch,
		})
		stateStr := firstNonEmpty(p.State, "open")
		armedSuffix := "/unarmed"
		if p.Armed {
			armedSuffix = "/armed"
		}
		updatedAt := firstNonEmpty(p.LastActivity, p.OpenedAt)
		baseRef := firstNonEmpty(p.BaseRef, "main")

		decorated = append(decorated, decoratedItem{
			priority: prio,
			number:   p.Number,
			item: verifyloop.ListedItem{
				ID:        p.ID,
				Key:       key,
				Project:   p.Repo,
				Kind:      stateStr + armedSuffix,
				Title:     p.Title,
				URL:       p.URL,
				CreatedAt: p.OpenedAt,
				UpdatedAt: updatedAt,
				Payload: listedPullPayload{
					Repo:               p.Repo,
					Number:             p.Number,
					State:              stateStr,
					Armed:              p.Armed,
					Urgent:             p.Urgent || p.CIUrgent,
					CI:                 p.CI,
					BaseRef:            baseRef,
					HeadRef:            p.HeadRef,
					HeadSHA:            p.HeadSHA,
					Pushes:             p.Pushes,
					CommentsTotal:      commentsTotal,
					FindingsTotal:      findingsTotal,
					ChangesRequested:   p.ChangesRequested,
					SupersededAt:       p.SupersededAt,
					GitMergeStatus:     gitEntry.MergeDefault.Status,
					EmptyDiffVsDefault: gitEntry.EmptyDiffVsDefault,
					Priority:           prio,
					Summary:            p,
				},
			},
		})
	}
	sort.Slice(decorated, func(i, j int) bool {
		if decorated[i].priority != decorated[j].priority {
			return decorated[i].priority > decorated[j].priority
		}
		return decorated[i].number < decorated[j].number
	})
	out := make([]verifyloop.ListedItem, len(decorated))
	for i, d := range decorated {
		out[i] = d.item
	}
	return out, nil
}

// CollectEvidence collects live per-PR Waypoint APIs in parallel, combines them
// with local git plumbing, evaluates hard gates, and runs Stage 0 short-circuits.
func (a *Adapter) CollectEvidence(ctx context.Context, item verifyloop.ListedItem, _ *verifyloop.ItemRecord, cfg verifyloop.Config) (map[string]any, error) {
	client, err := verifyloop.NewWPClient(cfg)
	if err != nil {
		return nil, err
	}
	prID := verifyloop.AnyString(item.ID)
	repo := item.Project
	number := 0
	var summaryPayload PullSummary
	if lp, ok := item.Payload.(listedPullPayload); ok {
		if lp.Repo != "" {
			repo = lp.Repo
		}
		number = lp.Number
		summaryPayload = lp.Summary
	}
	if number == 0 {
		if _, after, ok := strings.Cut(item.Key, "#"); ok {
			number, _ = strconv.Atoi(after)
		}
	}
	key := item.Key
	if key == "" {
		key = fmt.Sprintf("%s#%d", repo, number)
	}

	var (
		detail       PullDetail
		detailOK     bool
		detailErr    string
		readiness    PullReadiness
		readinessOK  bool
		readinessErr string
		todo         PullTodo
		todoOK       bool
		todoErr      string
		babysitEnv   PullBabysitEnvelope
		babysitOK    bool
		babysitErr   string
		overlaps     []PullOverlap
		overlapsOK   bool
		overlapsErr  string
		churn        PullChurn
		churnOK      bool
		churnErr     string
		wg           sync.WaitGroup
	)
	wg.Add(6)
	go func() {
		defer wg.Done()
		detailOK, detailErr = client.GetOptionalJSON(ctx, "/api/v1/pulls/"+url.PathEscape(prID), &detail)
	}()
	go func() {
		defer wg.Done()
		readinessOK, readinessErr = client.GetOptionalJSON(ctx, "/api/v1/pulls/"+url.PathEscape(prID)+"/readiness", &readiness)
	}()
	go func() {
		defer wg.Done()
		todoOK, todoErr = client.GetOptionalJSON(ctx, "/api/v1/pulls/"+url.PathEscape(prID)+"/todo", &todo)
	}()
	go func() {
		defer wg.Done()
		babysitOK, babysitErr = client.GetOptionalJSON(ctx, "/api/v1/pulls/"+url.PathEscape(prID)+"/babysit", &babysitEnv)
	}()
	go func() {
		defer wg.Done()
		overlapsOK, overlapsErr = client.GetOptionalJSON(ctx, "/api/v1/pulls/"+url.PathEscape(prID)+"/overlaps", &overlaps)
	}()
	go func() {
		defer wg.Done()
		churnOK, churnErr = client.GetOptionalJSON(ctx, "/api/v1/pulls/"+url.PathEscape(prID)+"/churn", &churn)
	}()
	wg.Wait()

	if !detailOK {
		if detailErr == "" {
			detailErr = "empty response"
		}
		return nil, fmt.Errorf("failed to fetch PR detail for %s: %s", key, detailErr)
	}
	if detail.MergedAt != "" || detail.ClosedAt != "" || detail.State == "closed" || detail.State == "merged" {
		closedWord := "closed"
		if detail.MergedAt != "" {
			closedWord = "merged"
		}
		return map[string]any{
			"collectedAt":  time.Now().UTC().Format(time.RFC3339Nano),
			"shortCircuit": true,
			"ruleId":       "live_pr_closed",
			"bucket":       verifyloop.BucketClosedExternal,
			"finalReason":  fmt.Sprintf("PR %s is already %s", key, closedWord),
		}, nil
	}

	fetchErrors := map[string]any{}
	if !readinessOK {
		if detail.Shipping != nil && detail.Shipping.Readiness != nil {
			readiness = *detail.Shipping.Readiness
		} else {
			fetchErrors["readiness"] = firstNonEmpty(readinessErr, "readiness fetch failed")
		}
	}
	if !todoOK {
		fetchErrors["todo"] = firstNonEmpty(todoErr, "todo fetch failed")
	}
	if !babysitOK {
		fetchErrors["babysit"] = firstNonEmpty(babysitErr, "babysit fetch failed")
	}
	if !overlapsOK {
		fetchErrors["overlaps"] = firstNonEmpty(overlapsErr, "overlaps fetch failed")
	}
	var churnPtr *PullChurn
	if churnOK {
		churnPtr = &churn
	} else if detail.Churn != nil {
		churnPtr = detail.Churn
	} else {
		fetchErrors["churn"] = firstNonEmpty(churnErr, "churn fetch failed")
	}

	var babysitRaw *PullBabysit
	if babysitOK {
		if babysitEnv.Babysit != nil {
			babysitRaw = babysitEnv.Babysit
		} else {
			babysitRaw = &PullBabysit{
				Active:    babysitEnv.Active,
				State:     babysitEnv.State,
				Wait:      babysitEnv.Wait,
				Round:     babysitEnv.Round,
				MaxRounds: babysitEnv.MaxRounds,
				JobID:     babysitEnv.JobID,
				Rounds:    babysitEnv.Rounds,
			}
		}
	}

	checks := ClassifyChecks(detail, todo)
	openItems := ClassifyOpenFindings(detail, todo)

	a.mu.Lock()
	repoMap := a.ensureRepoMapLocked(cfg)
	repoPlumbing, hasPlumbing := a.gitPlumbing[strings.ToLower(repo)]
	baseStack, hasStack := a.stackByKey[key]
	lineInfo := a.lineInfoByKey[key]
	openPRNums := a.openPRNumsByRepo[strings.ToLower(repo)]
	inDoctorWork := a.ciDoctorWorkKeys[key]
	snap := a.fleetSnapshot
	localRepoPath := repoMap[strings.ToLower(repo)]
	a.mu.Unlock()

	var gitEntry GitPREntry
	if hasPlumbing {
		if ge, ok := repoPlumbing.ByPRNumber[number]; ok {
			gitEntry = ge
		} else {
			gitEntry.MergeDefault = MergeTreeResult{Status: "unknown", ConflictFiles: []string{}}
			gitEntry.MergeBase = MergeTreeResult{Status: "unknown", ConflictFiles: []string{}}
		}
	} else {
		gitEntry.MergeDefault = MergeTreeResult{Status: "unknown", ConflictFiles: []string{}}
		gitEntry.MergeBase = MergeTreeResult{Status: "unknown", ConflictFiles: []string{}}
		gitEntry.ChangedFilesTotal = detail.ChangedFiles
	}

	changedCap := gitEntry.ChangedFiles
	if len(changedCap) > 50 {
		changedCap = changedCap[:50]
	}
	if changedCap == nil {
		changedCap = []string{}
	}
	changedTotal := gitEntry.ChangedFilesTotal
	if changedTotal == 0 {
		changedTotal = len(gitEntry.ChangedFiles)
	}
	gitMap := map[string]any{
		"available":                  hasPlumbing && repoPlumbing.Available,
		"gitFetched":                 hasPlumbing && repoPlumbing.GitFetched,
		"gitFetchError":              repoPlumbing.GitFetchError,
		"defaultBranch":              firstNonEmpty(gitEntry.DefaultBranch, repoPlumbing.DefaultBranch, "main"),
		"originDefaultSha":           firstNonEmpty(gitEntry.OriginDefaultSHA, repoPlumbing.OriginDefaultSHA),
		"baseRef":                    firstNonEmpty(gitEntry.BaseRef, detail.BaseRef, "main"),
		"headRef":                    firstNonEmpty(gitEntry.HeadRef, detail.HeadRef),
		"expectedHeadSha":            firstNonEmpty(gitEntry.ExpectedHeadSHA, detail.HeadSHA),
		"refAvailable":               gitEntry.RefAvailable,
		"resolvedSha":                gitEntry.ResolvedSHA,
		"refMatchesHeadSha":          gitEntry.RefMatchesHeadSHA,
		"aheadDefault":               optIntAny(gitEntry.AheadDefault),
		"behindDefault":              optIntAny(gitEntry.BehindDefault),
		"aheadBase":                  optIntAny(gitEntry.AheadBase),
		"behindBase":                 optIntAny(gitEntry.BehindBase),
		"mergeDefault":               structToMap(gitEntry.MergeDefault),
		"mergeBase":                  structToMap(gitEntry.MergeBase),
		"changedFilesTotal":          changedTotal,
		"changedFiles":               changedCap,
		"emptyDiffVsDefault":         gitEntry.EmptyDiffVsDefault,
		"allCommitsAlreadyOnDefault": gitEntry.AllCommitsAlreadyOnDefault,
	}

	// Sibling overlaps: keep all conflict/unchecked/unknown + up to 5 clean pairs.
	var preservedSibs, cleanSibs []any
	if hasPlumbing {
		for _, pair := range repoPlumbing.PairwiseOverlaps {
			if pair.Low != number && pair.High != number {
				continue
			}
			other := pair.High
			if pair.High == number {
				other = pair.Low
			}
			sf := pair.SharedFiles
			if len(sf) > 6 {
				sf = sf[:6]
			}
			cf := pair.ConflictFiles
			if len(cf) > 6 {
				cf = cf[:6]
			}
			if cf == nil {
				cf = []string{}
			}
			entry := map[string]any{
				"otherPr":       other,
				"sharedCount":   pair.SharedCount,
				"sharedFiles":   sf,
				"mergeStatus":   pair.MergeStatus,
				"conflictFiles": cf,
			}
			if pair.MergeStatus == "conflict" || pair.MergeStatus == "unchecked" || pair.MergeStatus == "unknown" {
				preservedSibs = append(preservedSibs, entry)
			} else if len(cleanSibs) < 5 {
				cleanSibs = append(cleanSibs, entry)
			}
		}
	}
	siblingOverlaps := append(preservedSibs, cleanSibs...)
	if len(siblingOverlaps) > 15 {
		siblingOverlaps = siblingOverlaps[:15]
	}
	if siblingOverlaps == nil {
		siblingOverlaps = []any{}
	}

	if !hasStack {
		defBr := firstNonEmpty(repoPlumbing.DefaultBranch, "main")
		bRef := firstNonEmpty(detail.BaseRef, "main")
		baseStack = StackInfo{
			DefaultBranch:      defBr,
			BaseRef:            bRef,
			BaseIsDefault:      detail.BaseRef == "" || detail.BaseRef == defBr,
			MergesAfterParents: []int{},
			GitAncestryParents: []int{},
			AllParents:         []int{},
			BlocksPRs:          []int{},
		}
	}

	bsWait := lineInfo.Wait
	if babysitRaw != nil && babysitRaw.Wait != "" {
		bsWait = babysitRaw.Wait
	}
	rawExtraAfter := ExtractMergesAfter(bsWait, readiness.Reasons, overlaps, detail.MergeAfter, repo)
	var extraAfter []int
	for _, n := range rawExtraAfter {
		if n != number && (openPRNums == nil || openPRNums[n]) {
			extraAfter = append(extraAfter, n)
		}
	}
	extParents := ExtractExternalMergesAfter(bsWait, readiness.Reasons, detail.MergeAfter, repo)

	if len(extraAfter) > 0 {
		a.mu.Lock()
		for _, parNum := range extraAfter {
			pKey := fmt.Sprintf("%s#%d", repo, parNum)
			if ps, ok := a.stackByKey[pKey]; ok {
				if !slices.Contains(ps.BlocksPRs, number) {
					ps.BlocksPRs = append(ps.BlocksPRs, number)
					slices.Sort(ps.BlocksPRs)
					a.stackByKey[pKey] = ps
				}
			}
		}
		a.mu.Unlock()
	}

	allParents := dedupSortedInts(baseStack.AllParents, extraAfter)
	maParents := dedupSortedInts(baseStack.MergesAfterParents, extraAfter)
	stack := baseStack
	stack.MergesAfterParents = maParents
	stack.AllParents = allParents
	stack.ExternalParents = extParents
	stack.IsStacked = !baseStack.BaseIsDefault || len(allParents) > 0 || len(extParents) > 0

	roundClassCounts := map[string]int{}
	recentRounds := []map[string]any{}
	if babysitRaw != nil {
		for _, r := range babysitRaw.Rounds {
			cls := firstNonEmpty(r.Class, "unknown")
			roundClassCounts[cls]++
		}
		start := len(babysitRaw.Rounds) - 5
		if start < 0 {
			start = 0
		}
		for _, r := range babysitRaw.Rounds[start:] {
			recentRounds = append(recentRounds, map[string]any{
				"n":       r.N,
				"sha":     cutStr(r.SHA, 7),
				"class":   r.Class,
				"at":      emptyToNil(r.At),
				"endedAt": emptyToNil(r.EndedAt),
			})
		}
	}
	bsState := "none"
	bsActive := false
	bsRound, bsMaxRounds := 0, 0
	var bsJobID any
	if babysitRaw != nil {
		bsActive = babysitRaw.Active
		bsState = firstNonEmpty(babysitRaw.State, "stopped")
		bsRound = babysitRaw.Round
		bsMaxRounds = babysitRaw.MaxRounds
		bsJobID = babysitRaw.JobID
	}
	babysitMap := map[string]any{
		"active":           bsActive,
		"state":            bsState,
		"wait":             bsWait,
		"round":            bsRound,
		"maxRounds":        bsMaxRounds,
		"jobId":            bsJobID,
		"roundClassCounts": roundClassCounts,
		"recentRounds":     recentRounds,
	}

	churnReasons := []string{}
	churnTripped := false
	churnTotal, churnPushes, churnMaxFile := 0, 0, 0
	churnHold := false
	if churnPtr != nil {
		churnHold = churnPtr.HoldActive
		if churnPtr.Report != nil {
			churnTripped = churnPtr.Report.Tripped
			churnTotal = churnPtr.Report.TotalFindings
			churnPushes = churnPtr.Report.PushesWithFindings
			churnMaxFile = churnPtr.Report.MaxFileRounds
			churnReasons = churnPtr.Report.Reasons
			if len(churnReasons) > 10 {
				churnReasons = churnReasons[:10]
			}
			if churnReasons == nil {
				churnReasons = []string{}
			}
		}
	}
	churnMap := map[string]any{
		"holdActive":         churnHold,
		"tripped":            churnTripped,
		"totalFindings":      churnTotal,
		"pushesWithFindings": churnPushes,
		"maxFileRounds":      churnMaxFile,
		"reasons":            churnReasons,
	}

	var hoursOpen any
	if detail.HoursOpen != nil {
		hoursOpen = math.Round(*detail.HoursOpen*10) / 10
	}
	var hoursSinceAct any
	if h := hoursSince(detail.LastActivity); h != nil {
		hoursSinceAct = *h
	}
	supAt := firstNonEmpty(detail.SupersededAt, summaryPayload.SupersededAt)
	supBy := detail.SupersededBy
	if len(supBy) == 0 {
		supBy = summaryPayload.SupersededBy
	}
	if supBy == nil {
		supBy = []string{}
	}
	var mergeable any
	if detail.Shipping != nil && detail.Shipping.Mergeable != nil {
		mergeable = *detail.Shipping.Mergeable
	}
	issuesList := make([]map[string]any, 0, len(detail.Issues))
	for _, i := range detail.Issues {
		issuesList = append(issuesList, map[string]any{
			"key":    i.Key,
			"status": i.Status,
			"title":  cutStr(i.Title, 120),
		})
	}
	prSummary := map[string]any{
		"id":                 detail.ID,
		"repo":               repo,
		"number":             number,
		"key":                key,
		"title":              detail.Title,
		"url":                detail.URL,
		"state":              firstNonEmpty(detail.State, "open"),
		"wipAuto":            detail.WipAuto,
		"armed":              detail.Armed,
		"ciUrgent":           detail.Urgent || detail.CIUrgent || summaryPayload.Urgent || summaryPayload.CIUrgent,
		"baseRef":            firstNonEmpty(detail.BaseRef, "main"),
		"headRef":            detail.HeadRef,
		"headSha":            detail.HeadSHA,
		"hoursOpen":          hoursOpen,
		"hoursSinceActivity": hoursSinceAct,
		"pushes":             detail.Pushes,
		"additions":          detail.Additions,
		"deletions":          detail.Deletions,
		"changedFiles":       detail.ChangedFiles,
		"approvalsCount":     len(detail.Approvals),
		"changesRequested":   detail.ChangesRequested,
		"supersededAt":       emptyToNil(supAt),
		"supersededBy":       supBy,
		"mergeable":          mergeable,
		"issues":             issuesList,
	}

	readOnlyRepos := []string{}
	if localRepoPath != "" {
		if _, err := os.Stat(localRepoPath); err == nil {
			readOnlyRepos = append(readOnlyRepos, localRepoPath)
		}
	}

	var reviewGate any
	if detail.Shipping != nil && detail.Shipping.Gate != nil {
		g := detail.Shipping.Gate
		reviewGate = map[string]any{
			"enabled": g.Enabled,
			"state":   g.State,
			"sha":     g.SHA,
			"open":    g.Open,
			"note":    cutStr(g.Note, 180),
		}
	}
	holds := []any{}
	if detail.Shipping != nil {
		for _, h := range detail.Shipping.Holds {
			if h.Until != "" {
				continue
			}
			holds = append(holds, map[string]any{"what": h.What})
			if len(holds) >= 10 {
				break
			}
		}
	}

	serverOverlaps := []any{}
	for i, o := range overlaps {
		if i >= 10 {
			break
		}
		cf := o.ConflictFiles
		if len(cf) > 8 {
			cf = cf[:8]
		}
		if cf == nil {
			cf = []string{}
		}
		serverOverlaps = append(serverOverlaps, map[string]any{
			"id":            o.ID,
			"lowPr":         o.LowPRNumber,
			"highPr":        o.HighPRNumber,
			"status":        o.Status,
			"severity":      o.Severity,
			"action":        o.Action,
			"conflictFiles": cf,
		})
	}

	var frontNums []int
	var snapBottleneck any
	var snapRunnerPool any
	var snapQuotaGuard any
	if snap != nil {
		if snap.CIDoctor != nil {
			snapBottleneck = snap.CIDoctor.Bottleneck
		}
		if snap.RunnerPool != nil {
			snapRunnerPool = map[string]any{
				"busy":     snap.RunnerPool.Busy,
				"capacity": snap.RunnerPool.Capacity,
				"queued":   snap.RunnerPool.Queued,
			}
		}
		snapQuotaGuard = snap.QuotaGuard
		for _, ml := range snap.MergeLines {
			if ml.Repo == repo && ml.FrontNumber != nil && *ml.FrontNumber > 0 {
				frontNums = append(frontNums, *ml.FrontNumber)
			}
		}
	}
	if frontNums == nil {
		frontNums = []int{}
	}

	readinessReasons := readiness.Reasons
	if readinessReasons == nil {
		readinessReasons = []string{}
	}
	readinessNotes := readiness.Notes
	if readinessNotes == nil {
		readinessNotes = []string{}
	}

	evidence := map[string]any{
		"collectedAt": time.Now().UTC().Format(time.RFC3339Nano),
		"pr":          prSummary,
		"checks":      structToMap(checks),
		"openItems":   structToMap(openItems),
		"todo": map[string]any{
			"conflict":          todo.Conflict,
			"failedChecksCount": len(todo.Checks),
			"commentsCount":     openItems.TodoCommentsCount,
			"findingsCount":     openItems.TodoFindingsCount,
		},
		"readiness": map[string]any{
			"ready":   readiness.Ready,
			"reasons": readinessReasons,
			"notes":   readinessNotes,
		},
		"fetchErrors":     fetchErrors,
		"reviewGate":      reviewGate,
		"holds":           holds,
		"babysit":         babysitMap,
		"churn":           churnMap,
		"stack":           structToMap(stack),
		"git":             gitMap,
		"mergeLine":       structToMap(lineInfo),
		"siblingOverlaps": siblingOverlaps,
		"serverOverlaps":  serverOverlaps,
		"inCiDoctorWork":  inDoctorWork,
		"fleetContext": map[string]any{
			"bottleneck":     snapBottleneck,
			"runnerPool":     snapRunnerPool,
			"quotaGuard":     snapQuotaGuard,
			"frontPrNumbers": frontNums,
		},
		"readOnlyRepos": readOnlyRepos,
	}

	elig := EvaluateManualMergeEligibility(evidence)
	evidence["manualMergeEligibility"] = structToMap(elig)

	det := EvaluatePrStage0(evidence, cfg.AdapterOpts.Deep)
	evidence["shortCircuit"] = det.ShortCircuit
	if det.RuleID != "" {
		evidence["ruleId"] = det.RuleID
	}
	if det.Bucket != "" {
		evidence["bucket"] = det.Bucket
	}
	if det.FinalReason != "" {
		evidence["finalReason"] = det.FinalReason
	}
	if len(det.Meta) > 0 {
		evidence["meta"] = det.Meta
	}

	return evidence, nil
}

// Stages returns the 3-stage cross-family verification pipeline (all :ro Docker sandboxed).
func (a *Adapter) Stages() []verifyloop.Stage {
	return []verifyloop.Stage{
		{
			ID:              "stage1",
			Kind:            "llm",
			ModelRole:       "investigator",
			WorkspaceAccess: verifyloop.WorkspaceAccessRO,
			ShouldRun: func(rec *verifyloop.ItemRecord, _ map[string]bool, _ verifyloop.Config) bool {
				if rec.Bucket != verifyloop.BucketPending && rec.Bucket != verifyloop.BucketDeferred {
					return false
				}
				return rec.Stages["stage1"] == nil || !rec.Stages["stage1"].OK
			},
			BuildPrompt: buildStage1Prompt,
			Validate: func(obj map[string]any) (map[string]any, error) {
				return ValidatePrStage1Output(obj, nil)
			},
			ValidateGrounding: func(val map[string]any, rec *verifyloop.ItemRecord) error {
				return ValidatePrStage1Grounding(val, rec.Stage0)
			},
			Resolve: func(rec *verifyloop.ItemRecord, res verifyloop.StageResult, cfg verifyloop.Config) verifyloop.StageDecision {
				return ResolvePrPostStage1(rec, res, cfg.MaxStageRetries)
			},
		},
		{
			ID:              "stage2",
			Kind:            "llm",
			ModelRole:       "reviewer",
			WorkspaceAccess: verifyloop.WorkspaceAccessRO,
			ShouldRun: func(rec *verifyloop.ItemRecord, _ map[string]bool, _ verifyloop.Config) bool {
				s1 := rec.Stages["stage1"]
				if s1 == nil || !s1.OK {
					return false
				}
				if s2 := rec.Stages["stage2"]; s2 != nil && s2.OK {
					return false
				}
				isFront, _ := boolField(mapField(rec.Stage0, "mergeLine"), "isFrontOfLine")
				ciUrgent, _ := boolField(mapField(rec.Stage0, "pr"), "ciUrgent")
				s1Verdict := verifyloop.AnyString(s1.Value["verdict"])
				needsStage2 := highImpactStage1Verdicts[s1Verdict] || isFront || ciUrgent
				return needsStage2 && (rec.Bucket == verifyloop.BucketPending || rec.Bucket == verifyloop.BucketDeferred)
			},
			BuildPrompt: buildStage2Prompt,
			Validate: func(obj map[string]any) (map[string]any, error) {
				return ValidatePrStage2Output(obj, nil)
			},
			ValidateGrounding: func(val map[string]any, rec *verifyloop.ItemRecord) error {
				return ValidatePrStage2Grounding(val, rec.Stage0)
			},
			Resolve: func(rec *verifyloop.ItemRecord, res verifyloop.StageResult, cfg verifyloop.Config) verifyloop.StageDecision {
				return ResolvePrPostStage2(rec, res, cfg.MaxStageRetries)
			},
		},
		{
			ID:              "stage3",
			Kind:            "llm",
			ModelRole:       "crossVerifier",
			WorkspaceAccess: verifyloop.WorkspaceAccessRO,
			ShouldRun: func(rec *verifyloop.ItemRecord, _ map[string]bool, _ verifyloop.Config) bool {
				if rec.Bucket != BucketPendingCrossVerify {
					return false
				}
				return rec.Stages["stage3"] == nil || !rec.Stages["stage3"].OK
			},
			BuildPrompt: buildStage3Prompt,
			Validate: func(obj map[string]any) (map[string]any, error) {
				return ValidatePrStage3Output(obj, nil)
			},
			ValidateGrounding: func(val map[string]any, rec *verifyloop.ItemRecord) error {
				return ValidatePrStage3Grounding(val, rec.Stage0)
			},
			Resolve: func(rec *verifyloop.ItemRecord, res verifyloop.StageResult, cfg verifyloop.Config) verifyloop.StageDecision {
				return ResolvePrPostStage3(rec, res, cfg.MaxStageRetries)
			},
		},
	}
}

// FormatReport writes companion fleet-summary.json and returns Markdown REPORT.md.
func (a *Adapter) FormatReport(state *verifyloop.State, summary verifyloop.StateSummary, cfg verifyloop.Config) string {
	a.mu.Lock()
	snap := a.fleetSnapshot
	a.mu.Unlock()
	if snap == nil {
		snap = loadFleetSnapshotFromDisk(cfg.StateDir)
	}
	if cfg.StateDir != "" {
		_ = os.MkdirAll(cfg.StateDir, 0o750)
		fleetSummary := BuildFleetSummaryJSON(state, snap, summary, cfg)
		if b, err := json.MarshalIndent(fleetSummary, "", "  "); err == nil {
			_ = os.WriteFile(filepath.Join(cfg.StateDir, "fleet-summary.json"), append(b, '\n'), 0o600)
		}
	}
	return FormatPrFleetReport(state, summary, cfg, snap)
}

func buildStage1Prompt(rec *verifyloop.ItemRecord, sctx verifyloop.StageContext) string {
	stage0 := rec.Stage0
	repos := strings.Join(verifyloop.AnyStringSlice(stage0["readOnlyRepos"]), ", ")
	if repos == "" {
		repos = "(none mounted)"
	}
	elig := mapField(stage0, "manualMergeEligibility")
	eligOK, _ := boolField(elig, "eligible")
	ciTier := firstNonEmpty(verifyloop.AnyString(mapField(stage0, "checks")["ciTier"]), "none")
	rubricBlock := ""
	if sctx.RubricText != "" {
		rubricBlock = "\n## Persistent Rubric Extensions\n" + sctx.RubricText + "\n"
	}
	lines := []string{
		fmt.Sprintf("You are a strictly READ-ONLY Stage 1 PR Fleet Investigator assessing %s.", rec.Key),
		"DO NOT modify any code, git state, or Waypoint state. Never attempt to merge, push, comment, or mutate anything.",
		rubricBlock,
		"## Inputs",
		"- Pre-collected deterministic evidence bundle (READ THIS FIRST — authoritative ground truth from live Waypoint APIs + git merge-tree plumbing): " + sctx.EvidenceFile,
		"- Read-only local repository checkout (for targeted diff/file inspection when needed): " + repos,
		"- Required output JSON file: " + sctx.OutputFile,
		"",
		"## Deterministic Hard Gates (YOU CANNOT OVERRIDE THESE)",
		fmt.Sprintf("- Stage 0 observed ci_tier: %q (your output ci_tier MUST match this exact value).", ciTier),
		fmt.Sprintf("- Stage 0 manual_merge_eligibility.eligible: %v", eligOK),
	}
	if hb := verifyloop.AnyStringSlice(elig["hardBlockers"]); len(hb) > 0 {
		lines = append(lines, "- Stage 0 HARD BLOCKERS (forbid manual_merge_candidate): "+strings.Join(hb, " | "))
	}
	if ca := verifyloop.AnyStringSlice(elig["cautions"]); len(ca) > 0 {
		lines = append(lines, "- Stage 0 CAUTIONS (MUST be disclosed in risks_and_caveats if manual_merge_candidate): "+strings.Join(ca, " | "))
	}
	lines = append(lines,
		"",
		"## Efficiency & Grounding Rules (CRITICAL FOR LOCAL MODEL SPEED)",
		"- Keep internal reasoning **brief and direct (<150 words)** — do not over-analyze or re-summarize `evidence.json`.",
		"- Read `evidence.json` FIRST. If `evidence.json` already settles the verdict (which it does for almost every PR), write `outputFile` IMMEDIATELY on your next turn without reading extra repository files.",
		`- Every entry in evidence[] MUST be {"source": "...", "detail": "..."} citing evidence.json, a known subsystem (ci_doctor, ci_line, readiness, todo, babysit, churn, git_merge_tree, overlaps, checks), a real PR/issue/comment/finding ID from evidence.json, or an existing file path in the PR diff / mounted :ro repo.`,
		"- NEVER fabricate PR numbers, check statuses, or file paths. NEVER inspect `.git/` internals.",
		"- Only read at most 1-2 targeted source snippets if `evidence.json` has a concrete ambiguity that source code resolves.",
		"",
		"## Verdict Definitions (Fail Closed — Bad Merge Advice Causes Production Outages)",
		"- `manual_merge_candidate`: ONLY when Stage 0 `eligible === true`, merge-tree is clean, 0 open comments/blocking current-head findings, directly on default branch, AND merging provides concrete value. MUST disclose `draft_green` caveat if applicable.",
		"- `nudge_actionable`: PR is stuck and needs a concrete safe nudge (`arm_or_undraft`, `resume_babysit`, `merge_base`, `resolve_conflicts`, `fix_ci`, `address_reviews`, `unstick_audit`, `consolidate_overlap`).",
		"- `needs_architectural_diagnosis`: Evidence shows whack-a-mole churn requiring `rearchitect`/`simplify`/`narrow` rather than another patch.",
		"- `overlap_or_superseded`: Already landed on default branch, superseded by another PR, or duplicate/overlapping cluster.",
		"- `blocked_waiting_external`: Waiting legitimately on a human decision/request, external quota reset, or an active non-stalled check/audit.",
		"- `stacked_waiting_parent`: Stacked child PR cleanly waiting on an open parent PR.",
		"- `healthy_moving`: Progressing normally; no intervention needed.",
		"- `unsure_escalate`: Any ambiguity or missing proof -> fail closed here!",
		"",
		"## Required Output Schema",
		fmt.Sprintf("Write a single plain JSON object to %s (and print it in a ```json code block):", sctx.OutputFile),
		"{",
		`  "final": true,`,
		fmt.Sprintf(`  "verdict": "%s",`, strings.Join(Stage1Verdicts, `" | "`)),
		`  "confidence": "high" | "medium" | "low",`,
		fmt.Sprintf(`  "ci_tier": "%s",`, ciTier),
		`  "root_cause": "concrete factual explanation of why the PR is in its current state (>=10 chars)",`,
		`  "unblock_impact": "what merging/unblocking this PR unlocks (required if manual_merge_candidate)",`,
		fmt.Sprintf(`  "nudge_kind": "%s",`, strings.Join(NudgeKinds, `" | "`)),
		`  "recommended_action": "exact concrete next step or none",`,
		`  "suggested_command": "exact read-only or human-executable wp command or empty string",`,
		`  "risks_and_caveats": ["explicit caveats, e.g. draft-tier CI only, sibling overlaps, stale pre-head rows"],`,
		`  "summary": "2-4 sentence grounded factual summary (>=20 chars)",`,
		`  "evidence": [{"source": "evidence.json or known ref/file", "detail": "exact verified fact (>=8 chars)"}]`,
		"}",
	)
	return strings.Join(lines, "\n")
}

func buildStage2Prompt(rec *verifyloop.ItemRecord, sctx verifyloop.StageContext) string {
	repos := strings.Join(verifyloop.AnyStringSlice(rec.Stage0["readOnlyRepos"]), ", ")
	if repos == "" {
		repos = "(none mounted)"
	}
	var s1JSON []byte
	if s1 := rec.Stages["stage1"]; s1 != nil {
		s1JSON, _ = json.MarshalIndent(s1.Value, "", "  ")
	}
	rubricBlock := ""
	if sctx.RubricText != "" {
		rubricBlock = "\n## Persistent Rubric Extensions\n" + sctx.RubricText + "\n"
	}
	return strings.Join([]string{
		fmt.Sprintf("You are a FRESH, INDEPENDENT ADVERSARIAL Stage 2 Reviewer challenging Stage 1's assessment of %s.", rec.Key),
		"Your mission is to CATCH MISTAKES, HALLUCINATIONS, AND UNSAFE RECOMMENDATIONS before they reach the human operator.",
		"DO NOT modify any code, git state, or Waypoint state.",
		rubricBlock,
		"## Inputs",
		"- Ground-truth evidence bundle: " + sctx.EvidenceFile,
		"- Read-only local repo: " + repos,
		"- Stage 1 proposal to attack:",
		"```json",
		string(s1JSON),
		"```",
		"- Required output JSON file: " + sctx.OutputFile,
		"",
		"## Adversarial Attack Checklist (Keep thinking brief <150 words; read evidence.json first, then write outputFile directly unless 1 targeted file read is strictly required)",
		"1. Verify Stage 1 `ci_tier`, open comments/findings counts, stacking parents, and merge-tree status directly against `evidence.json`.",
		"2. If Stage 1 proposed `manual_merge_candidate`: try HARD to disqualify it! Check `manualMergeEligibility.eligible`, draft-tier CI caveats, pending checks, stale pre-head findings vs current-head findings, sibling hunk conflicts, or stacked parents.",
		"3. If Stage 1 proposed `nudge_actionable`: verify an active babysitter/CI run is NOT already handling it.",
		"4. If Stage 1 proposed `overlap_or_superseded`: verify whether the PR holds unique unmerged improvements.",
		"5. If Stage 1 proposed `needs_architectural_diagnosis`: verify actual multi-round churn / repeat findings.",
		"",
		"## Required Output Schema",
		fmt.Sprintf("Write a single plain JSON object to %s (and print it in a ```json code block):", sctx.OutputFile),
		"{",
		`  "final": true,`,
		fmt.Sprintf(`  "verdict": "%s",`, strings.Join(Stage2Verdicts, `" | "`)),
		`  "confidence": "high" | "medium" | "low",`,
		`  "hard_gates_verified": true,`,
		`  "critique": "concrete adversarial assessment citing verified facts (>=20 chars)",`,
		`  "counter_evidence": ["counter-facts found, or empty array"],`,
		`  "refined_action": "optional tighter action if APPROVE or RECLASSIFY_NUDGE",`,
		`  "refined_command": "optional tighter wp command",`,
		`  "evidence": [{"source": "evidence.json or known ref/file", "detail": "independently verified fact (>=8 chars)"}]`,
		"}",
	}, "\n")
}

func buildStage3Prompt(rec *verifyloop.ItemRecord, sctx verifyloop.StageContext) string {
	repos := strings.Join(verifyloop.AnyStringSlice(rec.Stage0["readOnlyRepos"]), ", ")
	if repos == "" {
		repos = "(none mounted)"
	}
	var s1JSON, s2JSON []byte
	s1Verdict := ""
	if s1 := rec.Stages["stage1"]; s1 != nil {
		s1JSON, _ = json.MarshalIndent(s1.Value, "", "  ")
		s1Verdict = verifyloop.AnyString(s1.Value["verdict"])
	}
	if s2 := rec.Stages["stage2"]; s2 != nil {
		s2JSON, _ = json.MarshalIndent(s2.Value, "", "  ")
	}
	effectiveVerdict := firstNonEmpty(verifyloop.AnyString(rec.Meta["effectiveVerdict"]), s1Verdict)
	invLabel, revLabel, crossLabel := modelLabels(sctx.Config)
	ciTier := firstNonEmpty(verifyloop.AnyString(mapField(rec.Stage0, "checks")["ciTier"]), "none")
	rubricBlock := ""
	if sctx.RubricText != "" {
		rubricBlock = "\n## Persistent Rubric Extensions\n" + sctx.RubricText + "\n"
	}
	return strings.Join([]string{
		fmt.Sprintf("You are an INDEPENDENT CROSS-FAMILY FINAL VERIFIER (Stage 3, %s) auditing the proposed PR fleet recommendation for %s.", crossLabel, rec.Key),
		fmt.Sprintf("Proposed disposition: %q (after Stage 1 %s and Stage 2 %s).", effectiveVerdict, invLabel, revLabel),
		"Because same-family models share blind spots, YOU are the final safety gate before this recommendation is presented to the human operator. Fail closed on any unproven claim.",
		"DO NOT modify any repo or Waypoint state.",
		rubricBlock,
		"## Inputs",
		"- Ground-truth evidence bundle: " + sctx.EvidenceFile,
		"- Read-only local repo: " + repos,
		"- Stage 1:",
		"```json",
		string(s1JSON),
		"```",
		"- Stage 2:",
		"```json",
		string(s2JSON),
		"```",
		"- Required output JSON file: " + sctx.OutputFile,
		"",
		"## Verification Rules",
		fmt.Sprintf("- Confirm Stage 0 ci_tier (%q) in ci_tier_confirmed.", ciTier),
		"- `APPROVE_VERDICT`: ONLY when evidence.json proves the recommendation is accurate, safe, and discloses all caveats (especially `draft_green` CI, sibling conflicts, and stacking order).",
		"- `DOWNGRADE_TO_NUDGE`: PR is NOT safe to merge manually, but has a clear safe nudge action instead.",
		"- `REJECT_ESCALATE`: Claims are unproven, contradictory, or risky -> fail closed.",
		"",
		"## Required Output Schema",
		fmt.Sprintf("Write a single plain JSON object to %s (and print it in a ```json code block):", sctx.OutputFile),
		"{",
		`  "final": true,`,
		fmt.Sprintf(`  "verdict": "%s",`, strings.Join(Stage3Verdicts, `" | "`)),
		`  "confidence": "high" | "medium" | "low",`,
		fmt.Sprintf(`  "ci_tier_confirmed": "%s",`, ciTier),
		`  "rationale": "concise independent verification rationale (>=20 chars)",`,
		`  "caveats": ["must include all relevant caveats"],`,
		`  "final_action": "final crisp recommended action",`,
		`  "final_command": "final wp command or empty string",`,
		`  "evidence": [{"source": "evidence.json or known ref/file", "detail": "verified fact (>=8 chars)"}]`,
		"}",
	}, "\n")
}

func hoursSince(isoStr string) *float64 {
	if strings.TrimSpace(isoStr) == "" {
		return nil
	}
	t, err := time.Parse(time.RFC3339Nano, isoStr)
	if err != nil {
		t, err = time.Parse(time.RFC3339, isoStr)
		if err != nil {
			return nil
		}
	}
	h := time.Since(t).Hours()
	if h < 0 {
		h = 0
	}
	return &h
}

func optIntField(m map[string]any, key string) *int {
	if m == nil {
		return nil
	}
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	n := anyToInt(v)
	return &n
}

func optFloatField(m map[string]any, key string) *float64 {
	if f, ok := floatField(m, key); ok {
		return &f
	}
	return nil
}

func optIntAny(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func emptyToNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func dedupSortedInts(a, b []int) []int {
	seen := map[int]bool{}
	out := make([]int, 0, len(a)+len(b))
	for _, n := range a {
		if n > 0 && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	for _, n := range b {
		if n > 0 && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

func structToMap(v any) map[string]any {
	b, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil || m == nil {
		return map[string]any{}
	}
	return m
}
