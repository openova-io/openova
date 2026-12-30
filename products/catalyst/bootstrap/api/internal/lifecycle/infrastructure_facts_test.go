package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

// baseFacts is the output day2_facts of a two-region Sovereign whose regions
// are those of the registry fixture (registry): region-a and region-b.
func baseFacts() map[string]string {
	return map[string]string{
		"network_ids_json":        `{"region-a":"net-a","region-b":"net-b"}`,
		"subnet_ids_json":         `{"region-a":"subnet-a","region-b":"subnet-b"}`,
		"security_group_ids_json": `{"region-a":"sg-a","region-b":"sg-b"}`,
		"k3s_server_url":          `{"region-a":"https://10.127.1.2:6443","region-b":"https://10.137.1.2:6443"}`,
		"keypair_name":            "catalyst-t99-key",
		"image_ref":               "image-1",
		"name_prefix":             "catalyst-t99",
	}
}

// regionVars is the data of the sovereign-variables of the cluster of one
// region of the registry fixture, as its first boot writes it.
func regionVars(meshName, meshID string) map[string]string {
	return map[string]string{
		"SOVEREIGN_DEPLOYMENT_ID": "0123456789abcdef",
		"SOVEREIGN_FQDN":          "t99.example.test",
		"CLUSTER_MESH_NAME":       meshName,
		"CLUSTER_MESH_ID":         meshID,
	}
}

// factsState is a state with the outputs day2_facts and network_registry.
func factsState(t *testing.T, facts map[string]string, registryDoc string) []byte {
	t.Helper()
	value, err := json.Marshal(facts)
	if err != nil {
		t.Fatal(err)
	}
	return state(t, `"day2_facts":{"value":`+string(value)+`,"type":["map","string"]},"network_registry":{"value":`+quoted(registryDoc)+`,"type":"string"}`)
}

// TestInfrastructureFactKeys: the keys every module gives are the six facts
// of the unit modules and the prefix of resource names.
func TestInfrastructureFactKeys(t *testing.T) {
	want := []string{"image_ref", "k3s_server_url", "keypair_name", "name_prefix", "network_ids_json", "security_group_ids_json", "subnet_ids_json"}
	if got := InfrastructureFactKeys(); !reflect.DeepEqual(got, want) {
		t.Fatalf("keys %q", got)
	}
}

