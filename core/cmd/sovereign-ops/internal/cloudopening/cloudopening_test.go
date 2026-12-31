package cloudopening

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const repo = "../../../../.."

// region is one region of a pack: what its first boot writes into
// sovereign-variables, and what its hold must and must not leave open.
type region struct {
	vars map[string]string
	// former names the keys a region first booted by an older release holds
	// under another name; its variables are written at first boot only.
	former map[string]string
	// open and shut are "host:port"; a host is a name or an address.
	open, shut []string
}

// The metadata address, which the disk driver of two packs reads, and hosts no
// region's opening may admit: a tether of the parent and the package hosts.
const metadata = "169.254.169.254:80"

var never = []string{"github.com:443", "ghcr.io:443", "parent.example.net:443", "203.0.113.9:443"}

// packs holds one representative region of every provider pack. The values are
// what the pack's module writes (main.tf: object_storage_endpoint,
// object_storage_region; provider-substitutes.yaml.tftpl).
var packs = map[string]region{
	"aws": {
		vars: map[string]string{
			"SOVEREIGN_REGION_KEY": "eu-west-1", "PROVIDER_API_CIDRS_YAML": "[]",
			"OBJECT_STORAGE_REGION": "eu-west-1", "OBJECT_STORAGE_ENDPOINT": "https://s3.eu-west-1.amazonaws.com",
		},
		open: []string{
			"ec2.eu-west-1.amazonaws.com:443", "elasticloadbalancing.eu-west-1.amazonaws.com:443", "sts.eu-west-1.amazonaws.com:443",
			"iam.amazonaws.com:443", "s3.eu-west-1.amazonaws.com:443", "a-bucket.s3.eu-west-1.amazonaws.com:443", metadata,
		},
		// Another region, the names of machines and balancers anybody rents
		// there, and the same hosts on another port.
		shut: []string{
			"ec2.us-east-1.amazonaws.com:443", "s3.us-east-1.amazonaws.com:443", "a-host.eu-west-1.compute.amazonaws.com:443",
			"a-balancer.elb.eu-west-1.amazonaws.com:443", "ec2.eu-west-1.amazonaws.com:80", "169.254.169.254:443",
		},
	},
	// No cloud: the one machine asks no API. The region below has an object
	// store outside the machine for its backups, which its owner named; the
	// hold leaves that store open and nothing else. Without one the endpoint
	// is the store inside the cluster, as for local.
	"given-server": {
		vars: map[string]string{
			"SOVEREIGN_REGION_KEY": "site-1", "PROVIDER_API_CIDRS_YAML": "[]",
			"OBJECT_STORAGE_REGION": "store-region", "OBJECT_STORAGE_ENDPOINT": "https://store.example.test",
		},
		open: []string{"store.example.test:443", "a-bucket.store.example.test:443"},
		shut: []string{"store.example.test:80", "other.example.test:443", metadata},
	},
	"hetzner": {
		vars: map[string]string{
			"SOVEREIGN_REGION_KEY": "fsn1", "PROVIDER_API_CIDRS_YAML": "[]",
			"OBJECT_STORAGE_REGION": "fsn1", "OBJECT_STORAGE_ENDPOINT": "https://fsn1.your-objectstorage.com",
		},
		open: []string{"api.hetzner.cloud:443", "fsn1.your-objectstorage.com:443", "a-bucket.fsn1.your-objectstorage.com:443", metadata},
		shut: []string{"nbg1.your-objectstorage.com:443", "console.hetzner.cloud:443", "api.hetzner.cloud:80"},
	},
	"huawei": {
		vars: map[string]string{
			"SOVEREIGN_REGION_KEY": "region-b", "PROVIDER_API_CIDRS_YAML": `["198.51.100.0/24"]`,
			"OBJECT_STORAGE_REGION": "region-b", "OBJECT_STORAGE_ENDPOINT": "https://obs.region-b.cloud.example.test",
			"CLOUD_API_DOMAIN": "cloud.example.test", "CLOUD_AUTH_URL": "https://identity.example.test/v3",
		},
		former: map[string]string{"CLOUD_API_DOMAIN": "HUAWEI_CLOUD_DOMAIN", "CLOUD_AUTH_URL": "HUAWEI_AUTH_URL"},
		open: []string{
			"evs.region-b.cloud.example.test:443", "ecs.region-b.cloud.example.test:443", "identity.example.test:443",
			"obs.region-b.cloud.example.test:443", "a-bucket.obs.region-b.cloud.example.test:443", "198.51.100.7:443",
		},
		shut: []string{"evs.region-c.cloud.example.test:443", "198.51.101.7:443", metadata},
	},
	"local": {
		vars: map[string]string{
			"SOVEREIGN_REGION_KEY": "local", "PROVIDER_API_CIDRS_YAML": "[]",
			"OBJECT_STORAGE_REGION": "us-east-1", "OBJECT_STORAGE_ENDPOINT": "http://seaweedfs-s3.seaweedfs.svc.cluster.local:8333",
		},
		shut: []string{metadata},
	},
}

