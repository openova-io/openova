package cloudprofile

import (
	"path/filepath"
	"slices"
	"testing"
)

// TestNodeRegionLabelsOfRepositoryPacks reads the packs of this repository:
// the hetzner profile names the two labels its cloud sets with a node's
// region; huawei and local name none. A second call returns the cached list.
func TestNodeRegionLabelsOfRepositoryPacks(t *testing.T) {
	dir := providersDir()
	want := []string{"instance.hetzner.cloud/location", "csi.hetzner.cloud/location"}
	if got := NodeRegionLabels(dir); !slices.Equal(got, want) {
		t.Fatalf("NodeRegionLabels(%s) = %v, want %v", dir, got, want)
	}
	if _, ok := nodeRegionLabels.Load(dir); !ok {
		t.Fatalf("NodeRegionLabels(%s) did not cache the list", dir)
	}
	if got := NodeRegionLabels(dir); !slices.Equal(got, want) {
		t.Fatalf("second NodeRegionLabels(%s) = %v, want %v", dir, got, want)
	}
}

// TestNodeRegionLabelsUnreadableDir: a dir without packs names no label.
func TestNodeRegionLabelsUnreadableDir(t *testing.T) {
	if got := NodeRegionLabels(filepath.Join(t.TempDir(), "absent")); got != nil {
		t.Fatalf("NodeRegionLabels(absent dir) = %v, want nil", got)
	}
}

// TestNodeRegionLabelsReadsTheCache: a dir already read is not read again;
// its cached list is returned as it stands.
func TestNodeRegionLabelsReadsTheCache(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cached")
	nodeRegionLabels.Store(dir, []string{"cached/region"})
	if got := NodeRegionLabels(dir); !slices.Equal(got, []string{"cached/region"}) {
		t.Fatalf("NodeRegionLabels(cached dir) = %v, want the cached list", got)
	}
}

// TestNodeRegionLabelsInPackNameOrder: the labels follow the pack names, not
// the order of the map, whatever order Go iterates it in.
func TestNodeRegionLabelsInPackNameOrder(t *testing.T) {
	profile := func(labels ...string) *Profile {
		p := &Profile{}
		p.Spec.Compute.NodeRegionLabels = labels
		return p
	}
	profiles := map[string]*Profile{
		"delta":   profile("d/region"),
		"alpha":   profile("a/region", "a/location"),
		"echo":    profile(),
		"charlie": profile("c/region"),
		"bravo":   profile("b/region"),
	}
	want := []string{"a/region", "a/location", "b/region", "c/region", "d/region"}
	for range 50 {
		if got := nodeRegionLabelsOf(profiles); !slices.Equal(got, want) {
			t.Fatalf("nodeRegionLabelsOf = %v, want %v", got, want)
		}
	}
}
