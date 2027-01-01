package closure

import (
	"strings"
	"testing"
)

// The platforms of an index are read by its digest; an image that is no index
// names none, and bytes of another digest are refused.
func TestPlatformsOfAnIndex(t *testing.T) {
	f := newFake(t)
	r := f.client("")
	both, _ := f.platforms("a/both", "both", "linux/amd64", "linux/arm64")
	if got, err := r.platforms(t.Context(), "a/both", both); err != nil || strings.Join(got, " ") != "linux/amd64 unknown/unknown linux/arm64 unknown/unknown" {
		t.Errorf("an index of two platforms with their attestations: %q %v", got, err)
	}
	one := f.image("a/one", "layer")
	if got, err := r.platforms(t.Context(), "a/one", one); err != nil || len(got) != 0 {
		t.Errorf("an image that is no index: %q %v", got, err)
	}
	f.locked(func() { f.tamper[both] = []byte(`{"manifests":[]}`) })
	if got, err := r.platforms(t.Context(), "a/both", both); err == nil {
		t.Errorf("bytes of another digest were read: %q", got)
	}
	if got, err := r.platforms(t.Context(), "a/gone", both); err == nil {
		t.Errorf("an image the registry does not hold was read: %q", got)
	}
}
