package orgdns

import (
	"slices"
	"testing"
)

func TestRecordSetNames(t *testing.T) {
	cases := []struct {
		name string
		org  Org
		want []string
	}{
		{
			name: "pool parent, subdomain set",
			org:  Org{Slug: "acme", ParentDomain: "omani.homes", Subdomain: "shop"},
			want: []string{"console.shop.omani.homes.", "*.shop.omani.homes.", "wordpress.shop.omani.homes.", "openclaw.shop.omani.homes.", "mail.shop.omani.homes.", "keycloak.shop.omani.homes."},
		},
		{
			name: "pool parent, subdomain defaults to slug",
			org:  Org{Slug: "acme", ParentDomain: "omani.homes."},
			want: []string{"console.acme.omani.homes.", "*.acme.omani.homes.", "wordpress.acme.omani.homes.", "openclaw.acme.omani.homes.", "mail.acme.omani.homes.", "keycloak.acme.omani.homes."},
		},
		{
			name: "internal Organization under the Sovereign FQDN",
			org:  Org{Slug: "ops", Kind: "Internal", SovereignRef: "HW1.omani.works"},
			want: []string{"console.ops.hw1.omani.works.", "*.ops.hw1.omani.works.", "wordpress.ops.hw1.omani.works.", "openclaw.ops.hw1.omani.works.", "mail.ops.hw1.omani.works.", "keycloak.ops.hw1.omani.works."},
		},
		{
			name: "customer Organization without a parent has none",
			org:  Org{Slug: "acme", Kind: "customer", SovereignRef: "hw1.omani.works"},
		},
		{
			name: "internal Organization of a two-label Sovereign has none",
			org:  Org{Slug: "ops", Kind: "internal", SovereignRef: "omani.works"},
		},
		{
			name: "no label has none",
			org:  Org{ParentDomain: "omani.homes"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RecordSetNames(tc.org); !slices.Equal(got, tc.want) {
				t.Fatalf("RecordSetNames(%+v) = %q, want %q", tc.org, got, tc.want)
			}
		})
	}
}

func TestParentZones(t *testing.T) {
	parent, zones := Parent(Org{Kind: "internal", SovereignRef: "hw1.omani.works"})
	if parent != "hw1.omani.works" || !slices.Equal(zones, []string{"hw1.omani.works", "omani.works"}) {
		t.Fatalf("Parent = %q %q", parent, zones)
	}
	parent, zones = Parent(Org{ParentDomain: "omani.homes", Kind: "internal", SovereignRef: "hw1.omani.works"})
	if parent != "omani.homes" || !slices.Equal(zones, []string{"omani.homes"}) {
		t.Fatalf("Parent = %q %q", parent, zones)
	}
}

// SOV-330: on a Sovereign whose Organization names are local, a customer
// Organization's names live in its pool zone and an internal one's in the
// Sovereign's own zone, never in the zone above it.
func TestLocalZone(t *testing.T) {
	for _, c := range []struct {
		name string
		org  Org
		want string
	}{
		{"customer, pool", Org{Slug: "acme", Kind: "customer", ParentDomain: "omani.homes", SovereignRef: "t1.omani.works"}, "omani.homes"},
		{"internal", Org{Slug: "t1-omani-works", Kind: "internal", SovereignRef: "T1.omani.works"}, "t1.omani.works"},
		{"customer, no pool", Org{Slug: "acme", Kind: "customer", SovereignRef: "t1.omani.works"}, ""},
		{"internal, sovereign of two labels", Org{Slug: "x", Kind: "internal", SovereignRef: "omani.works"}, ""},
	} {
		if got := LocalZone(c.org); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
