package bootstrapkit

// SEC-621: a database instance answers on 5432 to the applications bound to it,
// and to no other Pod. The test does not look for lines: it renders bp-postgres,
// reads the network policies the way the network does (a union of allows, a deny
// wins, a Kubernetes NetworkPolicy sees Pods of its own cluster only) and asks
// of one Pod after the other whether it gets a connection.
//
//  1. one region: an instance in an Organization's namespace;
//  2. the same instance as a pair of two regions, both halves;
//  3. the three platform databases (slots 16a, 16c and 16d of the bootstrap kit)
//     with their own values, in one region and in a pair, and every slot that
//     dials one of them;
//  4. the names of an Application's releases, the long and hashed ones too.
//
// A policy field the reader does not know fails the test, so no rule is passed
// over in silence. platform/postgres/chart/tests/bound-consumers-render.sh runs
// this test for the chart; BOUND_CONSUMERS_CHART names another chart folder.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	bcSQL, bcStatus, bcMetrics = 5432, 8000, 9187
	bcHere, bcPeer             = "region-a", "region-b"
)

type bcSelector struct {
	MatchLabels      map[string]string `yaml:"matchLabels"`
	MatchExpressions []struct {
		Key      string   `yaml:"key"`
		Operator string   `yaml:"operator"`
		Values   []string `yaml:"values"`
	} `yaml:"matchExpressions"`
}

type bcPort struct {
	Port     string `yaml:"port"`
	Protocol string `yaml:"protocol"`
}

type bcFrom struct {
	IPBlock           map[string]any `yaml:"ipBlock"`
	NamespaceSelector *bcSelector    `yaml:"namespaceSelector"`
	PodSelector       *bcSelector    `yaml:"podSelector"`
}

type bcRule struct {
	From          []bcFrom     `yaml:"from"`
	Ports         []bcPort     `yaml:"ports"`
	FromEndpoints []bcSelector `yaml:"fromEndpoints"`
	ToPorts       []struct {
		Ports []bcPort `yaml:"ports"`
	} `yaml:"toPorts"`
}

type bcSpec struct {
	Description       any         `yaml:"description"`
	PolicyTypes       []string    `yaml:"policyTypes"`
	PodSelector       *bcSelector `yaml:"podSelector"`
	EndpointSelector  *bcSelector `yaml:"endpointSelector"`
	Ingress           []bcRule    `yaml:"ingress"`
	IngressDeny       []bcRule    `yaml:"ingressDeny"`
	Egress            any         `yaml:"egress"`
	EnableDefaultDeny struct {
		Ingress *bool `yaml:"ingress"`
		Egress  *bool `yaml:"egress"`
	} `yaml:"enableDefaultDeny"`
}

type bcPolicy struct {
	kind, name, namespace string
	spec                  bcSpec
}

type bcPod struct {
	ns, sa, cluster string
	labels          map[string]string
}

func bcAPod(ns string, labels map[string]string) bcPod {
	return bcPod{ns: ns, sa: "default", cluster: bcHere, labels: labels}
}

func (p bcPod) as(sa string) bcPod      { p.sa = sa; return p }
func (p bcPod) in(cluster string) bcPod { p.cluster = cluster; return p }
func bcApp(name string) map[string]string {
	return map[string]string{"app.kubernetes.io/instance": name}
}

// identity is what Cilium knows of a Pod.
func (p bcPod) identity() map[string]string {
	out := map[string]string{}
	maps.Copy(out, p.labels)
	out["io.kubernetes.pod.namespace"] = p.ns
	out["io.cilium.k8s.policy.cluster"] = p.cluster
	out["io.cilium.k8s.policy.serviceaccount"] = p.sa
	return out
}

func bcKey(k string) string {
	return strings.TrimPrefix(strings.TrimPrefix(k, "k8s:"), "any:")
}

