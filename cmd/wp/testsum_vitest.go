package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"git.jmann.me/claude/waypoint/internal/lazyre"
)

var (
	// rePnpmLinePrefix matches workspace-prefixed child output lines from
	// `pnpm -r test` (e.g. "packages/a test: ..." or "@acme/web test:unit: ...")
	// without matching Vitest error lines like "Error: ..." or "AssertionError: ...".
	rePnpmLinePrefix = lazyre.New(`^([^\s:]+)\s+(?:test(?::[^\s:]+)?|vitest):\s?(.*)$`)
	rePnpmHeaderLine = lazyre.New(`^([^\s$]+)\s+(?:test(?::[^\s$]+)?|vitest)\$\s+`)

	reVitestFiles           = lazyre.New(`(?m)^\s*Test Files\s+(.+)$`)
	reVitestTests           = lazyre.New(`(?m)^\s*Tests\s+(.+)$`)
	reVitestErrors          = lazyre.New(`(?m)^\s*Errors\s+(\d+)\s+errors?\b`)
	reVitestDuration        = lazyre.New(`(?m)^\s*Duration\s+([^(\n]+)`)
	reVitestFailedBanner    = lazyre.New(`(?m)^[⎯─-]{3,}\s*Failed (?:Tests|Suites)\s+\d+\s*[⎯─-]{3,}$`)
	reVitestUnhandledBanner = lazyre.New(`(?m)^[⎯─-]{3,}\s*(Unhandled (?:Errors?|Rejection))\s*[⎯─-]{3,}$`)
	reVitestRunBanner       = lazyre.New(`(?m)^\s*RUN\s+v\d+\.\d+`)
	reVitestCount           = lazyre.New(`(\d+)\s+(failed|passed|skipped|todo)`)
	reVitestTotalParen      = lazyre.New(`\((\d+)\)`)
	reVitestFailHead        = lazyre.New(`^\s*FAIL\s+(.+?)\s*$`)
	reVitestFailHeadStrict  = lazyre.New(`^\s*FAIL\s{2,}(?:\[[^\]]+\]\s+)?(\S+\.(?:[cm]?[jt]sx?|vue|svelte)\b.*)`)
	reVitestInlineFail      = lazyre.New(`^\s*[×✗]\s+(.+?)(?:\s+\d+(?:\.\d+)?m?s)?\s*$`)
	reVitestLoc             = lazyre.New(`(?:❯\s+|at\s+(?:[^(\n]*\()?)([^\s():]+\.(?:[cm]?[jt]sx?|vue|svelte)):(\d+)`)
	reVitestSep             = lazyre.New(`^[⎯─]{3,}`)
	reVitestCodeFrame       = lazyre.New(`^\s*\d+\|`)
	reVitestCaret           = lazyre.New(`^\s*\|?\s*\^+`)
	reVitestDurMin          = lazyre.New(`(\d+)m\s*([\d.]+)s`)
	reVitestDurMs           = lazyre.New(`([\d.]+)ms`)
	reVitestDurSec          = lazyre.New(`([\d.]+)s`)
)

type vitestStream struct {
	pkg   string
	lines []string
}

// splitVitestStreams demultiplexes pnpm/workspace prefixed or header-grouped
// output into ordered per-package streams with prefixes stripped (WP-2690).
func splitVitestStreams(plain string) []vitestStream {
	plain = strings.ReplaceAll(plain, "\r\n", "\n")
	rawLines := strings.Split(plain, "\n")
	var order []string
	byPkg := map[string][]string{}
	appendLine := func(pkg, line string) {
		if _, ok := byPkg[pkg]; !ok {
			order = append(order, pkg)
		}
		byPkg[pkg] = append(byPkg[pkg], line)
	}
	curHeaderPkg := ""
	for _, raw := range rawLines {
		l := strings.TrimRight(raw, "\r")
		if m := rePnpmLinePrefix.FindStringSubmatch(l); m != nil {
			appendLine(m[1], m[2])
			continue
		}
		if m := rePnpmHeaderLine.FindStringSubmatch(l); m != nil {
			curHeaderPkg = m[1]
			continue
		}
		appendLine(curHeaderPkg, l)
	}
	out := make([]vitestStream, 0, len(order))
	for _, pkg := range order {
		out = append(out, vitestStream{pkg: pkg, lines: byPkg[pkg]})
	}
	return out
}

