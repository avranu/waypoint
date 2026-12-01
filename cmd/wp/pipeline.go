package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/core"
)

var pipelineCmd = &command{
	name: "pipeline", group: "Tasks", args: "SUBCOMMAND [FLAGS]",
	summary: "inspect and customize 3-tier quality pipelines and check efficacy",
	about: `Manage Waypoint's sparse 3-tier quality pipeline configuration:
system defaults -> user account opt-in defaults -> project overrides ->
per-repo overrides, plus server-derived check efficacy metrics.`,
	examples: []string{
		"wp pipeline defaults --expanded=true",
		"wp pipeline show",
		"wp pipeline show --repo owner/app",
		"wp pipeline export --repo owner/app > override.json",
		"wp pipeline import -f override.json --repo owner/app",
		"wp pipeline simulate --paths internal/api/auth.go,web/src/App.tsx --stakes high",
		"wp pipeline efficacy --days 30",
	},
	subs: []*command{
		{
			name: "defaults", args: "[--expanded=true|false]",
			summary:  "show or update your account-wide quality pipeline defaults",
			run:      cmdPipelineDefaults,
			examples: []string{"wp pipeline defaults", "wp pipeline defaults --expanded=true"},
		},
		{
			name: "show", args: "[--repo OWNER/NAME] [--json]",
			summary:  "show the resolved 3-tier quality pipeline and provenance",
			run:      cmdPipelineShow,
			examples: []string{"wp pipeline show", "wp pipeline show --repo owner/app"},
		},
		{
			name: "export", args: "[--repo OWNER/NAME]",
			summary:  "print the sparse JSON override for lossless import",
			run:      cmdPipelineExport,
			examples: []string{"wp pipeline export --repo owner/app > override.json"},
		},
		{
			name: "import", args: "-f FILE [--repo OWNER/NAME] [--version N]",
			summary:  "save a sparse JSON override (accepts export or show --json)",
			run:      cmdPipelineImport,
			examples: []string{"wp pipeline import -f override.json --repo owner/app"},
		},
		{
			name: "reset", args: "[--repo OWNER/NAME] [--version N]",
			summary:  "remove the override for this project or repository scope",
			run:      cmdPipelineReset,
			examples: []string{"wp pipeline reset --repo owner/app", "wp pipeline reset --repo owner/app --version 3"},
		},
		{
			name: "runs", args: "[--issue KEY] [--check NAME] [--limit N]",
			summary:  "list server-derived quality check runs",
			run:      cmdPipelineRuns,
			examples: []string{"wp pipeline runs --issue WP-12 --check claims"},
		},
		{
			name: "efficacy", args: "[--repo OWNER/NAME] [--days 30]",
			summary:  "show check confirmation rate, settled precision, priors, and alarms",
			run:      cmdQualityPipelineReport,
			examples: []string{"wp pipeline efficacy --days 30"},
		},
		{
			name: "pre-task", args: "KEY [--repo OWNER/NAME] [--json]",
			summary:  "inspect the resolved pre-task plan, stack base, prep freshness, and custom command trust",
			run:      cmdPipelinePreTask,
			examples: []string{"wp pipeline pre-task WP-42", "wp pipeline pre-task WP-42 --repo owner/app"},
		},
		{
			name: "simulate", args: "[--repo OWNER/NAME] [--paths A,B] [--diff-file FILE] [--stakes TIER] [--round N] [--human=true|false] [--override-file FILE] [--json]",
			summary: "dry-run the effective pipeline against custom paths, diff, stakes, and round",
			run:     cmdPipelineSimulate,
			examples: []string{
				"wp pipeline simulate --paths internal/api/auth.go,web/src/App.tsx --stakes high",
				"wp pipeline simulate --repo owner/app --paths docs/DEPLOY.md --round 2",
				"wp pipeline simulate --diff-file patch.diff --override-file draft.json --json",
			},
		},
	},
}

var qualityPipelineCmd = &command{
	name: "pipeline", args: "[--repo OWNER/NAME] [--days 30]",
	summary:  "quality pipeline efficacy scorecard by check and model",
	run:      cmdQualityPipelineReport,
	examples: []string{"wp report quality pipeline --days 30", "wp report quality pipeline --repo owner/app"},
}

func (c *cli) pipelineProject(sf scopeFlags) (string, error) {
	sc, err := c.scopeFor(sf)
	if err != nil {
		return "", err
	}
	return sc.home()
}