func (s *bcSelector) match(t *testing.T, labels map[string]string) bool {
	t.Helper()
	for k, want := range s.MatchLabels {
		if got, has := labels[bcKey(k)]; !has || got != want {
			return false
		}
	}
	for _, e := range s.MatchExpressions {
		got, has := labels[bcKey(e.Key)]
		ok := false
		switch e.Operator {
		case "In":
			ok = has && slices.Contains(e.Values, got)
		case "NotIn":
			ok = !has || !slices.Contains(e.Values, got)
		case "Exists":
			ok = has
		case "DoesNotExist":
			ok = !has
		default:
			t.Fatalf("a selector has the operator %q", e.Operator)
		}
		if !ok {
			return false
		}
	}
	return true
}

// endpoint: a Cilium selector that names no namespace means the policy's own.
func (s *bcSelector) endpoint(t *testing.T, p bcPod, own string) bool {
	t.Helper()
	named := false
	for k := range s.MatchLabels {
		named = named || strings.Contains(k, "io.kubernetes.pod.namespace")
	}
	for _, e := range s.MatchExpressions {
		named = named || strings.Contains(e.Key, "io.kubernetes.pod.namespace")
	}
	return (named || p.ns == own) && s.match(t, p.identity())
}

func (f bcFrom) admits(t *testing.T, p bcPod, own string) bool {
	t.Helper()
	switch {
	case f.IPBlock != nil || p.cluster != bcHere:
		return false
	case f.NamespaceSelector != nil:
		if !f.NamespaceSelector.match(t, map[string]string{"kubernetes.io/metadata.name": p.ns}) {
			return false
		}
	case p.ns != own:
		return false
	}
	return f.PodSelector == nil || f.PodSelector.match(t, p.labels)
}

func bcOnPort(ports []bcPort, port int) bool {
	return len(ports) == 0 || slices.ContainsFunc(ports, func(x bcPort) bool { return x.Port == strconv.Itoa(port) })
}

func bcCiliumAdmits(t *testing.T, rules []bcRule, p bcPod, own string, port int) bool {
	t.Helper()
	for _, r := range rules {
		var ports []bcPort
		for _, tp := range r.ToPorts {
			ports = append(ports, tp.Ports...)
		}
		if bcOnPort(ports, port) && slices.ContainsFunc(r.FromEndpoints, func(s bcSelector) bool { return s.endpoint(t, p, own) }) {
			return true
		}
	}
	return false
}

func bcConnects(t *testing.T, policies []bcPolicy, target, p bcPod, port int) bool {
	t.Helper()
	held, allowed := false, false
	for _, d := range policies {
		if d.namespace != target.ns {
			continue
		}
		if d.kind == "NetworkPolicy" {
			if !d.spec.PodSelector.match(t, target.labels) || (len(d.spec.PolicyTypes) > 0 && !slices.Contains(d.spec.PolicyTypes, "Ingress")) {
				continue
			}
			held = true
			for _, r := range d.spec.Ingress {
				if bcOnPort(r.Ports, port) && (len(r.From) == 0 || slices.ContainsFunc(r.From, func(f bcFrom) bool { return f.admits(t, p, d.namespace) })) {
					allowed = true
				}
			}
			continue
		}
		if !d.spec.EndpointSelector.match(t, target.identity()) {
			continue
		}
		if bcCiliumAdmits(t, d.spec.IngressDeny, p, d.namespace, port) {
			return false
		}
		held = held || d.spec.EnableDefaultDeny.Ingress == nil || *d.spec.EnableDefaultDeny.Ingress
		allowed = allowed || bcCiliumAdmits(t, d.spec.Ingress, p, d.namespace, port)
	}
	return allowed || !held
}

// bcJudge asks the questions and counts them.
type bcJudge struct {
	t      *testing.T
	helm   string
	chart  string
	checks int
}

func (j *bcJudge) want(shape string, policies []bcPolicy, cluster string, yes bool, who string, p bcPod, port int) {
	j.t.Helper()
	j.checks++
	if len(policies) == 0 {
		j.t.Fatalf("%s: no network policy renders", shape)
	}
	target := bcAPod(policies[0].namespace, map[string]string{"cnpg.io/cluster": cluster})
	if bcConnects(j.t, policies, target, p, port) != yes {
		verb := "REACHES"
		if yes {
			verb = "does NOT reach"
		}
		j.t.Errorf("%s: %s %s %s:%d", shape, who, verb, cluster, port)
	}
}

