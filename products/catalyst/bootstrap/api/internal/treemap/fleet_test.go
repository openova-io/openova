// fleet_test.go — pure-function coverage for the fleet-treemap value
// projection helpers (TBD-E14) and the Organization attribution of a row
// (#5613). The answer over HTTP is tested where the fleet is known, in
// internal/handler.
package treemap

import (
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

func TestFleetTreemapSizeValueAppsDefault(t *testing.T) {
	got := fleetTreemapSizeValue(Sovereign{}, "apps")
	if got != 1 {
		t.Fatalf("apps default floor = %v, want 1", got)
	}
}

func TestFleetTreemapSizeValueAgeRecent(t *testing.T) {
	now := time.Now().UTC()
	s := Sovereign{CreatedAt: now.Add(-5 * 24 * time.Hour).Format(time.RFC3339)}
	got := fleetTreemapSizeValue(s, "age")
	if got < 4 || got > 6 {
		t.Fatalf("age=%v days for 5d ago, want ~5", got)
	}
}

func TestFleetTreemapSizeValueAgeMissing(t *testing.T) {
	got := fleetTreemapSizeValue(Sovereign{CreatedAt: ""}, "age")
	if got != 1 {
		t.Fatalf("age missing → floor 1, got %v", got)
	}
}

func TestFleetTreemapColorValueHealthMap(t *testing.T) {
	now := time.Now().UTC()
	cases := []struct {
		health string
		want   *float64
	}{
		{"green", float64Ptr(100)},
		{"yellow", float64Ptr(50)},
		{"red", float64Ptr(0)},
		{"unknown", nil},
		{"", nil},
	}
	for _, c := range cases {
		got := fleetTreemapColorValue(Sovereign{Health: c.health}, "health", now)
		if (got == nil) != (c.want == nil) {
			t.Fatalf("health=%q got=%v want=%v", c.health, got, c.want)
		}
		if got != nil && *got != *c.want {
			t.Fatalf("health=%q got=%v want=%v", c.health, *got, *c.want)
		}
	}
}

func TestFleetTreemapColorValueAgeClamps(t *testing.T) {
	// 0 days → 0% (allow tolerance for elapsed wall-clock between
	// CreatedAt parse and now in case the format strips sub-seconds).
	now := time.Now().UTC()
	s := Sovereign{CreatedAt: now.Format(time.RFC3339)}
	got := fleetTreemapColorValue(s, "age", now)
	if got == nil || *got < 0 || *got > 1 {
		var v float64
		if got != nil {
			v = *got
		}
		t.Fatalf("age=0 want pct≈0, got=%v", v)
	}
	// AgeNormaliseDays * 10 days → clamped to 100%
	s.CreatedAt = now.Add(-time.Duration(AgeNormaliseDays*10) * 24 * time.Hour).Format(time.RFC3339)
	got = fleetTreemapColorValue(s, "age", now)
	if got == nil || *got != 100 {
		var v float64
		if got != nil {
			v = *got
		}
		t.Fatalf("very old Sov want pct=100, got=%v", v)
	}
}

func TestFleetTreemapDisplayName(t *testing.T) {
	if got := fleetTreemapDisplayName(Sovereign{ID: "abc", FQDN: "foo.example"}); got != "foo.example" {
		t.Fatalf("FQDN preferred, got %q", got)
	}
	if got := fleetTreemapDisplayName(Sovereign{ID: "abc"}); got != "abc" {
		t.Fatalf("ID fallback, got %q", got)
	}
}

func float64Ptr(v float64) *float64 { return &v }

// TestFleetTreemapAuthorizedAllowsCatalystOwner — regression test for
// TBD-E14b / #1766. Wave 30 mothership treemap watch caught a 401 for
// callers whose JWT had `realm_access.roles=[catalyst-owner]` and an
// empty `tier` claim — the previous handler had no role-based fallback
// when the Tier claim was empty (PIN-flow JWTs don't populate it).
// This test locks in the role-based path so the regression cannot
// recur.
func TestFleetTreemapAuthorizedAllowsCatalystOwner(t *testing.T) {
	cases := []struct {
		name   string
		claims *auth.Claims
		want   bool
	}{
		{
			name:   "nil claims (sovereign-mode passthrough)",
			claims: nil,
			want:   true,
		},
		{
			name:   "owner tier",
			claims: &auth.Claims{Tier: "owner"},
			want:   true,
		},
		{
			name:   "admin tier",
			claims: &auth.Claims{Tier: "admin"},
			want:   true,
		},
		{
			name: "catalyst-owner realm role only (PIN-flow JWT shape)",
			claims: &auth.Claims{
				RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-owner"}},
			},
			want: true,
		},
		{
			name: "catalyst-admin realm role only",
			claims: &auth.Claims{
				RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-admin"}},
			},
			want: true,
		},
		{
			name: "mothership-admin realm role only",
			claims: &auth.Claims{
				RealmAccess: auth.RealmAccess{Roles: []string{"mothership-admin"}},
			},
			want: true,
		},
		{
			name: "viewer tier + no privileged role → denied",
			claims: &auth.Claims{
				Tier:        "viewer",
				RealmAccess: auth.RealmAccess{Roles: []string{"openova-user"}},
			},
			want: false,
		},
		{
			name: "developer tier + no privileged role → denied",
			claims: &auth.Claims{
				Tier:        "developer",
				RealmAccess: auth.RealmAccess{Roles: []string{"openova-user"}},
			},
			want: false,
		},
		{
			name:   "empty claims (no tier, no roles) → denied",
			claims: &auth.Claims{},
			want:   false,
		},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			if got := fleetTreemapAuthorized(c.claims); got != c.want {
				t.Fatalf("fleetTreemapAuthorized(%+v) = %v, want %v", c.claims, got, c.want)
			}
		})
	}
}