func (c *cli) emitIndentedJSON(v any) error {
	enc := json.NewEncoder(c.out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// pipelinePath is the API path of a project's pipeline, at repository
// scope when repo is set.
func pipelinePath(proj, repo string) string {
	path := fmt.Sprintf("/api/v1/projects/%s/pipeline", url.PathEscape(proj))
	if repo != "" {
		path += "?repo=" + url.QueryEscape(repo)
	}
	return path
}

func cmdPipelineDefaults(c *cli, args []string) error {
	fs := c.flags()
	expanded := fs.String("expanded", "", "set the account-wide expanded checks opt-in to `BOOL` (true or false)")
	multiModel := fs.String("multi-model", "", "set the account-wide multi-model adversarial council opt-in to `BOOL` (true or false)")
	version := fs.Int("version", -1, "expected version `N` for compare-and-swap")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	parseBoolFlag := func(flagName, raw string) (bool, error) {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "true", "1", "on", "yes":
			return true, nil
		case "false", "0", "off", "no":
			return false, nil
		default:
			return false, c.usage("%s must be true or false", flagName)
		}
	}
	var ud core.UserPipelineDefaults
	hasExp := strings.TrimSpace(*expanded) != ""
	hasMM := strings.TrimSpace(*multiModel) != ""
	if hasExp || hasMM {
		var in core.SaveUserPipelineDefaultsInput
		if hasExp {
			val, err := parseBoolFlag("--expanded", *expanded)
			if err != nil {
				return err
			}
			in.ExpandedChecks = &val
		}
		if hasMM {
			val, err := parseBoolFlag("--multi-model", *multiModel)
			if err != nil {
				return err
			}
			// Preserve any existing user overrides while updating multi_model.enabled.
			if err := c.do("GET", "/api/v1/me/pipeline-defaults", nil, &ud); err != nil {
				return err
			}
			ov := ud.Overrides
			if ov.MultiModel == nil {
				ov.MultiModel = &core.PipelineMultiModelOverride{}
			}
			ov.MultiModel.Enabled = &val
			in.Overrides = &ov
			if *version < 0 {
				v := ud.Version
				in.ExpectedVersion = &v
			}
		}
		if *version >= 0 {
			v := *version
			in.ExpectedVersion = &v
		}
		if err := c.do("PATCH", "/api/v1/me/pipeline-defaults", in, &ud); err != nil {
			return err
		}
	} else {
		if err := c.do("GET", "/api/v1/me/pipeline-defaults", nil, &ud); err != nil {
			return err
		}
	}
	if c.asJSON {
		return c.emitIndentedJSON(ud)
	}
	state := "off (opt-in)"
	if ud.ExpandedChecks {
		state = "on (applies to all your repos unless a repo opts out)"
	}
	mmState := "off (opt-in)"
	if ud.Overrides.MultiModel != nil && ud.Overrides.MultiModel.Enabled != nil && *ud.Overrides.MultiModel.Enabled {
		mmState = "on (applies to all your repos unless a repo opts out)"
	}
	_, _ = fmt.Fprintf(c.out, "User quality pipeline defaults (v%d): expanded_checks=%s, multi_model=%s\n", ud.Version, state, mmState)
	return nil
}

func cmdPipelineShow(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	repo := fs.String("repo", "", "repository `OWNER/NAME`")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	proj, err := c.pipelineProject(sf)
	if err != nil {
		return err
	}
	path := pipelinePath(proj, *repo)
	var res core.ResolvedPipeline
	if err := c.do("GET", path, nil, &res); err != nil {
		return err
	}
	if c.asJSON {
		return c.emitIndentedJSON(res)
	}
	_, _ = fmt.Fprintf(c.out, "Quality Pipeline [%s] scope=%s source=%s v%d\n", proj, cmpStr(res.Repo, "project"), res.Source, res.Version)
	_, _ = fmt.Fprintf(c.out, "Expanded checks: %v (from %s)\n", res.Effective.ExpandedChecks, res.Provenance.ExpandedChecks)
	_, _ = fmt.Fprintf(c.out, "Loop policy: max_rounds=%d yield_floor=%.2f need_base=%d need_growth=%d disable_probes=%v (from %s)\n",
		res.Effective.Loop.MaxRounds, res.Effective.Loop.YieldFloor, res.Effective.Loop.NeedBase, res.Effective.Loop.NeedGrowth, res.Effective.Loop.DisableProbes, res.Provenance.Loop)
	_, _ = fmt.Fprintf(c.out, "Aggregator: max_findings=%d (from %s)\n", res.Effective.Aggregator.MaxFindings, res.Provenance.Aggregator)
	mm := res.Effective.MultiModel
	_, _ = fmt.Fprintf(c.out, "Multi-model council: enabled=%v families=[%s] trigger_stakes=[%s] first_round_only=%v max_concurrent_gateway=%d report_openllms=%v (from %s)\n",
		mm.Enabled, strings.Join(mm.Families, ","), strings.Join(mm.TriggerStakes, ","), mm.FirstRoundOnly, mm.MaxConcurrentGateway, mm.ReportOpenLLMs, res.Provenance.MultiModel)
	if len(res.RepoOverrides) > 0 {
		_, _ = fmt.Fprintf(c.out, "Repo overrides: %s\n", strings.Join(res.RepoOverrides, ", "))
	}
	if len(res.Effective.Deterministic) > 0 {
		_, _ = fmt.Fprintln(c.out, "\nDeterministic pre-ship gates:")
		dnames := make([]string, 0, len(res.Effective.Deterministic))
		for id := range res.Effective.Deterministic {
			dnames = append(dnames, id)
		}
		slices.Sort(dnames)
		for _, id := range dnames {
			d := res.Effective.Deterministic[id]
			src := res.Provenance.Deterministic[id]
			extra := ""
			if len(d.UIGlobs) > 0 {
				extra = " globs=" + strings.Join(d.UIGlobs, ",")
			}
			_, _ = fmt.Fprintf(c.out, "  [%-5s] %-22s%s (from %s)\n", d.Mode, id, extra, src)
		}
	}
	_, _ = fmt.Fprintln(c.out, "\nLLM panel checks:")
	names := make([]string, 0, len(res.Effective.Checks))
	for id := range res.Effective.Checks {
		names = append(names, id)
	}
	slices.Sort(names)
	for _, id := range names {
		chk := res.Effective.Checks[id]
		src := res.Provenance.Checks[id]
		judge := ""
		if chk.JudgeModel != "" {
			judge = " judge=" + chk.JudgeModel
		}
		// An enabled expanded check doesn't run while expanded checks are off.
		note := ""
		if res.Effective.GatedOff(id) {
			note = ", expanded checks off"
		}
		_, _ = fmt.Fprintf(c.out, "  [%s] %-24s model=%-12s%s (from %s%s)\n", onOff(res.Effective.Runs(id)), id, chk.Model, judge, src, note)
	}
	if len(res.Effective.PreTask) > 0 {
		_, _ = fmt.Fprintln(c.out, "\nPre-task steps:")
		for _, blk := range res.Effective.PreTask {
			mode := "advisory"
			if blk.Blocking {
				mode = "blocking"
			}
			extra := ""
			if blk.StaleHours > 0 {
				extra += fmt.Sprintf(" stale=%dh", blk.StaleHours)
			}
			if blk.Kind == "custom_command" {
				extra += fmt.Sprintf(" custom sha256=%.12s", blk.CommandSHA256)
			}
			_, _ = fmt.Fprintf(c.out, "  [%s] %-23s phase=%-13s %-8s (from %s)%s\n",
				onOff(blk.Enabled), blk.ID, blk.EffectivePhase(), mode, cmpStr(blk.Source, "system"), extra)
		}
	}
	return nil
}

func cmdPipelinePreTask(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	repo := fs.String("repo", "", "repository `OWNER/NAME`")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return c.usage("wp pipeline pre-task requires one issue KEY")
	}
	key := strings.ToUpper(strings.TrimSpace(pos[0]))
	if !keyRE.MatchString(key) {
		return c.usage("%q isn't an issue key like APP-12", pos[0])
	}
	proj, _, _ := strings.Cut(key, "-")
	if proj == "" {
		if proj, err = c.pipelineProject(sf); err != nil {
			return err
		}
	}
	r := strings.TrimSpace(*repo)
	if r == "" {
		if dir, err := os.Getwd(); err == nil {
			r = repoSlugFor(dir)
		}
	}
	path := fmt.Sprintf("/api/v1/projects/%s/pipeline/pre-task/%s", url.PathEscape(proj), url.PathEscape(key))
	if r != "" {
		q := url.Values{"repo": {r}}
		// As the runner does, the checkout's origin host goes with its slug, so
		// the same slug on another forge isn't shown this repo's plan (audit
		// 2540.13).
		dir := cmpStr(c.dir, ".")
		if host := repoHostFor(dir); host != "" && strings.EqualFold(core.PipelineNormalizeRepo(repoSlugFor(dir)), core.PipelineNormalizeRepo(r)) {
			q.Set("host", host)
		}
		path += "?" + q.Encode()
	}
	var pl core.PipelinePreTaskPlan
	if err := c.do("GET", path, nil, &pl); err != nil {
		return err
	}
	if c.asJSON {
		return c.emitIndentedJSON(pl)
	}
	_, _ = fmt.Fprintf(c.out, "Pre-task plan for %s [%s] repo=%s\n", pl.IssueKey, pl.ProjectKey, cmpStr(pl.Repo, "(project)"))
	if pl.RecommendedBase != "" {
		_, _ = fmt.Fprintf(c.out, "Recommended base: origin/%s (%s)\n", pl.RecommendedBase, pl.StackReason)
	} else {
		_, _ = fmt.Fprintln(c.out, "Recommended base: default branch")
	}
	switch {
	case pl.PrepMissing:
		_, _ = fmt.Fprintf(c.out, "Task prep: missing (%s)\n", pl.PrepReason)
	case pl.PrepStale:
		_, _ = fmt.Fprintf(c.out, "Task prep: stale (%s)\n", pl.PrepReason)
	case pl.PrepReason != "":
		// Pending or lately failed: not redone yet (audit 2540.52).
		_, _ = fmt.Fprintf(c.out, "Task prep: not refreshed (%s)\n", pl.PrepReason)
	default:
		_, _ = fmt.Fprintln(c.out, "Task prep: fresh")
	}
	if len(pl.BaselineNotes) > 0 {
		_, _ = fmt.Fprintln(c.out, "\nBaseline notes:")
		for _, n := range pl.BaselineNotes {
			_, _ = fmt.Fprintf(c.out, "  - %s\n", n)
		}
	}
	st := c.loadState()
	_, _ = fmt.Fprintln(c.out, "\nSteps:")
	for _, blk := range pl.Blocks {
		mode := "advisory"
		if blk.Blocking {
			mode = "blocking"
		}
		_, _ = fmt.Fprintf(c.out, "  [%s] %-23s phase=%-13s %-8s (from %s)\n",
			onOff(blk.Enabled), blk.ID, blk.EffectivePhase(), mode, cmpStr(blk.Source, "system"))
		if blk.Kind == "custom_command" {
			// What the runner would judge: the digest of the command text, not
			// the one the server states (audit 2540.12). Without the text the
			// server's digest is all there is.
			digest := blk.CommandSHA256
			if strings.TrimSpace(blk.Command) != "" {
				digest = blockCommandDigest(blk)
			}
			var runnerRepos []string
			if st.Runner != nil {
				runnerRepos = st.Runner.TrustPreTaskRepos
			}
			localTrusted, via := preTaskLocalTrust(runnerRepos, st.PreTaskTrust, pl.Repo, digest)
			local := "untrusted"
			if localTrusted {
				local = "trusted (" + via + ")"
			}
			_, _ = fmt.Fprintf(c.out, "        cmd: %s\n", cmpStr(blk.Command, "(hidden: shown to project editors)"))
			_, _ = fmt.Fprintf(c.out, "        sha256: %s · server=%s · local=%s\n",
				digest, cmpStr(blk.TrustStatus, "unknown"), local)
			if blk.CommandSHA256 != "" && !strings.EqualFold(blk.CommandSHA256, digest) {
				_, _ = fmt.Fprintf(c.out, "        warning: the server states digest %s, which doesn't match the command; the runner refuses it\n", blk.CommandSHA256)
			}
			if !blk.Authorized && blk.TrustReason != "" {
				_, _ = fmt.Fprintf(c.out, "        refused: %s\n", blk.TrustReason)
			} else if blk.Authorized && !localTrusted && pl.Repo != "" {
				_, _ = fmt.Fprintf(c.out, "        trust locally: wp runner trust-pretask --repo %s --digest %s\n", pl.Repo, digest)
			}
		}
	}
	return nil
}

