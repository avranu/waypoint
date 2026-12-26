package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"git.jmann.me/claude/waypoint/internal/core"
	"git.jmann.me/claude/waypoint/internal/lazyre"
)

var reportDigestCmd = &command{
	name:    "digest",
	args:    "[-p PROJECT | -A] [--state FILE] [--full] [--exit-code] [--cap N] [--timeout 45s]",
	summary: "compact, delta-tracked fleet digest for low-token admin supervision and preflight gates",
	about: `Reads autopilot quota/stops, CI status, CI doctor problems (including main_red,
green_unarmed_draft, pr_churn, and partial-read warnings), open PR CI failures,
open requests (paginated), active server problems (excluding cleared history),
and local disk headroom in parallel.

When --state FILE is given, records all seen keys per scope (including overflow
items past --cap and active quota/disk holds) and prints only new or cleared
items (~220 bytes on a quiet tick). Pass --full to list all current items
uncapped without reading or modifying --state. State is persisted only after
output succeeds, under a lock held across the fetch-and-save cycle.

In --json mode, reports quiet, actionable_count, and escalate_recommended so a
cheap tier-1 supervisor (e.g. OpenCode Go Flash/Ember) or shell preflight can skip
waking a frontier model unless high-judgment intervention is warranted. With
--exit-code, exits 0 when quiet and 2 when actionable items or unavailable sources
are present.`,
	examples: []string{
		"wp report digest -A",
		"wp report digest -A --state ~/.cache/wp-supervisor/digest.json --exit-code",
		"wp report digest -p WP --state ~/.cache/wp-supervisor/wp.json --json",
		"wp report digest -A --full",
	},
	run: cmdReportDigest,
}

const (
	digestDefaultCap      = 25
	digestDefaultTimeout  = 45 * time.Second
	digestLowDiskGiB      = 10
	digestLineMaxRunes    = 240
	digestMaxRequestPages = 20
	digestMaxPullsCap     = 300 // matches internal/core.maxPRList
	digestMaxProblemsCap  = 500 // matches internal/core.jobProblemsAt limit
)

var (
	digestPlainNumRE   = lazyre.New(`^\d+(?:\.\d+)?$`)
	digestCurrencyRE   = lazyre.New(`^\$\d+(?:\.\d+)?$`)
	digestPercentRE    = lazyre.New(`^\d+(?:\.\d+)?%$`)
	digestDurationRE   = lazyre.New(`^\d+(?:d(?:\d+h)?|h(?:\d+m)?|m(?:\d+s)?|ms|s)$`)
	digestClockRE      = lazyre.New(`^\d{1,2}:\d{2}(?::\d{2})?$`)
	digestSizeInlineRE = lazyre.New(`^\d+(?:\.\d+)?(?:KiB|MiB|GiB|TiB|KB|MB|GB|TB|B)$`)
	digestSizeUnitRE   = lazyre.New(`^(?:KiB|MiB|GiB|TiB|KB|MB|GB|TB|B)$`)
)

type digestItem struct {
	Key        string `json:"key"`
	Line       string `json:"line"`
	Kind       string `json:"kind,omitempty"`
	Level      string `json:"level,omitempty"`
	Repo       string `json:"repo,omitempty"`
	Persistent bool   `json:"persistent,omitempty"`
}

type digestSection struct {
	Name    string       `json:"name"`
	Title   string       `json:"title"`
	First   bool         `json:"first,omitempty"`
	New     []digestItem `json:"new,omitempty"`
	Held    int          `json:"held,omitempty"`
	Cleared int          `json:"cleared,omitempty"`
}

type digestResult struct {
	CapturedAt          string          `json:"captured_at"`
	Scope               string          `json:"scope"`
	StatusLine          string          `json:"status_line"`
	Quiet               bool            `json:"quiet"`
	ActionableCount     int             `json:"actionable_count"`
	EscalateRecommended bool            `json:"escalate_recommended"`
	EscalationReasons   []string        `json:"escalation_reasons,omitempty"`
	Sections            []digestSection `json:"sections,omitempty"`
	Unavailable         []string        `json:"unavailable,omitempty"`
	LowDisk             []string        `json:"low_disk,omitempty"`
}

type digestStateFile struct {
	Scopes map[string]digestScopeState `json:"scopes"`
}

type digestScopeState struct {
	Headings map[string][]string `json:"headings"`
}

func cmdReportDigest(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	statePath := fs.String("state", "", "persist delta watermark in `FILE` (only new/cleared items printed)")
	showFull := fs.Bool("full", false, "list all current actionable items uncapped (read-only: does not update --state)")
	wantExit := fs.Bool("exit-code", false, "exit 2 when actionable items or unavailable sources exist, 0 when quiet")
	capItems := fs.Int("cap", digestDefaultCap, "max items displayed per section (overflow is still marked seen)")
	timeout := fs.Duration("timeout", digestDefaultTimeout, "per-endpoint request timeout")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return c.usage("unexpected %q", joinArgs(pos))
	}
	if *capItems <= 0 {
		return c.usage("--cap must be positive")
	}
	if *timeout <= 0 {
		return c.usage("--timeout must be positive")
	}

	sc, err := c.scopeFor(sf)
	if err != nil {
		return err
	}
	// Resolve server/token/agent before concurrent API calls.
	if c.server() == "" {
		return errors.New("no server set: wp config server https://your-waypoint")
	}
	_ = c.token()
	_ = c.agentHeader()

	scopeKey := "all"
	var projectKeys []string
	if !sc.all() {
		for _, p := range sc.projects {
			projectKeys = append(projectKeys, p.Key)
		}
		slices.SortFunc(projectKeys, func(a, b string) int {
			return strings.Compare(strings.ToLower(a), strings.ToLower(b))
		})
		projectKeys = slices.CompactFunc(projectKeys, strings.EqualFold)
		scopeKey = strings.ToLower(strings.Join(projectKeys, "+"))
	}

	res, pendingState, err := c.collectDigest(context.Background(), digestOptions{
		scopeKey:    scopeKey,
		allProjects: sc.all(),
		projectKeys: projectKeys,
		statePath:   strings.TrimSpace(*statePath),
		showAll:     *showFull,
		capItems:    *capItems,
		timeout:     *timeout,
		now:         time.Now().UTC(),
	})
	if err != nil {
		return err
	}
	if pendingState != nil {
		defer pendingState.release()
	}

	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	// Emit BEFORE saving state so a failed pipe/delivery never marks undelivered
	// alerts as seen.
	if err := c.emit(raw, func() string { return formatDigestText(res) }); err != nil {
		return err
	}
	if pendingState != nil {
		if err := pendingState.commit(); err != nil {
			fmt.Fprintf(c.err, "wp: warning: could not save digest state %s: %v\n", pendingState.path, err)
		}
	}
	if *wantExit && !res.Quiet {
		return exitCode(2)
	}
	return nil
}

