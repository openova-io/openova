package kinds

import (
	"maps"
	"strings"
	"testing"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

func inRegion(region string) *accessv1.AccessTarget {
	return &accessv1.AccessTarget{Spec: accessv1.AccessTargetSpec{Region: region}}
}

func TestOwnsAndElsewhere(t *testing.T) {
	r := Regions{Self: "a", Hosts: map[string]string{"a": "guacamole-a.s.example", "b": "guacamole-b.s.example"}}
	for _, c := range []struct {
		name, target, host string
		owns, other        bool
	}{
		{"a target of no region is served here", "", "", true, false},
		{"a target of this region is served here", "a", "", true, false},
		{"a target of the other region goes to its host", "b", "guacamole-b.s.example", false, true},
		{"a target of an unknown region has no host", "c", "", false, true},
	} {
		host, other := r.Elsewhere(inRegion(c.target))
		if Owns(inRegion(c.target), r.Self) != c.owns || host != c.host || other != c.other {
			t.Errorf("%s: owns %v, elsewhere (%q, %v); want %v, (%q, %v)", c.name, Owns(inRegion(c.target), r.Self), host, other, c.owns, c.host, c.other)
		}
	}
	if got := r.Own(); got != "guacamole-a.s.example" {
		t.Errorf("own host %q, want guacamole-a.s.example", got)
	}
	if got := (Regions{Self: "a"}).Own(); got != "" {
		t.Errorf("own host of a single region %q, want none", got)
	}
}

func TestParseHosts(t *testing.T) {
	// The bounds: a region id and a label of a host have 63 characters at most
	// (the bound of spec.region), a host 253.
	r63, l63, l64 := strings.Repeat("r", 63), strings.Repeat("a", 63), strings.Repeat("a", 64)
	h253 := l63 + "." + l63 + "." + l63 + "." + strings.Repeat("d", 61)
	for _, c := range []struct {
		in   string
		want map[string]string
	}{
		{"", map[string]string{}},
		{" ", map[string]string{}},
		{"a=guacamole-a.s.example", map[string]string{"a": "guacamole-a.s.example"}},
		{"a=guacamole-a.s.example, b=guacamole-b.s.example", map[string]string{"a": "guacamole-a.s.example", "b": "guacamole-b.s.example"}},
		{r63 + "=" + l63 + ".example", map[string]string{r63: l63 + ".example"}},
		{"a=" + h253, map[string]string{"a": h253}},
	} {
		got, err := ParseHosts(c.in)
		if err != nil || !maps.Equal(got, c.want) {
			t.Errorf("ParseHosts(%q) = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
	for _, in := range []string{"a", "a=", "=h.example", "A=h.example", "a=host", "a=h_x.example", "a=h.example,a=g.example", "a=h.example,", "a=-h.example",
		r63 + "r=h.example", "a=" + l64 + ".example", "a=" + h253 + "d"} {
		if got, err := ParseHosts(in); err == nil {
			t.Errorf("ParseHosts(%q) = %v, want an error", in, got)
		}
	}
}
