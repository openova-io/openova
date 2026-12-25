package chartupgrade

// The case of bp-powerdns (run by platform/powerdns/chart/tests/
// upgrade-over-deployed.sh), NET-187. Two objects a Sovereign holds change:
// the ConfigMap dnsdist-config, whose one backend moves from port 5353 of the
// powerdns Service (a port that Service does not declare, so dnsdist never
// reached PowerDNS) to its DNS port 53; and the DaemonSet dnsdist, whose Pod
// template carries the checksum of that configuration, so its Pods roll and
// read the new one. The chart under test applies over a fresh install and over
// each release that carries keep on its Secret (pdnsKeptFrom: 1.2.35, the
// release of SEC-239 and the pin of kit slot 11); the Pods of dnsdist roll
// exactly when its configuration changes.
//
// Each chart is rendered with the block dnsdist of kit slot 11 at the same
// commit, with POWERDNS_DNSDIST_HOSTPORT=true as the reference cloud's
// substitutes set it (the DaemonSet with host port 53 on every node).
//
// The known answer: the release 1.2.33 (the one the Sovereign ran on 27 Nov
// 2026, gate records hw307-20261127T143743Z-596b and
// hw307-20261127T174728Z-1f8f) sends dnsdist's queries to port 5353.
//
// What it cannot see: the old releases carry the Secret powerdns-api-credentials
// over by a lookup of the live Secret, which helm template cannot do, so their
// renders get a key by value (pdnsValues); since SEC-235 the chart renders no
// Secret of its own, and the case proves that the upgrade sends no Secret a new
// value and that Helm keeps the one that leaves the manifest. Nor does it see
// the defaults the API server adds to the live objects, or dnsdist reaching the
// server (the gate check NET-G19 on the Sovereign shows that).

// The case of bp-powerdns, run by platform/powerdns/chart/tests/
// api-credentials-kept.sh (SEC-239, SEC-235). Before Helm deletes an object
// that left the manifest it reads helm.sh/resource-policy on the LIVE object
// (Helm v3.18.4 pkg/kube/client.go 436-454). The chart under test (SEC-235)
// renders no Secret powerdns-api-credentials: its ExternalSecret of that name
// takes the kept Secret over once the seed Job has written the Secret's two
// values into the store. Deployed: each release of pdnsKeptFrom; every release
// since 1.2.10 renders the same Secret, and 1.2.35 is the first with keep
// (SEC-239 merged while Chart.yaml still read 1.2.34, the release of NET-187).
// helm template has no cluster: the values set here (pdnsLiveValues) stand in
// for those its lookup reads back from the live Secret. Known answer: from
// 1.2.33 and 1.2.34 live, the release under test deletes the Secret (gap G4 of
// the spike SEC-227), so a Sovereign must run 1.2.35 before it. Not seen: the
// Helm that Flux's helm-controller embeds, and the reflector's copies of the
// Secret.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const (
	pdnsChart     = "platform/powerdns/chart"
	pdnsSlot      = "clusters/_template/bootstrap-kit/11-powerdns.yaml"
	pdnsRelease   = "powerdns"
	pdnsConfig    = "ConfigMap/dnsdist-config"
	pdnsDaemonSet = "DaemonSet/dnsdist"
	pdnsHostPort  = "${POWERDNS_DNSDIST_HOSTPORT:=false}"
	// The switch of the move to the edge balancer (NET-186): false, the value
	// an installed Sovereign keeps, so the DaemonSet stays on every node.
	pdnsEdgeOnly = "${POWERDNS_DNSDIST_EDGE_ONLY:=false}"
	// The one backend line of dnsdist.conf before and after the change.
	pdnsBackendOld = `newServer({ address = backend .. ":5353", name = 'powerdns-auth' })`
	pdnsBackendNew = `newServer({ address = backend .. ":53", name = 'powerdns-auth' })`
)

// The values of the old releases' renders: a fixed key in place of the lookup
// of the live Secret (see above). The chart under test reads neither.
var pdnsValues = []string{"--set", "powerdns.apiKey=k-net187", "--set", "powerdns.webserverPassword=w-net187"}