type digestOptions struct {
	scopeKey    string
	allProjects bool
	projectKeys []string
	statePath   string
	showAll     bool
	capItems    int
	timeout     time.Duration
	now         time.Time
}

type digestPendingState struct {
	path   string
	state  digestStateFile
	unlock func()
}

func (p *digestPendingState) release() {
	if p == nil || p.unlock == nil {
		return
	}
	u := p.unlock
	p.unlock = nil
	u()
}

func (p *digestPendingState) commit() error {
	if p == nil {
		return nil
	}
	defer p.release()
	return saveDigestState(p.path, p.state)
}

func (c *cli) collectDigest(ctx context.Context, opt digestOptions) (digestResult, *digestPendingState, error) {
	var unavailable []string
	unavailableSources := map[string]bool{}

	// Acquire the exclusive state lock BEFORE launching API fetches so a slower
	// concurrent invocation cannot overwrite newer state with a stale snapshot.
	// --full is read-only and neither locks nor mutates --state.
	var (
		state       digestStateFile
		stateUnlock func()
		stateDirty  bool
		canSave     = opt.statePath != "" && !opt.showAll
	)
	if canSave {
		unlock, err := lockDigestState(opt.statePath)
		if err != nil {
			unavailable = append(unavailable, "digest state lock: "+compactErr(err))
			unavailableSources["digest_state"] = true
			canSave = false
		} else {
			stateUnlock = unlock
			defer func() {
				if stateUnlock != nil {
					stateUnlock()
				}
			}()
		}
	}

	ctx, cancel := context.WithTimeout(ctx, opt.timeout+5*time.Second)
	defer cancel()

	type callResult struct {
		body []byte
		err  error
	}

	ciPath := "/api/v1/ci"
	if !opt.allProjects && len(opt.projectKeys) > 0 {
		ciPath += "?" + url.Values{"project": {strings.Join(opt.projectKeys, ",")}}.Encode()
	}
	doctorPath := "/api/v1/ci/doctor"
	// CRITICAL: never pass all=1 to /api/v1/server/problems (all=1 includes 90d
	// of cleared historical problems; WP-2853).
	problemsPath := "/api/v1/server/problems"

	projectSet := make(map[string]bool, len(opt.projectKeys))
	for _, k := range opt.projectKeys {
		projectSet[strings.ToLower(k)] = true
	}

	var (
		apRes           callResult
		ciRes           callResult
		docRes          callResult
		probRes         callResult
		prItems         map[string]digestItem
		prRepos         map[string]bool
		prTotal         int
		prTruncatedMsgs []string
		prErr           error
		reqData         digestRequestData
		reqErr          error
		projRepos       map[string]bool
		projReposErr    error
		wg              sync.WaitGroup
	)
	fetch := func(dst *callResult, path string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dst.body, dst.err = c.callCtxTimeout(ctx, opt.timeout, "GET", path, nil)
		}()
	}
	fetch(&apRes, "/api/v1/autopilot")
	fetch(&ciRes, ciPath)
	fetch(&docRes, doctorPath)
	fetch(&probRes, problemsPath)

	wg.Add(1)
	go func() {
		defer wg.Done()
		prTotal, prItems, prRepos, prTruncatedMsgs, prErr = c.fetchDigestPulls(ctx, opt)
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		reqData, reqErr = c.fetchDigestRequests(ctx, opt)
	}()

	if !opt.allProjects && len(opt.projectKeys) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			projRepos, projReposErr = c.fetchDigestProjectRepos(ctx, opt)
		}()
	}

	wg.Wait()

	var statusParts []string
	sets := map[string]map[string]digestItem{}
	partialHeadings := map[string]bool{}
	systemItems := map[string]digestItem{}
	autopilotOK := false

	// 1. Autopilot quota & stopped/failed steps.
	if apRes.err != nil {
		unavailable = append(unavailable, "autopilot: "+compactErr(apRes.err))
		unavailableSources["autopilot"] = true
	} else {
		qPart, paused, guardRule, stops, err := parseDigestAutopilot(apRes.body, opt.allProjects, projectSet)
		if err != nil {
			unavailable = append(unavailable, "autopilot: "+err.Error())
			unavailableSources["autopilot"] = true
		} else {
			autopilotOK = true
			statusParts = append(statusParts, qPart)
			sets["stops"] = stops
			if paused != "" {
				// Map known server pause categories (hourly, five_hour, week,
				// week_max, quota_guard) to canonical delta keys so an unchanged
				// ongoing pause stays quiet across ticking numbers/dates while a
				// switch to a different pause category still alerts (WP-2853).
				k := digestQuotaPausedKey(paused, guardRule)
				systemItems[k] = digestItem{Key: k, Line: "Quota paused: " + paused, Kind: "quota_paused", Level: "problem"}
			}
		}
	}

	// 2. CI status (and authoritative scoped repo discovery when -p is set).
	scopedRepos := map[string]bool{}
	for r := range projRepos {
		scopedRepos[r] = true
	}
	for r := range prRepos {
		scopedRepos[r] = true
	}
	if projReposErr != nil {
		unavailable = append(unavailable, "project repos: "+compactErr(projReposErr))
		unavailableSources["project_repos"] = true
	}
	if ciRes.err != nil {
		unavailable = append(unavailable, "ci status: "+compactErr(ciRes.err))
		unavailableSources["ci_status"] = true
	} else {
		cPart, ciRepos, err := parseDigestCIStatus(ciRes.body, opt.allProjects, projectSet)
		if err != nil {
			unavailable = append(unavailable, "ci status: "+err.Error())
			unavailableSources["ci_status"] = true
		} else {
			statusParts = append(statusParts, cPart)
			for r := range ciRepos {
				scopedRepos[r] = true
			}
		}
	}

	// 3. CI doctor (abnormal bottlenecks + problems + green_unarmed_draft + pr_churn + main_red + missing/partial).
	if docRes.err != nil {
		unavailable = append(unavailable, "ci doctor: "+compactErr(docRes.err))
		unavailableSources["ci_doctor"] = true
	} else {
		dPart, items, missing, err := parseDigestDoctor(docRes.body, opt.allProjects, scopedRepos)
		if err != nil {
			unavailable = append(unavailable, "ci doctor: "+err.Error())
			unavailableSources["ci_doctor"] = true
		} else {
			statusParts = append(statusParts, dPart)
			sets["doctor"] = items
			if len(missing) > 0 || (!opt.allProjects && (projReposErr != nil || (ciRes.err != nil && len(projRepos) == 0))) {
				partialHeadings["doctor"] = true
			}
			if len(missing) > 0 {
				unavailableSources["ci_doctor"] = true
			}
			for _, m := range missing {
				unavailable = append(unavailable, "ci doctor partial: "+clipDigestLine(m, 160))
			}
		}
	}

	// 4. Active server problems (admins only: 403 is non-fatal for non-admins).
	if probRes.err != nil {
		var ae *apiError
		if !errors.As(probRes.err, &ae) || ae.status != 403 {
			unavailable = append(unavailable, "server problems: "+compactErr(probRes.err))
			unavailableSources["server_problems"] = true
		}
	} else {
		pPart, items, probTruncated, err := parseDigestProblems(probRes.body)
		if err != nil {
			unavailable = append(unavailable, "server problems: "+err.Error())
			unavailableSources["server_problems"] = true
		} else {
			statusParts = append(statusParts, pPart)
			sets["problems"] = items
			if probTruncated {
				partialHeadings["problems"] = true
				unavailable = append(unavailable, fmt.Sprintf("server problems hit server cap (%d): older active problems may be omitted", digestMaxProblemsCap))
				unavailableSources["server_problems"] = true
			}
		}
	}

	// 5. Open human requests (paginated).
	if reqErr != nil {
		unavailable = append(unavailable, "requests: "+compactErr(reqErr))
		unavailableSources["requests"] = true
	} else {
		reqCountLabel := strconv.Itoa(reqData.total)
		if len(reqData.truncated) > 0 && reqData.total <= len(reqData.items) {
			reqCountLabel += "+"
		}
		statusParts = append(statusParts, fmt.Sprintf("requests: %s open", reqCountLabel))
		sets["requests"] = reqData.items
		if len(reqData.truncated) > 0 {
			partialHeadings["requests"] = true
			unavailable = append(unavailable, reqData.truncated...)
			unavailableSources["requests"] = true
		}
	}

	// 6. Open PRs with failed CI.
	if prErr != nil {
		unavailable = append(unavailable, "pulls: "+compactErr(prErr))
		unavailableSources["pulls"] = true
	} else {
		prCountLabel := strconv.Itoa(prTotal)
		if len(prTruncatedMsgs) > 0 {
			prCountLabel += "+"
		}
		statusParts = append(statusParts, fmt.Sprintf("PRs: %s open, %d CI failed", prCountLabel, len(prItems)))
		sets["prs"] = prItems
		if len(prTruncatedMsgs) > 0 {
			partialHeadings["prs"] = true
			unavailable = append(unavailable, prTruncatedMsgs...)
			unavailableSources["pulls"] = true
		}
	}

	// 7. Local disk headroom.
	diskPart, lowDisk := checkDigestDisk()
	if diskPart != "" {
		statusParts = append(statusParts, diskPart)
	}
	for _, ld := range lowDisk {
		k := "low_disk:" + ld.mount
		systemItems[k] = digestItem{Key: k, Line: "Low disk: " + ld.label, Kind: "low_disk", Level: "problem"}
	}
	sets["system"] = systemItems

	// Load prior delta state under the lock acquired above.
	if canSave {
		loaded, err := loadDigestState(opt.statePath)
		if err != nil {
			unavailable = append(unavailable, "digest state read (not overwritten): "+compactErr(err))
			unavailableSources["digest_state"] = true
			canSave = false
		} else {
			state = loaded
			stateDirty = true
		}
	}
	if state.Scopes == nil {
		state.Scopes = map[string]digestScopeState{}
	}
	scopeState := state.Scopes[opt.scopeKey]
	if scopeState.Headings == nil {
		scopeState.Headings = map[string][]string{}
	}

	order := []struct {
		key   string
		title string
	}{
		{"system", "SYSTEM HOLDS (QUOTA / DISK)"},
		{"doctor", "CI DOCTOR FINDINGS"},
		{"prs", "PULL REQUESTS WITH CI FAILED"},
		{"requests", "OPEN REQUESTS"},
		{"stops", "AUTOPILOT STOPPED/FAILED STEPS"},
		{"problems", "ACTIVE SERVER PROBLEMS"},
	}

	var sections []digestSection
	uncappedFresh := map[string][]digestItem{}
	actionable := 0
	for _, spec := range order {
		cur, ok := sets[spec.key]
		if !ok {
			continue
		}
		var prevSet map[string]bool
		if canSave {
			if prevKeys, exists := scopeState.Headings[spec.key]; exists {
				prevSet = make(map[string]bool, len(prevKeys))
				for _, k := range prevKeys {
					prevSet[k] = true
				}
			}
		}
		first := prevSet == nil
		var fresh []digestItem
		for k, item := range cur {
			if opt.showAll || first || !prevSet[k] {
				fresh = append(fresh, item)
			}
		}
		sortDigestItems(fresh)
		uncappedFresh[spec.key] = fresh

		held := 0
		shown := fresh
		if !opt.showAll && len(fresh) > opt.capItems {
			shown = fresh[:opt.capItems]
			held = len(fresh) - opt.capItems
		}
		cleared := 0
		if !first && !opt.showAll && !partialHeadings[spec.key] {
			for k := range prevSet {
				// If autopilot could not be read, never treat previously-seen
				// quota_paused holds as cleared.
				if spec.key == "system" && !autopilotOK && strings.HasPrefix(k, "quota_paused:") {
					continue
				}
				if _, still := cur[k]; !still {
					cleared++
				}
			}
		}

		// Persist ALL currently-active keys so overflow never drips onto the next tick.
		// On partial/incomplete readings, preserve prior seen keys so outages never
		// drop state and trigger duplicate escalations on recovery.
		if canSave {
			merged := make(map[string]bool, len(cur)+len(prevSet))
			for k := range cur {
				merged[k] = true
			}
			if partialHeadings[spec.key] {
				for k := range prevSet {
					merged[k] = true
				}
			} else if spec.key == "system" && !autopilotOK {
				for k := range prevSet {
					if strings.HasPrefix(k, "quota_paused:") {
						merged[k] = true
					}
				}
			}
			allKeys := make([]string, 0, len(merged))
			for k := range merged {
				allKeys = append(allKeys, k)
			}
			slices.Sort(allKeys)
			scopeState.Headings[spec.key] = allKeys
		}

		actionable += len(fresh)
		if len(shown) > 0 || cleared > 0 {
			sections = append(sections, digestSection{
				Name:    spec.key,
				Title:   spec.title,
				First:   first,
				New:     shown,
				Held:    held,
				Cleared: cleared,
			})
		}
	}

	var pending *digestPendingState
	if canSave && stateDirty {
		state.Scopes[opt.scopeKey] = scopeState
		pending = &digestPendingState{
			path:   opt.statePath,
			state:  state,
			unlock: stateUnlock,
		}
		stateUnlock = nil
	}

	// Evaluate escalation over ALL uncapped fresh items (never truncated by --cap)
	// and delta-tracked system holds (so unchanged quota/disk pauses don't re-wake
	// the frontier model every tick).
	escReasons := evaluateDigestEscalation(uncappedFresh, len(unavailableSources))
	quiet := actionable == 0 && len(unavailable) == 0

	var lowDiskLabels []string
	for _, ld := range lowDisk {
		lowDiskLabels = append(lowDiskLabels, ld.label)
	}

	return digestResult{
		CapturedAt:          opt.now.UTC().Format(time.RFC3339),
		Scope:               opt.scopeKey,
		StatusLine:          fmt.Sprintf("[%s] %s", opt.now.UTC().Format("15:04Z"), strings.Join(statusParts, " | ")),
		Quiet:               quiet,
		ActionableCount:     actionable,
		EscalateRecommended: len(escReasons) > 0,
		EscalationReasons:   escReasons,
		Sections:            sections,
		Unavailable:         unavailable,
		LowDisk:             lowDiskLabels,
	}, pending, nil
}

