package wiperesume

import (
	"reflect"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

func TestParentZones(t *testing.T) {
	for _, c := range []struct {
		name string
		req  provisioner.Request
		want []string
	}{
		{"the parent domains, without an empty one", provisioner.Request{SovereignFQDN: "s.example.com", ParentDomains: []provisioner.ParentDomain{{Name: "a.example"}, {}, {Name: "b.example"}}}, []string{"a.example", "b.example"}},
		{"the domain above the name", provisioner.Request{SovereignFQDN: "s.example.com"}, []string{"example.com"}},
		{"no name", provisioner.Request{}, nil},
		{"no domain above", provisioner.Request{SovereignFQDN: "example"}, nil},
	} {
		if got := ParentZones(c.req); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