// pdnsOld renders a release of the history with the block dnsdist of slot 11
// at its commit.
func pdnsOld(t *testing.T, root, v string) map[string]Object {
	t.Helper()
	c := releaseCommit(t, root, pdnsChart, v)
	t.Logf("%s: the chart and slot 11 at commit %s", v, c)
	values := pdnsSlotValues(t, []byte(git(t, root, "show", c+":"+pdnsSlot)))
	return render(t, withDependencies(t, extract(t, root, pdnsChart, c)), pdnsRelease, append(append([]string{}, pdnsValues...), "-f", values))
}

// pdnsUnderTest is the chart under test with its dependencies built where it
// is: its library dependency is a path relative to the chart's folder
// (file://../../secrets-lib/chart), which a copy elsewhere cannot resolve;
// charts/ and Chart.lock are not tracked.
func pdnsUnderTest(t *testing.T, root string) string {
	t.Helper()
	chart := chartUnderTest(root, pdnsChart)
	t.Logf("the chart under test: %s", chart)
	return withDependencies(t, chart)
}

func TestPowerDNSAppliesOverEveryState(t *testing.T) {
	root := needTools(t)
	renders := map[string]map[string]Object{}
	for _, v := range append([]string{"1.2.33"}, pdnsKeptFrom...) {
		renders[v] = pdnsOld(t, root, v)
	}
	slot, err := os.ReadFile(filepath.Join(root, pdnsSlot)) // #nosec G304 -- a slot file of the repository
	if err != nil {
		t.Fatal(err)
	}
	next := render(t, pdnsUnderTest(t, root), pdnsRelease, append(append([]string{}, pdnsValues...), "-f", pdnsSlotValues(t, slot)))

	t.Run("known answer: 1.2.33 sends dnsdist's queries to port 5353", func(t *testing.T) {
		if got := backendLine(t, renders["1.2.33"][pdnsConfig]); got != pdnsBackendOld {
			t.Errorf("%s of 1.2.33: backend %q, want %q", pdnsConfig, got, pdnsBackendOld)
		}
	})
	t.Run("fresh install", func(t *testing.T) { pdnsCheck(t, nil, nil, next) })
	for _, v := range pdnsKeptFrom {
		t.Run(v+" deployed and live", func(t *testing.T) { pdnsCheck(t, renders[v], renders[v], next) })
	}
}

// pdnsCheck: every object the model judges applies and becomes the new render;
// dnsdist's backend is port 53; when a release is live the DaemonSet's Pods
// roll exactly when dnsdist's configuration changes, no Secret gets a new
// value, and Helm keeps a Secret that leaves the manifest.
func pdnsCheck(t *testing.T, deployed, live, next map[string]Object) {
	t.Helper()
	outcomes := map[string]Outcome{}
	var unjudged []string
	for k, m := range next {
		if !kinds.Recognizes(m.GVK) {
			unjudged = append(unjudged, k)
			continue
		}
		o, err := Upgrade(objPtr(deployed[k]), objPtr(live[k]), m)
		if err != nil {
			t.Fatal(err)
		}
		outcomes[k] = o
	}
	sort.Strings(unjudged)
	t.Logf("not judged (kinds the model does not hold): %v", unjudged)
	converges(t, outcomes, next)
	for _, k := range []string{pdnsConfig, pdnsDaemonSet} {
		if _, ok := outcomes[k]; !ok {
			t.Fatalf("the new render has no %s", k)
		}
	}
	if got := backendLine(t, outcomes[pdnsConfig].Object); got != pdnsBackendNew {
		t.Errorf("%s after the upgrade: backend %q, want %q", pdnsConfig, got, pdnsBackendNew)
	}
	if live == nil {
		return
	}
	before, after := podChecksum(t, live[pdnsDaemonSet]), podChecksum(t, outcomes[pdnsDaemonSet].Object)
	confChanged := dnsdistConf(t, live[pdnsConfig]) != dnsdistConf(t, outcomes[pdnsConfig].Object)
	switch {
	case confChanged && before == after:
		t.Errorf("%s: checksum/config stays %q: the running dnsdist keeps the configuration it read at start", pdnsDaemonSet, before)
	case !confChanged && before != after:
		t.Errorf("%s: checksum/config %s -> %s with the same configuration: the Pods roll for nothing", pdnsDaemonSet, before, after)
	default:
		t.Logf("%s: configuration changed %v, checksum/config %s -> %s", pdnsDaemonSet, confChanged, before, after)
	}
	secrets := 0
	for k, l := range live {
		if l.GVK.Kind != "Secret" {
			continue
		}
		secrets++
		o, ok := outcomes[k]
		if !ok {
			if helmDeletes(t, deployed, next, stored(t, l)) {
				t.Errorf("%s: not in the new release and not kept, Helm deletes it", k)
			} else if _, es := next["ExternalSecret/"+l.Name]; !es {
				t.Errorf("%s: kept by Helm, but no ExternalSecret of the new release takes it over", k)
			}
			continue
		}
		if a, b := secretData(t, l), secretData(t, o.Object); !reflect.DeepEqual(a, b) {
			t.Errorf("%s: the upgrade changes the value of the Secret", k)
		}
	}
	if secrets == 0 {
		t.Errorf("the live release holds no Secret: the value check judged nothing")
	}
}

