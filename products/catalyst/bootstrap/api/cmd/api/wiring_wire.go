package main

import (
	"log/slog"
	"strings"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/crossregion"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/lifecycle"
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