func cmdPipelineExport(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	repo := fs.String("repo", "", "repository `OWNER/NAME`")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	proj, err := c.pipelineProject(sf)
	if err != nil {
		return err
	}
	path := pipelinePath(proj, *repo)
	var res core.ResolvedPipeline
	if err := c.do("GET", path, nil, &res); err != nil {
		return err
	}
	ov := res.ProjectOverride
	if res.Repo != "" {
		ov = res.RepoOverride
	}
	return c.emitIndentedJSON(ov)
}

// pipelineScope is the scope a `wp pipeline show --json` file was taken from.
type pipelineScope struct {
	ProjectID int64
	Repo      string
}

// decodePipelineOverride accepts either a sparse PipelineConfigOverride JSON,
// a SavePipelineOverrideInput wrapper, or the output of `wp pipeline show --json`
// so piping show/export into import is always lossless (audit H16, 2383.12, 2382.18).
// Unknown JSON keys are rejected so typos never silently wipe an existing override.
// For show output it also returns the scope the file names, which the caller
// must match against the import target (checkImportScope); the other two
// shapes name no scope and return nil. Show output also records the version
// of the override it read, which is returned as the expected version so the
// import fails instead of overwriting an override saved since (c7982), as
// the wrapper's expected_version does; a bare sparse override names neither.
func decodePipelineOverride(raw []byte, isRepoScope bool) (core.PipelineConfigOverride, *int, *pipelineScope, error) {
	strictUnmarshal := func(b []byte, dst any) error {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(dst); err != nil {
			return err
		}
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			return fmt.Errorf("unexpected trailing JSON token")
		}
		return nil
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return core.PipelineConfigOverride{}, nil, nil, fmt.Errorf("invalid pipeline JSON: %w", err)
	}
	if probe == nil {
		return core.PipelineConfigOverride{}, nil, nil, fmt.Errorf("invalid pipeline JSON: expected JSON object, got null")
	}
	// Case 1: SavePipelineOverrideInput {"overrides": {...}, "expected_version": N}
	if rawOv, hasOv := probe["overrides"]; hasOv {
		if bytes.Equal(bytes.TrimSpace(rawOv), []byte("null")) {
			return core.PipelineConfigOverride{}, nil, nil, fmt.Errorf("invalid override wrapper JSON: overrides cannot be null")
		}
		var in core.SavePipelineOverrideInput
		if err := strictUnmarshal(raw, &in); err != nil {
			return core.PipelineConfigOverride{}, nil, nil, fmt.Errorf("invalid override wrapper JSON: %w", err)
		}
		return in.Overrides, in.ExpectedVersion, nil, nil
	}
	// Case 2: ResolvedPipeline from `wp pipeline show --json`
	if _, hasEff := probe["effective"]; hasEff {
		var res core.ResolvedPipeline
		if err := strictUnmarshal(raw, &res); err != nil {
			return core.PipelineConfigOverride{}, nil, nil, fmt.Errorf("invalid resolved pipeline JSON: %w", err)
		}
		from := &pipelineScope{ProjectID: res.ProjectID, Repo: strings.TrimSpace(res.Repo)}
		if isRepoScope {
			if from.Repo == "" {
				return core.PipelineConfigOverride{}, nil, nil, fmt.Errorf("cannot import project-scope `wp pipeline show` output into a repository override; export the repository scope or pass a sparse override file")
			}
			return res.RepoOverride, &res.Version, from, nil
		}
		if from.Repo != "" {
			return core.PipelineConfigOverride{}, nil, nil, fmt.Errorf("cannot import repository-scope `wp pipeline show --repo %s` output into project scope; pass --repo or export project scope", res.Repo)
		}
		return res.ProjectOverride, &res.Version, from, nil
	}
	// Case 3: direct sparse PipelineConfigOverride
	var ov core.PipelineConfigOverride
	if err := strictUnmarshal(raw, &ov); err != nil {
		return core.PipelineConfigOverride{}, nil, nil, fmt.Errorf("invalid sparse override JSON: %w", err)
	}
	return ov, nil, nil, nil
}