// TestInfrastructureFacts_EveryKeyAbsentEmptyWrong is the table of every key
// of the ConfigMap against every fault, for the cluster of the SECOND region
// (region-b): absent from its source, empty, and wrong for this cluster. A
// cell is "used" (the document holds want) or the refusal it gives. A plain
// fact is one value for every region, so it cannot be wrong for one cluster:
// that cell is the value used.
func TestInfrastructureFacts_EveryKeyAbsentEmptyWrong(t *testing.T) {
	doc := registry(t)
	type inputs struct {
		facts map[string]string
		vars  map[string]string
		reg   []registryRegion
	}
	type cell struct {
		change  func(*inputs)
		refusal string // "" means used
		want    string // the value the document holds for key when used
	}
	onlyA := func(key, value string) func(*inputs) {
		return func(in *inputs) { in.facts[key] = `{"region-a":"` + value + `"}` }
	}
	emptyB := func(key string) func(*inputs) {
		return func(in *inputs) {
			m := map[string]string{}
			_ = json.Unmarshal([]byte(in.facts[key]), &m)
			m["region-b"] = ""
			b, _ := json.Marshal(m)
			in.facts[key] = string(b)
		}
	}
	drop := func(key string) func(*inputs) { return func(in *inputs) { delete(in.facts, key) } }
	set := func(key, value string) func(*inputs) { return func(in *inputs) { in.facts[key] = value } }
	// emptyUsed is the value the document holds when an empty entry is used;
	// "" means the empty entry is refused.
	perRegion := func(key, emptyUsed string) map[string]cell {
		empty := cell{change: emptyB(key), refusal: "key " + key + " of output day2_facts is empty for region region-b"}
		if emptyUsed != "" {
			empty = cell{change: emptyB(key), want: emptyUsed}
		}
		return map[string]cell{
			"absent": {change: drop(key), refusal: "output day2_facts has no key " + key},
			"empty":  empty,
			"wrong":  {change: onlyA(key, "x"), refusal: "key " + key + " of output day2_facts has no entry for region region-b"},
		}
	}
	plain := func(key string, emptyUsed bool) map[string]cell {
		empty := cell{change: set(key, ""), refusal: "key " + key + " of output day2_facts is empty"}
		if emptyUsed {
			empty = cell{change: set(key, ""), want: ""}
		}
		return map[string]cell{
			"absent": {change: drop(key), refusal: "output day2_facts has no key " + key},
			"empty":  empty,
			"wrong":  {change: func(*inputs) {}, want: baseFacts()[key]},
		}
	}
	table := map[string]map[string]cell{
		"network_ids_json":        perRegion("network_ids_json", ""),
		"subnet_ids_json":         perRegion("subnet_ids_json", ""),
		"security_group_ids_json": perRegion("security_group_ids_json", `{"region-a":"sg-a","region-b":""}`),
		"k3s_server_url":          perRegion("k3s_server_url", ""),
		"keypair_name":            plain("keypair_name", true),
		"image_ref":               plain("image_ref", false),
		"name_prefix":             plain("name_prefix", false),
		"region_code": {
			"absent": {change: func(in *inputs) { delete(in.vars, "CLUSTER_MESH_NAME") }, refusal: "has no CLUSTER_MESH_NAME or CLUSTER_MESH_ID"},
			"empty":  {change: func(in *inputs) { in.reg[1].Code = "" }, refusal: `the region of the network registry with cluster name "t99-region-b" has no code`},
			"wrong": {change: func(in *inputs) { in.vars["CLUSTER_MESH_ID"] = "1" },
				refusal: `no region of the network registry has cluster name "t99-region-b" and cluster identifier "1"`},
		},
		"sovereign_fqdn": {
			"absent": {change: func(in *inputs) { delete(in.vars, "SOVEREIGN_FQDN") }, refusal: "has no SOVEREIGN_FQDN"},
			"empty":  {change: func(in *inputs) { in.vars["SOVEREIGN_FQDN"] = "" }, refusal: "has no SOVEREIGN_FQDN"},
			// The cluster's own value is the source: there is no other to judge it by.
			"wrong": {change: func(in *inputs) { in.vars["SOVEREIGN_FQDN"] = "other.example.test" }, want: "other.example.test"},
		},
		"deployment_id": {
			"absent": {change: func(in *inputs) { delete(in.vars, "SOVEREIGN_DEPLOYMENT_ID") }, refusal: `the cluster names deployment "" in SOVEREIGN_DEPLOYMENT_ID, not "0123456789abcdef"`},
			"empty":  {change: func(in *inputs) { in.vars["SOVEREIGN_DEPLOYMENT_ID"] = "" }, refusal: `the cluster names deployment "" in SOVEREIGN_DEPLOYMENT_ID, not "0123456789abcdef"`},
			"wrong":  {change: func(in *inputs) { in.vars["SOVEREIGN_DEPLOYMENT_ID"] = "fedcba9876543210" }, refusal: `the cluster names deployment "fedcba9876543210" in SOVEREIGN_DEPLOYMENT_ID, not "0123456789abcdef"`},
		},
	}
	if len(table) != len(factRules)+3 {
		t.Fatalf("the table has %d keys; the facts have %d plus region_code, sovereign_fqdn and deployment_id", len(table), len(factRules))
	}
	for key, cells := range table {
		for _, fault := range []string{"absent", "empty", "wrong"} {
			c, ok := cells[fault]
			if !ok {
				t.Errorf("%s %s: no cell", key, fault)
				continue
			}
			regions, err := registryRegions(doc)
			if err != nil {
				t.Fatal(err)
			}
			in := &inputs{facts: baseFacts(), vars: regionVars("t99-region-b", "2"), reg: regions}
			c.change(in)
			facts, err := InfrastructureFactsFromState(factsState(t, in.facts, doc))
			var document, code string
			if err == nil {
				document, code, err = infrastructureFactsDocument(facts, in.reg, in.vars, "0123456789abcdef")
			}
			if c.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), c.refusal) {
					t.Errorf("%s %s: want refused with %q, got %v", key, fault, c.refusal, err)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s %s: want used, refused: %v", key, fault, err)
				continue
			}
			got := map[string]string{}
			if err := json.Unmarshal([]byte(document), &got); err != nil {
				t.Fatal(err)
			}
			if got[key] != c.want || got["region_code"] != "region-b" || code != "region-b" {
				t.Errorf("%s %s: the document holds %q for the key and region %q (%q), want %q and region-b", key, fault, got[key], got["region_code"], code, c.want)
			}
		}
	}
}

