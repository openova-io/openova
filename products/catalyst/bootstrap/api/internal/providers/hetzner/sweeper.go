package hetzner

import (
	"context"

	hcloudpurge "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/hetzner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.OrphanSweeper = (*Provider)(nil)

// SweepKinds implements providers.OrphanSweeper.
func (p *Provider) SweepKinds() []string { return hcloudpurge.SweptKinds() }

// SweepOrphans implements providers.OrphanSweeper. The project of the token is
// the whole scope; a cloud region narrows nothing.
func (p *Provider) SweepOrphans(ctx context.Context, in providers.SweepInput) (providers.SweepResult, error) {
	return hcloudpurge.SweepEnded(ctx, in.Creds.Raw["hcloud_token"], in)
}