// checkImportScope refuses a `wp pipeline show --json` file taken from a
// different project or repository than the one being imported into: show
// output names its scope, so importing it elsewhere is a mistake, not a copy.
// target is the server's view of the import target, so repository names are
// compared as the server spells them. Copying an override on purpose goes
// through `wp pipeline export`, whose output names no scope.
func checkImportScope(from pipelineScope, target core.ResolvedPipeline) error {
	copyHint := "to copy an override between scopes, import the output of `wp pipeline export` instead"
	if from.ProjectID != target.ProjectID {
		return fmt.Errorf("this `wp pipeline show --json` output is from another project (id %d, importing into id %d); %s", from.ProjectID, target.ProjectID, copyHint)
	}
	if !strings.EqualFold(from.Repo, target.Repo) {
		return fmt.Errorf("this `wp pipeline show --json` output is for %s, not %s; %s", cmpStr(from.Repo, "project scope"), cmpStr(target.Repo, "project scope"), copyHint)
	}
	return nil
}

func cmdPipelineImport(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	file := fs.String("f", "", "JSON sparse override `FILE` (- for stdin)")
	repo := fs.String("repo", "", "repository `OWNER/NAME`")
	version := fs.Int("version", -1, "expected version `N` for compare-and-swap")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	if *file == "" {
		return c.usage("-f FILE is required")
	}
	proj, err := c.pipelineProject(sf)
	if err != nil {
		return err
	}
	var raw []byte
	if *file == "-" {
		raw, err = io.ReadAll(os.Stdin)
	} else {
		raw, err = os.ReadFile(*file)
	}
	if err != nil {
		return err
	}
	ov, embeddedVer, from, err := decodePipelineOverride(raw, strings.TrimSpace(*repo) != "")
	if err != nil {
		return err
	}
	in := core.SavePipelineOverrideInput{Overrides: ov, ExpectedVersion: embeddedVer}
	if *version >= 0 {
		v := *version
		in.ExpectedVersion = &v
	}
	path := pipelinePath(proj, *repo)
	if from != nil {
		var target core.ResolvedPipeline
		if err := c.do("GET", path, nil, &target); err != nil {
			return err
		}
		if err := checkImportScope(*from, target); err != nil {
			return err
		}
	}
	var res core.ResolvedPipeline
	if err := c.do("PUT", path, in, &res); err != nil {
		var ae *apiError
		if from != nil && *version < 0 && errors.As(err, &ae) && ae.status == http.StatusConflict {
			return fmt.Errorf("%w: the override changed after this `wp pipeline show --json` output was taken: show it again, or pass --version N to overwrite version N", err)
		}
		return err
	}
	if c.asJSON {
		return c.emitIndentedJSON(res)
	}
	_, _ = fmt.Fprintf(c.out, "Saved quality pipeline override for %s (%s) v%d: %s\n",
		proj, cmpStr(res.Repo, "project"), res.Version, res.Effective.FormatSummary())
	return nil
}

