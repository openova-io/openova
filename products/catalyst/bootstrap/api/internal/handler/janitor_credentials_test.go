package handler

import (
	"path/filepath"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// sweepCredentials is what the orphan sweep of the account without a name runs under.
func (h *Handler) sweepCredentials(cp providers.CloudProvider, name, tofuWorkDir string) (map[string]string, bool) {
	return cloudPass(h, tofuWorkDir).Credentials(cp, name, "")
}

// janitorWipeCredsRaw is what the janitor's calls for a deployment of one provider group run under.
func (h *Handler) janitorWipeCredsRaw(cp providers.CloudProvider, name string, dep *Deployment, tofuWorkDir string) map[string]string {
	creds, _ := providergroup.CallCredentials(cp, name, nil, dep.Request, filepath.Join(tofuWorkDir, dep.ID))
	return creds
}