func bcDocs(t *testing.T, raw []byte) []map[string]any {
	t.Helper()
	var docs []map[string]any
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var d map[string]any
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			return docs
		}
		if err != nil {
			t.Fatalf("yaml: %v", err)
		}
		if d != nil {
			docs = append(docs, d)
		}
	}
}

func (j *bcJudge) render(release, ns string, values map[string]any, cilium bool) []bcPolicy {
	j.t.Helper()
	raw, err := yaml.Marshal(values)
	if err != nil {
		j.t.Fatal(err)
	}
	file := filepath.Join(j.t.TempDir(), "values.yaml")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		j.t.Fatal(err)
	}
	args := []string{"template", release, j.chart, "--namespace", ns, "-f", file, "--api-versions", "postgresql.cnpg.io/v1"}
	if cilium {
		args = append(args, "--api-versions", "cilium.io/v2")
	}
	var stderr bytes.Buffer
	cmd := exec.Command(j.helm, args...) //nolint:gosec // G204: helm over a chart of the tree with values this test wrote
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		j.t.Fatalf("the render of %s: %v\n%s", release, err, stderr.String())
	}
	var policies []bcPolicy
	for _, d := range bcDocs(j.t, out) {
		kind, _ := d["kind"].(string)
		if kind != "NetworkPolicy" && kind != "CiliumNetworkPolicy" {
			continue
		}
		meta, _ := d["metadata"].(map[string]any)
		p := bcPolicy{kind: kind}
		p.name, _ = meta["name"].(string)
		p.namespace, _ = meta["namespace"].(string)
		spec, err := yaml.Marshal(d["spec"])
		if err != nil {
			j.t.Fatal(err)
		}
		dec := yaml.NewDecoder(bytes.NewReader(spec))
		dec.KnownFields(true)
		if err := dec.Decode(&p.spec); err != nil {
			j.t.Fatalf("%s %s: the reader does not know this policy: %v", kind, p.name, err)
		}
		if (kind == "NetworkPolicy" && p.spec.PodSelector == nil) || (kind == "CiliumNetworkPolicy" && p.spec.EndpointSelector == nil) {
			j.t.Fatalf("%s %s names no Pod it is about", kind, p.name)
		}
		policies = append(policies, p)
	}
	return policies
}

var (
	bcOperator = bcAPod("cnpg-system", map[string]string{"app.kubernetes.io/name": "cloudnative-pg"})
	bcMeter    = bcAPod("opentelemetry", map[string]string{"app.kubernetes.io/name": "opentelemetry-collector"})
	bcStore    = bcAPod("openbao", map[string]string{"app.kubernetes.io/name": "openbao", "component": "server"}).as("openbao")
)

// bcValues is an instance of an Organization with one bound application.
func bcValues(application string, topology map[string]any) map[string]any {
	return map[string]any{
		"instance": map[string]any{"name": "my-db", "namespace": "acme"},
		"databases": []any{
			map[string]any{
				"name": "pay", "capability": "postgres", "contract": "v1", "alias": "database",
				"consumer": map[string]any{"blueprint": "bp-fingate", "application": application, "namespace": "acme", "mode": "shared"},
				"binding":  map[string]any{"path": "mounted/data/acme/shared/binding-database/e1"},
			},
			map[string]any{"name": "wiki", "owner": "wiki", "reflect": map[string]any{"secretName": "wiki-db", "namespaces": []any{"wiki-ns"}}},
		},
		"databaseCredentials": map[string]any{"static": []any{
			map[string]any{"serviceAccount": "reports", "namespace": "acme", "database": "pay", "role": "pay_ro"},
		}},
		"topology": topology,
	}
}

// bcSameOrg is the Organization's own rule: every Pod of its namespace to every other.
var bcSameOrg = bcPolicy{kind: "NetworkPolicy", name: "allow-same-org", namespace: "acme",
	spec: bcSpec{PodSelector: &bcSelector{}, Ingress: []bcRule{{From: []bcFrom{{PodSelector: &bcSelector{}}}}}}}