func cmdPipelineReset(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	repo := fs.String("repo", "", "repository `OWNER/NAME`")
	version := fs.Int("version", -1, "expected version `N` for compare-and-swap")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	proj, err := c.pipelineProject(sf)
	if err != nil {
		return err
	}
	path := pipelinePath(proj, *repo)
	if *version >= 0 {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		path += sep + "version=" + strconv.Itoa(*version)
	}
	var res core.ResolvedPipeline
	if err := c.do("DELETE", path, nil, &res); err != nil {
		return err
	}
	if c.asJSON {
		return c.emitIndentedJSON(res)
	}
	_, _ = fmt.Fprintf(c.out, "Reset quality pipeline override for %s (%s); now inheriting from %s\n",
		proj, cmpStr(*repo, "project"), res.Source)
	return nil
}

func cmdPipelineRuns(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	issue := fs.String("issue", "", "filter by issue `KEY`")
	phase := fs.String("phase", "", "filter by `PHASE`")
	check := fs.String("check", "", "filter by check `NAME`")
	limit := fs.Int("limit", 30, "at most `N` rows")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	proj, err := c.pipelineProject(sf)
	if err != nil {
		return err
	}
	q := url.Values{}
	if *issue != "" {
		q.Set("issue", *issue)
	}
	if *phase != "" {
		q.Set("phase", *phase)
	}
	if *check != "" {
		q.Set("check", *check)
	}
	q.Set("limit", fmt.Sprintf("%d", *limit))
	var runs []core.PipelineCheckRunRecord
	if err := c.do("GET", fmt.Sprintf("/api/v1/projects/%s/pipeline/runs?%s", url.PathEscape(proj), q.Encode()), nil, &runs); err != nil {
		return err
	}
	if c.asJSON {
		return c.emitIndentedJSON(runs)
	}
	if len(runs) == 0 {
		_, _ = fmt.Fprintln(c.out, "No quality check runs recorded.")
		return nil
	}
	for _, r := range runs {
		modelDesc := cmpStr(r.Model, "default")
		if r.JudgeModel != "" {
			modelDesc += "->" + r.JudgeModel
		}
		diffDesc := ""
		if r.DiffType != "" {
			diffDesc = " diff=" + r.DiffType
		}
		_, _ = fmt.Fprintf(c.out, "%-8s %-10s %-16s %-8s model=%-16s%s findings=%d confirmed=%d fixed=%d rej=%d %dms\n",
			cmpStr(r.IssueKey, "-"), r.Phase, r.CheckName, r.Verdict, modelDesc, diffDesc,
			r.FindingsCount, r.ConfirmedCount, r.FixedCount, r.RejectedCount, r.DurationMS)
	}
	return nil
}

