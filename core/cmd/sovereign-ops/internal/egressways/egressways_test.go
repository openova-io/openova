package egressways

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"
)

const (
	own    = "sovereign.example"
	second = "region-b"
)

// TestMain shortens the pauses between the repeats.
func TestMain(m *testing.M) {
	readPause, releaseFor, releasePause = time.Millisecond, 100*time.Millisecond, time.Millisecond
	os.Exit(m.Run())
}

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
	// mirror and depot lie in no range that another policy names, so only the
	// closing of their name holds them.
	mirror   = place{"mirror.origin.example", "192.0.2.80", 443}
	depot    = place{"depot.origin.example", "192.0.2.81", 443}
	store    = place{"store.cloud.example", "203.0.113.200", 443}
	cloudAPI = place{"disk.region.cloud.example", "203.0.113.201", 443}
	cloudIP  = place{"", "198.51.100.7", 443}
	resolver = place{"", "192.0.2.53", 53}
)

// outsidePlaces are what no Pod may reach during a hold.
var outsidePlaces = []place{origin, parent, anywhere, mirror, depot, {"registry.parent.example", "203.0.113.20", 6443}, {"", "2001:db8::1", 443}}

// The openings a Sovereign has beside its hold, in the forms its charts use.
const (
	plane = `{"metadata":{"name":"registry-default-deny","namespace":"registry"},"spec":{"podSelector":{},"egress":[
		{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}}}],"ports":[{"port":53,"protocol":"UDP"}]},
		{"to":[{"namespaceSelector":{}}]},{"to":[{"ipBlock":{"cidr":"0.0.0.0/0"}}]}]}}`
	openPort = `{"metadata":{"name":"open-port","namespace":"tools"},"spec":{"podSelector":{"matchLabels":{"app":"tool"}},"egress":[{"ports":[{"port":443,"protocol":"TCP"}]}]}}`
	named    = `{"metadata":{"name":"allow-registry","namespace":"registry"},"spec":{"endpointSelector":{"matchLabels":{"component":"core"}},"egress":[
		{"toFQDNs":[{"matchName":"Origin-Registry.example"},{"matchName":"store.cloud.example"},{"matchName":"registry.sovereign.example"}],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]}]}}`
	// spelled and dotted write their names as DNS allows and no other policy of
	// their Pods opens anything: a capital letter, a closing dot, an underscore
	// in front.
	spelled = `{"metadata":{"name":"spelled","namespace":"names"},"spec":{"endpointSelector":{},"egress":[{"toFQDNs":[{"matchName":"Mirror.Origin.example"}]}]}}`
	dotted  = `{"metadata":{"name":"dotted","namespace":"dots"},"spec":{"endpointSelector":{},"egress":[{"toFQDNs":[{"matchName":"Depot.Origin.example."},{"matchName":"_files.example"}]}]}}`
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
	// Cilium refuses these for their selector and may still enforce an earlier
	// text, so no word of theirs says what their Pods reach.
	underscore = `{"metadata":{"name":"underscore","namespace":"refused"},"spec":{"endpointSelector":{"matchLabels":{"_app":"x"}},"egress":[{"toEntities":["cluster"]}]}}`
	twoColons  = `{"metadata":{"name":"two-colons","namespace":"refused"},"specs":[{"endpointSelector":{}},{"endpointSelector":{"matchExpressions":[{"key":"a:b:c","operator":"Exists"}]}}]}`
	noValues   = `{"metadata":{"name":"no-values"},"spec":{"endpointSelector":{"matchExpressions":[{"key":"app","operator":"In"}]},"egress":[{"toFQDNs":[{"matchName":"origin-registry.example"}]}]}}`
	node       = `{"metadata":{"name":"node-rule"},"spec":{"nodeSelector":{},"egress":[{"toEntities":["world"]}]}}`
)

// cluster holds the policies of one region by resource, as JSON, and its hold.
type cluster struct {
	policies map[string][]string
	hold     string
	refused  string
	// ipv6 is enable-ipv6 of cilium-config; "" stands for "false".
	ipv6 string
	// lost is the number of reads whose answer is still to be lost.
	lost *int
}

