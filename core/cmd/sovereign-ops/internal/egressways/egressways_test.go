package egressways

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const (
	own    = "sovereign.example"
	second = "region-b"
)

// manifest is a hold as the step writes it: a cloud opened by pattern and by
// range, an object store by name, port 53.
const manifest = `apiVersion: cilium.io/v2
kind: CiliumClusterwideNetworkPolicy
metadata:
  name: cutover-egress-block
spec:
  endpointSelector: {}
  egress:
    - toEntities: [cluster, kube-apiserver, host, remote-node, ingress]
    - toCIDR: ["10.0.0.0/8"]
    - {"toCIDR":["198.51.100.0/24"],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]}
    - {"toFQDNs":[{"matchPattern":"*.region.cloud.example"}],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]}
    - {"toFQDNs":[{"matchName":"store.cloud.example"},{"matchPattern":"*.store.cloud.example"}],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]}
    - toPorts: [{ports: [{port: "53", protocol: UDP}, {port: "53", protocol: TCP}]}]
`

// place is somewhere outside the cluster: its address and the name a Pod
// looked it up by.
type place struct {
	name, address string
	port          int
}

var (
	origin   = place{"origin-registry.example", "203.0.113.10", 443}
	parent   = place{"registry.parent.example", "203.0.113.20", 443}
	anywhere = place{"", "192.0.2.77", 443}
	store    = place{"store.cloud.example", "203.0.113.200", 443}
	cloudAPI = place{"disk.region.cloud.example", "203.0.113.201", 443}
	cloudIP  = place{"", "198.51.100.7", 443}
	resolver = place{"", "192.0.2.53", 53}
)

// outsidePlaces are what no Pod may reach during a hold.
var outsidePlaces = []place{origin, parent, anywhere, {"registry.parent.example", "203.0.113.20", 6443}, {"", "2001:db8::1", 443}}

// The openings a Sovereign has beside its hold, in the forms its charts use.
const (
	plane = `{"metadata":{"name":"registry-default-deny","namespace":"registry"},"spec":{"podSelector":{},"egress":[
		{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}}}],"ports":[{"port":53,"protocol":"UDP"}]},
		{"to":[{"namespaceSelector":{}}]},{"to":[{"ipBlock":{"cidr":"0.0.0.0/0"}}]}]}}`
	openPort = `{"metadata":{"name":"open-port","namespace":"tools"},"spec":{"podSelector":{"matchLabels":{"app":"tool"}},"egress":[{"ports":[{"port":443,"protocol":"TCP"}]}]}}`
	named    = `{"metadata":{"name":"allow-registry","namespace":"registry"},"spec":{"endpointSelector":{"matchLabels":{"component":"core"}},"egress":[
		{"toFQDNs":[{"matchName":"Origin-Registry.example."},{"matchName":"store.cloud.example"},{"matchName":"registry.sovereign.example"}],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]}]}}`
	scanner = `{"metadata":{"name":"allow-scanner","namespace":"scanner"},"spec":{"endpointSelector":{},"egress":[
		{"toFQDNs":[{"matchPattern":"*.parent.example"}]},{"toEndpoints":[{"matchLabels":{"io.kubernetes.pod.namespace":"registry"}}]}]}}`
	narrow = `{"metadata":{"name":"allow-range"},"spec":{"endpointSelector":{"matchLabels":{"any:app":"ranger"}},"egress":[
		{"toCIDRSet":[{"cidr":"203.0.113.0/27","except":["203.0.113.1/32"]}]},{"toCIDR":["198.51.100.7/32"]},{"toCIDR":["2001:db8::/32"]}]}}`
	world = `{"metadata":{"name":"allow-world"},"specs":[{"endpointSelector":{"matchLabels":{"app":"browser"}},"egress":[{"toEntities":["world"],"toPorts":[{"ports":[{"port":"443","protocol":"ANY"}]}]}]}]}`
	raw   = `{"metadata":{"name":"allow-identity"},"spec":{"endpointSelector":{"matchLabels":{"app":"raw"}},"egress":[{"toEndpoints":[{"matchExpressions":[{"key":"reserved:world","operator":"Exists"}]}]}]}}`
	// harmless opens nothing outside, or only what the list opens too.
	harmless = `{"metadata":{"name":"baseline"},"spec":{"endpointSelector":{},"egress":[
		{"toEntities":["cluster","kube-apiserver"]},{"toEndpoints":[{"matchLabels":{"reserved:kube-apiserver":""}}]},{"toFQDNs":[{"matchName":"disk.region.cloud.example"}]},
		{"toPorts":[{"ports":[{"port":"53","protocol":"UDP"}]}]},{"toCIDR":["10.1.0.0/16"]},{"icmps":[{"fields":[{"type":8}]}]}],"egressDeny":[{"toCIDR":["169.254.169.254/32"]}]}}`
	node = `{"metadata":{"name":"node-rule"},"spec":{"nodeSelector":{},"egress":[{"toEntities":["world"]}]}}`
)

