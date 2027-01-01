package huawei

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// A wipe that left nothing ends clean where the gateway of the firewall service
// refuses a call without a content type, as the stand-in of gateServe does.
func TestLastReading_AnEmptyAccountEndsClean(t *testing.T) {
	neutralizeEVSThrottle(t)
	asked := map[string]bool{}
	gateServe(t, gateAccount(t), func(_ http.ResponseWriter, r *http.Request) bool {
		asked[r.URL.Path] = true
		return false
	})
	out, err := New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: owA, SovereignFQDN: owFQDN, Creds: gateCreds(), ProtectedIDs: map[string]struct{}{owA[:8]: {}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !out.VerifiedZeroOrphans || out.NotEmpty || !slices.Contains(out.KindsRead, "web application firewalls") || !asked["/v1/proj/waf/policy"] {
		t.Errorf("verified %v, not empty %v, read %q, not read %q, errors %q; want a clean end", out.VerifiedZeroOrphans, out.NotEmpty, out.KindsRead, out.KindsNotRead, out.Errors)
	}
}

// An object of the deployment of any kind that only the last reading looks for
// is named and keeps the record open; the same kind of a neighbour does not.
// A service that the cloud does not publish holds nothing.
func TestLastReading_NamesWhatStandsOfEveryKind(t *testing.T) {
	for _, l := range []struct {
		kind, path, key, left string
		item                  func(name string) map[string]any
		optional              bool
		absent                string // how the report names the list that the cloud does not publish
	}{
		{"images", "/cloudimages", "images", "images", named, true, "images"},
		{"managed clusters", "/clusters", "items", "managed_clusters", func(n string) map[string]any { return map[string]any{"metadata": named(n)} }, true, "managed clusters"},
		{"databases", "/instances", "instances", "databases", named, true, "databases"},
		{"web application firewalls", "/premium-waf/instance", "items", "web_application_firewalls", func(n string) map[string]any { return map[string]any{"id": "id-" + n, "instancename": n} }, true, "web application firewalls"},
		{"web application firewalls", "/waf/policy", "items", "web_application_firewalls", named, true, "web application firewall policies"},
		{"address groups", "/elb/ipgroups", "ipgroups", "address_groups", named, false, ""},
		{otherVolumes, "/cloudvolumes/detail", "volumes", "volumes", func(n string) map[string]any {
			return map[string]any{"id": "id-" + n, "name": n, "status": "in-use", "attachments": []any{map[string]any{"server_id": "s"}}}
		}, false, ""},
	} {
		t.Run(l.kind+l.path, func(t *testing.T) {
			wipe := func(status int, body any) *providers.WipeResult {
				neutralizeEVSThrottle(t)
				gateServe(t, gateAccount(t), func(w http.ResponseWriter, r *http.Request) bool {
					if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, l.path) {
						return false
					}
					bdAnswer(w, status, body)
					return true
				})
				out, err := New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: owA, SovereignFQDN: owFQDN, Creds: gateCreds(), ProtectedIDs: map[string]struct{}{owA[:8]: {}}}, nil)
				if err != nil {
					t.Fatal(err)
				}
				return out
			}
			own := owPA + "-left"
			out := wipe(200, map[string]any{l.key: []any{l.item(owPB + "-theirs"), l.item(own)}})
			if out.VerifiedZeroOrphans || !out.NotEmpty || !slices.Equal(out.ResidualOrphans[l.left], []string{own}) || !slices.Contains(out.KindsRead, l.kind) {
				t.Errorf("verified %v, not empty %v, left %v, read %q; want %s named and the record open", out.VerifiedZeroOrphans, out.NotEmpty, out.ResidualOrphans, out.KindsRead, own)
			}
			out = wipe(200, map[string]any{l.key: []any{l.item(owPB + "-theirs")}})
			if !out.VerifiedZeroOrphans || out.NotEmpty || len(out.KindsNotRead) != 0 {
				t.Errorf("a neighbour's object alone: verified %v, left %v, not read %q, errors %q", out.VerifiedZeroOrphans, out.ResidualOrphans, out.KindsNotRead, out.Errors)
			}
			out = wipe(404, map[string]any{"error_code": "APIGW.0101", "error_msg": "the API does not exist or has not been published"})
			if out.VerifiedZeroOrphans != l.optional || slices.Contains(out.KindsNotRead, l.kind) == l.optional {
				t.Errorf("an unpublished list: verified %v, not read %q; want verified %v", out.VerifiedZeroOrphans, out.KindsNotRead, l.optional)
			}
			if want := map[bool][]string{true: {l.absent}}[l.optional]; !slices.Equal(out.KindsNotOffered, want) {
				t.Errorf("an unpublished list: not offered %q; want %q", out.KindsNotOffered, want)
			}
			out = wipe(404, map[string]any{"error_msg": "not found"})
			if out.VerifiedZeroOrphans || !slices.Contains(out.KindsNotRead, l.kind) {
				t.Errorf("another 404 is no answer of the list: verified %v, not read %q", out.VerifiedZeroOrphans, out.KindsNotRead)
			}
		})
	}
}

