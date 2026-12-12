package fluxdiffaction_test

import (
	"os"
	"regexp"
	"testing"
)

// The review request cannot run outside GitHub Actions, so its definition is pinned here.
func TestDependabotReviewWorkflow(t *testing.T) {
	data, err := os.ReadFile(".github/workflows/dependabot-review.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for name, pattern := range map[string]string{
		"runs when a pull request is opened or reopened":    `(?m)^  pull_request:\n    types: \[opened, reopened\]$`,
		"only acts on pull requests authored by Dependabot": `(?m)^    if: github\.event\.pull_request\.user\.login == 'dependabot\[bot\]'$`,
		"grants no permission at workflow level":            `(?m)^permissions: \{\}$`,
		"lets this one job write pull requests":             `(?m)^    permissions:\n      pull-requests: write\n    \S`,
		"takes the reviewer from the repository owner":      `(?m)^          OWNER: \$\{\{ github\.repository_owner \}\}$`,
		"requests the review through the API":               `requested_reviewers" -f "reviewers\[\]=\$OWNER"`,
	} {
		if !regexp.MustCompile(pattern).Match(data) {
			t.Errorf("the workflow no longer %s", name)
		}
	}
}
