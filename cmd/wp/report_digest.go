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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

var reportDigestCmd = &command{
	name:    "digest",
	args:    "[-p PROJECT | -A] [--state FILE] [--full] [--exit-code] [--cap N] [--timeout 45s]",
	summary: "compact, delta-tracked fleet digest for low-token admin supervision and preflight gates",
	about: `Reads autopilot quota/stops, CI status, CI doctor problems (including main_red,
green_unarmed_draft, and pr_churn), open PR CI failures, open requests, active
server problems (excluding cleared history), and local disk headroom in parallel.

When --state FILE is given, records all seen keys per scope and prints only new
or cleared items (~220 bytes on a quiet tick). Unlike snapshot.py, overflow items
past --cap are still marked seen on the baseline so old backlogs never drip across
subsequent ticks. Pass --full to list all current items rather than only deltas.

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
	digestDefaultCap     = 25
	digestDefaultTimeout = 45 * time.Second
	digestLowDiskGiB     = 10
	digestLineMaxChars   = 240
)

var digestDigitsRE = regexp.MustCompile(`\d+`)

type digestItem struct {
	Key        string `json:"key"`
	Line       string `json:"line"`
	Kind       string `json:"kind,omitempty"`
	Level      string `json:"level,omitempty"`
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
	showFull := fs.Bool("full", false, "list all current actionable items, not only deltas since --state")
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
	// Resolve server/token/scope before concurrent API calls.
	if c.server() == "" {
		return errors.New("no server set: wp config server https://your-waypoint")
	}
	_ = c.token()
	_ = c.agentHeader()

	scopeKey := "all"
	var projectKeys []string
	var singleProject string
	if !sc.all() {
		home, err := sc.home()
		if err != nil {
			return err
		}
		singleProject = home
		for _, p := range sc.projects {
			projectKeys = append(projectKeys, p.Key)
		}
		slices.SortFunc(projectKeys, func(a, b string) int {
			return strings.Compare(strings.ToLower(a), strings.ToLower(b))
		})
		if len(projectKeys) == 0 {
			projectKeys = []string{home}
		}
		scopeKey = strings.ToLower(strings.Join(projectKeys, "+"))
	}

	res, err := c.collectDigest(context.Background(), digestOptions{
		scopeKey:      scopeKey,
		allProjects:   sc.all(),
		projectKeys:   projectKeys,
		singleProject: singleProject,
		statePath:     strings.TrimSpace(*statePath),
		showAll:       *showFull,
		capItems:      *capItems,
		timeout:       *timeout,
		now:           time.Now().UTC(),
	})
	if err != nil {
		return err
	}

	raw, err := json.Marshal(res)
	if err != nil {
		return err
	}
	if err := c.emit(raw, func() string { return formatDigestText(res) }); err != nil {
		return err
	}
	if *wantExit && !res.Quiet {
		return exitCode(2)
	}
	return nil
}

type digestOptions struct {
	scopeKey      string
	allProjects   bool
	projectKeys   []string
	singleProject string
	statePath     string
	showAll       bool
	capItems      int
	timeout       time.Duration
	now           time.Time
}

func (c *cli) collectDigest(ctx context.Context, opt digestOptions) (digestResult, error) {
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
	// Fleet CI doctor (avoids mis-scoping -p OTHER to cwd's git origin).
	doctorPath := "/api/v1/ci/doctor"
	pullsQ := url.Values{"state": {"open"}, "days": {"3650"}}
	reqsQ := url.Values{"state": {"open"}}
	if !opt.allProjects && opt.singleProject != "" {
		pullsQ.Set("project", opt.singleProject)
		reqsQ.Set("project", opt.singleProject)
	}
	pullsPath := "/api/v1/pulls?" + pullsQ.Encode()
	reqsPath := "/api/v1/requests?" + reqsQ.Encode()
	// CRITICAL: never pass all=1 to /api/v1/server/problems (all=1 includes 90d
	// of cleared historical problems; WP-2853).
	problemsPath := "/api/v1/server/problems"

	var (
		apRes   callResult
		ciRes   callResult
		docRes  callResult
		prRes   callResult
		reqRes  callResult
		probRes callResult
		wg      sync.WaitGroup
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
	fetch(&prRes, pullsPath)
	fetch(&reqRes, reqsPath)
	fetch(&probRes, problemsPath)
	wg.Wait()

	var statusParts []string
	var unavailable []string
	sets := map[string]map[string]digestItem{}
	quotaPaused := ""

	// 1. Autopilot quota & stopped/failed steps.
	if apRes.err != nil {
		unavailable = append(unavailable, "autopilot: "+compactErr(apRes.err))
	} else {
		qPart, paused, stops, err := parseDigestAutopilot(apRes.body)
		if err != nil {
			unavailable = append(unavailable, "autopilot: "+err.Error())
		} else {
			statusParts = append(statusParts, qPart)
			quotaPaused = paused
			sets["stops"] = stops
		}
	}

	// 2. CI status.
	if ciRes.err != nil {
		unavailable = append(unavailable, "ci status: "+compactErr(ciRes.err))
	} else {
		cPart, err := parseDigestCIStatus(ciRes.body)
		if err != nil {
			unavailable = append(unavailable, "ci status: "+err.Error())
		} else {
			statusParts = append(statusParts, cPart)
		}
	}

	// 3. CI doctor (problems + bottleneck + green_unarmed_draft + pr_churn + main_red).
	if docRes.err != nil {
		unavailable = append(unavailable, "ci doctor: "+compactErr(docRes.err))
	} else {
		dPart, items, err := parseDigestDoctor(docRes.body)
		if err != nil {
			unavailable = append(unavailable, "ci doctor: "+err.Error())
		} else {
			statusParts = append(statusParts, dPart)
			sets["doctor"] = items
		}
	}

	// 4. Active server problems (admins only: 403 is non-fatal for non-admins).
	if probRes.err != nil {
		var ae *apiError
		if !errors.As(probRes.err, &ae) || ae.status != 403 {
			unavailable = append(unavailable, "server problems: "+compactErr(probRes.err))
		}
	} else {
		pPart, items, err := parseDigestProblems(probRes.body)
		if err != nil {
			unavailable = append(unavailable, "server problems: "+err.Error())
		} else {
			statusParts = append(statusParts, pPart)
			sets["problems"] = items
		}
	}

	// 5. Open human requests.
	if reqRes.err != nil {
		unavailable = append(unavailable, "requests: "+compactErr(reqRes.err))
	} else {
		rPart, items, err := parseDigestRequests(reqRes.body)
		if err != nil {
			unavailable = append(unavailable, "requests: "+err.Error())
		} else {
			statusParts = append(statusParts, rPart)
			sets["requests"] = items
		}
	}

	// 6. Open PRs with failed CI.
	if prRes.err != nil {
		unavailable = append(unavailable, "pulls: "+compactErr(prRes.err))
	} else {
		prPart, items, err := parseDigestPulls(prRes.body)
		if err != nil {
			unavailable = append(unavailable, "pulls: "+err.Error())
		} else {
			statusParts = append(statusParts, prPart)
			sets["prs"] = items
		}
	}

	// 7. Local disk headroom.
	diskPart, lowDisk := checkDigestDisk()
	if diskPart != "" {
		statusParts = append(statusParts, diskPart)
	}

	// Load prior delta state if --state is set.
	var state digestStateFile
	if opt.statePath != "" {
		state = loadDigestState(opt.statePath)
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
		{"doctor", "CI DOCTOR FINDINGS"},
		{"prs", "PULL REQUESTS WITH CI FAILED"},
		{"requests", "OPEN REQUESTS"},
		{"stops", "AUTOPILOT STOPPED/FAILED STEPS"},
		{"problems", "ACTIVE SERVER PROBLEMS"},
	}

	var sections []digestSection
	actionable := 0
	for _, spec := range order {
		cur, ok := sets[spec.key]
		if !ok {
			continue
		}
		var prevSet map[string]bool
		if opt.statePath != "" {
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

		held := 0
		shown := fresh
		if len(fresh) > opt.capItems {
			shown = fresh[:opt.capItems]
			held = len(fresh) - opt.capItems
		}
		cleared := 0
		if !first && !opt.showAll {
			for k := range prevSet {
				if _, still := cur[k]; !still {
					cleared++
				}
			}
		}

		// Persist ALL currently-active keys so overflow never drips onto the next tick.
		if opt.statePath != "" {
			allKeys := make([]string, 0, len(cur))
			for k := range cur {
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

	if opt.statePath != "" {
		state.Scopes[opt.scopeKey] = scopeState
		if err := saveDigestState(opt.statePath, state); err != nil {
			return digestResult{}, fmt.Errorf("save digest state: %w", err)
		}
	}

	escReasons := evaluateDigestEscalation(sections, quotaPaused, lowDisk, unavailable)
	quiet := actionable == 0 && len(unavailable) == 0 && len(lowDisk) == 0 && quotaPaused == ""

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
		LowDisk:             lowDisk,
	}, nil
}

func evaluateDigestEscalation(sections []digestSection, quotaPaused string, lowDisk, unavailable []string) []string {
	var reasons []string
	add := func(r string) {
		if !slices.Contains(reasons, r) {
			reasons = append(reasons, r)
		}
	}
	if quotaPaused != "" {
		add("quota_paused")
	}
	if len(lowDisk) > 0 {
		add("low_disk")
	}
	if len(unavailable) >= 2 {
		add("multiple_sources_unavailable")
	}
	newDoctorProblems := 0
	newPersistentProblems := 0
	for _, sec := range sections {
		switch sec.Name {
		case "doctor":
			for _, it := range sec.New {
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
		case "problems":
			for _, it := range sec.New {
				if it.Persistent {
					newPersistentProblems++
				}
			}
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
		case it.Kind == "bottleneck" || it.Kind == "main_red":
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
	if len(res.LowDisk) > 0 {
		b.WriteString("LOW DISK:\n")
		for _, d := range res.LowDisk {
			fmt.Fprintf(&b, "  %s\n", d)
		}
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
				fmt.Fprintf(&b, "  %s\n", clipDigestLine(it.Line, digestLineMaxChars))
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
			fmt.Fprintf(&b, "  %s\n", clipDigestLine(u, digestLineMaxChars))
		}
	}
	return b.String()
}

func clipDigestLine(s string, maxChars int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxChars {
		return s
	}
	return s[:maxChars-1] + "…"
}

func compactErr(err error) string {
	if err == nil {
		return ""
	}
	return clipDigestLine(err.Error(), 160)
}

func parseDigestAutopilot(raw []byte) (string, string, map[string]digestItem, error) {
	var d struct {
		Meter struct {
			CombinedWeekPercent *float64 `json:"combined_week_percent"`
			CombinedPoolCount   int      `json:"combined_pool_count"`
			CombinedWeekEven    float64  `json:"combined_week_even"`
			WeekPercent         float64  `json:"week_percent"`
			WeekEven            float64  `json:"week_even"`
			PausedBecause       string   `json:"paused_because"`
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
		return "", "", nil, err
	}
	var quota string
	if d.Meter.CombinedWeekPercent != nil {
		quota = fmt.Sprintf("quota: combined week %.0f%% across %d pools (even %.0f%%)",
			*d.Meter.CombinedWeekPercent, d.Meter.CombinedPoolCount, d.Meter.CombinedWeekEven)
	} else {
		quota = fmt.Sprintf("quota: week %.0f%% (even %.0f%%)", d.Meter.WeekPercent, d.Meter.WeekEven)
	}
	paused := strings.TrimSpace(d.Meter.PausedBecause)
	if paused != "" {
		quota += "; paused: " + paused
	}
	stops := map[string]digestItem{}
	for _, p := range d.Projects {
		for _, s := range p.Steps {
			stoppedBad := s.State == "stopped" && s.Reason != "shipped" && s.Reason != "prompted"
			if s.State != "failed" && !stoppedBad {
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
	return quota, paused, stops, nil
}

func parseDigestCIStatus(raw []byte) (string, error) {
	var d struct {
		Summary struct {
			Running  int `json:"running"`
			Capacity int `json:"capacity"`
			Waiting  int `json:"waiting"`
			Blocked  int `json:"blocked"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return "", err
	}
	return fmt.Sprintf("ci: %d/%d busy, %d queued, %d blocked",
		d.Summary.Running, d.Summary.Capacity, d.Summary.Waiting, d.Summary.Blocked), nil
}

