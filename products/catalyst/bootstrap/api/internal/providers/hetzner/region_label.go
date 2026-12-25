// region_label.go: providers.RegionLabeler of this adapter.

package hetzner

import (
	"regexp"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.RegionLabeler = (*Provider)(nil)

var labelDigits = regexp.MustCompile(`[0-9]+`)

// RegionLabel implements providers.RegionLabeler: the module labels a region
// by its cloud region without the digits.
func (p *Provider) RegionLabel(_, cloudRegion string) string {
	return providers.RegionLabelOf("hz", labelDigits.ReplaceAllString(cloudRegion, ""))
}
