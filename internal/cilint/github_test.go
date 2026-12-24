package cilint

import (
	"strings"
	"testing"
)

const ghGood = `on:
  push:
    branches: [main]
  schedule:
    - cron: "0 3 * * 1"
  workflow_dispatch:
permissions:
  contents: read
jobs:
  a:
    if: github.server_url == 'https://github.com' && github.ref == 'refs/heads/main'
    runs-on: ubuntu-latest
    permissions:
      contents: read
      security-events: write
    steps:
      # secrets and .forgejo/ in a comment are fine
      - run: make
`

func TestGitHubWorkflowProblems(t *testing.T) {
	sub := func(old, repl string) string {
		if !strings.Contains(ghGood, old) {
			t.Fatalf("fixture lacks %q", old)
		}
		return strings.Replace(ghGood, old, repl, 1)
	}
	if got := GitHubWorkflowProblems("w.yml", []byte(ghGood)); len(got) != 0 {
		t.Fatalf("good workflow flagged: %v", got)
	}
	tests := []struct {
		name, bad string
		wants     []string
	}{
		{"secrets dot", sub("make", "make ${{ secrets.X }}"), []string{"secrets context"}},
		{"secrets toJSON", sub("make", "echo ${{ toJSON(secrets) }}"), []string{"secrets context"}},
		{"secrets bare", sub("make", "echo ${{ secrets }}"), []string{"secrets context"}},
		{"secrets upper case", sub("make", "echo ${{ SECRETS.X }}"), []string{"secrets context"}},
		{"secrets title case", sub("make", "echo ${{ Secrets.X }}"), []string{"secrets context"}},
		{"secrets inherit", sub("    steps:", "    secrets: inherit\n    steps:"), []string{"secrets context"}},
		{"forgejo path", sub("make", "./.forgejo/x.sh"), []string{".forgejo/"}},
		{"forgejo bare dir", sub("make", "ls .forgejo"), []string{".forgejo/"}},
		{"secrets in a run comment", sub("- run: make", "- run: |\n          # echo ${{ secrets.X }}\n          make"), []string{"secrets context"}},
		{"secrets in a call in a run comment", sub("- run: make", "- run: |\n          # echo ${{ format('{0}', secrets.X) }}\n          make"), []string{"secrets context"}},
		{"push without branches", sub("  push:\n    branches: [main]\n", "  push:\n"), []string{"push must be branches: [main] only"}},
		{"push to more branches", sub("branches: [main]", "branches: [main, dev]"), []string{"push must be branches: [main] only"}},
		{"push with tags", sub("    branches: [main]\n", "    branches: [main]\n    tags: ['v*']\n"), []string{"push must be branches: [main] only"}},
		{"no top permissions", sub("permissions:\n  contents: read\njobs", "jobs"), []string{"top-level permissions"}},
		{"malformed yaml", ghGood + "\n  bad: [unclosed\n", []string{"yaml"}},
		{"pull_request", sub("  workflow_dispatch:", "  pull_request:"), []string{"runs on pull_request"}},
		{"pull_request_target", sub("  workflow_dispatch:", "  pull_request_target:"), []string{"runs on pull_request_target"}},
		{"issue_comment", sub("  workflow_dispatch:", "  issue_comment:"), []string{"runs on issue_comment"}},
		{"workflow_run", sub("  workflow_dispatch:", "  workflow_run:"), []string{"runs on workflow_run"}},
		{"on a string", sub("on:\n  push:\n    branches: [main]\n  schedule:\n    - cron: \"0 3 * * 1\"\n  workflow_dispatch:\n", "on: push\n"), []string{"on:", "map"}},
		{"top permissions write", sub("permissions:\n  contents: read\njobs", "permissions:\n  contents: write\njobs"), []string{"top-level permissions"}},
		{"top permissions extra", sub("permissions:\n  contents: read\njobs", "permissions:\n  contents: read\n  actions: read\njobs"), []string{"top-level permissions"}},
		{"job write-all", sub("    permissions:\n      contents: read\n      security-events: write\n", "    permissions: write-all\n"), []string{"permissions", "map"}},
		{"job contents write", sub("      contents: read\n      security", "      contents: write\n      security"), []string{"contents: write"}},
		{"job id-token write", sub("      security-events: write", "      id-token: write"), []string{"id-token: write"}},
		{"runs-on self-hosted", sub("ubuntu-latest", "self-hosted"), []string{"self-hosted"}},
		{"if missing", sub("    if: github.server_url == 'https://github.com' && github.ref == 'refs/heads/main'\n", ""), []string{"its if:", "github.server_url == 'https://github.com'"}},
		{"if or true", sub("github.ref == 'refs/heads/main'", "github.ref == 'refs/heads/main' || true"), []string{"its if:", "github.server_url == 'https://github.com'"}},
		{"if or first", sub("github.server_url == 'https://github.com' &&", "true || github.server_url == 'https://github.com' &&"), []string{"its if:", "github.server_url == 'https://github.com'"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := GitHubWorkflowProblems("w.yml", []byte(tc.bad))
			joined := strings.Join(got, "\n")
			for _, w := range tc.wants {
				if !strings.Contains(joined, w) {
					t.Errorf("want a problem containing %q, got %v", w, got)
				}
			}
		})
	}
	bare := sub(" && github.ref == 'refs/heads/main'", "")
	if got := GitHubWorkflowProblems("w.yml", []byte(bare)); len(got) != 0 {
		t.Errorf("bare github.server_url condition flagged: %v", got)
	}
}

func TestGitHubFileProblemsAction(t *testing.T) {
	if got := GitHubFileProblems("action.yml", []byte("# secrets\nruns:\n  using: composite\n")); len(got) != 0 {
		t.Errorf("good action flagged: %v", got)
	}
	if got := GitHubFileProblems("action.yml", []byte("runs:\n  steps:\n    - run: ${{ toJSON(secrets) }}\n")); len(got) != 1 {
		t.Errorf("want one secrets problem, got %v", got)
	}
}