// pdnsSlotValues writes the block dnsdist of the HelmRelease bp-powerdns of a
// slot file into a values file, with the host-port switch substituted as the
// reference cloud sets it.
func pdnsSlotValues(t *testing.T, slot []byte) string {
	t.Helper()
	r := utilyaml.NewYAMLReader(bufio.NewReader(bytes.NewReader(slot)))
	var found map[string]any
	for {
		doc, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		var hr struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec struct {
				Values map[string]any `json:"values"`
			} `json:"spec"`
		}
		doc = bytes.ReplaceAll(doc, []byte(pdnsHostPort), []byte("true"))
		doc = bytes.ReplaceAll(doc, []byte(pdnsEdgeOnly), []byte("false"))
		if err := yaml.Unmarshal(doc, &hr); err != nil {
			t.Fatal(err)
		}
		if hr.Kind == "HelmRelease" && hr.Metadata.Name == "bp-powerdns" {
			found = hr.Spec.Values
		}
	}
	if found == nil {
		t.Fatalf("%s: no HelmRelease bp-powerdns", pdnsSlot)
	}
	block, ok := found["dnsdist"]
	if !ok {
		t.Fatalf("%s: the values of bp-powerdns have no block dnsdist", pdnsSlot)
	}
	b, err := yaml.Marshal(map[string]any{"dnsdist": block})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte("hostPortMode: true")) || bytes.Contains(b, []byte("${")) {
		t.Fatalf("%s: the block dnsdist is not the host-port DaemonSet with every substitution made:\n%s", pdnsSlot, b)
	}
	f := filepath.Join(t.TempDir(), "slot-11.yaml")
	if err := os.WriteFile(f, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return f
}

