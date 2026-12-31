package provisioner

import (
	"slices"
	"testing"
)

func TestRecordedParentZones(t *testing.T) {
	for name, c := range map[string]struct {
		req  Request
		want []string
	}{
		"the named zones":         {Request{SovereignFQDN: "t1.example.test", ParentDomains: []ParentDomain{{Name: "a.test"}, {}, {Name: "b.test"}}}, []string{"a.test", "b.test"}},
		"none named, the zone up": {Request{SovereignFQDN: "t1.example.test"}, []string{"example.test"}},
		"no name at all":          {Request{}, nil},
	} {
		if got := RecordedParentZones(&c.req); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}
