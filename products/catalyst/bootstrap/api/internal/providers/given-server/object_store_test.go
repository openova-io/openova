package givenserver

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// noStore are the five fields as an owner leaves them who names no store.
var noStore = map[string]string{fieldEndpoint: "", fieldRegion: "", fieldBucket: "", fieldAccessKey: "", fieldSecretKey: ""}

// TestAPackWithoutAStoreInsideStillAsks: the word of the profile decides, not
// the name of the pack. Without it none of the five values may be missing.
func TestAPackWithoutAStoreInsideStillAsks(t *testing.T) {
	inside := packProfile(t)
	if !inside.Spec.ObjectStorage.Inside {
		t.Fatal("the pack does not say that its object store is inside")
	}
	outside := *inside
	outside.Spec.ObjectStorage.Inside = false
	raw := owner(t)
	maps.Copy(raw, noStore)
	normalize := func(p *cloudprofile.Profile) error {
		return New().Normalize(&providers.ProvisionSpec{Regions: []providers.RegionSpec{{}}, Creds: providers.ProviderCreds{Raw: raw}}, p)
	}
	if err := normalize(&outside); fieldOf(err) != "credentials."+fieldEndpoint {
		t.Errorf("a pack that needs a store outside: %v", err)
	}
	must(t, normalize(inside))
}

// TestTheServerIsNoSecondPlace: every writing of the server's own address is
// refused on the field, and every other machine is taken.
func TestTheServerIsNoSecondPlace(t *testing.T) {
	const direct, routed = "203.0.113.7", "192.0.2.10"
	for endpoint, want := range map[string]struct{ direct, routed bool }{
		"https://203.0.113.7":                   {true, true},
		"https://203.0.113.7:443":               {true, true},
		"https://203.0.113.7:9000":              {true, false}, // another machine behind the same router
		"https://192.0.2.10":                    {false, true},
		"https://192.0.2.10:9000":               {false, true},
		"https://127.0.0.1:9000":                {true, true},
		"https://0.0.0.0":                       {true, true},
		"https://localhost":                     {true, true},
		"https://LocalHost.:9000":               {true, true},
		"https://10.42.0.9":                     {true, true}, // a Pod
		"https://10.96.0.9":                     {true, true}, // a Service
		"https://sov.example.test":              {true, true},
		"https://S3.Sov.Example.Test.":          {true, true},
		"https://seaweedfs-s3.seaweedfs.svc":    {true, true},
		"https://s3.store.svc.cluster.local:83": {true, true},
		"https://2130706433":                    {true, true}, // 127.0.0.1 in another writing
		"https://127.1":                         {true, true},
		"https://0x7f.0x1":                      {true, true},
		"https://0x":                            {true, true},
		"https://.":                             {true, true},
		"https://a..example.test":               {true, true},
		"https://192.0.2.11":                    {false, false},
		"https://s3.example.test:9000":          {false, false},
		"https://othersov.example.test":         {false, false},
		"https://mysvc":                         {false, false},
	} {
		for node, refused := range map[string]bool{direct: want.direct, routed: want.routed} {
			raw := owner(t)
			raw[fieldEndpoint], raw[fieldNodeIP] = endpoint, node
			err := New().Normalize(&providers.ProvisionSpec{SovereignFQDN: "sov.example.test", Regions: []providers.RegionSpec{{}}, Creds: providers.ProviderCreds{Raw: raw}}, packProfile(t))
			if refused && fieldOf(err) != "credentials."+fieldEndpoint || !refused && err != nil {
				t.Errorf("%s on the server %s: %v, refused is %t", endpoint, node, err, refused)
			}
		}
	}
}

// TestTheNameOfTheStoreIsLookedUp: a name that leads to the server ends the
// installation before the server is reached; a name nobody here knows does not.
func TestTheNameOfTheStoreIsLookedUp(t *testing.T) {
	for name, c := range map[string]struct {
		found   []string
		err     error
		refused bool
	}{
		"the server":                  {[]string{"198.51.100.1", "127.0.0.1"}, nil, true},
		"another machine":             {[]string{"198.51.100.1"}, nil, false},
		"a name that nobody has here": {nil, errors.New("no such host"), false},
	} {
		t.Run(name, func(t *testing.T) {
			m, r := newStandIn(t), newRegistry(t, "amd64", false)
			p, asked := adapter(t, r), ""
			p.lookup = func(ctx context.Context, _, host string) ([]netip.Addr, error) {
				if until, ok := ctx.Deadline(); !ok || time.Until(until) > 10*time.Second {
					t.Error("the look-up has no end")
				}
				asked = host
				var out []netip.Addr
				for _, a := range c.found {
					out = append(out, netip.MustParseAddr(a))
				}
				return out, c.err
			}
			spec := m.spec()
			maps.Copy(spec.Creds.Raw, map[string]string{fieldEndpoint: "https://s3.example.test", fieldRegion: "r", fieldBucket: "b", fieldAccessKey: "a", fieldSecretKey: "s"})
			_, err := p.Preflight(context.Background(), providers.PreflightInput{Spec: spec})
			if asked != "s3.example.test" {
				t.Errorf("looked up %q", asked)
			}
			if c.refused {
				if fieldOf(err) != "credentials."+fieldEndpoint || !strings.Contains(err.Error(), "the server itself") || m.commands() != nil {
					t.Errorf("Preflight = %v, and the server ran %v", err, m.commands())
				}
				return
			}
			must(t, err)
		})
	}
}