// A kind that the cloud says it does not offer is named apart: it was not read, and
// a wrong address of a list would answer alike.
func TestLastReading_NamesEveryKindNotOffered(t *testing.T) {
	neutralizeEVSThrottle(t)
	services := []string{"/autoscaling-api/", "/v3/users", "/cloudimages", "/clusters", "/v3/proj/instances", "/waf/", "/premium-waf/"}
	gateServe(t, gateAccount(t), func(w http.ResponseWriter, r *http.Request) bool {
		if !slices.ContainsFunc(services, func(s string) bool { return strings.Contains(r.URL.Path, s) }) {
			return false
		}
		bdAnswer(w, 404, map[string]any{"error_code": "APIGW.0101", "error_msg": "the API does not exist or has not been published"})
		return true
	})
	out, err := New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: owA, SovereignFQDN: owFQDN, Creds: gateCreds(), ProtectedIDs: map[string]struct{}{owA[:8]: {}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"scaling groups", "scaling configurations", "users", "images", "managed clusters", "databases", "web application firewalls"}
	if !slices.Equal(out.KindsNotOffered, want) || !out.VerifiedZeroOrphans || out.DisksLeft {
		t.Errorf("not offered %q, verified %v, disks left %v, errors %q; want %q and a clean end", out.KindsNotOffered, out.VerifiedZeroOrphans, out.DisksLeft, out.Errors, want)
	}
	for _, kind := range want {
		if slices.Contains(out.KindsRead, kind) || slices.Contains(out.KindsNotRead, kind) {
			t.Errorf("%s is among those read %q or not read %q", kind, out.KindsRead, out.KindsNotRead)
		}
	}
}

// A protected host name of the firewall is a domain and carries no mark of the
// deployment: the policy that it uses says whose it is.
func TestLastReading_NamesAHostNameOfAnOwnPolicy(t *testing.T) {
	neutralizeEVSThrottle(t)
	lists := map[string][]any{
		"/waf/policy": {named(owPA + "-region-a-waf-shop-policy"), named(owPB + "-region-a-waf-shop-policy")},
		"/premium-waf/host": {
			map[string]any{"id": "h1", "hostname": "shop.example.com", "policyid": "id-" + owPA + "-region-a-waf-shop-policy"},
			map[string]any{"id": "h2", "hostname": "theirs.example.com", "policyid": "id-" + owPB + "-region-a-waf-shop-policy"},
			map[string]any{"id": "h3", "hostname": "bare.example.com"},
		},
	}
	gateServe(t, gateAccount(t), func(w http.ResponseWriter, r *http.Request) bool {
		for end, items := range lists {
			if strings.HasSuffix(r.URL.Path, end) {
				bdAnswer(w, 200, map[string]any{"items": items, "total": len(items)})
				return true
			}
		}
		return false
	})
	out, err := New().Wipe(context.Background(), providers.WipeSpec{DeploymentID: owA, SovereignFQDN: owFQDN, Creds: gateCreds(), ProtectedIDs: map[string]struct{}{owA[:8]: {}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{owPA + "-region-a-waf-shop-policy", "shop.example.com"}
	if got := out.ResidualOrphans["web_application_firewalls"]; out.VerifiedZeroOrphans || !out.NotEmpty || !slices.Equal(got, want) {
		t.Errorf("verified %v, left %q; want %q and the record open", out.VerifiedZeroOrphans, got, want)
	}
}

func named(name string) map[string]any { return map[string]any{"id": "id-" + name, "name": name} }