type digestRequestData struct {
	total     int
	items     map[string]digestItem
	truncated []string
}

func (c *cli) fetchDigestProjectRepos(ctx context.Context, opt digestOptions) (map[string]bool, error) {
	repos := map[string]bool{}
	var errs []error
	for _, proj := range opt.projectKeys {
		raw, err := c.callCtxTimeout(ctx, opt.timeout, "GET", "/api/v1/projects/"+esc(proj)+"/repos", nil)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", proj, err))
			continue
		}
		var list []struct {
			Repo string `json:"repo"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", proj, err))
			continue
		}
		for _, r := range list {
			if strings.TrimSpace(r.Repo) != "" {
				repos[strings.ToLower(strings.TrimSpace(r.Repo))] = true
			}
		}
	}
	return repos, errors.Join(errs...)
}

func (c *cli) fetchDigestPulls(ctx context.Context, opt digestOptions) (int, map[string]digestItem, map[string]bool, []string, error) {
	projects := []string{""}
	if !opt.allProjects && len(opt.projectKeys) > 0 {
		projects = opt.projectKeys
	}
	seenAll := map[string]bool{}
	items := map[string]digestItem{}
	repos := map[string]bool{}
	maxReportedOpenNow := 0
	var truncated []string
	for _, proj := range projects {
		q := url.Values{"state": {"open"}, "days": {"3650"}}
		if proj != "" {
			q.Set("project", proj)
		}
		raw, err := c.callCtxTimeout(ctx, opt.timeout, "GET", "/api/v1/pulls?"+q.Encode(), nil)
		if err != nil {
			return 0, nil, nil, nil, err
		}
		var d struct {
			Pulls []struct {
				Repo   string `json:"repo"`
				Number int    `json:"number"`
				State  string `json:"state"`
				Title  string `json:"title"`
				CI     string `json:"ci"`
			} `json:"pulls"`
			Totals struct {
				OpenNow int `json:"open_now"`
			} `json:"totals"`
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			return 0, nil, nil, nil, err
		}
		if d.Totals.OpenNow > maxReportedOpenNow {
			maxReportedOpenNow = d.Totals.OpenNow
		}
		if d.Totals.OpenNow > len(d.Pulls) {
			scopeLabel := "all"
			if proj != "" {
				scopeLabel = proj
			}
			truncated = append(truncated, fmt.Sprintf("pulls (%s) truncated: showing %d of %d open PRs", scopeLabel, len(d.Pulls), d.Totals.OpenNow))
		} else if len(d.Pulls) >= digestMaxPullsCap {
			scopeLabel := "all"
			if proj != "" {
				scopeLabel = proj
			}
			truncated = append(truncated, fmt.Sprintf("pulls (%s) hit server cap (%d): older open PRs may be omitted", scopeLabel, digestMaxPullsCap))
		}
		for _, p := range d.Pulls {
			if p.Repo != "" {
				repos[strings.ToLower(p.Repo)] = true
			}
			k := fmt.Sprintf("pr:%s#%d", strings.ToLower(p.Repo), p.Number)
			seenAll[k] = true
			if strings.ToLower(p.CI) != "failed" {
				continue
			}
			line := fmt.Sprintf("%s#%d %s %s [ci failed]", p.Repo, p.Number, p.State, p.Title)
			items[k] = digestItem{Key: k, Line: strings.Join(strings.Fields(line), " "), Kind: "pr_ci_failed", Level: "warn", Repo: p.Repo}
		}
	}
	return max(len(seenAll), maxReportedOpenNow), items, repos, truncated, nil
}

func (c *cli) fetchDigestRequests(ctx context.Context, opt digestOptions) (digestRequestData, error) {
	projects := []string{""}
	if !opt.allProjects && len(opt.projectKeys) > 0 {
		projects = opt.projectKeys
	}
	items := map[string]digestItem{}
	totalReported := 0
	var truncated []string
	for _, proj := range projects {
		offset := 0
		hitCap := false
		for page := 0; page < digestMaxRequestPages; page++ {
			q := url.Values{"state": {"open"}, "limit": {"50"}}
			if proj != "" {
				q.Set("project", proj)
			}
			if offset > 0 {
				q.Set("offset", strconv.Itoa(offset))
			}
			raw, err := c.callCtxTimeout(ctx, opt.timeout, "GET", "/api/v1/requests?"+q.Encode(), nil)
			if err != nil {
				return digestRequestData{}, err
			}
			var d struct {
				Requests []struct {
					Ref   string `json:"ref"`
					Kind  string `json:"kind"`
					Title string `json:"title"`
				} `json:"requests"`
				Total int `json:"total"`
				Next  int `json:"next"`
			}
			if err := json.Unmarshal(raw, &d); err != nil {
				return digestRequestData{}, err
			}
			if page == 0 && d.Total > 0 {
				totalReported += d.Total
			}
			for _, r := range d.Requests {
				k := "req:" + r.Ref
				line := fmt.Sprintf("%s %s %s", r.Ref, r.Kind, r.Title)
				items[k] = digestItem{Key: k, Line: strings.Join(strings.Fields(line), " "), Kind: "request", Level: "warn"}
			}
			if d.Next <= offset || len(d.Requests) == 0 {
				break
			}
			if page == digestMaxRequestPages-1 {
				hitCap = true
				break
			}
			offset = d.Next
		}
		if hitCap {
			scopeLabel := "all"
			if proj != "" {
				scopeLabel = proj
			}
			truncated = append(truncated, fmt.Sprintf("requests (%s) truncated after %d pages: older open requests may be omitted", scopeLabel, digestMaxRequestPages))
		}
	}
	total := max(len(items), totalReported)
	return digestRequestData{total: total, items: items, truncated: truncated}, nil
}

func evaluateDigestEscalation(freshBySection map[string][]digestItem, unavailableSourceCount int) []string {
	var reasons []string
	add := func(r string) {
		if !slices.Contains(reasons, r) {
			reasons = append(reasons, r)
		}
	}
	if unavailableSourceCount >= 2 {
		add("multiple_sources_unavailable")
	}
	for _, it := range freshBySection["system"] {
		switch it.Kind {
		case "quota_paused":
			add("quota_paused")
		case "low_disk":
			add("low_disk")
		}
	}
	newDoctorProblems := 0
	for _, it := range freshBySection["doctor"] {
		if it.Level == "problem" {
			newDoctorProblems++
		}
		switch it.Kind {
		case "bottleneck", "main_red", "line_stalled", "pool_no_progress", "host_no_progress":
			add("doctor:" + it.Kind)
		case "pr_churn":
			if it.Level == "problem" {
				add("doctor:pr_churn")
			}
		}
	}
	newPersistentProblems := 0
	for _, it := range freshBySection["problems"] {
		if it.Persistent {
			newPersistentProblems++
		}
	}
	if newDoctorProblems >= 3 {
		add(fmt.Sprintf("doctor_problems:%d", newDoctorProblems))
	}
	if newPersistentProblems >= 5 {
		add(fmt.Sprintf("persistent_server_problems:%d", newPersistentProblems))
	}
	return reasons
}

func sortDigestItems(items []digestItem) {
	rank := func(it digestItem) int {
		switch {
		case it.Kind == "quota_paused" || it.Kind == "low_disk" || it.Kind == "bottleneck" || it.Kind == "main_red":
			return 0
		case it.Level == "problem" || it.Persistent:
			return 1
		case it.Level == "warn":
			return 2
		default:
			return 3
		}
	}
	slices.SortStableFunc(items, func(a, b digestItem) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), strings.Compare(a.Key, b.Key))
	})
}

func formatDigestText(res digestResult) string {
	var b strings.Builder
	b.WriteString(res.StatusLine)
	b.WriteByte('\n')
	if res.Quiet {
		totalCleared := 0
		for _, sec := range res.Sections {
			totalCleared += sec.Cleared
		}
		if totalCleared > 0 {
			fmt.Fprintf(&b, "QUIET: no new actionable items (%d cleared).\n", totalCleared)
		} else {
			b.WriteString("QUIET: no new actionable items.\n")
		}
		return b.String()
	}
	if res.EscalateRecommended {
		fmt.Fprintf(&b, "ESCALATE RECOMMENDED (%s)\n", strings.Join(res.EscalationReasons, ", "))
	}
	for _, sec := range res.Sections {
		if len(sec.New) > 0 {
			prefix := "NEW "
			if sec.First {
				prefix = ""
			}
			clearedSuffix := ""
			if sec.Cleared > 0 {
				clearedSuffix = fmt.Sprintf(" (%d cleared)", sec.Cleared)
			}
			fmt.Fprintf(&b, "%s%s%s:\n", prefix, sec.Title, clearedSuffix)
			for _, it := range sec.New {
				fmt.Fprintf(&b, "  %s\n", clipDigestLine(it.Line, digestLineMaxRunes))
			}
			if sec.Held > 0 {
				fmt.Fprintf(&b, "  … and %d more (recorded as seen; pass --full to view all)\n", sec.Held)
			}
		} else if sec.Cleared > 0 {
			fmt.Fprintf(&b, "%s: none new, %d cleared\n", sec.Title, sec.Cleared)
		}
	}
	if len(res.Unavailable) > 0 {
		b.WriteString("UNAVAILABLE (previous state kept):\n")
		for _, u := range res.Unavailable {
			fmt.Fprintf(&b, "  %s\n", clipDigestLine(u, digestLineMaxRunes))
		}
	}
	return b.String()
}

func clipDigestLine(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes-1]) + "…"
}

func compactErr(err error) string {
	if err == nil {
		return ""
	}
	return clipDigestLine(err.Error(), 160)
}

func parseDigestAutopilot(raw []byte, allProjects bool, projectSet map[string]bool) (string, string, string, map[string]digestItem, error) {
	var d struct {
		Meter struct {
			CombinedWeekPercent *float64 `json:"combined_week_percent"`
			CombinedPoolCount   int      `json:"combined_pool_count"`
			CombinedWeekEven    float64  `json:"combined_week_even"`
			WeekPercent         *float64 `json:"week_percent"`
			WeekEven            *float64 `json:"week_even"`
			PausedBecause       string   `json:"paused_because"`
			GuardHold           *struct {
				Rule string `json:"rule"`
			} `json:"guard_hold"`
		} `json:"meter"`
		Projects []struct {
			ProjectKey string `json:"project_key"`
			Steps      []struct {
				ID     int    `json:"id"`
				State  string `json:"state"`
				Reason string `json:"reason"`
				Detail string `json:"detail"`
				Done   struct {
					Key string `json:"key"`
				} `json:"done"`
			} `json:"steps"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return "", "", "", nil, err
	}
	var quota string
	switch {
	case d.Meter.CombinedWeekPercent != nil:
		quota = fmt.Sprintf("quota: combined week %.0f%% across %d pools (even %.0f%%)",
			*d.Meter.CombinedWeekPercent, d.Meter.CombinedPoolCount, d.Meter.CombinedWeekEven)
	case d.Meter.WeekPercent != nil:
		if d.Meter.WeekEven != nil {
			quota = fmt.Sprintf("quota: week %.0f%% (even %.0f%%)", *d.Meter.WeekPercent, *d.Meter.WeekEven)
		} else {
			quota = fmt.Sprintf("quota: week %.0f%%", *d.Meter.WeekPercent)
		}
	default:
		quota = "quota: unknown"
	}
	paused := strings.TrimSpace(d.Meter.PausedBecause)
	if paused != "" {
		quota += "; paused: " + paused
	}
	guardRule := ""
	if d.Meter.GuardHold != nil {
		guardRule = strings.TrimSpace(d.Meter.GuardHold.Rule)
	}
	stops := map[string]digestItem{}
	for _, p := range d.Projects {
		if !allProjects && len(projectSet) > 0 && !projectSet[strings.ToLower(p.ProjectKey)] {
			continue
		}
		for _, s := range p.Steps {
			stoppedBad := s.State == core.StepStopped && core.IsActionableStepStop(s.Reason)
			if s.State != core.StepFailed && !stoppedBad {
				continue
			}
			key := fmt.Sprintf("step:%d", s.ID)
			reason := ""
			if s.Reason != "" {
				reason = " (" + s.Reason + ")"
			}
			line := fmt.Sprintf("step %d %s %s %s%s: %s", s.ID, p.ProjectKey, s.Done.Key, s.State, reason, s.Detail)
			stops[key] = digestItem{Key: key, Line: strings.Join(strings.Fields(line), " "), Kind: "autopilot_stop", Level: "warn"}
		}
	}
	return quota, paused, guardRule, stops, nil
}