func vitestScopeName(pkg, name string) string {
	if pkg == "" || strings.HasPrefix(name, pkg+": ") || strings.HasPrefix(name, pkg+"/") {
		return name
	}
	return pkg + ": " + name
}

type vitestJSONFile struct {
	Name             string `json:"name"`
	Status           string `json:"status"`
	Message          string `json:"message"`
	StartTime        int64  `json:"startTime"`
	EndTime          int64  `json:"endTime"`
	AssertionResults []struct {
		FullName        string   `json:"fullName"`
		Title           string   `json:"title"`
		Status          string   `json:"status"`
		FailureMessages []string `json:"failureMessages"`
	} `json:"assertionResults"`
}

type vitestJSONReport struct {
	NumTotalTestSuites  *int             `json:"numTotalTestSuites"`
	NumFailedTestSuites int              `json:"numFailedTestSuites"`
	NumTotalTests       *int             `json:"numTotalTests"`
	NumPassedTests      int              `json:"numPassedTests"`
	NumFailedTests      int              `json:"numFailedTests"`
	NumPendingTests     int              `json:"numPendingTests"`
	NumTodoTests        int              `json:"numTodoTests"`
	Success             *bool            `json:"success"`
	TestResults         []vitestJSONFile `json:"testResults"`
}

func (r *vitestJSONReport) isValid() bool {
	return r.TestResults != nil && r.NumTotalTests != nil && (r.NumTotalTestSuites != nil || r.Success != nil)
}

type vitestJSONEntry struct {
	pkg string
	rep vitestJSONReport
}

func isVitestJSON(data []byte) bool {
	return len(extractVitestJSONReports(data)) > 0
}

// extractVitestJSONReports locates and decodes every valid Vitest JSON report
// object across all demultiplexed workspace streams, tolerating pnpm/npm
// banners, workspace line prefixes, and unrelated log JSON objects (WP-2690).
func extractVitestJSONReports(data []byte) []vitestJSONEntry {
	if !bytes.Contains(data, []byte(`"testResults"`)) || !bytes.Contains(data, []byte(`"numTotalTests"`)) {
		return nil
	}
	var out []vitestJSONEntry
	for _, st := range splitVitestStreams(stripANSI(string(data))) {
		buf := []byte(strings.Join(st.lines, "\n"))
		out = append(out, extractVitestJSONInBytes(st.pkg, buf)...)
	}
	return out
}

func extractVitestJSONInBytes(pkg string, data []byte) []vitestJSONEntry {
	if !bytes.Contains(data, []byte(`"testResults"`)) || !bytes.Contains(data, []byte(`"numTotalTests"`)) {
		return nil
	}
	var out []vitestJSONEntry
	for offset := 0; offset < len(data); {
		nl := bytes.IndexByte(data[offset:], '\n')
		var line []byte
		if nl < 0 {
			line = data[offset:]
		} else {
			line = data[offset : offset+nl]
		}
		ltrim := bytes.TrimLeft(line, " \t\r")
		if len(ltrim) > 0 && ltrim[0] == '{' {
			pos := offset + (len(line) - len(ltrim))
			var rep vitestJSONReport
			dec := json.NewDecoder(bytes.NewReader(data[pos:]))
			if err := dec.Decode(&rep); err == nil && rep.isValid() {
				out = append(out, vitestJSONEntry{pkg: pkg, rep: rep})
				adv := pos + int(dec.InputOffset())
				if adv > offset {
					offset = adv
					continue
				}
			}
		}
		if nl < 0 {
			break
		}
		offset += nl + 1
	}
	return out
}