// packConstants reads provider-variables of a pack from the kit, substituted
// with the region's own variables as Flux does: ${KEY}, or ${KEY:=${FORMER}},
// which takes the second key where the first is absent or empty.
func packConstants(t *testing.T, pack string, vars map[string]string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repo, "clusters", "_template", "providers", pack, "variables", "provider-variables.yaml")) //nolint:gosec // G304: a file of the kit
	if err != nil {
		t.Fatal(err)
	}
	ref := regexp.MustCompile(`\$\{([A-Z_]+)(?::=\$\{([A-Z_]+)\})?\}`)
	text := ref.ReplaceAllStringFunc(string(raw), func(s string) string {
		m := ref.FindStringSubmatch(s)
		return cmp.Or(vars[m[1]], vars[m[2]])
	})
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal([]byte(text), &cm); err != nil {
		t.Fatalf("%s: %v", pack, err)
	}
	return cm.Data
}

func merged(a, b map[string]string) map[string]string {
	out := maps.Clone(a)
	maps.Copy(out, b)
	return out
}

// admits judges an opening as Cilium does: "*" of a matchPattern stands for
// characters of one label, "**." in front for one label or several; a rule
// without ports admits every port.
func admits(t *testing.T, opening, target string) bool {
	t.Helper()
	var rules []rule
	if err := yaml.UnmarshalStrict([]byte(opening), &rules); err != nil {
		t.Fatalf("the opening is no list of egress rules: %v\n%s", err, opening)
	}
	host, p, _ := strings.Cut(target, ":")
	for _, r := range rules {
		if len(r.ToPorts) > 0 && !slices.ContainsFunc(r.ToPorts, func(x ports) bool { return slices.Contains(x.Ports, port{p, "TCP"}) }) {
			continue
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			for _, c := range r.ToCIDR {
				if netip.MustParsePrefix(c).Contains(ip) {
					return true
				}
			}
			continue
		}
		for _, f := range r.ToFQDNs {
			several, rest := "", f.MatchPattern
			if r, ok := strings.CutPrefix(rest, "**."); ok {
				several, rest = `([-a-z0-9_]+\.)+`, r
			}
			re := several + strings.ReplaceAll(regexp.QuoteMeta(rest), `\*`, `[-a-z0-9_]*`)
			if f.MatchName == host || (f.MatchPattern != "" && regexp.MustCompile("^"+re+"$").MatchString(host)) {
				return true
			}
		}
	}
	return false
}