func digestQuotaPausedKey(paused, guardRule string) string {
	low := strings.ToLower(strings.TrimSpace(paused))
	switch {
	case strings.HasPrefix(low, "the last hour"):
		return "quota_paused:hourly"
	case strings.HasPrefix(low, "the quota guard holds automation back:"):
		if rule := strings.ToLower(strings.TrimSpace(guardRule)); rule != "" {
			return "quota_paused:quota_guard:" + rule
		}
		return "quota_paused:quota_guard"
	case strings.HasPrefix(low, "the five-hour"):
		return "quota_paused:five_hour"
	case strings.Contains(low, "points ahead"):
		return "quota_paused:week"
	case strings.HasPrefix(low, "the week"):
		return "quota_paused:week_max"
	default:
		return "quota_paused:" + normalizeDigestTitle(paused)
	}
}

func parseDigestCIStatus(raw []byte, allProjects bool, projectSet map[string]bool) (string, map[string]bool, error) {
	var d struct {
		Summary struct {
			Running  int `json:"running"`
			Capacity int `json:"capacity"`
			Waiting  int `json:"waiting"`
			Blocked  int `json:"blocked"`
		} `json:"summary"`
		Repos []struct {
			Repo    string `json:"repo"`
			Project string `json:"project"`
		} `json:"repos"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return "", nil, err
	}
	repos := make(map[string]bool, len(d.Repos))
	for _, r := range d.Repos {
		if r.Repo == "" {
			continue
		}
		if !allProjects && len(projectSet) > 0 && !projectSet[strings.ToLower(strings.TrimSpace(r.Project))] {
			continue
		}
		repos[strings.ToLower(r.Repo)] = true
	}
	return fmt.Sprintf("ci: %d/%d busy, %d queued, %d blocked",
		d.Summary.Running, d.Summary.Capacity, d.Summary.Waiting, d.Summary.Blocked), repos, nil
}

func parseDigestDoctor(raw []byte, allProjects bool, scopedRepos map[string]bool) (string, map[string]digestItem, []string, error) {
	var d struct {
		Verdict    string   `json:"verdict"`
		Missing    []string `json:"missing"`
		Bottleneck *struct {
			Kind    string `json:"kind"`
			Repo    string `json:"repo"`
			Base    string `json:"base"`
			Summary string `json:"summary"`
		} `json:"bottleneck"`
		Findings []struct {
			Level string `json:"level"`
			Kind  string `json:"kind"`
			Repo  string `json:"repo"`
			PR    int    `json:"pr"`
			Title string `json:"title"`
			Next  string `json:"next"`
			Key   string `json:"key"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return "", nil, nil, err
	}
	repoInScope := func(repo string) bool {
		if allProjects || strings.TrimSpace(repo) == "" {
			return true
		}
		return scopedRepos[strings.ToLower(strings.TrimSpace(repo))]
	}
	items := map[string]digestItem{}
	if d.Bottleneck != nil && strings.TrimSpace(d.Bottleneck.Summary) != "" {
		// Healthy/normal bottlenecks ("none", "line") are informational only;
		// only abnormal bottlenecks ("stalled", "runner", "runners", "quota", etc.)
		// are actionable/escalatable.
		bk := strings.ToLower(strings.TrimSpace(d.Bottleneck.Kind))
		if bk != "" && bk != "none" && bk != "line" && repoInScope(d.Bottleneck.Repo) {
			k := fmt.Sprintf("bottleneck:%s:%s:%s", bk, strings.ToLower(d.Bottleneck.Repo), d.Bottleneck.Base)
			line := fmt.Sprintf("BOTTLENECK (%s): %s", bk, d.Bottleneck.Summary)
			items[k] = digestItem{Key: k, Line: strings.Join(strings.Fields(line), " "), Kind: "bottleneck", Level: "problem", Repo: d.Bottleneck.Repo}
		}
	}
	for _, f := range d.Findings {
		include := f.Level == "problem" ||
			f.Kind == "green_unarmed_draft" ||
			f.Kind == "pr_churn" ||
			f.Kind == "main_red" ||
			f.Kind == "doctor_partial"
		if !include || !repoInScope(f.Repo) {
			continue
		}
		k := digestDoctorFindingKey(f.Key, f.Kind, f.Repo, f.PR, f.Title)
		lvl := strings.ToUpper(f.Level)
		if lvl == "" {
			lvl = "INFO"
		}
		line := fmt.Sprintf("%s [%s] %s: %s", lvl, f.Kind, f.Repo, f.Title)
		if strings.TrimSpace(f.Next) != "" {
			line += " (next: " + strings.TrimSpace(f.Next) + ")"
		}
		items[k] = digestItem{Key: k, Line: strings.Join(strings.Fields(line), " "), Kind: f.Kind, Level: f.Level, Repo: f.Repo}
	}
	verdict := strings.ToUpper(strings.TrimSpace(d.Verdict))
	if verdict == "" {
		verdict = "UNKNOWN"
	}
	return "doctor: " + verdict, items, d.Missing, nil
}