func sovereign() cluster {
	return cluster{policies: map[string][]string{
		clusterWide:                         {narrow, world, raw, harmless, node},
		"ciliumnetworkpolicies.cilium.io":   {named, spelled, dotted, scanner},
		"networkpolicies.networking.k8s.io": {plane, openPort},
	}}
}

func (c cluster) with(resource, p string) cluster {
	out := cluster{policies: map[string][]string{}, hold: c.hold, refused: c.refused, ipv6: c.ipv6}
	for k, v := range c.policies {
		out.policies[k] = slices.Clone(v)
	}
	out.policies[resource] = append(out.policies[resource], p)
	return out
}

// inPod refuses what kubectl cannot do in a Pod: without a kubeconfig it takes
// the Pod's login only while no flag changes its client configuration.
func inPod(kubeconfig string, args []string) error {
	for _, a := range args {
		name, _, _ := strings.Cut(a, "=")
		if kubeconfig == "" && slices.Contains([]string{"--request-timeout", "--server", "-s", "--context", "--cluster", "--user", "--token", "--as", "--tls-server-name", "--insecure-skip-tls-verify", "--certificate-authority"}, name) {
			return errors.New("The connection to the server localhost:8080 was refused - did you specify the right host or port?") //nolint:revive,staticcheck // kubectl's own words
		}
	}
	return nil
}

