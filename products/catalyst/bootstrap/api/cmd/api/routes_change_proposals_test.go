package main

import "testing"

// TestChangeProposalLister: the route reads the open pull requests only
// when the Gitea of the intent is configured; one missing setting leaves
// the lister nil, so the route answers 503 rather than proposing blind.
func TestChangeProposalLister(t *testing.T) {
	full := map[string]string{
		"CATALYST_GITEA_URL":    "https://gitea.example.invalid",
		"CATALYST_OPENBAO_ADDR": "https://openbao.example.invalid",
		"SOVEREIGN_FQDN":        "t1.example.invalid",
	}
	if changeProposalLister(func(k string) string { return full[k] }) == nil {
		t.Fatal("every setting present: lister is nil")
	}
	for missing := range full {
		getenv := func(k string) string {
			if k == missing {
				return ""
			}
			return full[k]
		}
		if l := changeProposalLister(getenv); l != nil {
			t.Errorf("%s missing: lister %T, want nil", missing, l)
		}
	}
}