func bcSingleton(instances int) map[string]any {
	return map[string]any{"mode": "singleton", "instances": instances}
}

func bcPair(side string) map[string]any {
	return map[string]any{
		"mode": "active-hot-standby", "side": side, "instances": 3,
		"primary": map[string]any{"region": "region-one"}, "replica": map[string]any{"region": "region-two"},
		"replication":   map[string]any{"mode": "sync", "sync": map[string]any{"commit": "remote_apply", "numSync": 1}},
		"networkPolicy": map[string]any{"crossRegionPeerClusters": []any{bcPeer}},
	}
}

func (j *bcJudge) organization(shape string, topology map[string]any, cluster string, regions ...string) []bcPolicy {
	j.t.Helper()
	v := bcValues("pay-app", topology)
	if side, ok := topology["side"]; ok {
		self := "rb"
		if side == "primary" {
			self = "ra"
		}
		v["secretRegions"] = map[string]any{"selfRegion": self, "regions": `["ra","rb"]`}
	}
	pol := append(j.render("my-db", "acme", v, true), bcSameOrg)
	other := bcApp("other-db")
	other["cnpg.io/cluster"] = "other-db"
	for _, where := range regions {
		for _, c := range []struct {
			yes bool
			who string
			p   bcPod
		}{
			{true, "the bound application", bcAPod("acme", bcApp("pay-app"))},
			{true, "the bound application's release in region A", bcAPod("acme", bcApp("pay-app-rtz-a"))},
			{true, "the bound application's release in region B", bcAPod("acme", bcApp("pay-app-rtz-b"))},
			{true, "the namespace a credential is reflected to", bcAPod("wiki-ns", bcApp("anything"))},
			{true, "the service account with a login of its own", bcAPod("acme", bcApp("jobs")).as("reports")},
			{true, "an instance of the database", bcAPod("acme", map[string]string{"cnpg.io/cluster": cluster})},
			{true, "an access session", bcAPod("acme", map[string]string{"access.openova.io/session": "true"})},
			{false, "an unbound Pod of the namespace", bcAPod("acme", nil)},
			{false, "an unbound application of the namespace", bcAPod("acme", bcApp("other-app"))},
			{false, "another database of the namespace", bcAPod("acme", other)},
			{false, "the bound application's name in another namespace", bcAPod("elsewhere", bcApp("pay-app"))},
			{false, "that service account's name in another namespace", bcAPod("elsewhere", nil).as("reports")},
			{false, "a Pod of another namespace", bcAPod("elsewhere", nil)},
		} {
			j.want(shape+", from "+where, pol, cluster, c.yes, c.who, c.p.in(where), bcSQL)
		}
	}
	j.want(shape, pol, cluster, true, "the function test", bcAPod("acme", bcApp("my-db")), bcSQL)
	j.want(shape, pol, cluster, true, "the secret store", bcStore, bcSQL)
	j.want(shape, pol, cluster, true, "the database operator", bcOperator, bcStatus)
	j.want(shape, pol, cluster, true, "the database operator", bcOperator, bcMetrics)
	j.want(shape, pol, cluster, true, "the metrics collector", bcMeter, bcMetrics)
	j.want(shape, pol, cluster, false, "the database operator", bcOperator, bcSQL)
	j.want(shape, pol, cluster, false, "the metrics collector", bcMeter, bcSQL)
	return pol
}

// newBCJudge finds helm and the chart, its dependencies built.
func newBCJudge(t *testing.T) *bcJudge {
	t.Helper()
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	chart := os.Getenv("BOUND_CONSUMERS_CHART")
	if _, err := exec.LookPath(helmBin); err != nil {
		if chart != "" {
			t.Fatalf("helm not on PATH: %v", err)
		}
		t.Skipf("helm not on PATH (%v)", err)
	}
	if chart == "" {
		chart = filepath.Join(repoRoot(t), "platform", "postgres", "chart")
		ensureChartDeps(t, helmBin, chart)
	}
	return &bcJudge{t: t, helm: helmBin, chart: chart}
}