// Every provider pack of the repository supplies its own cloud's opening:
// its API and object storage are open, and nothing else.
func TestEveryPackSuppliesItsOpening(t *testing.T) {
	dirs, err := os.ReadDir(filepath.Join(repo, "infra", "providers"))
	if err != nil {
		t.Fatal(err)
	}
	var known []string
	for _, d := range dirs {
		if d.IsDir() && !strings.HasPrefix(d.Name(), "_") {
			known = append(known, d.Name())
		}
	}
	if want := slices.Sorted(maps.Keys(packs)); !slices.Equal(known, want) {
		t.Fatalf("the packs are %v; this test knows a region of %v: add what the hold of the new pack must leave open", known, want)
	}
	for _, pack := range known {
		r := packs[pack]
		constants := packConstants(t, pack, r.vars)
		if constants[keyEndpoints] == "" {
			t.Errorf("pack %s supplies no opening to its cloud: its provider-variables.yaml writes no %s", pack, keyEndpoints)
			continue
		}
		opening, err := Opening(merged(constants, r.vars))
		if err != nil {
			t.Errorf("pack %s: %v", pack, err)
			continue
		}
		for _, h := range r.open {
			if !admits(t, opening, h) {
				t.Errorf("pack %s: the hold closes %s\n%s", pack, h, opening)
			}
		}
		for _, h := range append(slices.Clone(r.shut), never...) {
			if admits(t, opening, h) {
				t.Errorf("pack %s: the hold opens %s\n%s", pack, h, opening)
			}
		}
		// A rule by name works only when the lookups pass the DNS proxy, and
		// that rule is there only when a name is.
		if strings.Contains(opening, "toFQDNs") != strings.Contains(opening, `"dns":[{"matchPattern":"*"}]`) {
			t.Errorf("pack %s: rules by name and the DNS rule do not go together\n%s", pack, opening)
		}
		// A region that still holds the former names has the same opening.
		if len(r.former) > 0 {
			old := maps.Clone(r.vars)
			for key, former := range r.former {
				old[former] = old[key]
				delete(old, key)
			}
			if got, err := Opening(merged(packConstants(t, pack, old), old)); err != nil || got != opening {
				t.Errorf("pack %s: a region with the former names of its variables opens %q (%v), want\n%s", pack, got, err, opening)
			}
		}
		// Without what the pack writes, and with no range, the region is refused.
		bare := merged(r.vars, map[string]string{"PROVIDER_API_CIDRS_YAML": "[]"})
		if _, err := Opening(bare); err == nil || !strings.Contains(err.Error(), "name no cloud API") {
			t.Errorf("pack %s: a region whose pack supplies nothing is not refused: %v", pack, err)
		}
	}
	if o, err := Opening(merged(packConstants(t, "local", nil), packs["local"].vars)); err != nil || o != "" {
		t.Errorf("a pack without a cloud API opens %q (%v), want nothing", o, err)
	}
}

// fakeKubectl serves the ConfigMaps of each region, by kubeconfig.
func fakeKubectl(regions map[string]map[string]map[string]string) func(context.Context, string, []byte, ...string) ([]byte, error) {
	return func(_ context.Context, kubeconfig string, _ []byte, args ...string) ([]byte, error) {
		cms, ok := regions[strings.TrimSuffix(filepath.Base(kubeconfig), ".yaml")]
		if !ok {
			return nil, errors.New("connection refused")
		}
		if slices.Equal(args[:2], []string{"get", "clusterissuers.cert-manager.io"}) {
			ci, ok := cms["issuer "+args[2]]
			if !ok {
				return nil, nil
			}
			return json.Marshal(map[string]any{"spec": map[string]any{"acme": ci}})
		}
		if want := []string{"-n", "flux-system", "get", "configmap"}; !slices.Equal(args[:4], want) {
			return nil, errors.New("unexpected call")
		}
		data, ok := cms[args[4]]
		if !ok {
			return nil, nil
		}
		return json.Marshal(map[string]any{"data": data})
	}
}