func cmdQualityPipelineReport(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	days := fs.Int("days", 30, "look back `N` days")
	repo := fs.String("repo", "", "repository `OWNER/NAME`")
	if _, err := c.parse(fs, args); err != nil {
		return err
	}
	proj, err := c.pipelineProject(sf)
	if err != nil {
		return err
	}
	q := url.Values{}
	q.Set("days", fmt.Sprintf("%d", *days))
	if *repo != "" {
		q.Set("repo", *repo)
	}
	var rep core.PipelineEfficacyReport
	if err := c.do("GET", fmt.Sprintf("/api/v1/projects/%s/pipeline/efficacy?%s", url.PathEscape(proj), q.Encode()), nil, &rep); err != nil {
		return err
	}
	if c.asJSON {
		return c.emitIndentedJSON(rep)
	}
	_, _ = fmt.Fprintf(c.out, "Quality Pipeline Efficacy (%s, %dd): %d runs, $%.4f total\n", proj, rep.Days, rep.TotalRuns, rep.TotalCostUSD)
	if len(rep.ByCheck) > 0 {
		_, _ = fmt.Fprintln(c.out, "\nBy Check & Model:")
		for _, ch := range rep.ByCheck {
			modelDesc := cmpStr(ch.Model, "default")
			if ch.JudgeModel != "" {
				modelDesc += "->" + ch.JudgeModel
			}
			diffDesc := ""
			if ch.DiffType != "" {
				diffDesc = " [" + ch.DiffType + "]"
			}
			_, _ = fmt.Fprintf(c.out, "  %-16s %-16s%s runs=%-4d conf=%3.0f%% settled=%3.0f%% (fixed=%d rej=%d) prior=%.2f cost=$%.3f\n",
				ch.CheckName, modelDesc, diffDesc, ch.Runs, ch.ConfirmationRate*100, ch.SettledPrecision*100,
				ch.Fixed, ch.Rejected, ch.PriorWeight, ch.TotalCostUSD)
		}
	}
	if len(rep.Alarms) > 0 {
		_, _ = fmt.Fprintln(c.out, "\nActive Efficacy Alarms:")
		for _, a := range rep.Alarms {
			_, _ = fmt.Fprintf(c.out, "  [%s] %s: %s\n", strings.ToUpper(a.Severity), a.Target, a.Message)
		}
	}
	return nil
}

