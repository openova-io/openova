package store_test

import (
	"context"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/collector"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// layerKind is a registered kind of a given layer, standing in for a
// collector the main program registers.
type layerKind struct{ kind, layer string }

func (k layerKind) Kind() string          { return k.kind }
func (k layerKind) Layer() string         { return k.layer }
func (k layerKind) NeedsCredential() bool { return false }
func (k layerKind) Verify(context.Context, collector.Source, map[string]string) error {
	return nil
}
func (k layerKind) Run(context.Context)       {}
func (k layerKind) ClassOf(sku string) string { return "other" }

// A registered cloud kind the built-in table does not know: the table would
// answer platform, so a LayerOfKind that ignores the registry fails its row.
const registeredCloudKind = "zz-layer-cloud"

func init() {
	collector.Register(layerKind{registeredCloudKind, collector.LayerCloud})
}

// TestLayerOfKindAsksTheRegistryFirst: a registered kind's layer is its
// collector's Layer; a kind no collector serves falls back to the table the
// kinds had before the registry.
func TestLayerOfKindAsksTheRegistryFirst(t *testing.T) {
	cases := []struct{ kind, want string }{
		{registeredCloudKind, store.LayerCloud},           // registered, unknown to the table
		{store.SourceKindFile, store.LayerCloud},          // not registered here, table says cloud
		{store.SourceKindHuaweiProject, store.LayerCloud}, // not registered here, table says cloud
		{store.SourceKindOrg, store.LayerPlatform},        // the adapter's own
		{store.SourceKindNamespace, store.LayerPlatform},  // the adapter's own
		{store.SourceKindPlatform, store.LayerPlatform},   // the internal source
		{"acme-bill", store.LayerPlatform},                // served by nothing
	}
	for _, tc := range cases {
		if got := store.LayerOfKind(tc.kind); got != tc.want {
			t.Errorf("LayerOfKind(%q) = %q, want %q", tc.kind, got, tc.want)
		}
	}
}