// TestInfrastructureFactsFromState: a state without the output, an output
// that is no map of strings, a per-region fact that is no JSON object, a key
// that the post-hand-over step writes itself, and a broken state are refused.
func TestInfrastructureFactsFromState(t *testing.T) {
	doc := registry(t)
	if _, err := InfrastructureFactsFromState(state(t, `"network_registry":{"value":`+quoted(doc)+`}`)); !errors.Is(err, ErrNoInfrastructureFacts) {
		t.Fatalf("no output: %v", err)
	}
	if _, err := InfrastructureFactsFromState(state(t, `"day2_facts":{"value":["a"]}`)); err == nil || err.Error() != "output day2_facts is not a map of strings" {
		t.Fatalf("a list: %v", err)
	}
	if _, err := InfrastructureFactsFromState([]byte("not json")); err == nil {
		t.Fatal("a broken state is read")
	}
	f := baseFacts()
	f["subnet_ids_json"] = `["subnet-a"]`
	if _, err := InfrastructureFactsFromState(factsState(t, f, doc)); err == nil || err.Error() != "key subnet_ids_json of output day2_facts is not a JSON object from region code to string" {
		t.Fatalf("a list of subnets: %v", err)
	}
	for _, key := range []string{"region_code", "sovereign_fqdn", "deployment_id"} {
		f := baseFacts()
		f[key] = "x"
		if _, err := InfrastructureFactsFromState(factsState(t, f, doc)); err == nil || err.Error() != "output day2_facts has key "+key+", which the post-hand-over step writes" {
			t.Errorf("%s given by the module: %v", key, err)
		}
	}
	f = baseFacts()
	f["flavor_default"] = "s7n.large.4"
	got, err := InfrastructureFactsFromState(factsState(t, f, doc))
	if err != nil || got["flavor_default"] != "s7n.large.4" {
		t.Fatalf("a key a module adds: %v, %v", got, err)
	}
}

// TestRegionCode: the code is that of the one region with the cluster's mesh
// name AND identifier.
func TestRegionCode(t *testing.T) {
	regs := []registryRegion{{Code: "a", ClusterName: "n-a", ClusterID: "1"}, {Code: "b", ClusterName: "n-b", ClusterID: "2"}, {Code: "c", ClusterName: "n-b", ClusterID: "3"}}
	for _, c := range []struct{ name, id, want, refusal string }{
		{"n-a", "1", "a", ""},
		{"n-b", "2", "b", ""},
		{"n-b", "3", "c", ""},
		{"n-a", "2", "", `no region of the network registry has cluster name "n-a" and cluster identifier "2"`},
		{"", "1", "", `no region of the network registry has cluster name "" and cluster identifier "1"`},
	} {
		got, err := regionCode(regs, c.name, c.id)
		if got != c.want || (c.refusal == "") != (err == nil) || (err != nil && err.Error() != c.refusal) {
			t.Errorf("%s/%s: %q, %v", c.name, c.id, got, err)
		}
	}
	twice := append(regs, registryRegion{Code: "d", ClusterName: "n-a", ClusterID: "1"})
	if _, err := regionCode(twice, "n-a", "1"); err == nil || err.Error() != `2 regions of the network registry have cluster name "n-a" and cluster identifier "1"` {
		t.Fatalf("two regions: %v", err)
	}
}

// variablesConfigMap is the sovereign-variables of a cluster.
func variablesConfigMap(vars map[string]string) *unstructured.Unstructured {
	data := map[string]any{}
	for k, v := range vars {
		data[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]any{"name": "sovereign-variables", "namespace": "flux-system"}, "data": data}}
}