// TestFleetTreemapLayersParam — pure-function coverage for the
// `layers`/`group_by` alias parsing that gates the #5613 org projection.
func TestFleetTreemapLayersParam(t *testing.T) {
	cases := []struct {
		name            string
		layers, groupBy string
		want            []string
	}{
		{"empty both", "", "", nil},
		{"layers only", "organization", "", []string{"organization"}},
		{"group_by alias", "", "organization", []string{"organization"}},
		{"layers wins over group_by", "organization", "sovereign", []string{"organization"}},
		{"multi-token trims", " organization , kind ", "", []string{"organization", "kind"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := fleetTreemapLayers(c.layers, c.groupBy)
			if len(got) != len(c.want) {
				t.Fatalf("got %+v want %+v", got, c.want)
			}
			for i := range got {
				if got[i] != c.want[i] {
					t.Fatalf("got %+v want %+v", got, c.want)
				}
			}
		})
	}
}

// TestFleetOrgItemsForSovereign_SeparatesCustomerFromPlatform — pure-
// function proof of the #5613 attribution math: a customer-Org row and
// an infra-namespace row (no Org label) must land in two DIFFERENT
// buckets — the real Org and the synthetic platformOrg sentinel — using
// the orgForRow resolver of fleet.go (not a re-implementation,
// not the billing path).
func TestFleetOrgItemsForSovereign_SeparatesCustomerFromPlatform(t *testing.T) {
	rows := []podRow{
		{namespace: "uatco", application: "wordpress", org: "uatco", cpuReq: 100, memReq: 256 << 20},
		{namespace: "kube-system", application: "coredns", org: "", cpuReq: 50, memReq: 64 << 20},
	}
	infra := infraNamespaceSet("")
	items := fleetOrgItemsForSovereign(rows, "t10.omani.works", infra)

	if len(items) < 2 {
		t.Fatalf("expected >=2 items (customer Org + Platform overhead), got %d: %+v", len(items), items)
	}
	byName := map[string]FleetItem{}
	for _, it := range items {
		byName[it.Name] = it
	}
	uatco, ok := byName["uatco"]
	if !ok {
		t.Fatalf("expected a 'uatco' customer Org item; got %+v", items)
	}
	if uatco.Count != 1 {
		t.Errorf("uatco count = %d, want 1 (only the wordpress pod)", uatco.Count)
	}
	platform, ok := byName["Platform overhead"]
	if !ok {
		t.Fatalf("expected a 'Platform overhead' item; got %+v", items)
	}
	if platform.Count != 1 {
		t.Errorf("platform overhead count = %d, want 1 (only the coredns pod)", platform.Count)
	}
}

// TestOrgForRow_KeysOnLabelNotName — the resolver keys on the
// `openova.io/organization` label carried on podRow.org and on the
// infra-namespace set, never on a name: a labelled namespace is its
// Organization, and an infra namespace, a Job-owned pod and an
// unlabelled namespace are platform overhead.
func TestOrgForRow_KeysOnLabelNotName(t *testing.T) {
	infra := infraNamespaceSet("")
	cases := []struct {
		name string
		row  podRow
		want string
	}{
		{"labelled org namespace", podRow{namespace: "acme", org: "acme", ownerKind: "Deployment"}, "acme"},
		{"infra namespace", podRow{namespace: "kube-system", org: "", ownerKind: "DaemonSet"}, platformOrg},
		{"job-owned in org namespace", podRow{namespace: "acme", org: "acme", ownerKind: "Job"}, platformOrg},
		{"unlabelled host pod", podRow{namespace: "some-host-ns", org: "", ownerKind: "Deployment"}, platformOrg},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := orgForRow(tc.row, infra); got != tc.want {
				t.Errorf("orgForRow(%s) = %q, want %q", tc.name, got, tc.want)
			}
		})
	}
}

// TestInfraNamespaceSet_EnvOverrideExtendsFloor — the value of
// SHOWBACK_INFRA_NAMESPACES adds to the built-in floor and never
// replaces it.
func TestInfraNamespaceSet_EnvOverrideExtendsFloor(t *testing.T) {
	set := infraNamespaceSet("my-infra, another-infra ")
	for _, ns := range []string{"kube-system", "flux-system", "my-infra", "another-infra"} {
		if _, ok := set[ns]; !ok {
			t.Errorf("infra set missing %q (floor + env override)", ns)
		}
	}
	if _, ok := set["acme"]; ok {
		t.Errorf("the namespace of an Organization must NOT be in the infra set")
	}
}