func cmdPipelineSimulate(c *cli, args []string) error {
	fs := c.flags()
	sf := addScopeFlags(fs)
	repo := fs.String("repo", "", "repository `OWNER/NAME`")
	pathsRaw := fs.String("paths", "", "comma-separated changed file `PATHS`")
	diffFile := fs.String("diff-file", "", "unified diff `FILE` (- for stdin)")
	overrideFile := fs.String("override-file", "", "optional unsaved sparse override JSON `FILE` to preview")
	stakes := fs.String("stakes", "", "stakes `TIER` (high, elevated, normal, unknown; default unknown)")
	round := fs.Int("round", 1, fmt.Sprintf("1-based review `ROUND` (1-%d)", core.PipelineMaxSimulateRound))
	humanRaw := fs.String("human", "true", "whether task is human-filed (`BOOL`: true or false)")
	pos, err := c.parse(fs, args)
	if err != nil {
		return err
	}
	if *round < 1 || *round > core.PipelineMaxSimulateRound {
		return c.usage("--round must be between 1 and %d", core.PipelineMaxSimulateRound)
	}
	var humanTask bool
	switch strings.ToLower(strings.TrimSpace(*humanRaw)) {
	case "true", "1", "yes", "on":
		humanTask = true
	case "false", "0", "no", "off":
		humanTask = false
	default:
		return c.usage("--human must be true or false")
	}
	proj, err := c.pipelineProject(sf)
	if err != nil {
		return err
	}
	var paths []string
	if strings.TrimSpace(*pathsRaw) != "" {
		for _, p := range strings.Split(*pathsRaw, ",") {
			if p = strings.TrimSpace(p); p != "" {
				paths = append(paths, p)
			}
		}
	}
	for _, p := range pos {
		if p = strings.TrimSpace(p); p != "" {
			paths = append(paths, p)
		}
	}
	var diffText string
	if strings.TrimSpace(*diffFile) != "" {
		const maxDiffBytes = core.PipelineMaxSimulateDiffBytes
		var raw []byte
		if *diffFile == "-" {
			raw, err = io.ReadAll(io.LimitReader(os.Stdin, maxDiffBytes+1))
		} else {
			f, openErr := os.Open(*diffFile)
			if openErr != nil {
				return openErr
			}
			raw, err = io.ReadAll(io.LimitReader(f, maxDiffBytes+1))
			_ = f.Close()
		}
		if err != nil {
			return err
		}
		if len(raw) > maxDiffBytes {
			return fmt.Errorf("diff exceeds %d bytes limit", maxDiffBytes)
		}
		diffText = string(raw)
	}
	var ovPtr *core.PipelineConfigOverride
	if strings.TrimSpace(*overrideFile) != "" {
		raw, err := os.ReadFile(*overrideFile)
		if err != nil {
			return err
		}
		ov, _, _, err := decodePipelineOverride(raw, strings.TrimSpace(*repo) != "")
		if err != nil {
			return err
		}
		ovPtr = &ov
	}

	in := core.PipelineSimulateInput{
		Repo:      strings.TrimSpace(*repo),
		Overrides: ovPtr,
		Paths:     paths,
		Diff:      diffText,
		Stakes:    strings.TrimSpace(*stakes),
		Round:     *round,
		HumanTask: &humanTask,
	}
	var res core.PipelineSimulateResult
	if err := c.do("POST", fmt.Sprintf("/api/v1/projects/%s/pipeline/simulate", url.PathEscape(proj)), in, &res); err != nil {
		return err
	}
	if c.asJSON {
		return c.emitIndentedJSON(res)
	}
	author := "human"
	if !res.HumanTask {
		author = "agent"
	}
	_, _ = fmt.Fprintf(c.out, "Pipeline Simulation [%s] scope=%s source=%s stakes=%s round=%d author=%s\n",
		proj, cmpStr(res.Repo, "project"), res.Source, res.Stakes, res.Round, author)
	domains := "none"
	if len(res.DiffProfile.Domains) > 0 {
		domains = strings.Join(res.DiffProfile.Domains, ", ")
	}
	diffType := res.DiffProfile.DiffType
	if res.DiffProfile.Unknown {
		diffType += " (no paths/diff provided)"
	}
	_, _ = fmt.Fprintf(c.out, "Diff profile: type=%s rendered_ui=%v domains=[%s]\n",
		diffType, res.DiffProfile.RenderedUI, domains)

	_, _ = fmt.Fprintf(c.out, "\nPre-task steps (%d/%d active):\n", res.Counts.PreTaskActive, res.Counts.PreTaskTotal)
	for _, st := range res.PreTask {
		state := "RUN "
		reason := ""
		if !st.WillRun {
			state = "SKIP"
			reason = " (" + st.SkipReason + ")"
		} else if st.Condition != "" {
			state = "COND"
		}
		mode := "advisory"
		if st.Blocking {
			mode = "blocking"
		}
		cond := ""
		if st.Condition != "" {
			cond = " · " + st.Condition
		}
		_, _ = fmt.Fprintf(c.out, "  [%s] %-23s phase=%-13s %-8s%s%s\n", state, st.ID, st.Phase, mode, reason, cond)
	}

	_, _ = fmt.Fprintf(c.out, "\nDeterministic gates (%d block, %d warn, %d off):\n",
		res.Counts.DeterministicBlock, res.Counts.DeterministicWarn, res.Counts.DeterministicOff)
	for _, g := range res.Deterministic {
		note := g.TriggeredHint
		if !g.WillRun {
			note = g.SkipReason
		}
		_, _ = fmt.Fprintf(c.out, "  [%-5s] %-22s %s\n", g.Mode, g.ID, note)
	}

	_, _ = fmt.Fprintf(c.out, "\nLLM panel checks (%d run, %d skipped):\n", res.Counts.ChecksActive, res.Counts.ChecksSkipped)
	for _, ch := range res.Checks {
		state := "RUN "
		note := ""
		if !ch.WillRun {
			state = "SKIP"
			note = " — " + ch.SkipReason
		}
		modelDesc := ch.Model
		if ch.JudgeModel != "" {
			modelDesc += "->" + ch.JudgeModel
		}
		_, _ = fmt.Fprintf(c.out, "  [%s] %-24s model=%-16s tier=%-13s%s\n", state, ch.ID, modelDesc, ch.Tier, note)
	}

	_, _ = fmt.Fprintln(c.out, "\nMulti-model adversarial council:")
	if res.Council.WillRun {
		_, _ = fmt.Fprintf(c.out, "  [RUN ] families=[%s] max_concurrent=%d openllms=%v\n",
			strings.Join(res.Council.Families, ","), res.Council.MaxConcurrentGateway, res.Council.ReportOpenLLMs)
		if res.Council.FamilyCaveat != "" {
			_, _ = fmt.Fprintf(c.out, "         (%s)\n", res.Council.FamilyCaveat)
		}
	} else {
		_, _ = fmt.Fprintf(c.out, "  [SKIP] %s\n", res.Council.SkipReason)
	}
	if res.LoopEnded {
		_, _ = fmt.Fprintf(c.out, "\nRound %d is past max_rounds=%d: the review loop ends before it, so no panel check or council runs.\n", res.Round, res.Loop.MaxRounds)
	}
	_, _ = fmt.Fprintf(c.out, "\nLoop policy: max_rounds=%d yield_floor=%.2f need_base=%d need_growth=%d disable_probes=%v | Aggregator: max_findings=%d\n",
		res.Loop.MaxRounds, res.Loop.YieldFloor, res.Loop.NeedBase, res.Loop.NeedGrowth, res.Loop.DisableProbes, res.Aggregator.MaxFindings)
	return nil
}

func onOff(b bool) string {
	if b {
		return "ON "
	}
	return "OFF"
}