func TestBoundConsumers_AnInstanceOfAnOrganization(t *testing.T) {
	j := newBCJudge(t)
	j.organization("one region", bcSingleton(1), "my-db", bcHere)
	three := j.organization("one region, three instances", bcSingleton(3), "my-db", bcHere)
	j.want("one region, three instances", three, "my-db", true, "an instance of the database",
		bcAPod("acme", map[string]string{"cnpg.io/cluster": "my-db"}), bcStatus)

	one := j.organization("a pair, primary half", bcPair("primary"), "my-db", bcHere, bcPeer)
	two := j.organization("a pair, replica half", bcPair("secondary"), "my-db-replica", bcHere, bcPeer)
	j.want("a pair, primary half", one, "my-db", true, "the standby of the other region",
		bcAPod("acme", map[string]string{"cnpg.io/cluster": "my-db-replica"}).in(bcPeer), bcSQL)
	j.want("a pair, replica half", two, "my-db-replica", true, "the returning primary of the other region",
		bcAPod("acme", map[string]string{"cnpg.io/cluster": "my-db"}).in(bcPeer), bcSQL)
	j.want("a pair", one, "my-db", false, "a region that is no peer", bcAPod("acme", bcApp("pay-app")).in("region-z"), bcSQL)

	// Without Cilium the Kubernetes rule stands alone and names the same consumers.
	plain := j.render("my-db", "acme", bcValues("pay-app", bcSingleton(1)), false)
	j.want("without Cilium", plain, "my-db", true, "the bound application", bcAPod("acme", bcApp("pay-app")), bcSQL)
	j.want("without Cilium", plain, "my-db", false, "an unbound Pod", bcAPod("acme", bcApp("other-app")), bcSQL)
	for _, p := range plain {
		if p.kind != "NetworkPolicy" {
			t.Errorf("without Cilium: the %s %s renders", p.kind, p.name)
		}
	}
	t.Logf("%d connections judged", j.checks)
}

type bcConsumer struct {
	who string
	p   bcPod
}

// bcPlatform is each platform database's slot, the name of its release, its
// instance, and every Pod that opens a connection to it, by hand from the charts.
var bcPlatform = []struct {
	slot, release, instance string
	consumers               []bcConsumer
}{
	{"16a-bp-postgres-shared.yaml", "bp-postgres-shared", "shared-pg", []bcConsumer{
		{"Keycloak", bcAPod("keycloak", bcApp("keycloak")).as("keycloak")},
		{"Harbor core", bcAPod("harbor", map[string]string{"app": "harbor", "component": "core"}).as("harbor-core")},
	}},
	{"16c-bp-postgres-shared-b.yaml", "bp-postgres-shared-b", "shared-pg-b", []bcConsumer{
		{"Grafana", bcAPod("grafana", bcApp("grafana")).as("grafana")},
		{"PowerDNS", bcAPod("powerdns", bcApp("powerdns")).as("powerdns")},
		{"PowerDNS-Admin", bcAPod("powerdns-admin", bcApp("powerdns-admin")).as("powerdns-admin")},
	}},
	{"16d-bp-postgres-shared-c.yaml", "bp-postgres-shared-c", "shared-pg-c", []bcConsumer{
		{"the services of the Organizations", bcAPod("org-services", map[string]string{"app": "billing"})},
		{"FerretDB", bcAPod("org-services", map[string]string{"app": "ferretdb"})},
		{"OpenOva Flow", bcAPod("catalyst-system", map[string]string{"app.kubernetes.io/name": "openova-flow-server"})},
	}},
}

var (
	bcVariable  = regexp.MustCompile(`\$\{(\w+)(?::[-=]([^}]*))?\}`)
	bcComment   = regexp.MustCompile(`(?m)(^|\s)#.*$`)
	bcSeparator = regexp.MustCompile(`(?m)^---\s*$`)
	bcTarget    = regexp.MustCompile(`(?m)^  targetNamespace:\s*(\S+)`)
	bcHost      = regexp.MustCompile(`\b(shared-pg(?:-[a-z])?)-(?:mesh-)?rw\b`)
	bcListed    = regexp.MustCompile(`(?m)^    - name:\s*(\S+)`)
)