func isVitestText(plain string) bool {
	for _, st := range splitVitestStreams(plain) {
		joined := strings.Join(st.lines, "\n")
		if m := reVitestFiles.FindStringSubmatch(joined); m != nil && (reVitestCount.MatchString(m[1]) || strings.Contains(m[1], "no tests")) {
			return true
		}
		if reVitestFailedBanner.MatchString(joined) || reVitestUnhandledBanner.MatchString(joined) {
			return true
		}
		if m := reVitestTests.FindStringSubmatch(joined); m != nil && reVitestDuration.MatchString(joined) &&
			(reVitestCount.MatchString(m[1]) || strings.Contains(m[1], "no tests")) {
			return true
		}
	}
	return false
}

func parseVitestDuration(s string) float64 {
	s = strings.TrimSpace(s)
	if m := reVitestDurMin.FindStringSubmatch(s); m != nil {
		mins, _ := strconv.ParseFloat(m[1], 64)
		secs, _ := strconv.ParseFloat(m[2], 64)
		return mins*60 + secs
	}
	if m := reVitestDurMs.FindStringSubmatch(s); m != nil {
		ms, _ := strconv.ParseFloat(m[1], 64)
		return ms / 1000
	}
	if m := reVitestDurSec.FindStringSubmatch(s); m != nil {
		secs, _ := strconv.ParseFloat(m[1], 64)
		return secs
	}
	return 0
}

func vitestStripRoot(p string, roots []string) string {
	norm := filepath.ToSlash(p)
	for _, r := range roots {
		if r == "" {
			continue
		}
		if rel, ok := strings.CutPrefix(norm, r); ok && rel != "" {
			return rel
		}
	}
	return norm
}

func vitestCommonAbsPrefix(paths []string) string {
	var dirs []string
	for _, p := range paths {
		s := filepath.ToSlash(p)
		if !strings.HasPrefix(s, "/") {
			return ""
		}
		i := strings.LastIndexByte(s, '/')
		if i <= 0 {
			return ""
		}
		dirs = append(dirs, s[:i+1])
	}
	if len(dirs) < 2 {
		return ""
	}
	prefix := dirs[0]
	for _, d := range dirs[1:] {
		for !strings.HasPrefix(d, prefix) {
			trimmed := strings.TrimSuffix(prefix, "/")
			i := strings.LastIndexByte(trimmed, '/')
			if i <= 0 {
				return ""
			}
			prefix = trimmed[:i+1]
		}
	}
	if prefix == "/" {
		return ""
	}
	return prefix
}

func vitestBaseRoots() []string {
	var roots []string
	if wd, err := os.Getwd(); err == nil && wd != "" {
		w := filepath.ToSlash(wd)
		if !strings.HasSuffix(w, "/") {
			w += "/"
		}
		roots = append(roots, w)
		if real, err := filepath.EvalSymlinks(wd); err == nil && real != "" {
			r := filepath.ToSlash(real)
			if !strings.HasSuffix(r, "/") {
				r += "/"
			}
			if r != w {
				roots = append(roots, r)
			}
		}
	}
	return roots
}