// factsHeld returns the facts document a cluster's ConfigMap carries.
func factsHeld(t *testing.T, c *dynamicfake.FakeDynamicClient) map[string]string {
	t.Helper()
	obj, err := c.Tracker().Get(configMapsGVR, InfrastructureFactsNamespace, InfrastructureFactsName)
	if err != nil {
		t.Fatalf("the cluster holds no facts ConfigMap: %v", err)
	}
	text, _, _ := unstructured.NestedString(obj.(*unstructured.Unstructured).Object, "data", InfrastructureFactsKey)
	out := map[string]string{}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestDeliverInfrastructureFacts_TwoRegions: each region's cluster gets the
// facts with ITS OWN region code, named by its own sovereign-variables; the
// second region never carries the first region's code. A cluster that names
// another deployment, a cluster without its variables and a cluster without a
// client are refused, each on its own line; the cluster of another deployment
// gets no call.
func TestDeliverInfrastructureFacts_TwoRegions(t *testing.T) {
	doc := registry(t)
	cache := &regions{clients: map[string]*dynamicfake.FakeDynamicClient{
		"0123456789abcdef":            applyingClient(variablesConfigMap(regionVars("t99-region-a", "1"))),
		"0123456789abcdef-region-b-1": applyingClient(variablesConfigMap(regionVars("t99-region-b", "2"))),
		"0123456789abcdef-region-c-2": applyingClient(variablesConfigMap(map[string]string{"SOVEREIGN_DEPLOYMENT_ID": "fedcba9876543210"})),
		"0123456789abcdef-region-d-3": applyingClient(),
		"fedcba9876543210":            applyingClient(variablesConfigMap(regionVars("t99-region-a", "1"))),
	}, broken: map[string]bool{"0123456789abcdef-region-e-4": true}}

	// A key this program does not know is delivered too: the acceptance suite
	// reads control_plane_public_ips_json where the cloud sets no ExternalIP.
	facts := func() map[string]string {
		f := baseFacts()
		f["control_plane_public_ips_json"] = `{"region-a":"192.0.2.10","region-b":"192.0.2.20"}`
		return f
	}
	got := DeliverInfrastructureFacts(context.Background(), factsState(t, facts(), doc), "0123456789abcdef", cache, ApplyInfrastructureFacts)
	want := []string{
		"0123456789abcdef: region region-a",
		"0123456789abcdef-region-b-1: region region-b",
		`0123456789abcdef-region-c-2: the cluster names deployment "fedcba9876543210" in SOVEREIGN_DEPLOYMENT_ID, not "0123456789abcdef"`,
		`0123456789abcdef-region-d-3: read flux-system/sovereign-variables: configmaps "sovereign-variables" not found`,
		"0123456789abcdef-region-e-4: not registered",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lines\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for id, code := range map[string]string{"0123456789abcdef": "region-a", "0123456789abcdef-region-b-1": "region-b"} {
		held := factsHeld(t, cache.clients[id])
		wantDoc := facts()
		wantDoc["region_code"], wantDoc["sovereign_fqdn"], wantDoc["deployment_id"] = code, "t99.example.test", "0123456789abcdef"
		if !reflect.DeepEqual(held, wantDoc) {
			t.Errorf("%s holds %v, want %v", id, held, wantDoc)
		}
	}
	for _, id := range []string{"0123456789abcdef-region-c-2", "0123456789abcdef-region-d-3", "fedcba9876543210"} {
		if _, err := cache.clients[id].Tracker().Get(configMapsGVR, InfrastructureFactsNamespace, InfrastructureFactsName); err == nil {
			t.Errorf("%s got a facts ConfigMap", id)
		}
	}
	if c := calls(cache.clients["fedcba9876543210"]); len(c) != 0 {
		t.Errorf("the cluster of another deployment got %q", c)
	}

	f := baseFacts()
	delete(f, "image_ref")
	if got := DeliverInfrastructureFacts(context.Background(), factsState(t, f, doc), "0123456789abcdef", cache, ApplyInfrastructureFacts); len(got) != 1 || got[0] != "not delivered: output day2_facts has no key image_ref" {
		t.Fatalf("a state without a key: %q", got)
	}
	if got := DeliverInfrastructureFacts(context.Background(), state(t, `"network_registry":{"value":`+quoted(doc)+`}`), "0123456789abcdef", cache, ApplyInfrastructureFacts); len(got) != 1 || got[0] != "not delivered: "+ErrNoInfrastructureFacts.Error() {
		t.Fatalf("a state without the output: %q", got)
	}
	value, _ := json.Marshal(baseFacts())
	if got := DeliverInfrastructureFacts(context.Background(), state(t, `"day2_facts":{"value":`+string(value)+`}`), "0123456789abcdef", cache, ApplyInfrastructureFacts); len(got) != 1 || got[0] != "not delivered: "+ErrNoNetworkRegistry.Error() {
		t.Fatalf("a state without the registry: %q", got)
	}
	var none *regions
	if got := DeliverInfrastructureFacts(context.Background(), factsState(t, baseFacts(), doc), "0123456789abcdef", none, ApplyInfrastructureFacts); len(got) != 1 || got[0] != "not delivered: the parent has no cluster cache" {
		t.Fatalf("no cache: %q", got)
	}
}

// TestApplyInfrastructureFacts: the write is a server-side apply of the
// ConfigMap catalyst-infra/infrastructure-facts under the field manager of
// the facts, taking over fields.
func TestApplyInfrastructureFacts(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = r.Method + " " + r.URL.Path + "?" + r.URL.RawQuery + " " + r.Header.Get("Content-Type") + " " + string(body)
		rw.Header().Set("Content-Type", "application/json")
		_, _ = rw.Write([]byte(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"infrastructure-facts","namespace":"catalyst-infra"}}`))
	}))
	defer srv.Close()
	dyn, err := dynamic.NewForConfig(&rest.Config{Host: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err := ApplyInfrastructureFacts(context.Background(), dyn, InfrastructureFactsConfigMap(`{"region_code":"region-a"}`)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"PATCH /api/v1/namespaces/catalyst-infra/configmaps/infrastructure-facts?",
		"fieldManager=catalyst-api%2Finfrastructure-facts", "force=true", " application/apply-patch+yaml ",
		`"data":{"facts.auto.tfvars.json":"{\"region_code\":\"region-a\"}"}`} {
		if !strings.Contains(got, want) {
			t.Errorf("request %q lacks %q", got, want)
		}
	}
}

// TestInfrastructureFactsVerbsAreGranted: in one region the delivery makes
// exactly a get of the cluster's sovereign-variables and a patch of the facts
// ConfigMap, and the identity of the region's kubeconfig on the parent
// (ServiceAccount kube-system/parent-bootstrap of first boot) may make both.
func TestInfrastructureFactsVerbsAreGranted(t *testing.T) {
	rules := parentBootstrapRules(t)
	region := applyingClient(variablesConfigMap(regionVars("t99-region-a", "1")))
	cache := &regions{clients: map[string]*dynamicfake.FakeDynamicClient{"0123456789abcdef": region}}
	if got := DeliverInfrastructureFacts(context.Background(), factsState(t, baseFacts(), registry(t)), "0123456789abcdef", cache, ApplyInfrastructureFacts); !reflect.DeepEqual(got, []string{"0123456789abcdef: region region-a"}) {
		t.Fatalf("lines %q", got)
	}
	if c := calls(region); !reflect.DeepEqual(c, []string{"get configmaps flux-system/sovereign-variables", "patch configmaps catalyst-infra/infrastructure-facts"}) {
		t.Fatalf("calls %q, want a get of sovereign-variables and a patch of the facts", c)
	}
	for _, a := range region.Actions() {
		name := ""
		if g, ok := a.(k8stesting.GetAction); ok {
			name = g.GetName()
		}
		if !granted(rules, a.GetVerb(), a.GetResource().Group, a.GetResource().Resource, name) {
			t.Errorf("%s %s/%s %q is not granted to parent-bootstrap", a.GetVerb(), a.GetResource().Group, a.GetResource().Resource, name)
		}
	}
}