// bcSlotRelease is the HelmRelease of a slot that carries databases, the
// variables replaced as Flux replaces them.
func bcSlotRelease(t *testing.T, kit, slot string, vars map[string]string) (release, namespace string, values map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(kit, slot)) //nolint:gosec // G304: a slot of the tree
	if err != nil {
		t.Fatal(err)
	}
	text := bcVariable.ReplaceAllStringFunc(string(raw), func(m string) string {
		g := bcVariable.FindStringSubmatch(m)
		if v, ok := vars[g[1]]; ok {
			return v
		}
		return g[2]
	})
	for _, d := range bcDocs(t, []byte(text)) {
		spec, _ := d["spec"].(map[string]any)
		values, _ := spec["values"].(map[string]any)
		if dbs, _ := values["databases"].([]any); d["kind"] != "HelmRelease" || len(dbs) == 0 {
			continue
		}
		release, _ = spec["releaseName"].(string)
		if release == "" {
			release, _ = d["metadata"].(map[string]any)["name"].(string)
		}
		namespace, _ = spec["targetNamespace"].(string)
		return release, namespace, values
	}
	t.Fatalf("%s holds no HelmRelease with databases", slot)
	return "", "", nil
}

// bcDialled reads the kit: instance -> the namespaces of the releases that name
// its host or wait for it -> the slot.
func bcDialled(t *testing.T, kit string) map[string]map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(kit, "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no slot under %s (%v)", kit, err)
	}
	dialled := map[string]map[string]string{}
	for _, f := range files {
		name := filepath.Base(f)
		raw, err := os.ReadFile(f) //nolint:gosec // G304: a slot of the tree
		if err != nil {
			t.Fatal(err)
		}
		for _, doc := range bcSeparator.Split(bcComment.ReplaceAllString(string(raw), ""), -1) {
			instances := map[string]bool{}
			for _, m := range bcHost.FindAllStringSubmatch(doc, -1) {
				instances[m[1]] = true
			}
			for _, m := range bcListed.FindAllStringSubmatch(doc, -1) {
				for _, db := range bcPlatform {
					// Gitea waits for the slot and has a database of its own (ADR-0027).
					if m[1] == db.release && name != "10-gitea.yaml" {
						instances[db.instance] = true
					}
				}
			}
			ns := bcTarget.FindStringSubmatch(doc)
			for inst := range instances {
				if ns == nil {
					t.Errorf("%s names %s in a document without a target namespace", name, inst)
					continue
				}
				if dialled[inst] == nil {
					dialled[inst] = map[string]string{}
				}
				dialled[inst][ns[1]] = name
			}
		}
	}
	return dialled
}