func parseVitestJSON(data []byte) (*testResult, bool) {
	entries := extractVitestJSONReports(data)
	if len(entries) == 0 {
		return nil, false
	}
	res := &testResult{UnitName: "files"}
	baseRoots := vitestBaseRoots()
	for _, entry := range entries {
		rep := entry.rep
		res.Units += len(rep.TestResults)
		res.Passed += rep.NumPassedTests
		res.Skipped += rep.NumPendingTests + rep.NumTodoTests

		roots := append([]string(nil), baseRoots...)
		var absNames []string
		for _, tr := range rep.TestResults {
			rel := vitestStripRoot(tr.Name, roots)
			if strings.HasPrefix(rel, "/") {
				absNames = append(absNames, rel)
			}
		}
		if len(absNames) == len(rep.TestResults) {
			if common := vitestCommonAbsPrefix(absNames); common != "" {
				roots = append(roots, common)
			}
		}

		var minStart, maxEnd int64
		repFailures := 0
		for _, tr := range rep.TestResults {
			if tr.StartTime > 0 && (minStart == 0 || tr.StartTime < minStart) {
				minStart = tr.StartTime
			}
			if tr.EndTime > maxEnd {
				maxEnd = tr.EndTime
			}
			trName := vitestStripRoot(tr.Name, roots)
			suiteFailedTest := false
			for _, a := range tr.AssertionResults {
				if a.Status != "failed" {
					continue
				}
				suiteFailedTest = true
				name := a.FullName
				if name == "" {
					name = a.Title
				}
				if trName != "" && !strings.Contains(name, trName) {
					name = trName + " > " + name
				}
				loc, msg := vitestFailureLines(strings.Split(stripANSI(strings.Join(a.FailureMessages, "\n")), "\n"))
				loc = vitestStripRoot(loc, roots)
				res.Failures = append(res.Failures, testFailure{Name: vitestScopeName(entry.pkg, name), Loc: loc, Msg: msg})
				repFailures++
			}
			if !suiteFailedTest && tr.Status == "failed" {
				loc, msg := vitestFailureLines(strings.Split(stripANSI(tr.Message), "\n"))
				loc = vitestStripRoot(loc, roots)
				res.Failures = append(res.Failures, testFailure{Name: vitestScopeName(entry.pkg, trName), Loc: loc, Msg: msg})
				repFailures++
			}
		}
		if maxEnd > minStart && minStart > 0 {
			res.Seconds += float64(maxEnd-minStart) / 1000
		}

		repFailed := max(rep.NumFailedTests, rep.NumFailedTestSuites, repFailures)
		if repFailed == 0 && rep.Success != nil && !*rep.Success {
			repFailed = 1
			res.Failures = append(res.Failures, testFailure{
				Name: vitestScopeName(entry.pkg, "Vitest run failed (unhandled error)"),
				Msg:  []string{"Vitest JSON report marked success=false with no failed test cases"},
			})
		} else if rep.NumFailedTestSuites > 0 && repFailures == 0 {
			res.Failures = append(res.Failures, testFailure{
				Name: vitestScopeName(entry.pkg, "Vitest test suite failed"),
				Msg:  []string{fmt.Sprintf("%d test suite(s) failed", rep.NumFailedTestSuites)},
			})
		}
		res.Failed += repFailed
	}
	if res.Failed < len(res.Failures) {
		res.Failed = len(res.Failures)
	}
	if res.Passed+res.Failed+res.Skipped == 0 && len(res.Failures) == 0 && res.Units == 0 {
		res.NoneRan = true
	}
	return res, true
}

func vitestFailureLines(lines []string) (loc string, msg []string) {
	var fallbackLoc string
	for _, raw := range lines {
		l := strings.TrimRight(raw, "\r")
		trimmed := strings.TrimSpace(l)
		if trimmed == "" || reVitestSep.MatchString(trimmed) || reVitestCodeFrame.MatchString(l) || reVitestCaret.MatchString(l) {
			continue
		}
		if m := reVitestLoc.FindStringSubmatch(l); m != nil {
			cand := m[1] + ":" + m[2]
			if fallbackLoc == "" {
				fallbackLoc = cand
			}
			if loc == "" && !strings.Contains(m[1], "node_modules/") {
				loc = cand
			}
			continue
		}
		if strings.HasPrefix(trimmed, "❯ ") || strings.HasPrefix(trimmed, "at ") {
			continue
		}
		if len(msg) < testsumMsgLines {
			msg = append(msg, trimmed)
		}
	}
	if loc == "" {
		loc = fallbackLoc
	}
	return loc, msg
}

