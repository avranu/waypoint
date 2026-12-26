// Command wplint runs Waypoint's own static checks (internal/wplint).
//
//	wplint ./cmd/... ./internal/...      the Go rules (a go/analysis multichecker)
//	wplint repo [-base origin/main]      the rules about files: migrations, e2e waits
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"golang.org/x/tools/go/analysis/multichecker"

	"git.jmann.me/claude/waypoint/internal/wplint"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "repo" {
		os.Exit(repo(os.Args[2:]))
	}
	if rawTags, hasTags := extractTagsFlag(os.Args[1:]); hasTags {
		tags := wplint.ParseBuildTags(rawTags)
		wplint.SetFastTestBuildTags(tags)
		// multichecker's analysisflags treats -tags as a deprecated no-op;
		// propagate it via GOFLAGS so go/packages honors it for both non-test
		// files and explicit -test=true runs as well.
		tagFlag := "-tags=" + strings.Join(tags, ",")
		if cur := strings.TrimSpace(os.Getenv("GOFLAGS")); cur != "" {
			_ = os.Setenv("GOFLAGS", cur+" "+tagFlag)
		} else {
			_ = os.Setenv("GOFLAGS", tagFlag)
		}
	}
	if !hasTestFlag(os.Args[1:]) {
		// Default to -test=false with lightweight AST scanning for the three
		// test-aware rules (corelayers, schemachain, testenv) so go/packages
		// does not parse and type-check ~400k test lines twice (WP-2308).
		wplint.SetFastTestScan(true)
		args := make([]string, 0, len(os.Args)+1)
		args = append(args, os.Args[0], "-test=false")
		args = append(args, os.Args[1:]...)
		os.Args = args
	}
	multichecker.Main(wplint.Analyzers...)
}

func hasTestFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "-test" || a == "--test" || strings.HasPrefix(a, "-test=") || strings.HasPrefix(a, "--test=") {
			return true
		}
	}
	return false
}

func extractTagsFlag(args []string) (string, bool) {
	var val string
	var found bool
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		switch {
		case strings.HasPrefix(a, "-tags="):
			val, found = strings.TrimPrefix(a, "-tags="), true
		case strings.HasPrefix(a, "--tags="):
			val, found = strings.TrimPrefix(a, "--tags="), true
		case (a == "-tags" || a == "--tags") && i+1 < len(args):
			i++
			val, found = args[i], true
		}
	}
	return val, found
}

func repo(args []string) int {
	fs := flag.NewFlagSet("wplint repo", flag.ExitOnError)
	var o wplint.RepoOptions
	fs.StringVar(&o.Root, "root", ".", "repository root")
	fs.StringVar(&o.Base, "base", "origin/main", "the ref merged migrations and e2e waits are compared with")
	fs.BoolVar(&o.RequireBase, "require-base", false, "fail when the base ref is missing (CI)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	findings, err := wplint.CheckRepo(o)
	if err != nil {
		fmt.Fprintln(os.Stderr, "wplint:", err)
		return 2
	}
	for _, f := range findings {
		fmt.Fprintln(os.Stderr, f)
	}
	if len(findings) > 0 {
		return 1
	}
	return 0
}