func TestBoundConsumers_ThePlatformDatabases(t *testing.T) {
	j := newBCJudge(t)
	kit := filepath.Join(repoRoot(t), "clusters", "_template", "bootstrap-kit")
	dialled := bcDialled(t, kit)
	if len(dialled) != len(bcPlatform) {
		t.Fatalf("the kit's slots name only %v: the search for the hosts is blind", slices.Sorted(maps.Keys(dialled)))
	}
	pair := func(role, label string) map[string]string {
		return map[string]string{
			"SOVEREIGN_ENABLE_CNPG_PAIR": "true", "SOVEREIGN_REGION_ROLE": role, "SOVEREIGN_REGION_CANONICAL_LABEL": label,
			"SOVEREIGN_PRIMARY_REGION": "region-one", "SOVEREIGN_REPLICA_REGION": "region-two",
			"SOVEREIGN_REGIONS_JSON": `["ra","rb"]`, "SOVEREIGN_PEER_CLUSTERMESH_NAMES": `["` + bcPeer + `"]`,
		}
	}
	for _, db := range bcPlatform {
		for _, shape := range []struct {
			name    string
			vars    map[string]string
			regions []string
		}{
			{"one region", map[string]string{}, []string{bcHere}},
			{"a pair, primary region", pair("primary", "ra"), []string{bcHere, bcPeer}},
			{"a pair, second region", pair("secondary", "rb"), []string{bcHere, bcPeer}},
		} {
			tag := db.instance + ", " + shape.name
			shape.vars["SOVEREIGN_ENABLE_SHARED_PG"] = "true"
			release, target, values := bcSlotRelease(t, kit, db.slot, shape.vars)
			values["enabled"] = true
			instance, _ := values["instance"].(map[string]any)
			ns, _ := instance["namespace"].(string)
			if instance["name"] != db.instance || ns == "" {
				t.Fatalf("%s: the slot's instance is %v, want %s", tag, instance, db.instance)
			}
			if target == "" {
				target = ns
			}
			pol := j.render(release, target, values, true)
			clusters := map[string]bool{}
			for _, p := range pol {
				if c := ""; p.kind == "NetworkPolicy" {
					if c = p.spec.PodSelector.MatchLabels["cnpg.io/cluster"]; c != "" {
						clusters[c] = true
					}
				}
			}
			names := slices.Sorted(maps.Keys(clusters))
			if len(names) != 1 {
				t.Errorf("%s: the policies select %v, want one Cluster", tag, names)
				continue
			}
			for _, region := range shape.regions {
				for _, c := range db.consumers {
					j.want(tag, pol, names[0], true, c.who+" of "+region, c.p.in(region), bcSQL)
				}
				for n, by := range dialled[db.instance] {
					if n != ns {
						j.want(tag, pol, names[0], true, fmt.Sprintf("the release of %s (%s) of %s", by, n, region), bcAPod(n, nil).in(region), bcSQL)
					}
				}
				j.want(tag, pol, names[0], false, "an unbound namespace of "+region, bcAPod("acme", nil).in(region), bcSQL)
				j.want(tag, pol, names[0], false, "an unbound Pod beside it of "+region, bcAPod(ns, bcApp("other")).in(region), bcSQL)
			}
			j.want(tag, pol, names[0], true, "the secret store", bcStore, bcSQL)
			j.want(tag, pol, names[0], true, "the function test", bcAPod(ns, bcApp(release)), bcSQL)
			j.want(tag, pol, names[0], true, "the database operator", bcOperator, bcStatus)
			j.want(tag, pol, names[0], true, "the metrics collector", bcMeter, bcMetrics)
		}
	}
	t.Logf("%d connections judged; the kit's releases that dial a platform database: %v", j.checks, dialled)
}

// bcRelease is HRNameFor, then shortReleaseName, of the application controller.
func bcRelease(name, token string) string {
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	n := strings.ToLower(name + "-" + token)
	if len(n) > 63 {
		n = strings.TrimRight(n[:57], "-") + "-" + sum(name + "\x00" + token)[:5]
	}
	if len(n) > 53 {
		n = n[:40] + "-" + sum(n)[:12]
	}
	return n
}

func TestBoundConsumers_TheReleaseNames(t *testing.T) {
	j := newBCJudge(t)
	for _, size := range []int{7, 47, 48, 57, 58, 63} {
		name := strings.Repeat("payments-", 8)[:size-1] + "x"
		shape := fmt.Sprintf("a name of %d characters", size)
		pol := append(j.render("my-db", "acme", bcValues(name, bcSingleton(1)), true), bcSameOrg)
		for _, token := range []string{"rtz-A", "rtz-B", "mgmt-A", "mgmt-B", "dmz-A", "dmz-B"} {
			j.want(shape, pol, "my-db", true, "the release of "+token, bcAPod("acme", bcApp(bcRelease(name, token))), bcSQL)
		}
		j.want(shape, pol, "my-db", true, "the bare name", bcAPod("acme", bcApp(name)), bcSQL)
		j.want(shape, pol, "my-db", false, "a neighbour's release", bcAPod("acme", bcApp(bcRelease(name+"y", "rtz-A"))), bcSQL)
	}
	t.Logf("%d connections judged", j.checks)
}
