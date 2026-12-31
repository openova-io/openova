package wiperesume

import (
	"reflect"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

func TestOwnName(t *testing.T) {
	for _, c := range []struct {
		self, fqdn string
		want       bool
	}{
		{"s.example.com", "s.example.com", true},
		{" S.example.com ", "s.Example.com", true},
		{"s.example.com", "t.example.com", false},
		{"", "s.example.com", false},
		{"", "", false},
		{"s.example.com", "", false},
	} {
		if got := OwnName(c.self, c.fqdn); got != c.want {
			t.Errorf("OwnName(%q, %q) = %v", c.self, c.fqdn, got)
		}
	}
}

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