// cluster holds the policies of one region by resource, as JSON, and its hold.
type cluster struct {
	policies map[string][]string
	hold     string
	refused  string
}

func sovereign() cluster {
	return cluster{policies: map[string][]string{
		clusterWide:                         {narrow, world, raw, harmless, node},
		"ciliumnetworkpolicies.cilium.io":   {named, scanner},
		"networkpolicies.networking.k8s.io": {plane, openPort},
	}}
}

func (c cluster) with(resource, p string) cluster {
	out := cluster{policies: map[string][]string{}, hold: c.hold, refused: c.refused}
	for k, v := range c.policies {
		out.policies[k] = slices.Clone(v)
	}
	out.policies[resource] = append(out.policies[resource], p)
	return out
}

// kubectl answers from the regions: "" is the region the step runs in.
func kubectl(regions map[string]cluster) func(context.Context, string, []byte, ...string) ([]byte, error) {
	return func(_ context.Context, kubeconfig string, _ []byte, args ...string) ([]byte, error) {
		c, ok := regions[strings.TrimSuffix(filepath.Base(kubeconfig), ".yaml")]
		if !ok || args[0] != "get" {
			return nil, errors.New("connection refused")
		}
		if args[1] == c.refused {
			return nil, errors.New("Forbidden")
		}
		if args[2] == Hold {
			if c.hold == "" {
				return nil, errors.New("NotFound")
			}
			return []byte(c.hold), nil
		}
		items, ok := c.policies[args[1]]
		if !ok {
			return nil, errors.New(`error: the server doesn't have a resource type "x"`)
		}
		if args[1] == clusterWide && c.hold != "" {
			items = append(slices.Clone(items), c.hold)
		}
		return []byte(`{"items":[` + strings.Join(items, ",") + `]}`), nil
	}
}

// folder is a mount with the kubeconfig of the second region.
func folder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, second+".yaml"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// closed runs phase close for a region and returns its evidence and the hold
// as the API server would hold it.
func closed(t *testing.T, regions map[string]cluster, region string) ([]string, string, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "hold.yaml")
	if err := os.WriteFile(file, []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	ev, err := run(context.Background(), []string{"--phase", "close", "--region", region, "--manifest", file, "--fqdn", own, "--secondary-kubeconfigs", folder(t)}, &strings.Builder{}, kubectl(regions))
	b, rerr := os.ReadFile(file) //nolint:gosec // G304: a file of this test
	if rerr != nil {
		t.Fatal(rerr)
	}
	j, jerr := yaml.YAMLToJSONStrict(b)
	if jerr != nil {
		t.Fatalf("the hold is no YAML: %v\n%s", jerr, b)
	}
	return ev, string(j), err
}

// check runs phase check.
func check(t *testing.T, regions map[string]cluster, args ...string) ([]string, error) {
	t.Helper()
	return run(context.Background(), append([]string{"--phase", "check", "--fqdn", own, "--secondary-kubeconfigs", folder(t)}, args...), &strings.Builder{}, kubectl(regions))
}

// --- Cilium's rule for several policies: a Pod reaches a place that a rule of
// any policy allows and no deny of any policy names. ---

func parse(t *testing.T, items ...string) []policy {
	t.Helper()
	var out []policy
	for _, i := range items {
		var p policy
		if err := json.Unmarshal([]byte(i), &p); err != nil {
			t.Fatalf("%v: %s", err, i)
		}
		out = append(out, p)
	}
	return out
}

func matches(s *selector, labels map[string]string) bool {
	get := func(k string) (string, bool) {
		v, ok := labels[strings.TrimPrefix(strings.TrimPrefix(k, "any:"), "k8s:")]
		return v, ok
	}
	for k, v := range s.MatchLabels {
		if got, ok := get(k); !ok || got != v {
			return false
		}
	}
	for _, e := range s.MatchExpressions {
		v, ok := get(e.Key)
		switch e.Operator {
		case "Exists":
			if !ok {
				return false
			}
		case "DoesNotExist":
			if ok {
				return false
			}
		case "In":
			if !ok || !slices.Contains(e.Values, v) {
				return false
			}
		}
	}
	return true
}