// parseVitest parses Vitest / pnpm test output (both terminal text with or
// without ANSI color codes and --reporter=json). Workspace runs (interleaved
// `<pkg> test: ` prefixes or `<pkg> test$` sections) are demultiplexed per
// package before parsing so counts and failures stay accurate (WP-2690).
func parseVitest(data []byte) *testResult {
	if res, ok := parseVitestJSON(data); ok {
		return res
	}
	res := &testResult{UnitName: "files"}
	sawNoTests := false
	for _, st := range splitVitestStreams(stripANSI(string(data))) {
		parseVitestStream(st.pkg, st.lines, res, &sawNoTests)
	}
	if res.Failed < len(res.Failures) {
		res.Failed = len(res.Failures)
	}
	if sawNoTests && res.Passed == 0 && res.Failed == 0 && res.Skipped == 0 && len(res.Failures) == 0 {
		res.NoneRan = true
	}
	return res
}

func parseVitestStream(pkg string, lines []string, res *testResult, sawNoTests *bool) {
	var curNames []string
	var curBody []string
	inFailedSection := false
	inUnhandledSection := false

	var runFailures []testFailure
	var inlineFails []testFailure
	inlineSeen := map[string]bool{}
	var runFilesFailed, runTestsPassed, runTestsFailed, runTestsSkipped, runErrors int
	runHasData := false

	flushFail := func() {
		if len(curNames) == 0 {
			return
		}
		loc, msg := vitestFailureLines(curBody)
		for _, name := range curNames {
			runFailures = append(runFailures, testFailure{
				Name: vitestScopeName(pkg, name),
				Loc:  loc,
				Msg:  msg,
			})
		}
		curNames, curBody = nil, nil
	}
	flushUnhandled := func() {
		if !inUnhandledSection || len(curNames) == 0 {
			return
		}
		loc, msg := vitestFailureLines(curBody)
		if len(msg) > 0 || loc != "" {
			runFailures = append(runFailures, testFailure{
				Name: vitestScopeName(pkg, curNames[0]),
				Loc:  loc,
				Msg:  msg,
			})
		}
		curNames, curBody = nil, nil
	}
	finishRun := func() {
		flushUnhandled()
		flushFail()
		inFailedSection = false
		inUnhandledSection = false
		if !runHasData && len(runFailures) == 0 && len(inlineFails) == 0 {
			return
		}
		added := runFailures
		if len(added) == 0 && len(inlineFails) > 0 {
			added = inlineFails
		}
		res.Failures = append(res.Failures, added...)
		res.Passed += runTestsPassed
		res.Skipped += runTestsSkipped
		failed := max(runTestsFailed, runFilesFailed) + runErrors
		if failed < len(added) {
			failed = len(added)
		}
		res.Failed += failed

		runFailures = nil
		inlineFails = nil
		inlineSeen = map[string]bool{}
		runFilesFailed, runTestsPassed, runTestsFailed, runTestsSkipped, runErrors = 0, 0, 0, 0, 0
		runHasData = false
	}

	for i := 0; i < len(lines); i++ {
		l := strings.TrimRight(lines[i], "\r")
		trimmed := strings.TrimSpace(l)

		if reVitestFailedBanner.MatchString(trimmed) {
			flushUnhandled()
			flushFail()
			inFailedSection = true
			inUnhandledSection = false
			runHasData = true
			continue
		}
		if m := reVitestUnhandledBanner.FindStringSubmatch(trimmed); m != nil {
			flushUnhandled()
			flushFail()
			inFailedSection = false
			inUnhandledSection = true
			runHasData = true
			if !strings.EqualFold(m[1], "Unhandled Errors") {
				curNames = []string{m[1]}
				curBody = nil
			}
			continue
		}
		if reVitestSep.MatchString(trimmed) {
			flushUnhandled()
			flushFail()
			continue
		}
		if reVitestRunBanner.MatchString(l) || strings.HasPrefix(trimmed, "ELIFECYCLE") {
			finishRun()
			continue
		}
		if m := reVitestFiles.FindStringSubmatch(l); m != nil && (reVitestCount.MatchString(m[1]) || strings.Contains(m[1], "no tests")) {
			flushUnhandled()
			flushFail()
			inFailedSection = false
			inUnhandledSection = false
			runHasData = true
			if p := reVitestTotalParen.FindStringSubmatch(m[1]); p != nil {
				n, _ := strconv.Atoi(p[1])
				res.Units += n
			} else {
				for _, cm := range reVitestCount.FindAllStringSubmatch(m[1], -1) {
					n, _ := strconv.Atoi(cm[1])
					res.Units += n
				}
			}
			for _, cm := range reVitestCount.FindAllStringSubmatch(m[1], -1) {
				if cm[2] == "failed" {
					n, _ := strconv.Atoi(cm[1])
					runFilesFailed += n
				}
			}
			continue
		}
		if m := reVitestTests.FindStringSubmatch(l); m != nil && (reVitestCount.MatchString(m[1]) || strings.Contains(m[1], "no tests")) {
			flushUnhandled()
			flushFail()
			inFailedSection = false
			inUnhandledSection = false
			runHasData = true
			if strings.Contains(m[1], "no tests") {
				*sawNoTests = true
				continue
			}
			for _, cm := range reVitestCount.FindAllStringSubmatch(m[1], -1) {
				n, _ := strconv.Atoi(cm[1])
				switch cm[2] {
				case "passed":
					runTestsPassed += n
				case "failed":
					runTestsFailed += n
				case "skipped", "todo":
					runTestsSkipped += n
				}
			}
			continue
		}
		if m := reVitestErrors.FindStringSubmatch(l); m != nil {
			flushUnhandled()
			flushFail()
			inFailedSection = false
			inUnhandledSection = false
			runHasData = true
			n, _ := strconv.Atoi(m[1])
			runErrors += n
			continue
		}
		if strings.HasPrefix(trimmed, "Start at ") || strings.HasPrefix(trimmed, "Start at\t") {
			flushUnhandled()
			flushFail()
			inFailedSection = false
			inUnhandledSection = false
			continue
		}
		if m := reVitestDuration.FindStringSubmatch(l); m != nil {
			res.Seconds += parseVitestDuration(m[1])
			finishRun()
			continue
		}
		if inUnhandledSection {
			if len(curNames) == 0 {
				if trimmed == "" || strings.HasPrefix(trimmed, "Vitest caught ") || strings.HasPrefix(trimmed, "This error originated") {
					continue
				}
				curNames = []string{"Unhandled Error"}
			}
			curBody = append(curBody, l)
			continue
		}
		if inFailedSection {
			if m := reVitestFailHead.FindStringSubmatch(l); m != nil {
				if len(curNames) > 0 && len(curBody) > 0 {
					flushFail()
				}
				curNames = append(curNames, strings.TrimSpace(m[1]))
				runHasData = true
				continue
			}
		} else if m := reVitestFailHeadStrict.FindStringSubmatch(l); m != nil {
			if len(curNames) > 0 && len(curBody) > 0 {
				flushFail()
			}
			curNames = append(curNames, strings.TrimSpace(m[1]))
			runHasData = true
			continue
		}
		if len(curNames) > 0 {
			if trimmed != "" || len(curBody) > 0 {
				curBody = append(curBody, l)
			}
			continue
		}
		if m := reVitestInlineFail.FindStringSubmatch(l); m != nil {
			name := strings.TrimSpace(m[1])
			if name != "" && !inlineSeen[name] {
				inlineSeen[name] = true
				f := testFailure{Name: vitestScopeName(pkg, name)}
				if i+1 < len(lines) {
					next := strings.TrimSpace(strings.TrimRight(lines[i+1], "\r"))
					if after, ok := strings.CutPrefix(next, "→"); ok {
						if msg := strings.TrimSpace(after); msg != "" {
							f.Msg = []string{msg}
						}
					}
				}
				inlineFails = append(inlineFails, f)
				runHasData = true
			}
		}
	}
	finishRun()
}
