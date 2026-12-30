package tenantpublic

import (
	"reflect"
	"testing"
)

func TestSpec(t *testing.T) {
	cases := []struct {
		name        string
		parent, sub string
		byo         bool
		own         string
		targets     []string
		want        map[string]any
	}{
		{
			name: "free subdomain under a parent zone", parent: " Omani.Homes ", sub: "acme",
			want: map[string]any{"parentDomain": "omani.homes", "subdomain": "acme"},
		},
		{
			name: "own domain with its targets", parent: "omani.homes", sub: "beta", byo: true, own: " Beta.Example ",
			targets: []string{"T07.omani.works", "omani.homes", "", " omani.homes "},
			want: map[string]any{"parentDomain": "omani.homes", "subdomain": "beta", "ownDomain": "beta.example",
				"ownDomainTargets": []any{"t07.omani.works", "omani.homes"}},
		},
		{
			name: "own domain without a parent zone or targets", byo: true, own: "beta.example",
			want: map[string]any{"ownDomain": "beta.example"},
		},
		{
			name: "a domain on a free-subdomain record is not an own domain", parent: "omani.homes", sub: "acme",
			own: "acme.example", targets: []string{"t07.omani.works"},
			want: map[string]any{"parentDomain": "omani.homes", "subdomain": "acme"},
		},
		{name: "nothing to carry", byo: true, targets: []string{"t07.omani.works"}},
	}
	for _, c := range cases {
		got := Spec(c.parent, c.sub, c.byo, c.own, c.targets)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: Spec = %#v, want %#v", c.name, got, c.want)
		}
	}
}

func TestTargets(t *testing.T) {
	type parent struct{ Name string }
	got := Targets("t07.omani.works", []parent{{"omani.homes"}, {"omani.rest"}}, func(p parent) string { return p.Name })
	if want := []string{"t07.omani.works", "omani.homes", "omani.rest"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Targets = %v, want %v", got, want)
	}
	if got := Targets[parent]("t07.omani.works", nil, nil); !reflect.DeepEqual(got, []string{"t07.omani.works"}) {
		t.Errorf("Targets of an empty pool = %v", got)
	}
}
