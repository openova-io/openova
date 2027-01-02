// leftovers.go: what a wiped deployment left on its owner's server.

package givenserver

import (
	"context"
	"errors"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.LeftoverLister = (*Provider)(nil)

// ListLeftovers implements providers.LeftoverLister. There is no account to
// list: the one thing that can be left is the cluster on the server, and the
// server's own record says whose it is. It reads the fields of the server and
// its key from the credentials; without them, or when the server does not
// answer, it is an error and no report. Data that a removal keeps is the
// owner's and no leftover; the note names it.
func (p *Provider) ListLeftovers(ctx context.Context, spec providers.LeftoverSpec) (*providers.LeftoverReport, error) {
	if strings.TrimSpace(spec.DeploymentID) == "" || strings.TrimSpace(spec.SovereignFQDN) == "" {
		return nil, errors.New("given-server: the Sovereign FQDN and the deployment id are both required to list leftovers")
	}
	m, _, err := connect(ctx, spec.Creds)
	if err != nil {
		return nil, err
	}
	defer m.close()
	r, err := m.record(ctx)
	if err != nil {
		return nil, err
	}
	clusters := providers.LeftoverKind{Kind: clusterKind, Leftovers: []string{}}
	switch {
	case r == nil:
	case r.Installation == "":
		return nil, errors.New("given-server: the record on the server names no installation, so nobody knows whose cluster it is")
	case r.Kept:
		if r.Installation == spec.DeploymentID {
			clusters.Note = "the cluster is gone; the data of its volumes is kept on the server for its owner"
		}
	default:
		clusters.Used = 1
		if r.Installation == spec.DeploymentID {
			clusters.Leftovers = append(clusters.Leftovers, spec.SovereignFQDN)
		}
	}
	return &providers.LeftoverReport{NamePrefix: spec.SovereignFQDN, Kinds: []providers.LeftoverKind{clusters}}, nil
}