// normalizeDigestTitle normalizes volatile standalone counts, durations, sizes,
// currency, percentages, and clock timestamps while preserving digits embedded
// inside identifiers (e.g. runner1, runner2, ubuntu-22.04, build-1, #50).
func normalizeDigestTitle(s string) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	const (
		leadPunct  = "([{\"'`"
		trailPunct = ")]}\"'`,;:."
	)
	splitTok := func(tok string) (pre, core, suf string) {
		i := 0
		for i < len(tok) && strings.ContainsRune(leadPunct, rune(tok[i])) {
			i++
		}
		j := len(tok)
		for j > i && strings.ContainsRune(trailPunct, rune(tok[j-1])) {
			j--
		}
		return tok[:i], tok[i:j], tok[j:]
	}
	out := make([]string, 0, len(fields))
	// Track distance since the last standalone count ("n") within the current
	// clause (reset on punctuation) so plural nouns/verbs normalize even with
	// intervening adjectives (e.g. "1 wedged gateway audit job" vs "2 ... jobs").
	sinceNum := -1
	for i := 0; i < len(fields); i++ {
		pre, core, suf := splitTok(fields[i])
		if core == "" {
			out = append(out, strings.ToLower(fields[i]))
			sinceNum = -1
			continue
		}
		// Merge "<num> <size-unit>" (e.g. "10.5 GiB") into a single "size" token.
		if suf == "" && digestPlainNumRE.MatchString(core) && i+1 < len(fields) {
			nPre, nCore, nSuf := splitTok(fields[i+1])
			if nPre == "" && digestSizeUnitRE.MatchString(nCore) {
				out = append(out, pre+"size"+nSuf)
				i++
				if nSuf != "" {
					sinceNum = -1
				} else if sinceNum >= 0 {
					sinceNum++
				}
				continue
			}
		}
		var norm string
		isNum := false
		isDur := false
		switch {
		case digestDurationRE.MatchString(core):
			norm = "dur"
			isDur = true
			// Collapse split multi-part durations such as "2d 4h" or "1h 05m".
			for suf == "" && i+1 < len(fields) {
				nPre, nCore, nSuf := splitTok(fields[i+1])
				if nPre == "" && digestDurationRE.MatchString(nCore) {
					suf = nSuf
					i++
					continue
				}
				break
			}
		case digestSizeInlineRE.MatchString(core):
			norm = "size"
		case digestClockRE.MatchString(core):
			norm = "time"
		case digestCurrencyRE.MatchString(core):
			norm = "$n"
		case digestPercentRE.MatchString(core):
			norm = "n%"
		case digestPlainNumRE.MatchString(core):
			norm = "n"
			isNum = true
		default:
			norm = strings.ToLower(core)
			if sinceNum >= 0 && sinceNum <= 5 {
				switch norm {
				case "jobs", "runs", "times", "hosts", "runners", "prs", "requests", "steps", "items",
					"hours", "days", "minutes", "seconds", "errors", "audits", "sessions", "points", "merges":
					norm = strings.TrimSuffix(norm, "s")
				case "asks", "waits", "fails", "hits":
					norm = strings.TrimSuffix(norm, "s")
				}
			}
		}
		out = append(out, pre+norm+suf)
		switch {
		case isNum && suf == "":
			sinceNum = 0
		case isDur || suf != "":
			sinceNum = -1
		case sinceNum >= 0:
			sinceNum++
		}
	}
	return strings.Join(out, " ")
}