// kubectl answers from the regions: "" is the region the step runs in.
func kubectl(regions map[string]cluster) func(context.Context, string, []byte, ...string) ([]byte, error) {
	return func(_ context.Context, kubeconfig string, _ []byte, args ...string) ([]byte, error) {
		if err := inPod(kubeconfig, args); err != nil {
			return nil, err
		}
		c, ok := regions[strings.TrimSuffix(filepath.Base(kubeconfig), ".yaml")]
		if !ok || args[0] != "get" {
			return nil, errors.New("connection refused")
		}
		if args[1] == c.refused {
			return nil, errors.New("Forbidden")
		}
		if c.lost != nil && *c.lost > 0 {
			*c.lost--
			return nil, errors.New("connection lost")
		}
		if strings.Join(args, " ") == "get configmap cilium-config -n kube-system -o json" {
			if c.ipv6 == "unset" {
				return []byte(`{"data":{"enable-ipv4":"true"}}`), nil
			}
			return []byte(`{"data":{"enable-ipv6":"` + cmp.Or(c.ipv6, "false") + `"}}`), nil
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
// it that a rule names, every name or pattern of a rule that matches it. DNS
// compares names without regard to case and closing dot; the label carries the
// name as the rule writes it (Cilium 1.20: FQDNSelector.IdentityLabel).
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
					if n := f.MatchName + f.MatchPattern; p.name != "" && covers(normal(n), p.name) {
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
		if _, ok := id["fqdn:"+f.MatchName+f.MatchPattern]; ok {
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
	pod("scanner"), pod("names"), pod("dots"), pod("x", "app=ranger"), pod("x", "app=browser"), pod("x", "app=raw"), pod("anything"),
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
	unusable(t, hold)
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
	for _, want := range []string{"Pods on the host network", "port 53 and ICMP", "shares its address", "fits *.region.cloud.example or *.store.cloud.example;", "after the last one", "CronJob", "no agent is asked"} {
		if !strings.Contains(ev[1], want) {
			t.Errorf("what the hold does not prove lacks %q: %s", want, ev[1])
		}
	}
	text := strings.Join(ev[2:], "\n")
	for _, want := range []string{
		"closed for the hold: Origin-Registry.example, opened by CiliumNetworkPolicy registry/allow-registry",
		"closed for the hold: Mirror.Origin.example, opened by CiliumNetworkPolicy names/spelled",
		"closed for the hold: Depot.Origin.example., opened by CiliumNetworkPolicy dots/dotted",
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

// TestAClosingHoldsForThePodsOfItsPolicy: an Organization opens a range that
// holds the address of the cloud's API, and a name. Its own Pods lose both ways;
// the disk driver, which no policy but the hold selects, keeps its cloud.
func TestAClosingHoldsForThePodsOfItsPolicy(t *testing.T) {
	const orgs = `{"metadata":{"name":"out","namespace":"acme"},"spec":{"endpointSelector":{"matchLabels":{"app":"shop"}},"egress":[
		{"toCIDR":["203.0.113.0/24"]},{"toFQDNs":[{"matchName":"mirror.origin.example"}]}]}}`
	c := cluster{policies: map[string][]string{clusterWide: nil, "ciliumnetworkpolicies.cilium.io": {orgs}, "networkpolicies.networking.k8s.io": nil}}
	_, hold, err := closed(t, map[string]cluster{".": c}, "primary")
	if err != nil {
		t.Fatal(err)
	}
	all := c.all(t, hold)
	for _, p := range []map[string]string{pod("kube-system", "app=disk-driver"), pod("acme", "app=other"), pod("other", "app=shop")} {
		if !reaches(all, p, cloudAPI) {
			t.Errorf("%v loses its way to its own cloud through a policy that does not select it", p)
		}
	}
	for _, o := range outsidePlaces {
		if reaches(all, pod("acme", "app=shop"), o) {
			t.Errorf("a Pod of the policy reaches %+v", o)
		}
	}
	if n := len(parse(t, hold)[0].Specs); n != 2 {
		t.Errorf("%d closings, want one for the range and one for the name", n)
	}
}

// TestAClusterWithIPv6IsRefused: in either region and phase, a cluster whose
// Pods have IPv6, or that does not say so, is refused with that reason.
func TestAClusterWithIPv6IsRefused(t *testing.T) {
	_, hold, err := closed(t, map[string]cluster{".": sovereign()}, "primary")
	if err != nil {
		t.Fatal(err)
	}
	for bad, n := range map[string]string{".": "primary", second: second} {
		for v, want := range map[string]string{"true": `its Pods have IPv6 (enable-ipv6 is "true" in`, "unset": `its Pods have IPv6 (enable-ipv6 is "" in`, "unread": "whether its Pods have IPv6 cannot be read: Forbidden"} {
			c := sovereign()
			c.ipv6 = v
			if v == "unread" {
				c.refused = "configmap"
			}
			regions := map[string]cluster{".": sovereign(), second: sovereign()}
			regions[bad] = c
			if _, _, err := closed(t, regions, n); err == nil || !strings.Contains(err.Error(), "region "+n+": "+want) {
				t.Errorf("close, enable-ipv6 %s in %s: %v", v, n, err)
			}
			c.hold = hold
			regions[bad] = c
			if _, err := check(t, regions, "--regions", n); err == nil || !strings.Contains(err.Error(), "region "+n+": "+want) {
				t.Errorf("check, enable-ipv6 %s in %s: %v", v, n, err)
			}
		}
	}
}

// TestTheCheckNamesItsSources: from what the check knows that the hold stands,
// and that it is not from the agents.
func TestTheCheckNamesItsSources(t *testing.T) {
	c := sovereign()
	_, hold, err := closed(t, map[string]cluster{".": c}, "primary")
	if err != nil {
		t.Fatal(err)
	}
	for status, want := range map[string]string{
		"": "Cilium's operator has given no word on it yet",
		`"status":{"conditions":[{"type":"Valid","status":"True"}]},`: "Cilium's operator calls it valid (condition Valid of the hold's object)",
	} {
		c.hold = strings.Replace(hold, `"metadata"`, status+`"metadata"`, 1)
		ev, err := check(t, map[string]cluster{".": c}, "--regions", "primary")
		if err != nil || len(ev) != 1 {
			t.Fatalf("%q, %v", ev, err)
		}
		for _, w := range []string{want, "as read back from the region's API server", "no agent was asked"} {
			if !strings.Contains(ev[0], w) {
				t.Errorf("the check does not say %q: %s", w, ev[0])
			}
		}
	}
}

// unusable fails for a key that Cilium does not take as a label: it refuses the
// whole policy for one of them, and then the region has no hold at all.
func unusable(t *testing.T, hold string) {
	t.Helper()
	for _, m := range regexp.MustCompile(`"key":"fqdn:([^"]*)"`).FindAllStringSubmatch(hold, -1) {
		if n := m[1]; len(n) > 63 || !regexp.MustCompile(`^([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]$`).MatchString(n) {
			t.Errorf("Cilium refuses a hold with the key fqdn:%s", n)
		}
	}
}

// TestASelectorCiliumRefuses: such a selector never gets into the hold, which
// Cilium would refuse with it. The policy counts as open to every place for all
// the Pods it could select, and is named among what the hold does not prove.
func TestASelectorCiliumRefuses(t *testing.T) {
	for _, tc := range []struct{ resource, policy, id, namespace string }{
		{"ciliumnetworkpolicies.cilium.io", underscore, "CiliumNetworkPolicy refused/underscore", "refused"},
		{"ciliumnetworkpolicies.cilium.io", twoColons, "CiliumNetworkPolicy refused/two-colons", "refused"},
		{clusterWide, noValues, "CiliumClusterwideNetworkPolicy no-values", ""},
	} {
		t.Run(tc.id, func(t *testing.T) {
			c := sovereign().with(tc.resource, tc.policy)
			ev, hold, err := closed(t, map[string]cluster{".": c}, "primary")
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range parse(t, hold)[0].Specs {
				if !takes(p.EndpointSelector) {
					t.Errorf("Cilium refuses a hold with the selector %s", text(p))
				}
			}
			// An agent still enforces the text before it, which opened the world.
			before := strings.Replace(world, `"name":"allow-world"`, `"name":"before","namespace":"`+tc.namespace+`"`, 1)
			all := append(c.all(t, hold), parse(t, strings.Replace(before, `"matchLabels":{"app":"browser"}`, "", 1))...)
			for _, p := range []map[string]string{pod("refused"), pod("refused", "app=x")} {
				for _, o := range outsidePlaces {
					if reaches(all, p, o) {
						t.Errorf("%v reaches %+v", p, o)
					}
				}
			}
			if closedToo := !reaches(all, pod("anything"), cloudAPI); closedToo != (tc.namespace == "") {
				t.Errorf("a Pod of another namespace loses the hosts opened by pattern: %v", closedToo)
			}
			if want := "closed for the hold: every place, opened by " + tc.id; !slices.Contains(ev, want) {
				t.Errorf("the evidence lacks %q: %q", want, ev)
			}
			if want := "which text of " + tc.id + " the agents enforce"; !strings.Contains(ev[1], want) {
				t.Errorf("what the hold does not prove lacks %q: %s", want, ev[1])
			}
			c.hold = hold
			if _, err := check(t, map[string]cluster{".": c}, "--regions", "primary"); err != nil {
				t.Errorf("the check under that hold: %v", err)
			}
		})
	}
}

// TestTakesReadsASelectorAsCilium: the verdicts of Cilium 1.20.4 on a policy
// with this selector.
func TestTakesReadsASelectorAsCilium(t *testing.T) {
	long := strings.Repeat("a", 64)
	for s, want := range map[string]bool{
		`{}`: true, `{"matchLabels":{"app":""}}`: true, `{"matchLabels":{"k8s:io.kubernetes.pod.namespace":"x"}}`: true,
		`{"matchLabels":{"any:app.kubernetes.io/name":"x"}}`: true, `{"matchExpressions":[{"key":"reserved:init","operator":"DoesNotExist"}]}`: true,
		`{"matchExpressions":[{"key":"app","operator":"NotIn","values":["a","b"]}]}`: true,
		`{"matchLabels":{"_app":"x"}}`: false, `{"matchLabels":{"a:b:c":"x"}}`: false, `{"matchLabels":{":app":"x"}}`: false, `{"matchLabels":{"my-src:app":"x"}}`: false,
		`{"matchLabels":{"a/b/c":"x"}}`: false, `{"matchLabels":{"Upper.example/app":"x"}}`: false, `{"matchLabels":{"` + long + `":"x"}}`: false,
		`{"matchLabels":{"app":"-x"}}`: false, `{"matchLabels":{"app":"` + long + `"}}`: false,
		`{"matchExpressions":[{"key":"app","operator":"In"}]}`: false, `{"matchExpressions":[{"key":"app","operator":"NotIn","values":[]}]}`: false,
		`{"matchExpressions":[{"key":"app","operator":"Exists","values":["x"]}]}`: false, `{"matchExpressions":[{"key":"app","operator":"in","values":["x"]}]}`: false,
		`{"matchExpressions":[{"key":"app","operator":"In","values":["a b"]}]}`: false, `{"matchExpressions":[{"key":"app_","operator":"Exists"}]}`: false,
	} {
		var x selector
		if err := json.Unmarshal([]byte(s), &x); err != nil {
			t.Fatal(err)
		}
		if takes(&x) != want {
			t.Errorf("%s: taken %v, want %v", s, !want, want)
		}
	}
}

// TestTheLastCheckNeedsCiliumsWord: in either region, the check that ends the
// window passes only for a hold that Cilium has called valid; one before it
// waits for that word, but not after a refusal.
func TestTheLastCheckNeedsCiliumsWord(t *testing.T) {
	_, hold, err := closed(t, map[string]cluster{".": sovereign()}, "primary")
	if err != nil {
		t.Fatal(err)
	}
	const silent = "the hold has no word of Cilium that it is valid, so nothing shows that it closed the region"
	says := func(conditions string) cluster {
		c := sovereign()
		c.hold = strings.Replace(hold, `"metadata"`, `"status":{"conditions":[`+conditions+`]},"metadata"`, 1)
		return c
	}
	const valid = `{"type":"Valid","status":"True"}`
	for name, tc := range map[string]struct{ conditions, before, last string }{
		"absent":  {"", "", silent},
		"unknown": {`{"type":"Valid","status":"Unknown"}`, "", silent},
		"another": {`{"type":"Ready","status":"True"}`, "", silent},
		"refused": {`{"type":"Valid","status":"False","message":"no rule"}`, "the hold is refused by Cilium: no rule", "the hold is refused by Cilium: no rule"},
		"valid":   {valid, "", ""},
	} {
		for bad, n := range map[string]string{".": "primary", second: second} {
			t.Run(name+" in "+n, func(t *testing.T) {
				regions := map[string]cluster{".": says(valid), second: says(valid)}
				regions[bad] = says(tc.conditions)
				for want, args := range map[*string][]string{&tc.before: nil, &tc.last: {"--last", "--run", "7", "--status-namespace", "catalyst", "--status-configmap", "status"}} {
					_, err := check(t, regions, args...)
					if (*want == "" && err != nil) || (*want != "" && (err == nil || err.Error() != "region "+n+": "+*want)) {
						t.Errorf("check %q: %v, want %q", args, err, *want)
					}
				}
			})
		}
	}
}

// TestTheListItself: a name of the hold's own list stays open however the list
// or a policy writes it, and never makes the hold one that Cilium refuses.
func TestTheListItself(t *testing.T) {
	var hold policy
	if err := yaml.Unmarshal([]byte(strings.Replace(manifest, "store.cloud.example", "Store.cloud.example", 1)+
		"    - {\"toFQDNs\":[{\"matchName\":\"dotted.cloud.example.\"}]}\n"), &hold); err != nil {
		t.Fatal(err)
	}
	l, err := listOf(hold.Spec)
	if err != nil {
		t.Fatal(err)
	}
	keys := text(l.world(selector{}, ""))
	unusable(t, keys)
	if !strings.Contains(keys, `"fqdn:Store.cloud.example"`) {
		t.Errorf("the closings do not except the list's name as it is written: %s", keys)
	}
	p := parse(t, `{"metadata":{"name":"p"},"spec":{"endpointSelector":{},"egress":[{"toFQDNs":[{"matchName":"store.Cloud.example."},{"matchName":"dotted.cloud.example"}]}]}}`)
	if w := l.ways("CiliumNetworkPolicy", p[0], own); len(w) != 0 {
		t.Errorf("names of the list are closed: %+v", w)
	}
}

// TestALostReadIsRepeated: one read without an answer fails neither phase; a
// region that never answers does.
func TestALostReadIsRepeated(t *testing.T) {
	for lost, ok := range map[int]bool{0: true, 1: true, 2: true, 1000: false} {
		c := sovereign()
		n := lost
		c.lost = &n
		_, hold, err := closed(t, map[string]cluster{".": c}, "primary")
		if (err == nil) != ok {
			t.Errorf("close with %d lost reads: %v", lost, err)
		}
		if !ok {
			continue
		}
		n, c.hold = lost, hold
		if _, err := check(t, map[string]cluster{".": c}, "--regions", "primary"); err != nil {
			t.Errorf("check with %d lost reads: %v", lost, err)
		}
	}
}

// region is a region under the hold, as the release meets it.
type region struct {
	refuses   int    // deletes that are refused
	lost      bool   // the delete works, its answer is lost
	stays     bool   // the delete is accepted and the object stays
	unread    string // the answer of every read, an error
	unserved  bool
	applied   bool // the step sent a hold to it in this run
	reads     int
	gone, was bool
}

func (r *region) answer(args []string) ([]byte, error) {
	const kind = clusterWide
	if len(args) < 3 || args[1] != kind || args[2] != Hold || !slices.Contains(args, "--ignore-not-found=true") {
		return nil, errors.New("unexpected: " + strings.Join(args, " "))
	}
	if r.unserved {
		return nil, errors.New(`error: the server doesn't have a resource type "` + kind + `"`)
	}
	switch args[0] {
	case "delete":
		r.was = true
		if r.refuses > 0 {
			r.refuses--
			return nil, errors.New("Forbidden")
		}
		r.gone = !r.stays
		if r.lost {
			return nil, errors.New("connection lost")
		}
		return nil, nil
	case "get":
		r.reads++
		if r.unread != "" {
			return nil, errors.New(r.unread)
		}
		if r.gone {
			return nil, nil
		}
		return []byte("ciliumclusterwidenetworkpolicy.cilium.io/" + Hold + "\n"), nil
	}
	return nil, errors.New("unexpected: " + strings.Join(args, " "))
}

// TestTheReleaseIsReadBack: in either region, only a read that finds no hold
// is a release; every other end names the region.
func TestTheReleaseIsReadBack(t *testing.T) {
	const ever = 1 << 30
	for name, tc := range map[string]struct {
		r    region
		want string // "" is a release
	}{
		"deleted":                     {region{}, ""},
		"refused at first":            {region{refuses: 2}, ""},
		"the answer is lost":          {region{lost: true}, ""},
		"the kind is not served":      {region{unserved: true}, ""},
		"the kind is not served now":  {region{unserved: true, applied: true}, "the hold cannot be read back, so the region may still be closed: error: the server doesn't have a resource type \"" + clusterWide + "\""},
		"deleted after its apply":     {region{applied: true}, ""},
		"refused for ever":            {region{refuses: ever}, "the hold is still there, the region is closed: Forbidden"},
		"accepted, and it stays":      {region{stays: true}, "the hold is still there after its delete, the region is closed"},
		"it cannot be read back":      {region{unread: "Forbidden"}, "the hold cannot be read back, so the region may still be closed: Forbidden"},
		"refused, and gone by itself": {region{refuses: ever, gone: true}, ""},
	} {
		for bad, n := range map[string]string{".": "primary", second: second} {
			t.Run(name+" in "+n, func(t *testing.T) {
				regions := map[string]*region{".": {}, second: {}}
				r := tc.r
				regions[bad] = &r
				applied := ""
				if r.applied {
					applied = "elsewhere " + n
				}
				ev, err := run(context.Background(), []string{"--phase", "release", "--applied", applied, "--secondary-kubeconfigs", folder(t)}, &strings.Builder{},
					func(_ context.Context, kubeconfig string, _ []byte, args ...string) ([]byte, error) {
						if err := inPod(kubeconfig, args); err != nil {
							return nil, err
						}
						return regions[strings.TrimSuffix(filepath.Base(kubeconfig), ".yaml")].answer(args)
					})
				for k, x := range regions {
					if !x.unserved && (!x.was || x.reads == 0) {
						t.Errorf("region %s: deleted %v, read %d times", k, x.was, x.reads)
					}
				}
				if tc.want == "" {
					if err != nil || !slices.Equal(ev, []string{"region primary: the hold is gone", "region region-b: the hold is gone"}) {
						t.Errorf("%q, %v", ev, err)
					}
					return
				}
				if err == nil || err.Error() != "region "+n+": "+tc.want || len(ev) != 1 {
					t.Errorf("%q, %v; want region %s: %s", ev, err, n, tc.want)
				}
			})
		}
	}
}

// program is a kubectl on the PATH that treats its flags as the real one does in
// a Pod. $HOLDS has one file per region under the hold; the first delete in a
// region with the file <region>.hangs gets no answer.
const program = `#!/bin/sh
region=primary
if [ "$1" = --kubeconfig ]; then region=$(basename "$2" .yaml); shift 2; else
  case " $* " in *" --request-timeout"*|*" --server"*|*" --context"*|*" --token"*|*" --as"*)
    echo "The connection to the server localhost:8080 was refused - did you specify the right host or port?" >&2; exit 1 ;;
  esac
fi
if [ "$1" = delete ] && [ -e "$HOLDS/$region.hangs" ]; then rm "$HOLDS/$region.hangs"; exec sleep 60; fi
if [ "$1" = delete ]; then rm -f "$HOLDS/$region"; elif [ -e "$HOLDS/$region" ]; then echo "$2/$3"; fi
`

// TestTheReleaseThroughKubectlItself runs phase release as the step does, with a
// kubectl binary: the region of the step has no kubeconfig, its peer has one. A
// call without an answer is ended and tried again, in either region.
func TestTheReleaseThroughKubectlItself(t *testing.T) {
	limit, end := callLimit, releaseFor
	t.Cleanup(func() { callLimit, releaseFor = limit, end })
	callLimit, releaseFor = 3*time.Second, 30*time.Second
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "kubectl"), []byte(program), 0o700); err != nil { //nolint:gosec // G306: a program has to be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for name, files := range map[string][]string{
		"no hold":                           nil,
		"a hold in both regions":            {"primary", second},
		"the region of the step hangs once": {"primary", "primary.hangs", second},
		"the peer hangs once":               {"primary", second, second + ".hangs"},
	} {
		t.Run(name, func(t *testing.T) {
			holds := t.TempDir()
			t.Setenv("HOLDS", holds)
			for _, f := range files {
				if err := os.WriteFile(filepath.Join(holds, f), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ev, err := Main(context.Background(), []string{"--phase", "release", "--secondary-kubeconfigs", folder(t)}, &strings.Builder{})
			if err != nil || len(ev) != 2 {
				t.Errorf("%q, %v", ev, err)
			}
			if left, err := os.ReadDir(holds); err != nil || len(left) != 0 {
				t.Errorf("left in place: %v, %v", left, err)
			}
		})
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
	if err != nil || len(ev) != 2 || strings.Contains(hold, "specs") {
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
	t.Setenv("CUTOVER_NAMESPACE", "")
	t.Setenv("STATUS_CONFIGMAP", "")
	for _, args := range [][]string{nil, {"--phase", "check"}, {"--phase", "close", "--fqdn", own}, {"--phase", "check", "--fqdn", own, "--region", "primary", "--manifest", "x"}, {"--phase", "open", "--fqdn", own},
		{"--phase", "release", "--last"}, {"--phase", "check", "--fqdn", own, "--last"}, {"--phase", "check", "--fqdn", own, "--last", "--run", "7"},
		{"--phase", "check", "--fqdn", own, "--run", "7"}, {"--phase", "report", "--run", "7", "--status-namespace", "n", "--status-configmap", "s"},
		{"--phase", "report", "--work", "w", "--status-namespace", "n", "--status-configmap", "s"}, {"--phase", "check", "--fqdn", own, "--front-door", "yes"},
		{"--phase", "check", "--fqdn", own, "--applied", "primary"}} {
		if _, err := run(context.Background(), args, &strings.Builder{}, kubectl(nil)); err == nil || err.Error() != usage {
			t.Errorf("%q: %v", args, err)
		}
	}
}