// identity is the labels Cilium gives a place: the world, every range around
// it that a rule names, every name or pattern of a rule that matches it.
func (p place) identity(all []policy) map[string]string {
	a := netip.MustParseAddr(p.address)
	out := map[string]string{"reserved:world": ""}
	for i := 0; i <= a.BitLen(); i++ {
		r, _ := a.Prefix(i)
		out["cidr:"+r.String()] = ""
	}
	for _, x := range all {
		for _, s := range append(slices.Clone(x.Specs), *orEmpty(x.Spec)) {
			for _, r := range s.Egress {
				for _, f := range r.ToFQDNs {
					if n := normal(f.MatchName + f.MatchPattern); p.name != "" && covers(n, p.name) {
						out["fqdn:"+n] = ""
					}
				}
			}
		}
	}
	return out
}

func orEmpty(s *spec) *spec {
	if s == nil {
		return &spec{NodeSelector: &selector{}}
	}
	return s
}

func admits(r egress, p place, id map[string]string) bool {
	onPort := len(r.ToPorts)+len(r.Ports) == 0
	for _, t := range r.ToPorts {
		for _, x := range t.Ports {
			from, _ := strconv.Atoi(x.Port)
			onPort = onPort || p.port == from || (p.port > from && p.port <= x.EndPort)
		}
	}
	for _, x := range r.Ports {
		if n, ok := x.Port.(float64); ok && int(n) == p.port {
			onPort = true
		}
	}
	if !onPort {
		return false
	}
	if everywhere(r) {
		return true
	}
	in := func(c string) bool { _, ok := id["cidr:"+netip.MustParsePrefix(c).Masked().String()]; return ok }
	for _, c := range r.ToCIDR {
		if in(c) {
			return true
		}
	}
	for _, c := range r.ToCIDRSet {
		if in(c.CIDR) {
			return true
		}
	}
	for _, x := range r.To {
		if x.IPBlock != nil && in(x.IPBlock.CIDR) {
			return true
		}
	}
	for _, f := range r.ToFQDNs {
		if _, ok := id["fqdn:"+normal(f.MatchName+f.MatchPattern)]; ok {
			return true
		}
	}
	for i := range r.ToEndpoints {
		if matches(&r.ToEndpoints[i], id) {
			return true
		}
	}
	return slices.Contains(r.ToEntities, "world") || slices.Contains(r.ToEntities, "all")
}

func reaches(all []policy, pod map[string]string, p place) bool {
	id := p.identity(all)
	allow, deny := false, false
	for _, x := range all {
		for _, s := range append(slices.Clone(x.Specs), *orEmpty(x.Spec)) {
			from := s.EndpointSelector
			if from == nil {
				from = s.PodSelector
			}
			if from == nil || s.NodeSelector != nil || !matches(from, pod) ||
				(x.Metadata.Namespace != "" && x.Metadata.Namespace != pod["io.kubernetes.pod.namespace"]) {
				continue
			}
			for _, r := range s.Egress {
				allow = allow || admits(r, p, id)
			}
			for _, r := range s.EgressDeny {
				deny = deny || admits(r, p, id)
			}
		}
	}
	return allow && !deny
}

func (c cluster) all(t *testing.T, hold string) []policy {
	t.Helper()
	var items []string
	for _, l := range c.policies {
		items = append(items, l...)
	}
	return parse(t, append(items, hold)...)
}

func pod(ns string, labels ...string) map[string]string {
	out := map[string]string{"io.kubernetes.pod.namespace": ns}
	for _, l := range labels {
		k, v, _ := strings.Cut(l, "=")
		out[k] = v
	}
	return out
}

var pods = []map[string]string{
	pod("registry", "component=core"), pod("registry", "component=db"), pod("tools", "app=tool"), pod("tools", "app=other"),
	pod("scanner"), pod("x", "app=ranger"), pod("x", "app=browser"), pod("x", "app=raw"), pod("anything"),
}