func parseDigestDoctor(raw []byte) (string, map[string]digestItem, error) {
	var d struct {
		Verdict    string `json:"verdict"`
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
		} `json:"findings"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return "", nil, err
	}
	items := map[string]digestItem{}
	if d.Bottleneck != nil && strings.TrimSpace(d.Bottleneck.Summary) != "" {
		k := fmt.Sprintf("bottleneck:%s:%s:%s", d.Bottleneck.Kind, strings.ToLower(d.Bottleneck.Repo), d.Bottleneck.Base)
		line := fmt.Sprintf("BOTTLENECK (%s): %s", d.Bottleneck.Kind, d.Bottleneck.Summary)
		items[k] = digestItem{Key: k, Line: strings.Join(strings.Fields(line), " "), Kind: "bottleneck", Level: "problem"}
	}
	for _, f := range d.Findings {
		include := f.Level == "problem" ||
			f.Kind == "green_unarmed_draft" ||
			f.Kind == "pr_churn" ||
			f.Kind == "main_red"
		if !include {
			continue
		}
		what := strconv.Itoa(f.PR)
		if f.PR == 0 {
			what = digestDigitsRE.ReplaceAllString(f.Title, "N")
		}
		k := fmt.Sprintf("%s:%s:%s", f.Kind, strings.ToLower(f.Repo), what)
		lvl := strings.ToUpper(f.Level)
		if lvl == "" {
			lvl = "INFO"
		}
		line := fmt.Sprintf("%s [%s] %s: %s", lvl, f.Kind, f.Repo, f.Title)
		if strings.TrimSpace(f.Next) != "" {
			line += " (next: " + strings.TrimSpace(f.Next) + ")"
		}
		items[k] = digestItem{Key: k, Line: strings.Join(strings.Fields(line), " "), Kind: f.Kind, Level: f.Level}
	}
	verdict := strings.ToUpper(strings.TrimSpace(d.Verdict))
	if verdict == "" {
		verdict = "UNKNOWN"
	}
	return "doctor: " + verdict, items, nil
}

func parseDigestProblems(raw []byte) (string, map[string]digestItem, error) {
	var list []struct {
		ID         int64  `json:"id"`
		Source     string `json:"source"`
		Message    string `json:"message"`
		Target     string `json:"target"`
		Persistent bool   `json:"persistent"`
		Count      int    `json:"count"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", nil, err
	}
	items := map[string]digestItem{}
	persistent := 0
	for _, p := range list {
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
	return fmt.Sprintf("problems: %d active (%d persistent)", len(list), persistent), items, nil
}