func kubeconfig(t *testing.T, dir, region, server string) {
	t.Helper()
	text := "clusters:\n- name: x\n  cluster: {server: \"" + server + "\"}\nusers:\n- name: x\n  user: {token: never-shown}\n"
	if err := os.WriteFile(filepath.Join(dir, region+".yaml"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Beside its cloud a region keeps its certificate authority and its mail
// server, and the first region the API server of the second. The evidence names
// each of them with its port, and nothing else of the kubeconfig.
func TestWhatARegionNeedsStaysOpenAndIsNamed(t *testing.T) {
	const acme, api = "https://acme.authority.example/directory", "https://198.51.100.200:6443"
	base := merged(packConstants(t, "hetzner", packs["hetzner"].vars), packs["hetzner"].vars)
	for _, c := range []struct {
		name       string
		vars       map[string]string
		server     string
		open, shut []string
	}{
		{"own mail server", map[string]string{keyIssuer: "le", keyFQDN: "sov.example.test"}, api,
			[]string{"acme.authority.example:443", "mail.sov.example.test:587"}, []string{"sov.example.test:443", "x.authority.example:443"}},
		{"relay", map[string]string{keyMail: "relay", keyRelayHost: "relay.example.org.", keyRelayPort: "2525", keyFQDN: "sov.example.test"}, api,
			[]string{"relay.example.org:2525"}, []string{"mail.sov.example.test:587", "acme.authority.example:443"}},
		{"the parent's mail", map[string]string{keyMail: "parent", keyFQDN: "sov.example.test"}, api, nil, []string{"mail.sov.example.test:587"}},
		{"issuer inside the cluster", map[string]string{keyIssuer: "own"}, api, nil, []string{"acme.authority.example:443"}},
		{"issuer that is absent", map[string]string{keyIssuer: "gone"}, api, nil, []string{"acme.authority.example:443"}},
		{"bucket, API server by name", map[string]string{"OBJECT_STORAGE_BUCKET": "a-bucket"}, "https://api.second.example.test:6443", []string{"api.second.example.test:6443"}, nil},
	} {
		secondaries := t.TempDir()
		kubeconfig(t, secondaries, "second", c.server)
		vars := merged(base, c.vars)
		cms := map[string]map[string]string{"sovereign-variables": vars, "issuer le": {"server": acme}, "issuer own": {"server": "https://ca.pki.svc.cluster.local/acme"}}
		cfg := config{out: filepath.Join(t.TempDir(), "out"), secondaries: secondaries, namespace: "flux-system", names: []string{"sovereign-variables"}}
		evidence, err := run(context.Background(), cfg, fakeKubectl(map[string]map[string]map[string]string{".": cms, "second": cms}))
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if strings.Contains(strings.Join(evidence, "\n"), "never-shown") {
			t.Errorf("%s: the evidence shows a credential", c.name)
		}
		apiHost := strings.TrimPrefix(c.server, "https://")
		for i, region := range []string{"primary", "second"} {
			b, err := os.ReadFile(filepath.Join(cfg.out, region+".yaml")) //nolint:gosec // G304: a file of this test's temporary folder
			if err != nil {
				t.Fatal(err)
			}
			for _, h := range append(slices.Clone(c.open), packs["hetzner"].open...) {
				if h == "api.second.example.test:6443" && i == 1 {
					continue
				}
				if !admits(t, string(b), h) {
					t.Errorf("%s: region %s closes %s\n%s", c.name, region, h, b)
				}
			}
			for _, h := range append(slices.Clone(c.shut), never...) {
				if admits(t, string(b), h) {
					t.Errorf("%s: region %s opens %s\n%s", c.name, region, h, b)
				}
			}
			for _, h := range c.open {
				if host, p, _ := strings.Cut(h, ":"); i == 0 && !strings.Contains(evidence[0], host+":"+p) {
					t.Errorf("%s: the evidence does not name %s: %s", c.name, h, evidence[0])
				}
			}
			// Only the region the step runs in calls the other API server.
			if got := admits(t, string(b), apiHost); got != (i == 0) {
				t.Errorf("%s: region %s opens the second region's API server: %v", c.name, region, got)
			}
			if c.vars["OBJECT_STORAGE_BUCKET"] != "" && !strings.Contains(string(b), `{"matchName":"a-bucket.fsn1.your-objectstorage.com"}`) {
				t.Errorf("%s: the bucket is not opened by its own name\n%s", c.name, b)
			}
		}
	}
}

// What a region needs and cannot be read fails the whole by its name.
func TestANeedThatCannotBeReadIsNamed(t *testing.T) {
	base := merged(packConstants(t, "hetzner", packs["hetzner"].vars), packs["hetzner"].vars)
	for _, c := range []struct{ server, relay, port, want string }{
		{"", "", "", "the API server of region second"},
		{"https://198.51.100.200:6443", "no host", "587", "its mail server"},
		{"https://198.51.100.200:6443", "relay.example.org", "none", "its mail server"},
	} {
		secondaries := t.TempDir()
		kubeconfig(t, secondaries, "second", c.server)
		cms := map[string]map[string]string{"sovereign-variables": merged(base, map[string]string{keyMail: "relay", keyRelayHost: c.relay, keyRelayPort: c.port})}
		cfg := config{out: filepath.Join(t.TempDir(), "out"), secondaries: secondaries, namespace: "flux-system", names: []string{"sovereign-variables"}}
		_, err := run(context.Background(), cfg, fakeKubectl(map[string]map[string]map[string]string{".": cms, "second": cms}))
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "never-shown") {
			t.Errorf("%+v: %v", c, err)
		}
	}
}

// A Sovereign with one region on each of two clouds: each region's file holds
// its own cloud's opening and not the other's.
func TestEachRegionItsOwnCloud(t *testing.T) {
	secondaries := t.TempDir()
	kubeconfig(t, secondaries, "second", "https://198.51.100.200:6443")
	of := func(pack string) map[string]map[string]string {
		return map[string]map[string]string{"provider-variables": packConstants(t, pack, packs[pack].vars), "sovereign-variables": packs[pack].vars}
	}
	for _, pair := range [][2]string{{"aws", "huawei"}, {"huawei", "aws"}, {"hetzner", "huawei"}, {"huawei", "hetzner"}} {
		// filepath.Base("") is ".": the region the step runs in.
		regions := map[string]map[string]map[string]string{".": of(pair[0]), "second": of(pair[1])}
		c := config{out: filepath.Join(t.TempDir(), "cloud-opening"), secondaries: secondaries, namespace: "flux-system", names: []string{"provider-variables", "sovereign-variables"}}
		if _, err := run(context.Background(), c, fakeKubectl(regions)); err != nil {
			t.Fatalf("%v: %v", pair, err)
		}
		for i, file := range []string{"primary", "second"} {
			b, err := os.ReadFile(filepath.Join(c.out, file+".yaml")) //nolint:gosec // G304: a file of this test's temporary folder
			if err != nil {
				t.Fatal(err)
			}
			for _, h := range packs[pair[i]].open {
				if !admits(t, string(b), h) {
					t.Errorf("%v: region %s closes its own cloud's %s\n%s", pair, file, h, b)
				}
			}
			for _, h := range packs[pair[1-i]].open {
				if !slices.Contains(packs[pair[i]].open, h) && admits(t, string(b), h) {
					t.Errorf("%v: region %s opens the other cloud's %s\n%s", pair, file, h, b)
				}
			}
		}
	}
}

// A region without a cloud API, or one that cannot be read, fails the whole by
// its name, and nothing is written.
func TestARegionWithoutAnOpeningIsNamed(t *testing.T) {
	secondaries := t.TempDir()
	for _, n := range []string{"second", "third"} {
		kubeconfig(t, secondaries, n, "https://198.51.100.200:6443")
	}
	good := map[string]map[string]string{"sovereign-variables": packs["huawei"].vars}
	none := map[string]map[string]string{"sovereign-variables": {"SOVEREIGN_REGION_KEY": "eu-x", "PROVIDER_API_CIDRS_YAML": "[]", keyEndpoints: ""}}
	c := config{out: filepath.Join(t.TempDir(), "out"), secondaries: secondaries, namespace: "flux-system", names: []string{"provider-variables", "sovereign-variables"}}
	_, err := run(context.Background(), c, fakeKubectl(map[string]map[string]map[string]string{".": good, "second": none}))
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"region second (eu-x): its variables name no cloud API", "region third: its variables cannot be read: connection refused"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not say %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "primary") {
		t.Errorf("the good region is named: %v", err)
	}
	if _, err := os.Stat(c.out); !os.IsNotExist(err) {
		t.Errorf("an opening was written although a region failed: %v", err)
	}
}

// What is no opening is refused, never rendered: a name with an empty label is
// what an absent region variable leaves behind.
func TestOpeningRefuses(t *testing.T) {
	for _, c := range []struct{ key, value, want string }{
		{keyRanges, `["198.51.100.0"]`, "is no address range"},
		{keyRanges, `["0.0.0.0/0"]`, "wider than /8"},
		{keyRanges, `198.51.100.0/24`, "is no list"},
		{keyEndpoints, `["https://*..amazonaws.com"]`, "names no host"},
		{keyEndpoints, `["https://*.com"]`, "names no host"},
		{keyEndpoints, `["https://*"]`, "names no host"},
		{keyEndpoints, `["https://a.*.example.test"]`, "names no host"},
		{keyEndpoints, `[""]`, "is no http or https address"},
		{keyEndpoints, `["api.example.test"]`, "is no http or https address"},
		{keyEndpoints, `["https://api.example.test:99999"]`, "names no port"},
		{keyStorage, "obs.example.test", "is no http or https address"},
		{keyStorage, "", "is no http or https address"},
	} {
		vars := map[string]string{keyRanges: `["198.51.100.0/24"]`, keyEndpoints: "[]", keyStorage: "https://obs.example.test"}
		vars[c.key] = c.value
		if o, err := Opening(vars); err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), c.key) {
			t.Errorf("%s=%s: %v, want an error with %q\n%s", c.key, c.value, err, c.want, o)
		}
	}
}

func TestMainUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"--out", ""}, {"--out", "x", "y"}, {"--no-such"}} {
		if _, err := Main(context.Background(), args, &strings.Builder{}); err == nil || err.Error() != usage {
			t.Errorf("%v: %v", args, err)
		}
	}
}