// TestTheHoldIsTrueForEveryPod: with the policies of a Sovereign beside it the
// bare hold leaves ways out (which is what a hold of allows alone does); with
// the closings no Pod reaches an outside place, and each still reaches the list.
func TestTheHoldIsTrueForEveryPod(t *testing.T) {
	c := sovereign()
	bare, err := yaml.YAMLToJSON([]byte(manifest))
	if err != nil {
		t.Fatal(err)
	}
	leaks := func(hold string) (out []string) {
		all := c.all(t, hold)
		for _, p := range pods {
			for _, o := range outsidePlaces {
				if reaches(all, p, o) {
					out = append(out, p["io.kubernetes.pod.namespace"]+"/"+p["component"]+p["app"]+" reaches "+o.name+" "+o.address)
				}
			}
		}
		return out
	}
	if got := leaks(string(bare)); len(got) < 7 {
		t.Fatalf("the bare hold closes what other policies open, so this test proves nothing: %q", got)
	}
	ev, hold, err := closed(t, map[string]cluster{".": c}, "primary")
	if err != nil {
		t.Fatal(err)
	}
	if got := leaks(hold); len(got) != 0 {
		t.Errorf("under the hold:\n%s\n%s", strings.Join(got, "\n"), hold)
	}
	all := c.all(t, hold)
	for _, p := range pods {
		for _, o := range []place{store, cloudIP, resolver} {
			if !reaches(all, p, o) {
				t.Errorf("%v no longer reaches %+v of the hold's own list", p, o)
			}
		}
	}
	// A pattern cannot be excepted: only Pods without a broad opening keep it.
	if !reaches(all, pod("anything"), cloudAPI) || reaches(all, pod("x", "app=browser"), cloudAPI) {
		t.Error("a host opened by pattern: want it open to Pods without a broad opening alone")
	}
	if want := "*.region.cloud.example *.store.cloud.example 10.0.0.0/8 198.51.100.0/24 store.cloud.example port-53-everywhere"; ev[0] != want {
		t.Errorf("the list is\n%s\nwant\n%s", ev[0], want)
	}
	text := strings.Join(ev[1:], "\n")
	for _, want := range []string{
		"closed for the hold: origin-registry.example, opened by CiliumNetworkPolicy registry/allow-registry",
		"closed for the hold: *.parent.example, opened by CiliumNetworkPolicy scanner/allow-scanner",
		"closed for the hold: 0.0.0.0/0, opened by NetworkPolicy registry/registry-default-deny",
		"closed for the hold: every place, opened by NetworkPolicy tools/open-port",
		"closed for the hold: 203.0.113.0/27, opened by CiliumClusterwideNetworkPolicy allow-range",
		"closed for the hold: the entity world, opened by CiliumClusterwideNetworkPolicy allow-world",
		"closed for the hold: an identity outside the cluster, opened by CiliumClusterwideNetworkPolicy allow-identity",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the evidence does not say %q:\n%s", want, text)
		}
	}
	for _, not := range []string{"baseline", "node-rule", "registry.sovereign.example", "198.51.100.7", "store.cloud"} {
		if strings.Contains(text, not) {
			t.Errorf("the evidence names %s:\n%s", not, text)
		}
	}
}

// TestALaterPolicyIsNamed: the check is quiet while the hold closes every way
// out, in both regions, and names a policy that came after it.
func TestALaterPolicyIsNamed(t *testing.T) {
	first, other := sovereign(), sovereign().with("networkpolicies.networking.k8s.io", strings.ReplaceAll(openPort, "tools", "more"))
	regions := map[string]cluster{".": first, second: other}
	for key, region := range map[string]string{".": "primary", second: second} {
		_, hold, err := closed(t, regions, region)
		if err != nil {
			t.Fatal(err)
		}
		c := regions[key]
		c.hold = hold
		regions[key] = c
	}
	if ev, err := check(t, regions); err != nil || len(ev) != 2 || !strings.HasPrefix(ev[1], "region region-b: no policy opens a way out beside the list; ") {
		t.Fatalf("the hold as written: %v %v", ev, err)
	}
	late := `{"metadata":{"name":"late","namespace":"orgs"},"spec":{"endpointSelector":{},"egress":[{"toFQDNs":[{"matchName":"registry.parent.example"}]}]}}`
	regions[second] = regions[second].with("ciliumnetworkpolicies.cilium.io", late)
	_, err := check(t, regions)
	if want := "region region-b: CiliumNetworkPolicy orgs/late opens a way out to registry.parent.example that the hold does not close"; err == nil || err.Error() != want {
		t.Errorf("a later policy:\n%v\nwant\n%s", err, want)
	}
	if _, err := check(t, regions, "--regions", "primary"); err != nil {
		t.Errorf("the other region alone: %v", err)
	}
	if _, err := check(t, regions, "--regions", "nowhere"); err == nil {
		t.Error("a region nobody knows passes")
	}
}