func parseDigestRequests(raw []byte) (string, map[string]digestItem, error) {
	var d struct {
		Requests []struct {
			Ref   string `json:"ref"`
			Kind  string `json:"kind"`
			Title string `json:"title"`
		} `json:"requests"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return "", nil, err
	}
	items := map[string]digestItem{}
	for _, r := range d.Requests {
		k := "req:" + r.Ref
		line := fmt.Sprintf("%s %s %s", r.Ref, r.Kind, r.Title)
		items[k] = digestItem{Key: k, Line: strings.Join(strings.Fields(line), " "), Kind: "request", Level: "warn"}
	}
	return fmt.Sprintf("requests: %d open", len(items)), items, nil
}

func parseDigestPulls(raw []byte) (string, map[string]digestItem, error) {
	var d struct {
		Pulls []struct {
			Repo   string `json:"repo"`
			Number int    `json:"number"`
			State  string `json:"state"`
			Title  string `json:"title"`
			CI     string `json:"ci"`
		} `json:"pulls"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return "", nil, err
	}
	items := map[string]digestItem{}
	for _, p := range d.Pulls {
		if strings.ToLower(p.CI) != "failed" {
			continue
		}
		k := fmt.Sprintf("pr:%s#%d", strings.ToLower(p.Repo), p.Number)
		line := fmt.Sprintf("%s#%d %s %s [ci failed]", p.Repo, p.Number, p.State, p.Title)
		items[k] = digestItem{Key: k, Line: strings.Join(strings.Fields(line), " "), Kind: "pr_ci_failed", Level: "warn"}
	}
	return fmt.Sprintf("PRs: %d open, %d CI failed", len(d.Pulls), len(items)), items, nil
}

func checkDigestDisk() (string, []string) {
	paths := []string{"/"}
	if home, err := os.UserHomeDir(); err == nil && home != "" && home != "/" {
		paths = append(paths, home)
	}
	var parts []string
	var low []string
	seenFree := map[uint64]bool{}
	for _, p := range paths {
		free, total, ok := localDiskSpace(p)
		if !ok || total == 0 {
			continue
		}
		freeGiB := free >> 30
		if seenFree[freeGiB] {
			continue
		}
		seenFree[freeGiB] = true
		usedPct := (100 * (total - free)) / total
		label := fmt.Sprintf("%dG free on %s (%d%% used)", freeGiB, p, usedPct)
		parts = append(parts, label)
		if freeGiB < digestLowDiskGiB {
			low = append(low, label)
		}
	}
	if len(parts) == 0 {
		return "", nil
	}
	return "disk: " + strings.Join(parts, ", "), low
}

func loadDigestState(path string) digestStateFile {
	b, err := os.ReadFile(path) // #nosec G304 -- user-supplied state path
	if err != nil {
		return digestStateFile{}
	}
	var st digestStateFile
	if err := json.Unmarshal(b, &st); err != nil {
		return digestStateFile{}
	}
	return st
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
