package kubeconfigroute

import (
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

func TestOwnRegion(t *testing.T) {
	req := &provisioner.Request{Region: "one", Regions: []provisioner.RegionSpec{
		{CloudRegion: "one", Code: "a"}, {CloudRegion: "two", Code: "b"},
	}}
	for region, want := range map[string]bool{
		"one": true, "two": true, "a": true, "b": true,
		"one-0": true, "two-1": true, "b-1": true,
		"two-2": false, "two-": false, "two-01": false, "two-1-1": false,
		"three": false, "": false, "TWO": false,
		"two/x": false, "../two": false, "two.yaml": false, "*": false, "two\n": false,
	} {
		if got := OwnRegion(req, region); got != want {
			t.Errorf("OwnRegion(%q) = %v, want %v", region, got, want)
		}
	}
}