// TestWhatCannotBeReadFails: no fault of a read passes for a closed region.
func TestWhatCannotBeReadFails(t *testing.T) {
	_, hold, err := closed(t, map[string]cluster{".": sovereign()}, "primary")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		change func(*cluster)
		want   string
		close  bool
	}{
		"a list that is refused": {func(c *cluster) { c.refused = "networkpolicies.networking.k8s.io" }, "its NetworkPolicy objects cannot be listed: Forbidden", true},
		"no Cilium kind":         {func(c *cluster) { delete(c.policies, clusterWide) }, "its CiliumClusterwideNetworkPolicy objects cannot be listed", true},
		"rules of another tier": {func(c *cluster) {
			c.policies["clusternetworkpolicies.policy.networking.k8s.io"] = []string{`{"metadata":{"name":"admin"},"spec":{"egress":[{"action":"Accept"}]}}`}
		}, "ClusterNetworkPolicy admin has egress rules of another tier", true},
		"a hold that is gone": {func(c *cluster) { c.hold = "" }, "the hold cannot be read: NotFound", false},
		"a hold Cilium refuses": {func(c *cluster) {
			c.hold = strings.Replace(hold, `"metadata"`, `"status":{"conditions":[{"type":"Valid","status":"False","message":"no rule"}]},"metadata"`, 1)
		}, "the hold is refused by Cilium: no rule", false},
		"a hold with an open world": {func(c *cluster) {
			c.hold = strings.Replace(hold, `"10.0.0.0/8"`, `"10.0.0.0/8"]},{"toEntities":["world"`, 1)
		}, "the hold opens a place this command cannot name", false},
		"a hold that is not for all": {func(c *cluster) {
			c.hold = strings.Replace(hold, `"endpointSelector":{}`, `"endpointSelector":{"matchLabels":{"a":"b"}}`, 2)
		}, "the hold does not select every Pod", false},
	} {
		t.Run(name, func(t *testing.T) {
			c := sovereign()
			c.hold = hold
			tc.change(&c)
			if _, err := check(t, map[string]cluster{".": c, second: c}, "--regions", second); err == nil || !strings.Contains(err.Error(), "region region-b: "+tc.want) {
				t.Errorf("check: %v, want %s", err, tc.want)
			}
			if !tc.close {
				return
			}
			c.hold = ""
			if _, _, err := closed(t, map[string]cluster{".": c, second: c}, second); err == nil || !strings.Contains(err.Error(), "region region-b: "+tc.want) {
				t.Errorf("close: %v, want %s", err, tc.want)
			}
		})
	}
	if _, _, err := closed(t, map[string]cluster{".": sovereign()}, second); err == nil {
		t.Error("close of a region that does not answer passes")
	}
}

// TestNothingToClose: a region whose policies open nothing keeps its manifest.
func TestNothingToClose(t *testing.T) {
	c := cluster{policies: map[string][]string{clusterWide: {harmless}, "ciliumnetworkpolicies.cilium.io": nil, "networkpolicies.networking.k8s.io": nil}}
	ev, hold, err := closed(t, map[string]cluster{".": c}, "primary")
	if err != nil || len(ev) != 1 || strings.Contains(hold, "specs") {
		t.Errorf("close: %q %v\n%s", ev, err, hold)
	}
}

func TestCoversReadsAPatternAsCilium(t *testing.T) {
	for _, tc := range []struct {
		pattern, name string
		want          bool
	}{
		{"*.a.example", "x.a.example", true}, {"*.a.example", "x.y.a.example", false}, {"**.a.example", "x.y.a.example", true},
		{"**.a.example", "a.example", false}, {"a.example", "a.example", true}, {"a.example", "aXexample", false}, {"api-*.a.example", "api-1.a.example", true},
	} {
		if covers(tc.pattern, tc.name) != tc.want {
			t.Errorf("covers(%s, %s) is %v", tc.pattern, tc.name, !tc.want)
		}
	}
}

func TestUsage(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	for _, args := range [][]string{nil, {"--phase", "check"}, {"--phase", "close", "--fqdn", own}, {"--phase", "check", "--fqdn", own, "--region", "primary", "--manifest", "x"}, {"--phase", "open", "--fqdn", own}} {
		if _, err := run(context.Background(), args, &strings.Builder{}, kubectl(nil)); err == nil || err.Error() != usage {
			t.Errorf("%q: %v", args, err)
		}
	}
}
