package bootstrapkit

import (
	"regexp"
	"strings"
	"testing"
)

// Section 2.47 of the runbook ends every join token by its label. The API
// server lets the maker of the tokens store none without the label that the
// rule machine-join-token-scope demands, so the section must name that one, and
// delete by it before it takes the Secret of the pools away (CLD-607).
func TestJoinTokens_TheRunbookEndsThemByTheLabelTheRuleDemands_CLD607(t *testing.T) {
	root := repoRoot(t)
	rule := "platform/machine-operations/chart/templates/join-token-scope.yaml"
	demands := regexp.MustCompile(`labels\[\?'([^']+)'\]\.orValue\(''\) == '([^']+)'`).
		FindAllStringSubmatch(n164Read(t, root, "platform", "machine-operations", "chart", "templates", "join-token-scope.yaml"), -1)
	if len(demands) != 1 {
		t.Fatalf("%s demands %d labels, want one", rule, len(demands))
	}
	label := demands[0][1] + "=" + demands[0][2]
	section := acc627Between(t, "docs/RUNBOOKS.md", n164Read(t, root, "docs", "RUNBOOKS.md"), "### 2.47 ", "## ")
	rest := section
	for _, command := range []string{
		"`kubectl -n kube-system delete secret -l " + label + "`",
		"`kubectl -n catalyst-infra delete secret k3s-join-pools`",
		"`kubectl -n kube-system get secret -l " + label + "`",
	} {
		_, after, ok := strings.Cut(rest, command)
		if !ok {
			t.Fatalf("section 2.47 of the runbook does not say %s, in its place of the step", command)
		}
		rest = after
	}
}