func digestDoctorFindingKey(serverKey, kind, repo string, pr int, title string) string {
	kindLower := strings.ToLower(strings.TrimSpace(kind))
	if k := strings.ToLower(strings.TrimSpace(serverKey)); k != "" {
		if k == kindLower || strings.HasPrefix(k, kindLower+":") {
			return k
		}
		return kindLower + ":" + k
	}
	repoLower := strings.ToLower(strings.TrimSpace(repo))
	if pr > 0 {
		return fmt.Sprintf("%s:%s:%d", kindLower, repoLower, pr)
	}
	switch kindLower {
	case "main_red":
		if before, _, ok := strings.Cut(title, "'s latest push run"); ok {
			return fmt.Sprintf("main_red:%s:%s", repoLower, strings.ToLower(strings.TrimSpace(before)))
		}
	case "host_no_progress":
		if rest, ok := strings.CutPrefix(title, "CI host "); ok {
			if host, _, ok2 := strings.Cut(rest, " has made no progress"); ok2 {
				return fmt.Sprintf("host_no_progress:%s:host:%s", repoLower, strings.ToLower(strings.TrimSpace(host)))
			}
		}
	case "pool_no_progress":
		return "pool_no_progress"
	case "gateway_audit_stalled":
		return "gateway_audit_stalled"
	case "doctor_partial":
		return "doctor_partial"
	case "near_limit":
		if before, _, ok := strings.Cut(title, " runs close to "); ok {
			return fmt.Sprintf("near_limit:%s:%s", repoLower, strings.ToLower(strings.TrimSpace(before)))
		}
		if before, _, ok := strings.Cut(title, " ran into "); ok {
			return fmt.Sprintf("near_limit:%s:%s", repoLower, strings.ToLower(strings.TrimSpace(before)))
		}
	case "pool":
		if k, ok := digestPoolAlertKey(title); ok {
			return k
		}
	}
	return fmt.Sprintf("%s:%s:%s", kindLower, repoLower, normalizeDigestTitle(title))
}