// backendLine is the one newServer line of dnsdist.conf that is not a comment.
func backendLine(t *testing.T, o Object) string {
	t.Helper()
	var c corev1.ConfigMap
	if err := json.Unmarshal(o.JSON, &c); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, l := range strings.Split(c.Data["dnsdist.conf"], "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "newServer(") {
			lines = append(lines, l)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("%s: dnsdist.conf holds %d newServer lines, want 1: %q", o.Key(), len(lines), lines)
	}
	return lines[0]
}

// dnsdistConf is the file dnsdist.conf of the ConfigMap.
func dnsdistConf(t *testing.T, o Object) string {
	t.Helper()
	var c corev1.ConfigMap
	if err := json.Unmarshal(o.JSON, &c); err != nil {
		t.Fatal(err)
	}
	conf, ok := c.Data["dnsdist.conf"]
	if !ok {
		t.Fatalf("%s holds no dnsdist.conf", o.Key())
	}
	return conf
}

func podChecksum(t *testing.T, o Object) string {
	t.Helper()
	var d appsv1.DaemonSet
	if err := json.Unmarshal(o.JSON, &d); err != nil {
		t.Fatal(err)
	}
	sum := d.Spec.Template.Annotations["checksum/config"]
	if sum == "" {
		t.Fatalf("%s: the Pod template has no checksum/config", o.Key())
	}
	return sum
}

func secretData(t *testing.T, o Object) map[string]string {
	t.Helper()
	var s corev1.Secret
	if err := json.Unmarshal(o.JSON, &s); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for k, v := range s.Data {
		out[k] = string(v)
	}
	for k, v := range s.StringData {
		out[k] = v
	}
	return out
}

// The case of SEC-239 and SEC-235 (see the head of this file).
const (
	pdnsSecret                 = "Secret/powerdns-api-credentials"
	pdnsExternalSecret         = "ExternalSecret/powerdns-api-credentials"
	pdnsKeyValue, pdnsWebValue = "live-api-key", "live-webserver-password"
)

// The values that stand in for those the lookup of an old release reads back
// from the live Secret.
var pdnsLiveValues = []string{"--set", "powerdns.apiKey=" + pdnsKeyValue, "--set", "powerdns.webserverPassword=" + pdnsWebValue}

// The releases that carry keep on the Secret (SEC-239), one of which a
// Sovereign runs when the release of SEC-235 lands: 1.2.35, the pin of kit
// slot 11. The releases before it, which delete the Secret (the known answer).
var (
	pdnsKeptFrom    = []string{"1.2.35"}
	pdnsDeletedFrom = []string{"1.2.33", "1.2.34"}
)

func TestPowerDNSCredentialsKeptOverDeployed(t *testing.T) {
	root := needTools(t)
	next := render(t, pdnsUnderTest(t, root), pdnsRelease, nil)
	if _, ok := next[pdnsSecret]; ok {
		t.Fatalf("the chart under test renders %s: Helm still writes it", pdnsSecret)
	}
	if _, ok := next[pdnsExternalSecret]; !ok {
		t.Fatalf("the chart under test renders no %s to take the kept Secret over", pdnsExternalSecret)
	}
	// oldLive renders a release of the history with the live values; it fails
	// the subtest it is given.
	oldLive := func(t *testing.T, v string) map[string]Object {
		t.Helper()
		return render(t, withDependencies(t, extract(t, root, pdnsChart, releaseCommit(t, root, pdnsChart, v))), pdnsRelease, pdnsLiveValues)
	}
	for _, v := range pdnsDeletedFrom {
		t.Run("known answer: "+v+" live, the release under test deletes the Secret", func(t *testing.T) {
			deployed := oldLive(t, v)
			if !helmDeletes(t, deployed, next, stored(t, deployed[pdnsSecret])) {
				t.Fatalf("%s is kept; the Secret of %s has no keep annotation", pdnsSecret, v)
			}
		})
	}
	for _, v := range pdnsKeptFrom {
		t.Run(v+" deployed and live", func(t *testing.T) {
			deployed := oldLive(t, v)
			live := stored(t, deployed[pdnsSecret])
			if helmDeletes(t, deployed, next, live) {
				t.Fatalf("the release under test deletes %s: its seed Job would find no Secret and write new values", pdnsSecret)
			}
			want := map[string]string{"api-key": pdnsKeyValue, "webserver-password": pdnsWebValue}
			if got := secretData(t, deployed[pdnsSecret]); !reflect.DeepEqual(got, want) {
				t.Fatalf("data of the live Secret of %s: %q, want %q", v, got, want)
			}
			if got := pdnsAfterTakeover(t, next, live); !reflect.DeepEqual(got, want) {
				t.Errorf("after the seed and the takeover the Secret holds %q, want the values it held, %q", got, want)
			}
		})
	}
}

// pdnsAfterTakeover is the data the ExternalSecret of the release under test
// writes into the kept Secret once its seed Job has run against it: each key of
// the template, through the ExternalSecret's secretKey and remote path, to the
// line of the seed plan for that path, whose seed:<Secret>/<key> the Job reads
// from the kept Secret (the path being absent). It also checks that the
// ExternalSecret sets the kept Secret's own type (a Secret's type cannot change).
func pdnsAfterTakeover(t *testing.T, next map[string]Object, live corev1.Secret) map[string]string {
	t.Helper()
	var es struct {
		Spec struct {
			Target struct {
				Name     string `json:"name"`
				Template struct {
					Type string            `json:"type"`
					Data map[string]string `json:"data"`
				} `json:"template"`
			} `json:"target"`
			Data []struct {
				SecretKey string `json:"secretKey"`
				RemoteRef struct {
					Key      string `json:"key"`
					Property string `json:"property"`
				} `json:"remoteRef"`
			} `json:"data"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(next[pdnsExternalSecret].JSON, &es); err != nil {
		t.Fatal(err)
	}
	if es.Spec.Target.Name != live.Name {
		t.Fatalf("%s writes Secret %q, not the kept %q", pdnsExternalSecret, es.Spec.Target.Name, live.Name)
	}
	if typ := corev1.SecretType(es.Spec.Target.Template.Type); typ != live.Type && (typ != "" || live.Type != corev1.SecretTypeOpaque) {
		t.Fatalf("%s sets type %q on the kept Secret of type %q", pdnsExternalSecret, typ, live.Type)
	}
	path := map[string]string{}
	for _, d := range es.Spec.Data {
		if d.RemoteRef.Property != "password" {
			t.Fatalf("%s reads property %q of %s; the seed Job writes key password", pdnsExternalSecret, d.RemoteRef.Property, d.RemoteRef.Key)
		}
		path[d.SecretKey] = d.RemoteRef.Key
	}
	seed := map[string]string{}
	for k, o := range next {
		if !strings.HasPrefix(k, "ConfigMap/"+pdnsRelease+"-secrets-seed-") {
			continue
		}
		var c corev1.ConfigMap
		if err := json.Unmarshal(o.JSON, &c); err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(strings.TrimSpace(c.Data["plan"]), "\n") {
			if f := strings.Fields(line); len(f) >= 4 {
				seed[f[0]] = f[3]
			}
		}
	}
	ref := regexp.MustCompile(`^\{\{ (?:\.([a-z0-9-]+)|index \. "([a-z0-9-]+)") \}\}$`)
	out := map[string]string{}
	for key, tmpl := range es.Spec.Target.Template.Data {
		m := ref.FindStringSubmatch(tmpl)
		if m == nil {
			t.Fatalf("%s: template of key %s is %q, not one value", pdnsExternalSecret, key, tmpl)
		}
		p, ok := path[m[1]+m[2]]
		if !ok {
			t.Fatalf("%s: key %s takes %q, which it does not read", pdnsExternalSecret, key, m[1]+m[2])
		}
		src, ok := strings.CutPrefix(seed[p], "seed:"+live.Name+"/")
		if !ok {
			t.Fatalf("%s: key %s comes from %s, whose seed is %q, not a key of Secret %s", pdnsExternalSecret, key, p, seed[p], live.Name)
		}
		v, ok := live.Data[src]
		if !ok {
			t.Fatalf("the seed of %s reads key %s, which the kept Secret does not hold", p, src)
		}
		out[key] = string(v)
	}
	return out
}

// stored is the Secret as the API server keeps it: stringData written into data
// and never stored (k8s.io/kubernetes v1.33.2 pkg/apis/core/v1/conversion.go
// 407-423).
func stored(t *testing.T, o Object) corev1.Secret {
	t.Helper()
	var s corev1.Secret
	if err := json.Unmarshal(o.JSON, &s); err != nil {
		t.Fatal(err)
	}
	for k, v := range s.StringData {
		if s.Data == nil {
			s.Data = map[string][]byte{}
		}
		s.Data[k] = []byte(v)
	}
	s.StringData = nil
	return s
}

// helmDeletes is Helm's step for an object of the deployed release that the
// new release does not hold (pkg/kube/client.go 436-454): it reads the live
// object and deletes it unless its annotation helm.sh/resource-policy is keep.
func helmDeletes(t *testing.T, deployed, next map[string]Object, live corev1.Secret) bool {
	t.Helper()
	k := "Secret/" + live.Name
	if _, ok := deployed[k]; !ok {
		t.Fatalf("%s is not in the deployed release", k)
	}
	if _, ok := next[k]; ok {
		t.Fatalf("%s is in the new release: Helm patches it", k)
	}
	return live.Annotations["helm.sh/resource-policy"] != "keep"
}
