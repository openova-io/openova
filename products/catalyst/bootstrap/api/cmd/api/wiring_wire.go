package main

import (
	"log/slog"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/crossregion"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// newWiringGit builds the Git writer of the wiring between regions with the
// commit library of package intent (intentGitConfig). It is nil on the parent,
// which has no Sovereign of its own, and without that configuration; wiring
// that Flux owns is then left as it is. getenv is os.Getenv in production.
func newWiringGit(log *slog.Logger, getenv func(string) string) crossregion.GitWiring {
	fqdn := strings.TrimSpace(getenv("SOVEREIGN_FQDN"))
	if fqdn == "" {
		return nil
	}
	cfg, err := intentGitConfig(getenv)
	if err == nil {
		var git gitwrite.Writer
		if git, err = gitwrite.New(cfg); err == nil {
			return &lifecycle.WiringFile{Git: git, FQDN: fqdn, Log: log}
		}
	}
	log.Warn("wiring between regions: the commit library is not configured; a wiring that Git holds is not changed", "err", err)
	return nil
}

// newParentDomainList builds the step that puts an added parent domain into the
// installation's list (SVC-677), with the same commit library. It is nil where
// there is no Sovereign of its own, whose kit would read a list. A Sovereign
// without the commit library keeps the step, which then refuses every new
// domain: one that no service knows would be open to any product as a sender.
func newParentDomainList(log *slog.Logger, getenv func(string) string) provisioner.ParentDomainStep {
	fqdn := strings.TrimSpace(getenv("SOVEREIGN_FQDN"))
	if fqdn == "" {
		return nil
	}
	list := &lifecycle.ParentDomainList{FQDN: fqdn, Log: log}
	cfg, err := intentGitConfig(getenv)
	if err == nil {
		var git gitwrite.Writer
		if git, err = gitwrite.New(cfg); err == nil {
			list.Git = git
			return list
		}
	}
	log.Warn("parent domains: the commit library is not configured; no domain can be added", "err", err)
	return list
}