func digestPoolAlertKey(title string) (string, bool) {
	switch {
	case strings.HasPrefix(title, "CI host "):
		rest := strings.TrimPrefix(title, "CI host ")
		if host, _, ok := strings.Cut(rest, " is nearly out of disk"); ok {
			return "pool:host:" + strings.ToLower(strings.TrimSpace(host)) + ":low_disk", true
		}
		if host, _, ok := strings.Cut(rest, " hasn't reported for "); ok {
			return "pool:host:" + strings.ToLower(strings.TrimSpace(host)) + ":stale", true
		}
		if host, _, ok := strings.Cut(rest, "'s docker disk is "); ok {
			return "pool:host:" + strings.ToLower(strings.TrimSpace(host)) + ":docker_disk", true
		}
	case strings.HasPrefix(title, "Runner "):
		rest := strings.TrimPrefix(title, "Runner ")
		if runner, ok := strings.CutSuffix(rest, " is offline"); ok {
			return "pool:runner_offline:" + strings.ToLower(strings.TrimSpace(runner)), true
		}
		if runner, after, ok := strings.Cut(rest, ": "); ok {
			if _, reason, ok2 := strings.Cut(after, " because "); ok2 {
				return fmt.Sprintf("pool:fault:%s:%s", strings.ToLower(strings.TrimSpace(runner)), strings.ToLower(strings.TrimSpace(reason))), true
			}
		}
	case strings.HasPrefix(title, "A runner: "):
		if _, reason, ok := strings.Cut(title, " because "); ok {
			return "pool:fault::" + strings.ToLower(strings.TrimSpace(reason)), true
		}
	case title == "Nothing is running, but jobs are waiting":
		return "pool:pool_idle_with_queue", true
	case strings.Contains(title, " for runs-on ") && strings.HasSuffix(title, ", which no runner offers"):
		if _, after, ok := strings.Cut(title, " for runs-on "); ok {
			if label, ok2 := strings.CutSuffix(after, ", which no runner offers"); ok2 {
				return "pool:no_runner:" + strings.ToLower(strings.TrimSpace(label)), true
			}
		}
	case strings.HasPrefix(title, "Couldn't read Actions of "):
		repo := strings.TrimPrefix(title, "Couldn't read Actions of ")
		return "pool:repo_actions_error:" + strings.ToLower(strings.TrimSpace(repo)), true
	case strings.Contains(title, " has run ") && strings.Contains(title, "; it usually takes "):
		if job, _, ok := strings.Cut(title, " has run "); ok {
			return "pool:job_overrun:" + strings.ToLower(strings.TrimSpace(job)), true
		}
	}
	return "", false
}

