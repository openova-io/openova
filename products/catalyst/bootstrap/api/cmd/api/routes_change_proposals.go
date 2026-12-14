package main

import (
	"os"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/changeproposal"
)

// registerSessionChangeProposals: an agent of an Organization (the fixer,
// or any agent token of tier developer and above) or a person of that
// Organization proposes a change to the Organization's Applications as a
// pull request on branch change/<id> of the Organization's tenant
// repository, which a person merges. Nothing reaches main from this route.
// The path sits under /api/v1/org/ because it acts on the caller's own
// Organization only; see internal/changeproposal.
func registerSessionChangeProposals(rg chi.Router, d routeDeps) {
	route := changeproposal.New(d.log, orgIntakeApps.deps, changeProposalLister(os.Getenv))
	rg.Post("/api/v1/org/change-proposals", route.HandleCreate)
}

// changeProposalLister reads the open pull requests of a tenant repository
// through the Gitea the intent writes to. Without that Gitea's settings it
// is nil, and the route answers 503 git-unavailable instead of proposing a
// change it cannot check against the open ones.
func changeProposalLister(getenv func(string) string) changeproposal.OpenProposals {
	cfg, err := intentGitConfig(getenv)
	if err != nil {
		return nil
	}
	return changeproposal.NewGitea(cfg)
}