func parseDigestProblems(raw []byte) (string, map[string]digestItem, bool, error) {
	var list []struct {
		ID         int64      `json:"id"`
		Source     string     `json:"source"`
		Message    string     `json:"message"`
		Target     string     `json:"target"`
		Persistent bool       `json:"persistent"`
		Count      int        `json:"count"`
		ClearedAt  *time.Time `json:"cleared_at"`
		AckedAt    *time.Time `json:"acked_at"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", nil, false, err
	}
	items := map[string]digestItem{}
	persistent := 0
	for _, p := range list {
		if p.ClearedAt != nil || p.AckedAt != nil {
			continue
		}
		if p.Persistent {
			persistent++
		}
		k := fmt.Sprintf("problem:%d", p.ID)
		tag := ""
		if p.Persistent {
			tag = "[persistent] "
		}
		target := ""
		if strings.TrimSpace(p.Target) != "" {
			target = " (" + strings.TrimSpace(p.Target) + ")"
		}
		line := fmt.Sprintf("#%d %s%s: %s%s", p.ID, tag, p.Source, p.Message, target)
		items[k] = digestItem{Key: k, Line: strings.Join(strings.Fields(line), " "), Kind: "server_problem", Level: "warn", Persistent: p.Persistent}
	}
	truncated := len(items) >= digestMaxProblemsCap
	countLabel := strconv.Itoa(len(items))
	if truncated {
		countLabel += "+"
	}
	return fmt.Sprintf("problems: %s active (%d persistent)", countLabel, persistent), items, truncated, nil
}

type digestLowDisk struct {
	mount string
	label string
}

func checkDigestDisk() (string, []digestLowDisk) {
	paths := []string{"/"}
	if home, err := os.UserHomeDir(); err == nil && home != "" && home != "/" {
		paths = append(paths, home)
	}
	var parts []string
	var low []digestLowDisk
	seenFS := map[string]bool{}
	for _, p := range paths {
		free, total, fsID, ok := localDiskSpace(p)
		if !ok || total == 0 {
			continue
		}
		dedupKey := fsID
		if dedupKey == "" {
			dedupKey = fmt.Sprintf("%d:%d", free, total)
		}
		if seenFS[dedupKey] {
			continue
		}
		seenFS[dedupKey] = true
		freeGiB := free >> 30
		usedPct := (100 * (total - free)) / total
		label := fmt.Sprintf("%dG free on %s (%d%% used)", freeGiB, p, usedPct)
		parts = append(parts, label)
		if freeGiB < digestLowDiskGiB {
			low = append(low, digestLowDisk{mount: p, label: label})
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return "disk: " + strings.Join(parts, ", "), low
}

func loadDigestState(path string) (digestStateFile, error) {
	b, err := os.ReadFile(path) // #nosec G304 -- user-supplied state path
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return digestStateFile{}, nil
		}
		return digestStateFile{}, err
	}
	var st digestStateFile
	if err := json.Unmarshal(b, &st); err != nil {
		return digestStateFile{}, err
	}
	return st, nil
}

func saveDigestState(path string, st digestStateFile) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	} else {
		dir = "."
	}
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".digest-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
